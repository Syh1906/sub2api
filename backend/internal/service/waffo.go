package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type textCatalog struct {
	Provider string `json:"-"`
	Mode     string
	Store    string
	Products map[int]string
}

func (s *PaymentService) textCatalogFor(ctx context.Context, provider string) (textCatalog, error) {
	c := textCatalog{Provider: provider, Products: make(map[int]string)}
	switch c.Provider {
	case "creem":
		merchant := s.creemClient()
		c.Mode = merchant.mode
		for _, tier := range textTiers {
			if merchant.ready(tier) {
				c.Products[tier] = merchant.products[tier]
			}
		}
	case "waffo":
		if err := s.paymentResume().ensureSigningKey(); err != nil {
			return c, err
		}
		if err := waffoCall(ctx, "/catalog", nil, "", &c); err != nil {
			return c, err
		}
		if c.Store == "" || c.Mode != os.Getenv("WAFFO_MODE") || (c.Mode != "test" && c.Mode != "prod") {
			return c, infraerrors.ServiceUnavailable("TEXT_OFFER_UNAVAILABLE", "incorrect Waffo environment")
		}
	default:
		return c, infraerrors.ServiceUnavailable("TEXT_OFFER_UNAVAILABLE", "unknown purchase channel")
	}
	return c, nil
}

// 商户私钥只在 SDK 进程中使用。套接字由该进程和账户服务独占。
func waffoCall(ctx context.Context, path string, raw []byte, signature string, result any) error {
	socket := os.Getenv("WAFFO_SOCKET")
	if socket == "" {
		if path == "/checkout" {
			return errWaffoNotSent
		}
		return infraerrors.ServiceUnavailable("TEXT_OFFER_UNAVAILABLE", "Waffo is not configured")
	}
	client := http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://waffo"+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set("X-Waffo-Signature", signature)
		// Older accounts require /verify to return a fully checked transaction.
		req.Header.Set("X-Waffo-Refund-Notice", "1")
	}
	resp, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		if path == "/checkout" && errors.As(err, &op) && op.Op == "dial" {
			return fmt.Errorf("%w: %w", errWaffoNotSent, err)
		}
		return fmt.Errorf("request to Waffo %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if path == "/checkout" && resp.StatusCode == http.StatusUnprocessableEntity {
		return errWaffoNotSent
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
	case http.StatusForbidden:
		return infraerrors.Forbidden("INVALID_SIGNATURE", "invalid Waffo signature")
	case http.StatusConflict:
		return infraerrors.Conflict("PAYMENT_MISMATCH", "Waffo transaction mismatch")
	default:
		return infraerrors.New(502, "WAFFO_UNAVAILABLE", fmt.Sprintf("Waffo %s returned HTTP %d", path, resp.StatusCode))
	}
}

var errWaffoNotSent = errors.New("could not dispatch Waffo checkout")

type waffoSession struct {
	ID, URL                   string
	ExpiresAt, TokenExpiresAt time.Time
}

func (s *PaymentService) startWaffo(ctx context.Context, o *dbent.PaymentOrder, success string) (*CreateOrderResponse, error) {
	raw, err := json.Marshal(map[string]any{
		"store": o.ProviderSnapshot["store"], "mode": o.ProviderSnapshot["mode"], "product": o.ProviderSnapshot["product"],
		"tier": int(o.Amount), "trade": o.OutTradeNo, "success": success, "buyer": strconv.FormatInt(o.UserID, 10),
		"expires": int(time.Until(o.ExpiresAt).Seconds()),
	})
	if err != nil {
		return nil, err
	}
	var session waffoSession
	err = waffoCall(ctx, "/checkout", raw, "", &session)
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(err, errWaffoNotSent) {
		return s.retryableTextCheckout(save, o)
	}
	if err != nil || session.ID == "" || session.URL == "" || session.ExpiresAt.IsZero() || session.TokenExpiresAt.IsZero() {
		// 断线时商户可能已建单。保留原购买标识，等待核对或签名通知。
		return s.ResumeCheckout(save, o.ID, o.UserID)
	}
	if session.ExpiresAt.Before(o.ExpiresAt) {
		o.ExpiresAt = session.ExpiresAt
	}
	o.ProviderSnapshot["waffo_token_expires_at"] = session.TokenExpiresAt.Format(time.RFC3339Nano)
	result := &CreateOrderResponse{OrderID: o.ID, Amount: o.Amount, PayAmount: o.PayAmount, Currency: "USD", PaymentType: o.PaymentType,
		Status: OrderStatusPending, ExpiresAt: o.ExpiresAt, OutTradeNo: o.OutTradeNo, PayURL: session.URL}
	sealed, err := s.sealCheckout(result)
	if err != nil {
		return nil, err
	}
	if sealed == "" {
		return nil, infraerrors.ServiceUnavailable("CHECKOUT_UNAVAILABLE", "cannot protect checkout")
	}
	_, err = s.entClient.PaymentOrder.Update().Where(paymentorder.ID(o.ID), paymentorder.StatusEQ(OrderStatusPending),
		paymentorder.PaymentTradeNoEQ(""), paymentorder.CheckoutCiphertextIsNil()).SetCheckoutCiphertext(sealed).SetPaymentTradeNo(session.ID).
		SetExpiresAt(o.ExpiresAt).SetProviderSnapshot(o.ProviderSnapshot).Save(save)
	if err != nil {
		return nil, err
	}
	return s.ResumeCheckout(save, o.ID, o.UserID)
}

