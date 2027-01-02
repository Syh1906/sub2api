package service

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	sqlbuilder "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/ent/user"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type textRefundEvent struct {
	Order    *textPaidOrder `json:"order"`
	Checkout struct {
		ID      string `json:"id"`
		Request string `json:"request_id"`
		Mode    string `json:"mode"`
	} `json:"checkout"`
	ID          string           `json:"id"`
	Status      string           `json:"status"`
	Amount      int64            `json:"refund_amount"`
	Currency    string           `json:"refund_currency"`
	Transaction creemTransaction `json:"transaction"`
}

type creemTransaction struct {
	Mode     string `json:"mode"`
	Type     string `json:"type"`
	ID       string `json:"id"`
	Order    string `json:"order"`
	Currency string `json:"currency"`
	Status   string `json:"status"`
	Refunded int64  `json:"refunded_amount"`
	Paid     int64  `json:"amount_paid"`
}
type textRefundLot struct {
	txID, merchantOrder string
	cents               int64
	waffoRefundID       string
	redeemed            sql.NullTime
	spent               float64
	held                bool
}

func readRefundLot(ctx context.Context, c *dbent.Client, id int64) (textRefundLot, error) {
	var lot textRefundLot
	rows, err := c.QueryContext(ctx, "SELECT transaction_id,merchant_order_id,paid_cents,redeemed_at,spent,refund_hold FROM text_purchase_vouchers WHERE order_id=$1", id)
	if err != nil {
		return lot, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err = rows.Err(); err != nil {
			return lot, err
		}
		return lot, sql.ErrNoRows
	}
	err = rows.Scan(&lot.txID, &lot.merchantOrder, &lot.cents, &lot.redeemed, &lot.spent, &lot.held)
	return lot, err
}

func (s *PaymentService) textRefundRequiresUnredeemed(paidAt time.Time) bool {
	return !s.textVoucherUnredeemedFrom.IsZero() && !paidAt.Before(s.textVoucherUnredeemedFrom)
}

// Hold the voucher or the original purchase's unused points under the buyer lock.
func (s *PaymentService) requestTextRefund(ctx context.Context, oid, uid int64, reason string) error {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	o, err := lockTextRefundOrder(ctx, tx, uid, oid)
	if err != nil {
		return err
	}
	if o.Status == OrderStatusRefundRequested {
		return nil
	}
	if (o.Status != OrderStatusCompleted && o.Status != OrderStatusRefundFailed) || o.PaidAt == nil || textRefundExpired(*o.PaidAt, time.Now()) {
		return infraerrors.Conflict("REFUND_INELIGIBLE", "order cannot be refunded")
	}
	lot, err := readRefundLot(ctx, tx.Client(), oid)
	if err != nil {
		return err
	}
	if lot.held || lot.spent != 0 {
		return infraerrors.Conflict("REFUND_INELIGIBLE", "points already used or held")
	}
	if lot.redeemed.Valid && s.textRefundRequiresUnredeemed(*o.PaidAt) {
		return infraerrors.Conflict("REFUND_INELIGIBLE", "voucher already redeemed")
	}
	if _, err = tx.ExecContext(ctx, "UPDATE text_purchase_vouchers SET refund_hold=true WHERE order_id=$1", oid); err != nil {
		return err
	}
	if lot.redeemed.Valid {
		if err := guardRedeemedRefund(ctx, tx, uid); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, "UPDATE users SET balance=balance-$1,updated_at=now() WHERE id=$2 AND balance >= $1", o.Amount, uid)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return infraerrors.Conflict("REFUND_INELIGIBLE", "insufficient available points")
		}
	}
	now := time.Now()
	_, err = tx.PaymentOrder.UpdateOneID(oid).SetStatus(OrderStatusRefundRequested).SetRefundRequestedAt(now).SetRefundRequestReason(strings.TrimSpace(reason)).SetRefundAmount(o.Amount).SetRefundRequestedBy(fmt.Sprint(uid)).Save(ctx)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err == nil && lot.redeemed.Valid {
		s.invalidateRefundBalanceCache(ctx, uid)
	}
	return err
}

