package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/ent/setting"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// Waffo 建立收银会话时至少还需 60 秒。订单仅有一分钟时，落单和查价已占去部分时间。
func (cfg *PaymentConfig) supportsTextCheckoutWindow(channel string) bool {
	return channel != "waffo" || cfg.OrderTimeoutMin != 1
}

func (s *PaymentService) createTextOrder(ctx context.Context, req CreateOrderRequest, cfg *PaymentConfig) (*CreateOrderResponse, error) {
	tier := int(req.Amount)
	if !slices.Contains(cfg.TextVoucherChannels, req.PaymentType) || !cfg.supportsTextCheckoutWindow(req.PaymentType) ||
		req.PlanID != 0 || req.purchaseKeyHash == "" || req.Amount != float64(tier) {
		return nil, infraerrors.BadRequest("TEXT_OFFER_UNAVAILABLE", "text offer is unavailable")
	}
	c, err := s.textCatalogFor(ctx, req.PaymentType)
	if err != nil {
		return nil, err
	}
	if c.Products[tier] == "" {
		return nil, infraerrors.BadRequest("TEXT_OFFER_UNAVAILABLE", "text offer is unavailable")
	}
	ret, err := CanonicalizeReturnURL(req.ReturnURL, req.SrcHost, req.SrcURL)
	if err != nil {
		return nil, err
	}
	if ret == "" {
		return nil, infraerrors.BadRequest("INVALID_RETURN_URL", "missing checkout return address")
	}
	user, err := s.userRepo.GetByID(ctx, req.UserID)
	if err != nil {
		return nil, err
	}
	if user.Status != payment.EntityStatusActive {
		return nil, infraerrors.Forbidden("USER_INACTIVE", "user account disabled")
	}
	if err = s.checkCancelRateLimit(ctx, req.UserID, cfg); err != nil {
		return nil, err
	}
	sel := &payment.InstanceSelection{ProviderKey: c.Provider, Config: map[string]string{"product": c.Products[tier], "mode": c.Mode, "store": c.Store, "return_url": ret}}
	o, err := s.createOrderInTx(ctx, req, user, nil, cfg, req.Amount, req.Amount, 0, req.Amount, 0, sel)
	if err != nil {
		if prior, lookupErr := s.findPurchase(ctx, req); prior != nil || lookupErr != nil {
			return prior, lookupErr
		}
		return nil, err
	}
	return s.startTextCheckout(ctx, o)
}

// 远端查价期间管理员可能关闭渠道。新单写入前锁定两项设置，已有订单不经过此处。
func checkTextChannelAtCreation(ctx context.Context, tx *dbent.Tx, channel string) error {
	rows, err := tx.Setting.Query().Where(setting.KeyIn(SettingPaymentEnabled, SettingTextVoucherChannels)).ForShare().All(ctx)
	if err != nil {
		return err
	}
	var enabled, selected bool
	for _, row := range rows {
		switch row.Key {
		case SettingPaymentEnabled:
			enabled = row.Value == "true"
		case SettingTextVoucherChannels:
			selected = slices.Contains(strings.Split(row.Value, ","), channel)
		}
	}
	if !enabled {
		return infraerrors.Forbidden("PAYMENT_DISABLED", "payment system is disabled")
	}
	if !selected {
		return infraerrors.BadRequest("TEXT_OFFER_UNAVAILABLE", "text offer is unavailable")
	}
	return nil
}

func textRefundExpired(paidAt, at time.Time) bool {
	return at.After(paidAt.Add(14 * 24 * time.Hour))
}

type textPaidOrder struct {
	Mode        string    `json:"mode"`
	UpdatedAt   time.Time `json:"updated_at"`
	ID          string    `json:"id"`
	Product     string    `json:"product"`
	Currency    string    `json:"currency"`
	Amount      int64     `json:"amount"`
	Subtotal    int64     `json:"sub_total"`
	Paid        int64     `json:"amount_paid"`
	Due         int64     `json:"amount_due"`
	Tax         int64     `json:"tax_amount"`
	Discount    int64     `json:"discount_amount"`
	Status      string    `json:"status"`
	Type        string    `json:"type"`
	Transaction string    `json:"transaction"`
}
type textPaymentEvent struct {
	ID      string        `json:"id"`
	Request string        `json:"request_id"`
	Status  string        `json:"status"`
	Units   int           `json:"units"`
	Order   textPaidOrder `json:"order"`
	Product struct {
		ID       string `json:"id"`
		Billing  string `json:"billing_type"`
		Currency string `json:"currency"`
		Price    int64  `json:"price"`
	} `json:"product"`
}

