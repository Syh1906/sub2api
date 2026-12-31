package service

import (
	"context"
	"encoding/json"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// Only use references from the buyer's stored order. Merchant reads run outside
// the fulfillment transaction, which rechecks the order under the webhook lock.
func (s *PaymentService) verifyTextPayment(ctx context.Context, o *dbent.PaymentOrder) error {
	switch o.PaymentType {
	case "waffo":
		raw, err := json.Marshal(map[string]any{
			"trade": o.OutTradeNo, "store": o.ProviderSnapshot["store"], "mode": o.ProviderSnapshot["mode"],
		})
		if err != nil {
			return err
		}
		var p waffoPayment
		if err := waffoCall(ctx, "/lookup", raw, "", &p); err != nil {
			return err
		}
		if p.Status == "pending" {
			return nil
		}
		return s.deliverWaffoPayment(ctx, o.OutTradeNo, p)
	case "creem":
		if o.PaymentTradeNo == "" {
			return infraerrors.Conflict("CHECKOUT_UNCONFIRMED", "missing original checkout ID")
		}
		remote, err := s.readOriginalTextCheckout(ctx, o, o.PaymentTradeNo)
		if err != nil {
			return err
		}
		if remote.Status != "completed" {
			return nil
		}
		var ord textPaidOrder
		if err := json.Unmarshal(remote.Order, &ord); err != nil {
			return err
		}
		if remote.Mode != o.ProviderSnapshot["mode"] || ord.Mode != remote.Mode || ord.ID == "" ||
			ord.Transaction == "" || ord.Status != "paid" || ord.Product != o.ProviderSnapshot["product"] {
			return infraerrors.Conflict("PAYMENT_MISMATCH", "invalid paid checkout")
		}
		// Checkout data alone cannot rule out a refund after payment.
		lot := textRefundLot{txID: ord.Transaction, merchantOrder: ord.ID, cents: ord.Paid}
		transaction, err := s.textRefundTransaction(ctx, o, lot)
		if err != nil {
			return err
		}
		if transaction.Mode != remote.Mode || transaction.Type != "payment" || !lot.matchesUnrefunded(transaction) {
			return infraerrors.Conflict("PAYMENT_MISMATCH", "transaction does not match the paid order")
		}
		return s.deliverCreemPayment(ctx, o.OutTradeNo, remote.ID, ord)
	default:
		return infraerrors.Conflict("CHECKOUT_UNAVAILABLE", "unsupported voucher payment channel")
	}
}