// REFUNDING records approval before dispatch. A second operator may resume this
// state. Once PENDING is committed, only the winner may contact the provider.
func (s *PaymentService) sendTextRefund(ctx context.Context, o *dbent.PaymentOrder) (*RefundResult, error) {
	if o.RefundRequestedAt == nil {
		return nil, infraerrors.Conflict("INVALID_STATUS", "missing refund request")
	}
	attempt := paymentorder.RefundRequestedAtEQ(*o.RefundRequestedAt)
	if o.Status == OrderStatusRefundRequested {
		n, err := s.entClient.PaymentOrder.Update().Where(paymentorder.ID(o.ID), attempt, paymentorder.StatusEQ(OrderStatusRefundRequested)).SetStatus(OrderStatusRefunding).Save(ctx)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, infraerrors.Conflict("INVALID_STATUS", "refund approval already handled")
		}
	}
	lot, err := readRefundLot(ctx, s.entClient, o.ID)
	if err != nil {
		return nil, err
	}
	if !lot.held {
		return nil, infraerrors.Conflict("REFUND_INELIGIBLE", "no refund hold")
	}
	n, err := s.entClient.PaymentOrder.Update().Where(paymentorder.ID(o.ID), attempt, paymentorder.StatusEQ(OrderStatusRefunding)).SetStatus(OrderStatusRefundPending).Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, infraerrors.Conflict("INVALID_STATUS", "refund already submitted")
	}
	if o.PaymentType == "waffo" {
		return &RefundResult{Warning: "waffo_dashboard_required", TransactionID: lot.txID, RequestedAt: o.RefundRequestedAt}, nil
	}
	status, callErr := s.dispatchTextRefund(ctx, o, lot)
	// Once the merchant has responded, a disconnected operator must not prevent
	// saving the terminal result and returning this hold exactly once.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	switch {
	case creemRequestNotSent(callErr), creemRequestRejected(callErr):
		return s.finishTextRefund(settle, o, false)
	case callErr != nil:
		return nil, callErr
	case status == "failed", status == "canceled":
		return s.finishTextRefund(settle, o, false)
	case status == "succeeded":
		return s.finishTextRefund(settle, o, true)
	case status == "pending", status == "requiresAction":
		return &RefundResult{Warning: "pending"}, nil
	default:
		return nil, fmt.Errorf("unknown refund status")
	}
}

// Guard the single external call against an operator resolving a stranded
// PENDING marker. Process death releases this order lock, never its durable marker.
func (s *PaymentService) dispatchTextRefund(ctx context.Context, o *dbent.PaymentOrder, lot textRefundLot) (string, error) {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return "", creemNotSent{err}
	}
	defer func() { _ = tx.Rollback() }()
	current, err := tx.PaymentOrder.Query().Where(paymentorder.ID(o.ID), paymentorder.RefundRequestedAtEQ(*o.RefundRequestedAt), paymentorder.StatusEQ(OrderStatusRefundPending)).ForUpdate().Only(ctx)
	if err != nil {
		return "", creemNotSent{err}
	}
	if hasTextRefundNotice(current) {
		return "", infraerrors.Conflict("REFUND_UNCONFIRMED", "the merchant has already reported this refund")
	}
	c := s.creemClient()
	if c.mode != o.ProviderSnapshot["mode"] {
		return "", creemNotSent{fmt.Errorf("wrong store mode")}
	}
	var result struct {
		Status string `json:"status"`
	}
	err = c.call(ctx, "POST", "/v1/refunds", map[string]string{"transaction_id": lot.txID}, &result)
	return result.Status, err
}