// 恢复只签发买家登录凭证。旧单没有记录凭证期限时也沿用原收银会话。
func (s *PaymentService) resumeWaffo(ctx context.Context, o *dbent.PaymentOrder, saved *CreateOrderResponse) (*CreateOrderResponse, error) {
	expiry, _ := o.ProviderSnapshot["waffo_token_expires_at"].(string)
	until, _ := time.Parse(time.RFC3339Nano, expiry)
	// 收银链接可能先于订单到期，客户端按较早的时间撤下链接。
	if time.Until(until) > 15*time.Second {
		if until.Before(saved.ExpiresAt) {
			saved.ExpiresAt = until
		}
		return saved, nil
	}
	base, _, _ := strings.Cut(saved.PayURL, "#")
	raw, err := json.Marshal(map[string]any{
		"store": o.ProviderSnapshot["store"], "mode": o.ProviderSnapshot["mode"],
		"buyer": strconv.FormatInt(o.UserID, 10), "url": base,
	})
	if err != nil {
		return nil, err
	}
	var fresh waffoSession
	if err := waffoCall(ctx, "/renew", raw, "", &fresh); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(fresh.URL, base+"#token=") || !fresh.TokenExpiresAt.After(time.Now()) {
		return nil, infraerrors.Conflict("CHECKOUT_UNAVAILABLE", "invalid renewed checkout")
	}
	current, err := s.GetOrder(ctx, o.ID, o.UserID)
	if err != nil {
		return nil, err
	}
	if current.Status != OrderStatusPending || !current.ExpiresAt.After(time.Now()) {
		return s.checkoutForOrder(ctx, current)
	}
	saved.PayURL = fresh.URL
	if fresh.TokenExpiresAt.Before(saved.ExpiresAt) {
		saved.ExpiresAt = fresh.TokenExpiresAt
	}
	return saved, nil
}

type waffoPayment struct {
	Ignored                                                           bool
	Event, Store, Mode, Trade, Buyer, Product, Order, Payment, Status string
	RefundID                                                          string
	NoticeCents                                                       int64
	Paid, Subtotal, Refunded                                          int64
	PaidAt, RefundCreatedAt                                           time.Time
	Refunds                                                           []struct{ ID, Status string }
}

func (p waffoPayment) matchesReferences(o *dbent.PaymentOrder) bool {
	return o.OrderType == TextVoucherOrder && o.PaymentType == "waffo" && p.Store != "" && p.Store == o.ProviderSnapshot["store"] &&
		p.Mode == os.Getenv("WAFFO_MODE") && p.Mode == o.ProviderSnapshot["mode"] &&
		p.Trade == o.OutTradeNo && p.Buyer == strconv.FormatInt(o.UserID, 10) && p.Payment != "" && p.Order != ""
}

func (p waffoPayment) matches(o *dbent.PaymentOrder) bool {
	base := int64(o.Amount * 100)
	return p.matchesReferences(o) && p.Product != "" && p.Product == o.ProviderSnapshot["product"] &&
		p.Paid >= base && (p.Paid == base || p.Subtotal == base)
}

