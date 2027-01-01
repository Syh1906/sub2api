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
		ord, err := s.completedCreemOrder(ctx, o, o.PaymentTradeNo)
		if err != nil || ord == nil {
			return err
		}
		return s.deliverCreemPayment(ctx, o, o.PaymentTradeNo, *ord)
	default:
		return infraerrors.Conflict("CHECKOUT_UNAVAILABLE", "unsupported voucher payment channel")
	}
}

func (s *PaymentService) completedCreemOrder(ctx context.Context, o *dbent.PaymentOrder, checkoutID string) (*textPaidOrder, error) {
	remote, err := s.readOriginalTextCheckout(ctx, o, checkoutID)
	if err != nil || remote.Status != "completed" {
		return nil, err
	}
	var ord textPaidOrder
	if err := json.Unmarshal(remote.Order, &ord); err != nil {
		return nil, err
	}
	if remote.Mode != o.ProviderSnapshot["mode"] || ord.Mode != remote.Mode || !ord.matchesCreemPayment(o, checkoutID, remote.Mode) {
		return nil, infraerrors.Conflict("PAYMENT_MISMATCH", "invalid paid checkout")
	}
	return &ord, nil
}