func (s *PaymentService) finishTextRefund(ctx context.Context, o *dbent.PaymentOrder, success bool) (*RefundResult, error) {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := lockTextRefundOrder(ctx, tx, o.UserID, o.ID)
	if err != nil {
		return nil, err
	}
	if current.Status == OrderStatusRefunded {
		return &RefundResult{Success: true}, nil
	}
	if current.Status == OrderStatusRefundFailed && !success {
		return &RefundResult{Warning: "provider_rejected"}, nil
	}
	if current.Status != OrderStatusRefundRequested && current.Status != OrderStatusRefunding && current.Status != OrderStatusRefundPending {
		return nil, infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "refund requires an original order hold")
	}
	if current.ProviderSnapshot["waffo_refund_id"] != o.ProviderSnapshot["waffo_refund_id"] {
		return nil, infraerrors.Conflict("REFUND_UNCONFIRMED", "a new Waffo notice requires a matching refund check")
	}
	if hasTextRefundNotice(current) && hasTextRefundNotice(o) {
		if current.ProviderSnapshot["refunded_transaction"] != o.ProviderSnapshot["refunded_transaction"] {
			return nil, infraerrors.Conflict("REFUND_MISMATCH", "merchant transaction changed")
		}
	} else if o.RefundRequestedAt == nil || current.RefundRequestedAt == nil || !current.RefundRequestedAt.Equal(*o.RefundRequestedAt) {
		return nil, infraerrors.Conflict("REFUND_ATTEMPT_CHANGED", "refund request changed")
	}
	return s.settleTextRefund(ctx, tx, current, success)
}

func lockTextRefundOrder(ctx context.Context, tx *dbent.Tx, uid, oid int64) (*dbent.PaymentOrder, error) {
	// Serialize balance changes and redemptions, but allow the FK check of a
	// concurrent voucher insert that already holds the order lock.
	_, err := tx.User.Query().Where(user.ID(uid), user.DeletedAtIsNil()).
		ForUpdate(func(o *sqlbuilder.LockOptions) { o.Strength = sqlbuilder.LockNoKeyUpdate }).OnlyID(ctx)
	if err != nil {
		return nil, err
	}
	return tx.PaymentOrder.Query().Where(paymentorder.ID(oid), paymentorder.UserID(uid), paymentorder.OrderTypeEQ(TextVoucherOrder)).ForUpdate().Only(ctx)
}

// The caller holds both the buyer and order locks and has validated the attempt.
func (s *PaymentService) settleTextRefund(ctx context.Context, tx *dbent.Tx, o *dbent.PaymentOrder, success bool) (*RefundResult, error) {
	if hasTextRefundNotice(o) && !success {
		return nil, infraerrors.Conflict("REFUND_UNCONFIRMED", "a successful merchant notice prevents releasing the hold")
	}
	if refundBeforeIssue(o) {
		if err := tx.PaymentOrder.UpdateOneID(o.ID).SetStatus(OrderStatusRefunded).SetRefundAt(time.Now()).Exec(ctx); err != nil {
			return nil, err
		}
		return &RefundResult{Success: true}, tx.Commit()
	}
	lot, err := readRefundLot(ctx, tx.Client(), o.ID)
	if err != nil {
		return nil, err
	}
	if !lot.held {
		return nil, infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "missing refund hold")
	}
	update := tx.PaymentOrder.UpdateOneID(o.ID)
	result := &RefundResult{Success: success}
	if success {
		update.SetStatus(OrderStatusRefunded).SetRefundAt(time.Now())
		if _, err = tx.ExecContext(ctx, "UPDATE redeem_codes SET status='disabled' WHERE id=(SELECT redeem_id FROM text_purchase_vouchers WHERE order_id=$1) AND status='unused'", o.ID); err != nil {
			return nil, err
		}
	} else {
		update.SetStatus(OrderStatusRefundFailed)
		result.Warning = "provider_rejected"
		if lot.redeemed.Valid {
			if _, err = tx.ExecContext(ctx, "UPDATE users SET balance=balance+$1,updated_at=now() WHERE id=$2", o.Amount, o.UserID); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE text_purchase_vouchers SET refund_hold=false WHERE order_id=$1", o.ID); err != nil {
			return nil, err
		}
	}
	if _, err = update.Save(ctx); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if !success && lot.redeemed.Valid {
		s.invalidateRefundBalanceCache(ctx, o.UserID)
	}
	return result, nil
}

