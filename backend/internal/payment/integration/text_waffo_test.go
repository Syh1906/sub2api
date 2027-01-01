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
		case "/lookup":
			var input map[string]string
			var payment map[string]any
			blob := transaction.Load().([]byte)
			if json.NewDecoder(r.Body).Decode(&input) != nil || json.Unmarshal(blob, &payment) != nil ||
				input["store"] != "shop" || input["mode"] != "test" || input["trade"] != payment["trade"] {
				w.WriteHeader(409)
				return
			}
			_, _ = w.Write(blob)
		case "/transaction":
			var input map[string]string
			var payment map[string]any
			blob := transaction.Load().([]byte)
			if blob == nil {
				w.WriteHeader(502)
				return
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || json.Unmarshal(blob, &payment) != nil ||
				input["payment"] != payment["payment"] || input["order"] != payment["order"] {
				w.WriteHeader(409)
				return
			}
			_, _ = w.Write(blob)
		case "/verify":
			if r.Header.Get("X-Waffo-Signature") != "fixture" {
				w.WriteHeader(403)
				return
			}
			if r.Header.Get("X-Waffo-Refund-Notice") != "1" {
				w.WriteHeader(400)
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
	verify := func() (*dbent.PaymentOrder, error) {
		raw, err := json.Marshal(msg)
		require.NoError(t, err)
		transaction.Store(raw)
		return svc.VerifyOrderByOutTradeNo(ctx, msg["trade"].(string), uid)
	}
	msg["status"] = "pending"
	unpaid, err := verify()
	require.NoError(t, err)
	require.Nil(t, unpaid.PaidAt)
	msg["status"] = "completed"
	msg["paid"], msg["subtotal"] = 1100, 900
	_, err = verify()
	require.ErrorContains(t, err, "PAYMENT_MISMATCH")
	msg["paid"], msg["subtotal"] = 1050, 1000
	for key, value := range map[string]any{"store": "wrong", "mode": "prod", "buyer": "other", "product": "other", "paid": 999, "subtotal": 900, "refunded": 1} {
		old := msg[key]
		msg[key] = value
		_, err = verify()
		require.Error(t, err, key)
		require.Nil(t, db.PaymentOrder.GetX(ctx, original.ID).PaidAt)
		msg[key] = old
	}
	verified, err := verify()
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusCompleted, verified.Status)
	require.NotEmpty(t, verified.RechargeCode)
	verifiedAgain, err := verify()
	require.NoError(t, err)
	require.Equal(t, verified.RechargeCode, verifiedAgain.RechargeCode)
	require.NoError(t, send("fixture"))
	paid := db.PaymentOrder.GetX(ctx, original.ID)
	require.Equal(t, verified.RechargeCode, paid.RechargeCode)
	require.Equal(t, 10.5, paid.PayAmount)
	require.Nil(t, paid.CheckoutCiphertext)
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
	require.NoError(t, send("fixture"))
	require.Equal(t, paid.RechargeCode, db.PaymentOrder.GetX(ctx, original.ID).RechargeCode)
	detail, err := svc.TextDetail(ctx, db.PaymentOrder.GetX(ctx, original.ID), true)
	require.NoError(t, err)
	require.Equal(t, paid.RechargeCode, detail.Code)
	require.Nil(t, detail.RedeemedAt)
	msg["payment"] = "other"
	require.Error(t, send("fixture"))
	msg["payment"] = "pay_waffo"
	_, err = redeem.Redeem(ctx, uid, paid.RechargeCode)
	require.NoError(t, err)
	require.Equal(t, before+10, db.User.GetX(ctx, uid).Balance)
	_, err = redeem.Redeem(ctx, uid, paid.RechargeCode)
	require.Error(t, err)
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
	// 两个客户端同时核实原单，付款通知也在此时到达。
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	transaction.Store(raw)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, checkErr := svc.VerifyOrderByOutTradeNo(ctx, second.OutTradeNo, uid)
			results <- checkErr
		}()
	}
	notificationErr := svc.HandleWaffoEvent(ctx, raw, "fixture")
	firstErr, secondErr := <-results, <-results
	require.NoError(t, notificationErr)
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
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

	t.Run("refund before issuance", func(t *testing.T) {
		req.PurchaseKey = "waffo-refund-first"
		first, err := svc.CreateOrder(ctx, req)
		require.NoError(t, err)
		// 建单时已有 PAY- 参考号，只有发码才会换成可兑换的 TXT- 码。
		reference := db.PaymentOrder.GetX(ctx, first.OrderID).RechargeCode
		codes := db.RedeemCode.Query().CountX(ctx)
		msg["trade"], msg["order"], msg["payment"] = first.OutTradeNo, "ord_first", "pay_first"
		msg["paidAt"], msg["event"], msg["refunded"] = time.Now().UTC(), "refund.succeeded", 1000
		require.ErrorContains(t, send("fixture"), "PAYMENT_MISMATCH", "full refund must include tax")
		msg["event"] = "order.completed"
		require.ErrorContains(t, send("fixture"), "PAYMENT_MISMATCH", "a partial refund cannot issue a code")
		require.Nil(t, db.PaymentOrder.GetX(ctx, first.OrderID).PaidAt)
		msg["event"], msg["refunded"] = "refund.succeeded", 1050
		// 插券的外键检查持有买家行的 KEY SHARE 锁。退款不能同时阻塞它并等待订单锁。
		issuing, err := db.Tx(ctx)
		require.NoError(t, err)
		defer func() { _ = issuing.Rollback() }()
		_, err = issuing.ExecContext(ctx, "SELECT id FROM users WHERE id=$1 FOR KEY SHARE", uid)
		require.NoError(t, err)
		// 未发码时的站内申请也应及时返回不符合退款条件，不能与发码形成循环等待。
		request, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		require.ErrorContains(t, svc.RequestRefund(request, first.OrderID, uid, "not issued"), "REFUND_INELIGIBLE")
		notice, err := json.Marshal(msg)
		require.NoError(t, err)
		wait, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		err = svc.HandleWaffoEvent(wait, notice, "fixture")
		require.NoError(t, issuing.Rollback())
		require.NoError(t, err)
		refunded := db.PaymentOrder.GetX(ctx, first.OrderID)
		require.Equal(t, service.OrderStatusRefunded, refunded.Status)
		require.NotNil(t, refunded.PaidAt)
		require.NotNil(t, refunded.RefundAt)
		require.Equal(t, 10.5, refunded.PayAmount)
		require.Equal(t, 10.0, refunded.RefundAmount)
		require.Nil(t, refunded.CheckoutCiphertext)
		require.NoError(t, send("fixture"))
		// 旧通知可能查到最新的全退状态，也可能携带退款提交前已在途的付款快照。
		msg["event"] = "order.completed"
		require.NoError(t, send("fixture"))
		msg["refunded"] = 0
		require.NoError(t, send("fixture"))
		msg["payment"] = "pay_different"
		require.ErrorContains(t, send("fixture"), "REFUND_MISMATCH")
		msg["payment"] = "pay_first"
		current, err := verify()
		require.NoError(t, err)
		require.Equal(t, service.OrderStatusRefunded, current.Status)
		require.Equal(t, refunded.RefundAt, current.RefundAt)
		require.Equal(t, reference, current.RechargeCode)
		require.Nil(t, current.CompletedAt)
		detail, err := svc.TextDetail(ctx, current, true)
		require.NoError(t, err)
		require.Equal(t, "refund", detail.Reason)
		require.Empty(t, detail.Code)
		require.Equal(t, codes, db.RedeemCode.Query().CountX(ctx))
		require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
	})

	t.Run("merchant read lags refund notice", func(t *testing.T) {
		req.PurchaseKey = "waffo-refund-read-lag"
		res, err := svc.CreateOrder(ctx, req)
		require.NoError(t, err)
		codes := db.RedeemCode.Query().CountX(ctx)
		msg["trade"], msg["order"], msg["payment"] = res.OutTradeNo, "ord_lag", "pay_lag"
		msg["event"], msg["refunded"], msg["paidAt"] = "order.completed", 0, time.Now().UTC()
		notice := map[string]any{
			"event": "refund.succeeded", "refundID": "ref_lag", "store": "shop", "mode": "test",
			"trade": res.OutTradeNo, "order": "ord_lag", "payment": "pay_lag", "buyer": msg["buyer"],
		}
		refund := func() error {
			raw, err := json.Marshal(notice)
			require.NoError(t, err)
			return svc.HandleWaffoEvent(ctx, raw, "fixture")
		}
		notice["buyer"] = "wrong"
		require.ErrorContains(t, refund(), "PAYMENT_MISMATCH")
		require.Equal(t, service.OrderStatusPending, db.PaymentOrder.GetX(ctx, res.OrderID).Status)
		notice["buyer"] = msg["buyer"]
		// A signed notice can omit both amounts. Do not substitute the product price.
		transaction.Store([]byte(nil))
		require.ErrorContains(t, refund(), "WAFFO_UNAVAILABLE")
		held := db.PaymentOrder.GetX(ctx, res.OrderID)
		require.Equal(t, service.OrderStatusRefundPending, held.Status)
		require.Nil(t, held.PaidAt)
		require.Nil(t, held.CheckoutCiphertext)
		require.NoError(t, send("fixture"), "stale payment in flight")
		checked, err := verify()
		require.NoError(t, err)
		require.Equal(t, service.OrderStatusRefundPending, checked.Status)
		require.ErrorContains(t, refund(), "REFUND_UNCONFIRMED")
		notice["refundID"] = "other"
		require.ErrorContains(t, refund(), "REFUND_MISMATCH")
		notice["refundID"] = "ref_lag"
		msg["refunded"] = 1050
		msg["refunds"] = []map[string]string{{"id": "other", "status": "succeeded"}}
		require.ErrorContains(t, send("fixture"), "REFUND_MISMATCH")
		require.Equal(t, service.OrderStatusRefundPending, db.PaymentOrder.GetX(ctx, res.OrderID).Status)
		msg["refunds"] = []map[string]string{{"id": "ref_lag", "status": "succeeded"}}
		raw, err := json.Marshal(msg)
		require.NoError(t, err)
		transaction.Store(raw)
		result, err := svc.QueryAndFinalizeRefund(ctx, res.OrderID)
		require.NoError(t, err)
		require.True(t, result.Success)
		require.NoError(t, refund())
		require.NoError(t, send("fixture"))
		closed := db.PaymentOrder.GetX(ctx, res.OrderID)
		require.Equal(t, service.OrderStatusRefunded, closed.Status)
		require.NotNil(t, closed.PaidAt)
		require.Equal(t, 10.5, closed.PayAmount)
		require.Nil(t, closed.CompletedAt)
		require.Equal(t, codes, db.RedeemCode.Query().CountX(ctx))
		require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
		delete(msg, "refunds")
	})

	t.Run("refund found by buyer", func(t *testing.T) {
		req.PurchaseKey = "waffo-missed-refund"
		res, err := svc.CreateOrder(ctx, req)
		require.NoError(t, err)
		codes := db.RedeemCode.Query().CountX(ctx)
		msg["trade"], msg["order"], msg["payment"] = res.OutTradeNo, "ord_missed", "pay_missed"
		msg["event"], msg["refunded"], msg["paidAt"] = "order.completed", 1050, time.Now().UTC()
		closed, err := verify()
		require.NoError(t, err)
		require.Equal(t, service.OrderStatusRefunded, closed.Status)
		require.Equal(t, 10.5, closed.PayAmount)
		require.Nil(t, closed.CompletedAt)
		msg["refunded"] = 0
		require.NoError(t, send("fixture"))
		require.Equal(t, codes, db.RedeemCode.Query().CountX(ctx))
		require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
	})

	// 付款通知未到，本地先关闭收银台。到期后仍可核实原单，不恢复付款入口。
	req.PurchaseKey = "waffo-expired-lookup"
	late, err := svc.CreateOrder(ctx, req)
	require.NoError(t, err)
	msg["event"], msg["refunded"], msg["trade"] = "order.completed", 0, late.OutTradeNo
	msg["order"], msg["payment"], msg["paidAt"] = "ord_late", "pay_late", time.Now().UTC()
	db.PaymentOrder.UpdateOneID(late.OrderID).SetExpiresAt(time.Now()).ExecX(ctx)
	_, err = svc.ExpireTimedOutOrders(ctx)
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusExpired, db.PaymentOrder.GetX(ctx, late.OrderID).Status)
	_, err = svc.VerifyOrderByOutTradeNo(ctx, late.OutTradeNo, other)
	require.ErrorContains(t, err, "FORBIDDEN")
	msg["status"] = "pending"
	unpaid, err = verify()
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusExpired, unpaid.Status)
	require.Nil(t, unpaid.PaidAt)
	msg["status"], msg["paid"] = "completed", 999
	_, err = verify()
	require.ErrorContains(t, err, "PAYMENT_MISMATCH")
	require.Nil(t, db.PaymentOrder.GetX(ctx, late.OrderID).PaidAt)
	msg["paid"] = 1050
	confirmed, err := verify()
	require.NoError(t, err)
	require.Equal(t, service.OrderStatusCompleted, confirmed.Status)
	require.NotEmpty(t, confirmed.RechargeCode)
	require.NoError(t, send("fixture"))
	require.Equal(t, confirmed.RechargeCode, db.PaymentOrder.GetX(ctx, late.OrderID).RechargeCode)
	require.Equal(t, before, db.User.GetX(ctx, uid).Balance)

	t.Run("issued code held until matching refund", func(t *testing.T) {
		// Already issued but not redeemed. The merchant read still shows a paid transaction.
		notice := map[string]any{
			"event": "refund.succeeded", "refundID": "ref_late", "store": "shop", "mode": "test",
			"trade": late.OutTradeNo, "order": "ord_late", "payment": "pay_late", "buyer": msg["buyer"],
		}
		refund := func(cents int) error {
			notice["noticeCents"] = cents
			raw, err := json.Marshal(notice)
			require.NoError(t, err)
			return svc.HandleWaffoEvent(ctx, raw, "fixture")
		}
		require.ErrorContains(t, refund(1000), "REFUND_MISMATCH")
		require.Equal(t, service.OrderStatusCompleted, db.PaymentOrder.GetX(ctx, late.OrderID).Status)
		require.ErrorContains(t, refund(1050), "REFUND_UNCONFIRMED")
		held := db.PaymentOrder.GetX(ctx, late.OrderID)
		require.Equal(t, service.OrderStatusRefundPending, held.Status)
		detail, err := svc.TextDetail(ctx, held, true)
		require.NoError(t, err)
		require.Empty(t, detail.Code)
		msg["event"] = "refund.failed"
		require.NoError(t, send("fixture"))
		_, err = redeem.Redeem(ctx, uid, confirmed.RechargeCode)
		require.Error(t, err)
		msg["refunded"] = 1050
		msg["refunds"] = []map[string]string{{"id": "ref_late", "status": "succeeded"}}
		raw, err := json.Marshal(msg)
		require.NoError(t, err)
		transaction.Store(raw)
		require.NoError(t, refund(1050))
		require.Equal(t, service.OrderStatusRefunded, db.PaymentOrder.GetX(ctx, late.OrderID).Status)
		_, err = redeem.Redeem(ctx, uid, confirmed.RechargeCode)
		require.Error(t, err)
		require.Equal(t, before, db.User.GetX(ctx, uid).Balance)
	})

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