func (p waffoPayment) completedFor(o *dbent.PaymentOrder) bool {
	return p.Status == "completed" && !p.PaidAt.Before(o.CreatedAt.Truncate(time.Second)) && !p.PaidAt.After(time.Now())
}

func (s *PaymentService) deliverWaffoPayment(ctx context.Context, trade string, p waffoPayment) error {
	if p.Refunded > 0 && p.Refunded == p.Paid {
		// The original checkout may already be fully refunded even if no notice arrived.
		o, err := s.entClient.PaymentOrder.Query().Where(paymentorder.OutTradeNoEQ(trade), paymentorder.OrderTypeEQ(TextVoucherOrder)).Only(ctx)
		if err != nil {
			return err
		}
		return s.confirmWaffoRefund(ctx, o, p)
	}
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	o, err := tx.PaymentOrder.Query().Where(paymentorder.OutTradeNoEQ(trade), paymentorder.OrderTypeEQ(TextVoucherOrder)).ForUpdate().Only(ctx)
	if err != nil {
		return err
	}
	if !p.matches(o) || !p.completedFor(o) || !p.unrefunded() {
		return infraerrors.Conflict("PAYMENT_MISMATCH", "Waffo payment does not match this order")
	}
	if refundBeforeIssue(o) {
		return matchRefundedPayment(o, p.Payment, p.Order, p.Paid)
	}
	return issueTextVoucher(ctx, tx, o, o.PaymentTradeNo, textPaidOrder{UpdatedAt: p.PaidAt, ID: p.Order, Transaction: p.Payment, Paid: p.Paid})
}

func (s *PaymentService) HandleWaffoEvent(ctx context.Context, raw []byte, signature string) error {
	if signature == "" {
		return infraerrors.Forbidden("INVALID_SIGNATURE", "missing Waffo signature")
	}
	var p waffoPayment
	if err := waffoCall(ctx, "/verify", raw, signature, &p); err != nil {
		return err
	}
	if p.Ignored {
		return nil
	}
	if p.Event == "order.completed" {
		return s.deliverWaffoPayment(ctx, p.Trade, p)
	}
	mismatch := infraerrors.Conflict("PAYMENT_MISMATCH", "Waffo payment does not match this order")
	if p.Event != "refund.succeeded" && p.Event != "refund.failed" {
		return mismatch
	}
	o, err := s.entClient.PaymentOrder.Query().Where(paymentorder.OutTradeNoEQ(p.Trade), paymentorder.OrderTypeEQ(TextVoucherOrder)).Only(ctx)
	if err != nil {
		return err
	}
	if p.Event == "refund.succeeded" && p.RefundID != "" {
		// Commit the signed references before any merchant read can time out or return stale data.
		if !p.matchesReferences(o) || (p.NoticeCents != 0 && p.NoticeCents < int64(o.Amount*100)) {
			return mismatch
		}
		lot := textRefundLot{txID: p.Payment, merchantOrder: p.Order, cents: p.NoticeCents, waffoRefundID: p.RefundID}
		pending, err := s.holdTextRefund(ctx, o, o.PaymentTradeNo, nil, lot)
		if err != nil || pending.Status == OrderStatusRefunded {
			return err
		}
		return s.confirmPendingTextRefund(ctx, pending)
	}
	if !p.matches(o) {
		return mismatch
	}
	if p.Event == "refund.succeeded" {
		if p.Refunded != p.Paid {
			return mismatch
		}
		return s.confirmWaffoRefund(ctx, o, p)
	}
	if o.PaidAt == nil || hasTextRefundNotice(o) {
		return nil
	}
	lot, err := readRefundLot(ctx, s.entClient, o.ID)
	if err != nil {
		return err
	}
	if p.Payment != lot.txID || p.Order != lot.merchantOrder || p.Paid != lot.cents {
		return mismatch
	}
	if o.RefundRequestedAt == nil || p.RefundCreatedAt.Before(*o.RefundRequestedAt) {
		return nil
	}
	if !p.unrefunded() || (o.Status != OrderStatusRefundPending && o.Status != OrderStatusRefundFailed) {
		return mismatch
	}
	_, err = s.finishTextRefund(ctx, o, false)
	return err
}