// A refund can precede the first local fulfillment. Keep its identity on the
// original order so a later payment event cannot create a voucher for it.
func hasTextRefundNotice(o *dbent.PaymentOrder) bool {
	return o.ProviderSnapshot["refunded_transaction"] != nil
}

func refundBeforeIssue(o *dbent.PaymentOrder) bool {
	return o.ProviderSnapshot["refund_before_issue"] == true && hasTextRefundNotice(o)
}

func matchRefundedPayment(o *dbent.PaymentOrder, transaction, order string, cents int64) error {
	amountMatches := o.PayAmount == float64(cents)/100
	if o.PaymentType == "waffo" && cents == 0 {
		// Only a signed refund notice can omit amounts. Settlement requires the merchant payment.
		amountMatches = true
	} else if o.PaymentType == "waffo" && o.PaidAt == nil {
		// The checkout price is not proof of what was charged (tax may apply).
		expected, _ := o.ProviderSnapshot["waffo_notice_cents"].(string)
		amountMatches = expected == "" || expected == fmt.Sprint(cents)
	}
	if o.ProviderSnapshot["refunded_transaction"] != transaction || o.ProviderSnapshot["refunded_order"] != order || !amountMatches {
		return infraerrors.Conflict("REFUND_MISMATCH", "refund does not match the original payment")
	}
	return nil
}

func (s *PaymentService) creemRefundOrder(ctx context.Context, v textRefundEvent) (*dbent.PaymentOrder, error) {
	q := s.entClient.PaymentOrder.Query().Where(paymentorder.OrderTypeEQ(TextVoucherOrder), paymentorder.PaymentTypeEQ("creem"))
	switch {
	case v.Checkout.Request != "":
		q.Where(paymentorder.OutTradeNoEQ(v.Checkout.Request))
	case v.Checkout.ID != "":
		q.Where(paymentorder.PaymentTradeNoEQ(v.Checkout.ID))
	default:
		// Older events may only identify the transaction. Never guess by amount or buyer.
		q.Where(func(sel *sqlbuilder.Selector) {
			lots := sqlbuilder.Table("text_purchase_vouchers")
			sel.Where(sqlbuilder.Or(
				sqlbuilder.In(sel.C(paymentorder.FieldID), sqlbuilder.Select(lots.C("order_id")).From(lots).
					Where(sqlbuilder.EQ(lots.C("transaction_id"), v.Transaction.ID))),
				sqljson.ValueEQ(sel.C(paymentorder.FieldProviderSnapshot), v.Transaction.ID, sqljson.Path("refunded_transaction")),
			))
		})
	}
	o, err := q.Only(ctx)
	if dbent.IsNotFound(err) || dbent.IsNotSingular(err) {
		return nil, infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "refund cannot be linked to one original purchase")
	}
	if err != nil {
		return nil, err
	}
	mode := s.creemClient().mode
	if o.ProviderSnapshot["mode"] != mode || (v.Checkout.Mode != "" && v.Checkout.Mode != mode) ||
		(v.Transaction.Mode != "" && v.Transaction.Mode != mode) || (v.Transaction.Type != "" && v.Transaction.Type != "payment") ||
		(v.Checkout.ID != "" && o.PaymentTradeNo != "" && v.Checkout.ID != o.PaymentTradeNo) {
		return nil, infraerrors.Conflict("REFUND_MISMATCH", "refund does not match checkout")
	}
	return o, nil
}