func (s *PaymentService) HandleCreemEvent(ctx context.Context, raw []byte, signature string) error {
	c := s.creemClient()
	if !c.validSignature(raw, signature) {
		return infraerrors.Forbidden("INVALID_SIGNATURE", "invalid webhook signature")
	}
	var event struct {
		ID     string          `json:"id"`
		Type   string          `json:"eventType"`
		Object json.RawMessage `json:"object"`
	}
	if json.Unmarshal(raw, &event) != nil || event.ID == "" {
		return infraerrors.BadRequest("INVALID_WEBHOOK", "invalid event")
	}
	switch event.Type {
	case "checkout.completed":
		var v textPaymentEvent
		if err := json.Unmarshal(event.Object, &v); err != nil {
			return err
		}
		if v.Status != "completed" || v.Units != 1 || v.Product.ID != v.Order.Product ||
			v.Product.Billing != "onetime" || v.Product.Price != v.Order.Amount || v.Product.Currency != "USD" {
			return infraerrors.Conflict("PAYMENT_MISMATCH", "checkout does not match the purchased product")
		}
		o, err := s.entClient.PaymentOrder.Query().
			Where(paymentorder.OutTradeNoEQ(v.Request), paymentorder.OrderTypeEQ(TextVoucherOrder)).
			Only(ctx)
		if err != nil {
			return err
		}
		return s.deliverCreemPayment(ctx, o, v.ID, v.Order)
	case "refund.created":
		var v textRefundEvent
		if err := json.Unmarshal(event.Object, &v); err != nil {
			return err
		}
		return s.confirmTextRefundEvent(ctx, v)
	default:
		return nil
	}
}

func (ord textPaidOrder) matchesCreemPayment(o *dbent.PaymentOrder, checkoutID, mode string) bool {
	base := int64(o.Amount * 100)
	product, _ := o.ProviderSnapshot["product"].(string)
	correctAmount := ord.Amount == base && ord.Subtotal == base && ord.Discount == 0 && ord.Tax >= 0 &&
		ord.Paid == ord.Due && (ord.Paid == base || ord.Paid == base+ord.Tax)
	paid := ord.Type == "onetime" && ord.Status == "paid" && ord.Product == product && ord.Currency == "USD" && ord.ID != "" && ord.Transaction != ""
	checkoutMatches := checkoutID != "" && (o.PaymentTradeNo == "" || o.PaymentTradeNo == checkoutID)
	return o.PaymentType == "creem" && product != "" && correctAmount && paid && checkoutMatches &&
		o.ProviderSnapshot["mode"] == mode && (ord.Mode == "" || ord.Mode == mode)
}

func (s *PaymentService) deliverCreemPayment(ctx context.Context, original *dbent.PaymentOrder, checkoutID string, ord textPaidOrder) error {
	mode := s.creemClient().mode
	if !ord.matchesCreemPayment(original, checkoutID, mode) {
		return infraerrors.Conflict("PAYMENT_MISMATCH", "checkout does not match the purchased product")
	}
	// Both a signed event and a checkout can still report "paid" after a refund.
	// Check the current transaction before first issuance, outside the order lock.
	if original.PaidAt == nil && !refundBeforeIssue(original) {
		lot := textRefundLot{txID: ord.Transaction, merchantOrder: ord.ID, cents: ord.Paid}
		transaction, err := s.textRefundTransaction(ctx, original, lot)
		if err != nil {
			return err
		}
		if transaction.Mode != mode || transaction.Type != "payment" {
			return infraerrors.Conflict("PAYMENT_MISMATCH", "transaction does not match merchant environment")
		}
		if lot.matchesRefund(transaction) && lot.matchesOrder(&ord) {
			// The payment event may be the first evidence of a missing refund notice.
			pending, err := s.holdTextRefund(ctx, original, checkoutID, &ord, lot)
			if err != nil || pending.Status == OrderStatusRefunded {
				return err
			}
			_, err = s.finishTextRefund(ctx, pending, true)
			return err
		}
		if !lot.matchesUnrefunded(transaction) {
			return infraerrors.Conflict("PAYMENT_MISMATCH", "transaction does not match the paid order")
		}
	}
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	o, err := tx.PaymentOrder.Query().
		Where(paymentorder.IDEQ(original.ID), paymentorder.OutTradeNoEQ(original.OutTradeNo), paymentorder.OrderTypeEQ(TextVoucherOrder)).
		ForUpdate().Only(ctx)
	if err != nil {
		return err
	}
	if !ord.matchesCreemPayment(o, checkoutID, mode) || (original.PaidAt != nil && o.PaidAt == nil) {
		return infraerrors.Conflict("PAYMENT_MISMATCH", "order changed during payment verification")
	}
	if refundBeforeIssue(o) {
		return matchRefundedPayment(o, ord.Transaction, ord.ID, ord.Paid)
	}
	return issueTextVoucher(ctx, tx, o, checkoutID, ord)
}

