//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func verifyWaffo(t *testing.T, db *dbent.Client, svc *service.PaymentService, config *service.PaymentConfigService, redeem *service.RedeemService, uid, other int64) {
	ctx := context.Background()
	setChannels := func(channels ...string) {
		t.Helper()
		require.NoError(t, config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{TextVoucherChannels: append([]string{}, channels...)}))
		read, err := config.GetPaymentConfig(ctx)
		require.NoError(t, err)
		require.Equal(t, append([]string{}, channels...), read.TextVoucherChannels)
	}
	defer setChannels("creem")
	t.Setenv("WAFFO_MODE", "test")
	// Unix 套接字路径长度有限，测试工作区可能位于较深的目录。
	t.Chdir(t.TempDir())
	socket := "w.sock"
	t.Setenv("WAFFO_SOCKET", socket)
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var calls, renewals, checkoutStatus atomic.Int32
	var transaction atomic.Value
	var closeAfterQuote, disableDuringQuote atomic.Bool
	sessionExpiry := time.Now().UTC().Add(8 * time.Minute).Truncate(time.Second)
	const link = "https://pancake.waffo.ai/test#token=fixture"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog":
			if disableDuringQuote.Swap(false) {
				if err := config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{TextVoucherChannels: []string{"creem"}}); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			if closeAfterQuote.Load() {
				_ = listener.Close()
			}
			_, _ = io.WriteString(w, `{"mode":"test","store":"shop","products":{"10":"product10"}}`)
		case "/checkout":
			calls.Add(1)
			var input map[string]any
			if json.NewDecoder(r.Body).Decode(&input) != nil || input["product"] != "product10" || input["buyer"] != strconv.FormatInt(uid, 10) || input["trade"] == "" {
				w.WriteHeader(400)
				return
			}
			if status := checkoutStatus.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_1", "url": link, "expiresAt": sessionExpiry, "tokenExpiresAt": time.Now().Add(time.Minute)})
		case "/renew":
			renewals.Add(1)
			var input map[string]string
			if json.NewDecoder(r.Body).Decode(&input) != nil || input["buyer"] != strconv.FormatInt(uid, 10) ||
				input["store"] != "shop" || input["mode"] != "test" || input["url"] != "https://pancake.waffo.ai/test" {
				w.WriteHeader(409)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"url": input["url"] + "#token=renewed", "tokenExpiresAt": time.Now().Add(time.Minute)})
		case "/transaction":
			var input map[string]string
			if json.NewDecoder(r.Body).Decode(&input) != nil || input["payment"] != "pay_waffo" || input["order"] != "ord_waffo" {
				w.WriteHeader(409)
				return
			}
			_, _ = w.Write(transaction.Load().([]byte))
		case "/verify":
			if r.Header.Get("X-Waffo-Signature") != "fixture" {
				w.WriteHeader(403)
				return
			}
			_, _ = io.Copy(w, r.Body)
		default:
			w.WriteHeader(404)
		}
	}))
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()

	quote := func() []service.TextOffer {
		t.Helper()
		offers, err := svc.TextOffers(ctx)
		require.NoError(t, err)
		require.Len(t, offers, 4)
		return offers
	}
	for _, invalid := range [][]string{{"other"}, {"waffo", "waffo"}, {""}} {
		require.Error(t, config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{TextVoucherChannels: invalid}))
	}
	require.Equal(t, []string{"creem"}, quote()[0].PaymentTypes)
	setChannels()
	for _, offer := range quote() {
		require.False(t, offer.Available)
		require.Empty(t, offer.PaymentTypes)
	}
	setChannels("creem", "waffo")
	both := quote()
	require.Equal(t, []string{"creem", "waffo"}, both[0].PaymentTypes)
	for _, o := range both[1:] {
		require.Equal(t, []string{"creem"}, o.PaymentTypes)
	}
	enabled := false
	require.NoError(t, config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{Enabled: &enabled}))
	for _, offer := range quote() {
		require.Empty(t, offer.PaymentTypes)
		require.False(t, offer.Available)
	}
	enabled = true
	require.NoError(t, config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{Enabled: &enabled}))
	require.Equal(t, both, quote())
	t.Setenv("WAFFO_SOCKET", "")
	require.Equal(t, []string{"creem"}, quote()[0].PaymentTypes)
	t.Setenv("WAFFO_SOCKET", socket)
	setChannels("waffo")
	offers, err := svc.TextOffers(ctx)
	require.NoError(t, err)
	require.True(t, offers[0].Available)
	require.Equal(t, "waffo", offers[0].PaymentType)
	require.False(t, offers[1].Available)
	req := service.CreateOrderRequest{UserID: uid, PurchaseKey: "waffo-order-1", Amount: 10, OrderType: service.TextVoucherOrder, PaymentType: "creem", ReturnURL: "https://example.invalid/payment/result", SrcHost: "example.invalid"}
	_, err = svc.CreateOrder(ctx, req)
	require.ErrorContains(t, err, "TEXT_OFFER_UNAVAILABLE")
	req.PaymentType = "waffo"
	setChannels("creem")
	_, err = svc.CreateOrder(ctx, req)
	require.ErrorContains(t, err, "TEXT_OFFER_UNAVAILABLE")
	require.Zero(t, calls.Load())
	setChannels("waffo")
	disableDuringQuote.Store(true)
	_, err = svc.CreateOrder(ctx, req)
	require.ErrorContains(t, err, "TEXT_OFFER_UNAVAILABLE")
	_, err = svc.LookupPurchase(ctx, uid, req.PurchaseKey)
	require.ErrorContains(t, err, "PURCHASE_NOT_FOUND")
	require.Zero(t, calls.Load())
	setChannels("creem", "waffo")
	cfg, err := config.GetPaymentConfig(ctx)
	require.NoError(t, err)
	minutes := 1
	require.NoError(t, config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{OrderTimeoutMin: &minutes}))
	require.Equal(t, []string{"creem"}, quote()[0].PaymentTypes)
	_, err = svc.CreateOrder(ctx, req)
	require.ErrorContains(t, err, "TEXT_OFFER_UNAVAILABLE")
	_, err = svc.LookupPurchase(ctx, uid, req.PurchaseKey)
	require.ErrorContains(t, err, "PURCHASE_NOT_FOUND")
	require.Zero(t, calls.Load())
	require.NoError(t, config.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{OrderTimeoutMin: &cfg.OrderTimeoutMin}))
	require.Equal(t, both, quote())
	created, err := svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	require.Equal(t, link, created.PayURL)
	setChannels("creem")
	require.Equal(t, []string{"creem"}, quote()[0].PaymentTypes)
	original := db.PaymentOrder.GetX(ctx, created.OrderID)
	require.Nil(t, original.PayURL)
	require.NotNil(t, original.CheckoutCiphertext)
	require.NotContains(t, *original.CheckoutCiphertext, "fixture")
	_, err = svc.ResumeCheckout(ctx, created.OrderID, other)
	require.Error(t, err)
	again, err := svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	require.Equal(t, created.OrderID, again.OrderID)
	require.Equal(t, link, again.PayURL)
	require.EqualValues(t, 1, calls.Load())
	require.Empty(t, service.TextCheckoutState(original))
	require.True(t, original.ExpiresAt.Equal(sessionExpiry))
	require.True(t, created.ExpiresAt.Before(sessionExpiry))
	require.Zero(t, renewals.Load())
	original.ProviderSnapshot["waffo_token_expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	db.PaymentOrder.UpdateOneID(original.ID).SetProviderSnapshot(original.ProviderSnapshot).ExecX(ctx)
	_, err = svc.ResumeCheckout(ctx, original.ID, other)
	require.Error(t, err)
	require.Zero(t, renewals.Load())
	resumed, err := svc.ResumeCheckout(ctx, original.ID, uid)
	require.NoError(t, err)
	require.Equal(t, "https://pancake.waffo.ai/test#token=renewed", resumed.PayURL)
	require.EqualValues(t, 1, renewals.Load())
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, original.ID, resumed.OrderID)
	require.True(t, resumed.ExpiresAt.Before(sessionExpiry))

	msg := map[string]any{"event": "order.completed", "store": "shop", "mode": "test", "trade": created.OutTradeNo, "buyer": strconv.FormatInt(uid, 10), "product": "product10", "order": "ord_waffo", "payment": "pay_waffo", "status": "completed", "paid": 1050, "subtotal": 1000, "paidAt": time.Now().UTC()}
	send := func(signature string) error {
		raw, err := json.Marshal(msg)
		require.NoError(t, err)
		return svc.HandleWaffoEvent(ctx, raw, signature)
	}
	require.ErrorContains(t, send("invalid"), "INVALID_SIGNATURE")
	for key, value := range map[string]any{"store": "wrong", "mode": "prod", "buyer": "wrong", "product": "wrong", "paid": 999, "subtotal": 900, "status": "pending"} {
		saved := msg[key]
		msg[key] = value
		require.ErrorContains(t, send("fixture"), "PAYMENT_MISMATCH", key)
		msg[key] = saved
	}
	require.Nil(t, db.PaymentOrder.GetX(ctx, original.ID).PaidAt)
	before := db.User.GetX(ctx, uid).Balance
	require.NoError(t, send("fixture"))
	paid := db.PaymentOrder.GetX(ctx, original.ID)
	require.Equal(t, 10.5, paid.PayAmount)
	require.Nil(t, paid.CheckoutCiphertext)
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
	require.NoError(t, send("fixture"))
	require.Equal(t, paid.RechargeCode, db.PaymentOrder.GetX(ctx, original.ID).RechargeCode)
	msg["payment"] = "other"
	require.Error(t, send("fixture"))
	msg["payment"] = "pay_waffo"
	_, err = redeem.Redeem(ctx, uid, paid.RechargeCode)
	require.NoError(t, err)
	require.Equal(t, before+10, db.User.GetX(ctx, uid).Balance)
	require.NoError(t, svc.RequestRefund(ctx, paid.ID, uid, "unused"))
	plan, _, err := svc.PrepareRefund(ctx, paid.ID, 10, "unused", false, true)
	require.NoError(t, err)
	pending, err := svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err)
	require.False(t, pending.Success)
	require.Equal(t, "waffo_dashboard_required", pending.Warning)
	msg["event"] = "refund.failed"
	msg["refundCreatedAt"] = time.Now().Add(-time.Hour).UTC()
	msg["refunds"] = []map[string]string{{"status": "failed"}}
	require.NoError(t, send("fixture"))
	require.Equal(t, service.OrderStatusRefundPending, db.PaymentOrder.GetX(ctx, paid.ID).Status)
	msg["refundCreatedAt"] = time.Now().UTC()
	require.NoError(t, send("fixture"))
	require.NoError(t, send("fixture"))
	require.Equal(t, service.OrderStatusRefundFailed, db.PaymentOrder.GetX(ctx, paid.ID).Status)
	require.Equal(t, before+10, db.User.GetX(ctx, uid).Balance)
	require.NoError(t, svc.RequestRefund(ctx, paid.ID, uid, "retry"))
	plan, _, err = svc.PrepareRefund(ctx, paid.ID, 10, "retry", false, true)
	require.NoError(t, err)
	_, err = svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err)
	require.NoError(t, send("fixture"))
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
	msg["event"] = "refund.succeeded"
	msg["refunded"] = 1000
	require.ErrorContains(t, send("fixture"), "PAYMENT_MISMATCH")
	query := func() *service.RefundResult {
		raw, err := json.Marshal(msg)
		require.NoError(t, err)
		transaction.Store(raw)
		result, err := svc.QueryAndFinalizeRefund(ctx, paid.ID)
		require.NoError(t, err)
		return result
	}
	require.False(t, query().Success)
	require.Equal(t, service.OrderStatusRefundPending, db.PaymentOrder.GetX(ctx, paid.ID).Status)
	msg["refunded"] = 1050
	require.True(t, query().Success)
	require.NoError(t, send("fixture"))
	require.NoError(t, send("fixture"))
	require.Equal(t, service.OrderStatusRefunded, db.PaymentOrder.GetX(ctx, original.ID).Status)
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)

	// 另一笔未兑换的订单只靠退款通知结清。
	setChannels("waffo")
	req.PurchaseKey = "waffo-refund-notice"
	second, err := svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	msg["event"], msg["refunded"], msg["trade"] = "order.completed", 0, second.OutTradeNo
	msg["order"], msg["payment"], msg["paidAt"] = "ord_notice", "pay_notice", time.Now().UTC()
	delete(msg, "refunds")
	delete(msg, "refundCreatedAt")
	require.NoError(t, send("fixture"))
	code := db.PaymentOrder.GetX(ctx, second.OrderID).RechargeCode
	require.NoError(t, svc.RequestRefund(ctx, second.OrderID, uid, "unused"))
	plan, _, err = svc.PrepareRefund(ctx, second.OrderID, 10, "unused", false, true)
	require.NoError(t, err)
	_, err = svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err)
	msg["event"], msg["refunded"] = "refund.succeeded", 1050
	require.NoError(t, send("fixture"))
	require.NoError(t, send("fixture"))
	require.Equal(t, service.OrderStatusRefunded, db.PaymentOrder.GetX(ctx, second.OrderID).Status)
	_, err = redeem.Redeem(ctx, uid, code)
	require.Error(t, err)
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)

	// SDK 确认未发送时允许重试，发送结果未知时保留原单。
	req.PurchaseKey = "waffo-preflight"
	checkoutStatus.Store(422)
	_, err = svc.CreateOrder(ctx, req)
	require.ErrorContains(t, err, "CHECKOUT_REJECTED")
	retry, err := svc.LookupPurchase(ctx, uid, req.PurchaseKey)
	require.NoError(t, err)
	require.Equal(t, "ready", retry.CheckoutState)
	checkoutStatus.Store(502)
	unknown, err := svc.ContinueTextCheckout(ctx, retry.OrderID, uid)
	require.NoError(t, err)
	require.Equal(t, "needs_review", unknown.CheckoutState)
	priorCalls := calls.Load()
	again, err = svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	require.Equal(t, retry.OrderID, again.OrderID)
	require.Equal(t, priorCalls, calls.Load())

	req.PurchaseKey = "waffo-offline"
	checkoutStatus.Store(422)
	_, err = svc.CreateOrder(ctx, req)
	require.ErrorContains(t, err, "CHECKOUT_REJECTED")
	retry, err = svc.LookupPurchase(ctx, uid, req.PurchaseKey)
	require.NoError(t, err)
	closeAfterQuote.Store(true)
	_, err = svc.ContinueTextCheckout(ctx, retry.OrderID, uid)
	require.ErrorContains(t, err, "CHECKOUT_REJECTED")
	retry, err = svc.LookupPurchase(ctx, uid, req.PurchaseKey)
	require.NoError(t, err)
	require.Equal(t, "ready", retry.CheckoutState)
	_, err = svc.CancelOrder(ctx, retry.OrderID, uid)
	require.NoError(t, err)
}