func (s *PaymentService) confirmTextRefundEvent(ctx context.Context, v textRefundEvent) error {
	t := v.Transaction
	if v.ID == "" || v.Status != "succeeded" || v.Currency != "USD" || v.Amount <= 0 || t.ID == "" || t.Order == "" {
		return infraerrors.BadRequest("INVALID_REFUND", "invalid refund event")
	}
	o, err := s.creemRefundOrder(ctx, v)
	if err != nil {
		return err
	}
	refund := textRefundLot{txID: t.ID, merchantOrder: t.Order, cents: v.Amount}
	if !refund.matchesRefund(t) && !refund.matchesUnrefunded(t) {
		return infraerrors.Conflict("REFUND_MISMATCH", "expected a full refund of the original payment")
	}
	checkoutID := o.PaymentTradeNo
	var paid *textPaidOrder
	if o.PaidAt == nil && !refundBeforeIssue(o) {
		if checkoutID == "" {
			checkoutID = v.Checkout.ID
		}
		if checkoutID == "" || o.ProviderSnapshot["checkout_phase"] == "ready" {
			return infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "missing original checkout")
		}
		paid = v.Order
		if paid != nil && (!paid.matchesCreemPayment(o, checkoutID, s.creemClient().mode) ||
			!refund.matchesOrder(paid)) {
			return infraerrors.Conflict("REFUND_MISMATCH", "refund does not match the purchased product")
		}
		// The full charge can include tax. Only the verified checkout can
		// confirm the difference; the two signed references allow a hold first.
		if paid == nil && (v.Checkout.Request != o.OutTradeNo || v.Checkout.ID != o.PaymentTradeNo || v.Amount < int64(o.Amount*100)) {
			return infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "missing a verified checkout and order reference")
		}
	}
	// A signed success can still contain a pre-refund transaction snapshot.
	// Block issuance and redemption before the merchant read can fail or return stale data.
	pending, err := s.holdTextRefund(ctx, o, checkoutID, paid, refund)
	if err != nil || pending.Status == OrderStatusRefunded {
		return err
	}
	if refund.matchesRefund(t) && pending.PaidAt != nil {
		_, err = s.finishTextRefund(ctx, pending, true)
		return err
	}
	return s.confirmPendingTextRefund(ctx, pending)
}

func (s *PaymentService) confirmPendingTextRefund(ctx context.Context, pending *dbent.PaymentOrder) error {
	result, err := s.queryTextRefund(ctx, pending)
	if err != nil {
		return err
	}
	if !result.Success {
		return infraerrors.Conflict("REFUND_UNCONFIRMED", "awaiting confirmation of the full refund")
	}
	return nil
}

// Recheck under the buyer and order locks because issuance or redemption
// may have completed since the notice was matched to the purchase.
func (s *PaymentService) holdTextRefund(ctx context.Context, original *dbent.PaymentOrder, checkoutID string, paid *textPaidOrder, refund textRefundLot) (*dbent.PaymentOrder, error) {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	o, err := lockTextRefundOrder(ctx, tx, original.UserID, original.ID)
	if err != nil {
		return nil, err
	}
	if o.PaymentType != original.PaymentType ||
		o.ProviderSnapshot["mode"] != original.ProviderSnapshot["mode"] || o.ProviderSnapshot["store"] != original.ProviderSnapshot["store"] ||
		o.OutTradeNo != original.OutTradeNo || (o.PaymentTradeNo != "" && o.PaymentTradeNo != checkoutID) {
		return nil, infraerrors.Conflict("REFUND_MISMATCH", "order changed during refund verification")
	}
	if o.PaidAt == nil && (o.Amount != original.Amount || o.ProviderSnapshot["product"] != original.ProviderSnapshot["product"]) {
		return nil, infraerrors.Conflict("REFUND_MISMATCH", "order changed during refund verification")
	}
	if hasTextRefundNotice(o) {
		if id, _ := o.ProviderSnapshot["waffo_refund_id"].(string); id != "" && id != refund.waffoRefundID {
			return nil, infraerrors.Conflict("REFUND_MISMATCH", "merchant refund changed")
		}
		err = matchRefundedPayment(o, refund.txID, refund.merchantOrder, refund.cents)
		if err != nil || o.PaidAt != nil || paid == nil {
			return o, err
		}
		// An in-flight verified checkout can complete a references-only Creem hold.
		o, err = tx.PaymentOrder.UpdateOneID(o.ID).SetPaidAt(paid.UpdatedAt).Save(ctx)
		if err != nil {
			return nil, err
		}
		return o, tx.Commit()
	}
	var paidAt *time.Time
	if paid != nil {
		paidAt = &paid.UpdatedAt
	}
	pending, err := prepareTextRefundNotice(ctx, tx, o, checkoutID, paidAt, refund)
	if err != nil || pending.Status == OrderStatusRefunded {
		return pending, err
	}
	return pending, tx.Commit()
}