func issueTextVoucher(ctx context.Context, tx *dbent.Tx, o *dbent.PaymentOrder, checkoutID string, ord textPaidOrder) error {
	now := time.Now()
	if ord.UpdatedAt.IsZero() || ord.UpdatedAt.After(now) {
		return infraerrors.Conflict("PAYMENT_TIME_UNVERIFIED", "missing or future paid order timestamp")
	}
	if o.PaidAt != nil {
		rows, err := tx.QueryContext(ctx, "SELECT 1 FROM text_purchase_vouchers WHERE order_id=$1 AND transaction_id=$2 AND merchant_order_id=$3 AND paid_cents=$4", o.ID, ord.Transaction, ord.ID, ord.Paid)
		if err != nil {
			return err
		}
		matched := rows.Next()
		if err = rows.Close(); err != nil {
			return err
		}
		if !matched {
			return infraerrors.Conflict("PAYMENT_MISMATCH", "payment already fulfilled by another transaction")
		}
		// Earlier releases used the local fulfillment time. A matching replay may
		// correct it backwards but can never extend the refund period.
		if o.CompletedAt != nil && o.PaidAt.Equal(*o.CompletedAt) && ord.UpdatedAt.Before(*o.PaidAt) {
			if err = tx.PaymentOrder.UpdateOneID(o.ID).SetPaidAt(ord.UpdatedAt).Exec(ctx); err != nil {
				return err
			}
			return tx.Commit()
		}
		return nil
	}
	if o.Status != OrderStatusPending && o.Status != OrderStatusExpired && o.Status != OrderStatusCancelled {
		return infraerrors.Conflict("INVALID_STATUS", "order cannot receive payment")
	}
	var random [14]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	code := "TXT-" + hex.EncodeToString(random[:])
	rc, err := tx.RedeemCode.Create().SetCode(code).SetType(TextVoucherOrder).SetValue(o.Amount).SetStatus(StatusUnused).Save(ctx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO text_purchase_vouchers(order_id,user_id,redeem_id,transaction_id,merchant_order_id,paid_cents,points) VALUES($1,$2,$3,$4,$5,$6,$7)", o.ID, o.UserID, rc.ID, ord.Transaction, ord.ID, ord.Paid, o.Amount)
	if err != nil {
		return err
	}
	_, err = tx.PaymentOrder.UpdateOneID(o.ID).SetPaidAt(ord.UpdatedAt).SetCompletedAt(now).SetStatus(OrderStatusCompleted).SetPaymentTradeNo(checkoutID).SetPayAmount(float64(ord.Paid) / 100).ClearPayURL().ClearCheckoutCiphertext().SetRechargeCode(code).Save(ctx)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func lockTextBuyer(ctx context.Context, tx *dbent.Tx, id int64) error {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM users WHERE id=$1 AND deleted_at IS NULL FOR UPDATE", id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return sql.ErrNoRows
	}
	return rows.Err()
}
func claimTextPurchase(ctx context.Context, tx *dbent.Tx, uid, redeemID int64) error {
	if err := lockTextBuyer(ctx, tx, uid); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE text_purchase_vouchers SET redeemed_at=now() WHERE user_id=$1 AND redeem_id=$2 AND NOT refund_hold AND redeemed_at IS NULL", uid, redeemID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRedeemCodeNotFound
	}
	return nil
}