// Only the verified original payment can settle a hold. If issuance won the
// race, disable the matching unused voucher under the same buyer and order locks.
func (s *PaymentService) confirmWaffoRefund(ctx context.Context, original *dbent.PaymentOrder, p waffoPayment) error {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	o, err := lockTextRefundOrder(ctx, tx, original.UserID, original.ID)
	if err != nil {
		return err
	}
	if !p.matches(o) || !p.completedFor(o) || p.Refunded != p.Paid || !p.matchesRefundID(o) {
		return infraerrors.Conflict("REFUND_MISMATCH", "Waffo refund does not match this purchase")
	}
	if hasTextRefundNotice(o) {
		if err := matchRefundedPayment(o, p.Payment, p.Order, p.Paid); err != nil || o.Status == OrderStatusRefunded {
			return err
		}
		if refundBeforeIssue(o) {
			if err := tx.PaymentOrder.UpdateOneID(o.ID).SetPaidAt(p.PaidAt).SetPayAmount(float64(p.Paid) / 100).Exec(ctx); err != nil {
				return err
			}
		}
	} else {
		refund := textRefundLot{txID: p.Payment, merchantOrder: p.Order, cents: p.Paid}
		o, err = prepareTextRefundNotice(ctx, tx, o, o.PaymentTradeNo, &p.PaidAt, refund)
		if err != nil || o.Status == OrderStatusRefunded {
			return err
		}
	}
	_, err = s.settleTextRefund(ctx, tx, o, true)
	return err
}

func (p waffoPayment) matchesRefundID(o *dbent.PaymentOrder) bool {
	id, _ := o.ProviderSnapshot["waffo_refund_id"].(string)
	if id == "" {
		return true
	}
	for _, r := range p.Refunds {
		if r.ID == id && r.Status == "succeeded" {
			return true
		}
	}
	return false
}

func (p waffoPayment) unrefunded() bool {
	if p.Refunded != 0 {
		return false
	}
	for _, r := range p.Refunds {
		if r.Status != "failed" && r.Status != "canceled" {
			return false
		}
	}
	return true
}

func readWaffoTransaction(ctx context.Context, order, payment string) (waffoPayment, error) {
	var p waffoPayment
	raw, err := json.Marshal(map[string]string{"order": order, "payment": payment})
	if err != nil {
		return p, err
	}
	err = waffoCall(ctx, "/transaction", raw, "", &p)
	return p, err
}

func (s *PaymentService) queryWaffoRefundNotice(ctx context.Context, o *dbent.PaymentOrder) (*RefundResult, error) {
	order, _ := o.ProviderSnapshot["refunded_order"].(string)
	payment, _ := o.ProviderSnapshot["refunded_transaction"].(string)
	p, err := readWaffoTransaction(ctx, order, payment)
	if err != nil {
		return nil, err
	}
	if !p.matches(o) || p.Order != order || p.Payment != payment {
		return nil, infraerrors.Conflict("REFUND_MISMATCH", "incorrect Waffo payment")
	}
	if p.Refunded != p.Paid {
		return &RefundResult{Warning: "pending"}, nil
	}
	if err := s.confirmWaffoRefund(ctx, o, p); err != nil {
		return nil, err
	}
	return &RefundResult{Success: true}, nil
}

func waffoRefundTransaction(ctx context.Context, o *dbent.PaymentOrder, lot textRefundLot) (creemTransaction, error) {
	var t creemTransaction
	p, err := readWaffoTransaction(ctx, lot.merchantOrder, lot.txID)
	if err != nil {
		return t, err
	}
	if !p.matches(o) || p.Order != lot.merchantOrder || p.Payment != lot.txID || p.Paid != lot.cents ||
		(p.Paid == p.Refunded && !p.matchesRefundID(o)) {
		return t, infraerrors.Conflict("REFUND_MISMATCH", "incorrect Waffo payment")
	}
	t = creemTransaction{ID: p.Payment, Order: p.Order, Currency: "USD", Paid: p.Paid, Refunded: p.Refunded}
	switch {
	case p.Refunded == p.Paid:
		t.Status = "refunded"
	case p.unrefunded():
		t.Status = "paid"
	default:
		t.Status = "pending"
	}
	return t, nil
}