// The caller has matched the merchant notice under the buyer and order locks.
// Before issuance, the order itself is the only durable record of the payment.
func prepareTextRefundNotice(ctx context.Context, tx *dbent.Tx, o *dbent.PaymentOrder, checkoutID string, paidAt *time.Time, refund textRefundLot) (*dbent.PaymentOrder, error) {
	update := tx.PaymentOrder.UpdateOneID(o.ID)
	if refund.waffoRefundID != "" {
		o.ProviderSnapshot["waffo_refund_id"] = refund.waffoRefundID
	}
	if o.PaidAt == nil {
		if o.ProviderSnapshot["checkout_phase"] == "ready" ||
			(o.Status != OrderStatusPending && o.Status != OrderStatusExpired && o.Status != OrderStatusCancelled) {
			return nil, infraerrors.Conflict("REFUND_MISMATCH", "order cannot accept this refund")
		}
		o.ProviderSnapshot["refund_before_issue"] = true
		update.SetNillablePaidAt(paidAt).SetPaymentTradeNo(checkoutID).ClearPayURL().ClearCheckoutCiphertext()
		if refund.waffoRefundID == "" {
			update.SetPayAmount(float64(refund.cents) / 100)
		} else if refund.cents != 0 {
			o.ProviderSnapshot["waffo_notice_cents"] = fmt.Sprint(refund.cents)
		}
	} else {
		lot, err := readRefundLot(ctx, tx.Client(), o.ID)
		if err != nil {
			return nil, err
		}
		amountKnown := refund.waffoRefundID == "" || refund.cents != 0
		if lot.txID != refund.txID || lot.merchantOrder != refund.merchantOrder || (amountKnown && lot.cents != refund.cents) {
			return nil, infraerrors.Conflict("REFUND_MISMATCH", "refund does not match the issued voucher")
		}
		if o.Status == OrderStatusRefunded {
			return o, nil
		}
		if lot.held {
			if o.RefundRequestedAt == nil || (o.Status != OrderStatusRefundRequested && o.Status != OrderStatusRefunding && o.Status != OrderStatusRefundPending) {
				return nil, infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "refund hold requires review")
			}
		} else {
			if lot.redeemed.Valid || lot.spent != 0 || (o.Status != OrderStatusCompleted && o.Status != OrderStatusRefundFailed) {
				return nil, infraerrors.Conflict("REFUND_RECONCILIATION_REQUIRED", "refund requires review of the original purchase")
			}
			if _, err = tx.ExecContext(ctx, "UPDATE text_purchase_vouchers SET refund_hold=true WHERE order_id=$1", o.ID); err != nil {
				return nil, err
			}
		}
	}
	o.ProviderSnapshot["refunded_transaction"] = refund.txID
	o.ProviderSnapshot["refunded_order"] = refund.merchantOrder
	return update.SetProviderSnapshot(o.ProviderSnapshot).SetStatus(OrderStatusRefundPending).SetRefundAmount(o.Amount).Save(ctx)
}

func (lot textRefundLot) matchesOrder(o *textPaidOrder) bool {
	return o != nil && o.Transaction == lot.txID && o.ID == lot.merchantOrder && o.Paid == lot.cents &&
		!o.UpdatedAt.IsZero() && !o.UpdatedAt.After(time.Now())
}

func (lot textRefundLot) matchesRefund(t creemTransaction) bool {
	return t.ID == lot.txID && t.Order == lot.merchantOrder && t.Currency == "USD" && t.Status == "refunded" && t.Refunded == lot.cents && t.Paid == lot.cents
}
func (s *PaymentService) queryTextRefund(ctx context.Context, o *dbent.PaymentOrder) (*RefundResult, error) {
	if o.Status == OrderStatusRefunded {
		return &RefundResult{Success: true}, nil
	}
	if o.Status != OrderStatusRefundPending {
		return nil, infraerrors.Conflict("INVALID_STATUS", "no pending refund")
	}
	if o.PaymentType == "waffo" && hasTextRefundNotice(o) {
		return s.queryWaffoRefundNotice(ctx, o)
	}
	var lot textRefundLot
	if refundBeforeIssue(o) {
		lot.txID, _ = o.ProviderSnapshot["refunded_transaction"].(string)
		lot.merchantOrder, _ = o.ProviderSnapshot["refunded_order"].(string)
		lot.cents = int64(math.Round(o.PayAmount * 100))
		if o.PaidAt == nil {
			// A notice with only the two original references can block issuance,
			// but settlement still requires the matching checkout and transaction.
			paid, err := s.completedCreemOrder(ctx, o, o.PaymentTradeNo)
			if err != nil {
				return nil, err
			}
			if !lot.matchesOrder(paid) {
				return nil, infraerrors.Conflict("REFUND_MISMATCH", "refund does not match the original checkout")
			}
			if _, err = s.entClient.PaymentOrder.Update().Where(paymentorder.ID(o.ID), paymentorder.StatusEQ(OrderStatusRefundPending),
				paymentorder.PaymentTradeNoEQ(o.PaymentTradeNo), paymentorder.PaidAtIsNil()).SetPaidAt(paid.UpdatedAt).Save(ctx); err != nil {
				return nil, err
			}
		}
	} else {
		var err error
		lot, err = readRefundLot(ctx, s.entClient, o.ID)
		if err != nil {
			return nil, err
		}
	}
	t, err := s.textRefundTransaction(ctx, o, lot)
	if err != nil {
		return nil, err
	}
	if o.PaymentType == "creem" && hasTextRefundNotice(o) && (t.Mode != o.ProviderSnapshot["mode"] || t.Type != "payment") {
		return nil, infraerrors.Conflict("REFUND_MISMATCH", "transaction does not match merchant environment")
	}
	if lot.matchesRefund(t) {
		return s.finishTextRefund(ctx, o, true)
	}
	if !hasTextRefundNotice(o) && lot.matchesUnrefunded(t) {
		return &RefundResult{Warning: "merchant_confirmation_required", TransactionID: lot.txID, RequestedAt: o.RefundRequestedAt}, nil
	}
	return &RefundResult{Warning: "pending"}, nil
}

func (lot textRefundLot) matchesUnrefunded(t creemTransaction) bool {
	return t.ID == lot.txID && t.Order == lot.merchantOrder && t.Currency == "USD" && t.Status == "paid" && t.Paid == lot.cents && t.Refunded == 0
}
func (s *PaymentService) textRefundTransaction(ctx context.Context, o *dbent.PaymentOrder, lot textRefundLot) (creemTransaction, error) {
	if o.PaymentType == "waffo" {
		return waffoRefundTransaction(ctx, o, lot)
	}
	var t creemTransaction
	c := s.creemClient()
	if o.ProviderSnapshot["mode"] != c.mode {
		return t, infraerrors.Conflict("CREEM_UNAVAILABLE", "wrong store mode")
	}
	err := c.call(ctx, "GET", "/v1/transactions?transaction_id="+url.QueryEscape(lot.txID), nil, &t)
	return t, err
}
