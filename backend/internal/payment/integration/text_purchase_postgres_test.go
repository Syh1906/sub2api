//go:build integration

package integration_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

type voucherTransport func(*http.Request) (*http.Response, error)

func (t voucherTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }

func TestTextPurchasePostgres(t *testing.T) {
	dsn := os.Getenv("TEXT_VOUCHER_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a dedicated empty PostgreSQL test database")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	var existing bool
	require.NoError(t, db.QueryRow("SELECT to_regclass('public.users') IS NOT NULL").Scan(&existing))
	require.False(t, existing, "use a new test database")
	require.NoError(t, repository.ApplyMigrations(ctx, db))
	ent := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	defer func() { _ = ent.Close() }()
	settings := repository.NewSettingRepository(ent)
	require.NoError(t, settings.Set(ctx, service.SettingPaymentEnabled, "true"))
	users := repository.NewUserRepository(ent, db)
	t.Setenv("PAYMENT_RESUME_SIGNING_KEY", "fixture-payment-recovery-0000000")
	redeem := service.NewRedeemService(repository.NewRedeemCodeRepository(ent), users, nil, nil, nil, ent, nil, nil)
	payConfig := service.NewPaymentConfigService(ent, settings, nil)
	initial, err := payConfig.GetPaymentConfig(ctx)
	require.NoError(t, err)
	require.Empty(t, initial.TextVoucherChannels)
	require.NoError(t, payConfig.UpdatePaymentConfig(ctx, service.UpdatePaymentConfigRequest{TextVoucherChannels: []string{"creem"}}))
	svc := service.NewPaymentService(ent, payment.NewRegistry(), nil, redeem, nil, payConfig, users, nil, nil)
	u := ent.User.Create().SetEmail("voucher@example.invalid").SetUsername("voucher").SetPasswordHash("fixture").SetBalance(0).SaveX(ctx)
	other := ent.User.Create().SetEmail("other@example.invalid").SetUsername("other").SetPasswordHash("fixture").SaveX(ctx)
	for key, val := range map[string]string{"CREEM_MODE": "test", "CREEM_API_KEY": "fixture", "CREEM_WEBHOOK_SECRET": "fixture-signature", "CREEM_PRODUCT_10": "prod_10", "CREEM_PRODUCT_20": "prod_20", "CREEM_PRODUCT_50": "prod_50", "CREEM_PRODUCT_100": "prod_100"} {
		t.Setenv(key, val)
	}
	var creates, refunds, transactionReads atomic.Int32
	merchantStatus := "succeeded"
	var queryTransaction map[string]any
	var checkoutLookup map[string]any
	var afterTransactionRead func()
	// Intercept only the synthetic merchant calls in this test process.
	original := http.DefaultTransport
	http.DefaultTransport = voucherTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "test-api.creem.io" || r.Header.Get("x-api-key") != "fixture" {
			return nil, fmt.Errorf("unexpected merchant request")
		}
		var raw any
		switch r.URL.Path {
		case "/v1/checkouts":
			if r.Method == http.MethodGet {
				if r.URL.Query().Get("checkout_id") != checkoutLookup["id"] {
					return nil, fmt.Errorf("wrong checkout query")
				}
				raw = checkoutLookup
				break
			}
			var input map[string]any
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				return nil, err
			}
			trade, ok := input["request_id"].(string)
			if !ok {
				return nil, fmt.Errorf("missing request ID")
			}
			creates.Add(1)
			success, ok := input["success_url"].(string)
			if !ok {
				return nil, fmt.Errorf("missing return URL")
			}
			target, err := url.Parse(success)
			if err != nil || target.Query().Get("local_order_id") == "" || target.Query().Has("order_id") {
				return nil, fmt.Errorf("missing return order")
			}
			raw = map[string]string{"id": "ch_" + trade, "checkout_url": "https://checkout.example/" + trade}
		case "/v1/refunds":
			refunds.Add(1)
			if merchantStatus == "unauthorized" {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
			}
			if merchantStatus == "disconnected" {
				return nil, io.ErrUnexpectedEOF
			}
			raw = map[string]string{"status": merchantStatus}
		case "/v1/transactions":
			transactionReads.Add(1)
			if queryTransaction == nil {
				return nil, io.ErrUnexpectedEOF
			}
			if r.URL.Query().Get("transaction_id") != queryTransaction["id"] {
				return nil, fmt.Errorf("wrong transaction query")
			}
			raw = queryTransaction
		default:
			return nil, fmt.Errorf("unexpected merchant path %s", r.URL.Path)
		}
		b, _ := json.Marshal(raw)
		if r.URL.Path == "/v1/transactions" && afterTransactionRead != nil {
			run := afterTransactionRead
			afterTransactionRead = nil
			run()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b))), Header: http.Header{}}, nil
	})
	defer func() { http.DefaultTransport = original }()
	send := func(kind string, obj any, signed bool) error {
		raw, _ := json.Marshal(map[string]any{"id": "evt_fixture", "eventType": kind, "object": obj})
		mac := hmac.New(sha256.New, []byte("fixture-signature"))
		_, _ = mac.Write(raw)
		sig := hex.EncodeToString(mac.Sum(nil))
		if !signed {
			sig = "invalid"
		}
		return svc.HandleCreemEvent(ctx, raw, sig)
	}
	balance := func() float64 { return ent.User.GetX(ctx, u.ID).Balance }
	purchase := func(n int, key string) (*dbent.PaymentOrder, string) {
		before := balance()
		beforeCodes := ent.RedeemCode.Query().CountX(ctx)
		req := service.CreateOrderRequest{UserID: u.ID, PurchaseKey: key, Amount: float64(n), OrderType: service.TextVoucherOrder, PaymentType: "creem", ReturnURL: "https://example.invalid/payment/result", SrcHost: "example.invalid"}
		start := creates.Load()
		res, err := svc.CreateOrder(ctx, req)
		require.NoError(t, err)
		require.NotEmpty(t, res.PayURL)
		dup, err := svc.CreateOrder(ctx, req)
		require.NoError(t, err)
		require.Equal(t, res.OrderID, dup.OrderID)
		require.Equal(t, start+1, creates.Load())
		trade := res.OutTradeNo
		prod := fmt.Sprintf("prod_%d", n)
		paidTime := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
		if key == "expired" {
			paidTime = time.Now().UTC().Add(-14*24*time.Hour - time.Second).Truncate(time.Microsecond)
		}
		order := map[string]any{"updated_at": paidTime, "id": "ord_" + trade, "product": prod, "transaction": "tran_" + trade, "amount": n * 100, "sub_total": n * 100, "amount_due": n * 100, "amount_paid": n * 100, "currency": "USD", "status": "paid", "type": "onetime"}
		v := map[string]any{"request_id": trade, "id": "ch_" + trade, "units": 1, "status": "completed", "product": map[string]any{"id": prod, "billing_type": "onetime", "price": n * 100, "currency": "USD"}, "order": order}
		queryTransaction = map[string]any{"mode": "test", "id": order["transaction"], "order": order["id"], "currency": "USD", "status": "paid", "type": "payment", "amount_paid": n * 100, "refunded_amount": 0}
		require.Error(t, send("checkout.completed", v, false))
		order["currency"] = "EUR"
		require.Error(t, send("checkout.completed", v, true))
		order["currency"] = "USD"
		order["type"] = "recurring"
		require.Error(t, send("checkout.completed", v, true))
		order["type"] = "onetime"
		order["amount_paid"] = n*100 - 1
		require.Error(t, send("checkout.completed", v, true))
		order["amount_paid"] = n * 100
		delete(order, "updated_at")
		require.Error(t, send("checkout.completed", v, true))
		order["updated_at"] = paidTime
		if key == "one" || key == "two" {
			// 未收到通知时，只有购买者能按原单向商户核实。
			checkoutLookup = map[string]any{"id": v["id"], "mode": "test", "request_id": trade, "product": prod, "units": 1, "status": "pending"}
			verify := func() (*dbent.PaymentOrder, error) { return svc.VerifyOrderByOutTradeNo(ctx, trade, u.ID) }
			_, err = svc.VerifyOrderByOutTradeNo(ctx, trade, other.ID)
			require.ErrorContains(t, err, "FORBIDDEN")
			pending, err := verify()
			require.NoError(t, err)
			require.Nil(t, pending.PaidAt)
			if key == "two" {
				ent.PaymentOrder.UpdateOneID(res.OrderID).SetExpiresAt(time.Now()).ExecX(ctx)
				_, err = svc.ExpireTimedOutOrders(ctx)
				require.NoError(t, err)
				require.Equal(t, service.OrderStatusExpired, ent.PaymentOrder.GetX(ctx, res.OrderID).Status)
			}
			checkoutLookup["status"], checkoutLookup["order"] = "completed", order
			order["mode"] = "test"
			// A partial refund is neither an eligible payment nor a confirmed full refund.
			queryTransaction["status"], queryTransaction["refunded_amount"] = "refunded", n*100-1
			_, err = verify()
			require.ErrorContains(t, err, "PAYMENT_MISMATCH")
			require.ErrorContains(t, send("checkout.completed", v, true), "PAYMENT_MISMATCH")
			queryTransaction["status"], queryTransaction["refunded_amount"] = "paid", 1
			require.ErrorContains(t, send("checkout.completed", v, true), "PAYMENT_MISMATCH")
			current := queryTransaction
			queryTransaction = nil
			readErr := send("checkout.completed", v, true)
			require.ErrorIs(t, readErr, io.ErrUnexpectedEOF)
			require.NotContains(t, readErr.Error(), order["transaction"])
			queryTransaction = current
			queryTransaction["refunded_amount"] = nil // Creem also returns null on paid transactions.
			require.Equal(t, beforeCodes, ent.RedeemCode.Query().CountX(ctx))
			require.Nil(t, ent.PaymentOrder.GetX(ctx, res.OrderID).PaidAt)
			for _, mismatch := range []struct {
				data  map[string]any
				name  string
				wrong any
			}{
				{checkoutLookup, "request_id", "wrong"}, {checkoutLookup, "mode", "prod"}, {checkoutLookup, "product", "other"},
				{order, "amount_paid", n*100 - 1}, {order, "currency", "EUR"}, {order, "type", "recurring"},
				{queryTransaction, "type", "invoice"}, {queryTransaction, "mode", "prod"}, {queryTransaction, "amount_paid", 1},
				{queryTransaction, "order", "wrong"}, {queryTransaction, "status", "pending"}, {queryTransaction, "refunded_amount", 1},
			} {
				old := mismatch.data[mismatch.name]
				mismatch.data[mismatch.name] = mismatch.wrong
				_, err = verify()
				require.Error(t, err, mismatch.name)
				require.Nil(t, ent.PaymentOrder.GetX(ctx, res.OrderID).PaidAt)
				mismatch.data[mismatch.name] = old
			}
			if key == "two" {
				checked := make(chan error, 1)
				go func() {
					_, checkErr := verify()
					checked <- checkErr
				}()
				notificationErr := send("checkout.completed", v, true)
				require.NoError(t, <-checked)
				require.NoError(t, notificationErr)
			}
			paid, err := verify()
			require.NoError(t, err)
			require.Equal(t, service.OrderStatusCompleted, paid.Status)
			require.NotEmpty(t, paid.RechargeCode)
			checkoutLookup, queryTransaction = nil, nil
			again, err := verify()
			require.NoError(t, err)
			require.Equal(t, paid.RechargeCode, again.RechargeCode)
			require.NoError(t, send("checkout.completed", v, true))
			require.Equal(t, paid.RechargeCode, ent.PaymentOrder.GetX(ctx, res.OrderID).RechargeCode)
		}
		require.NoError(t, send("checkout.completed", v, true))
		reads := transactionReads.Load()
		queryTransaction = nil // A matching replay after fulfillment requires no merchant read.
		require.NoError(t, send("checkout.completed", v, true))
		require.Equal(t, reads, transactionReads.Load())
		require.Equal(t, beforeCodes+1, ent.RedeemCode.Query().CountX(ctx))
		o := ent.PaymentOrder.GetX(ctx, res.OrderID)
		require.True(t, o.PaidAt.Equal(paidTime))
		require.True(t, o.CompletedAt.After(*o.PaidAt))
		d, err := svc.TextDetail(ctx, o, true)
		require.NoError(t, err)
		require.Len(t, d.Code, 32)
		require.Equal(t, before, balance())
		_, err = svc.GetOrder(ctx, o.ID, other.ID)
		require.Error(t, err)
		_, err = redeem.Redeem(ctx, other.ID, d.Code)
		require.Error(t, err)
		return o, d.Code
	}
	// Start a balance-funded model request before the buyer has any redeemed purchase.
	ent.User.UpdateOneID(u.ID).SetBalance(1).SaveX(ctx)
	cache := service.NewBillingCacheService(nil, users, nil, nil, nil, nil, &config.Config{}, nil)
	defer cache.Stop()
	tracked, handlerDone, err := cache.AdmitTextUsage(ctx, u.ID)
	require.NoError(t, err)
	defer handlerDone()
	a, ac := purchase(20, "one")
	b, bc := purchase(10, "two")
	_, err = redeem.Redeem(ctx, u.ID, ac)
	require.NoError(t, err)
	_, err = redeem.Redeem(ctx, u.ID, ac)
	require.Error(t, err)
	_, err = redeem.Redeem(ctx, u.ID, bc)
	require.NoError(t, err)
	// Simulate another billed request exhausting the initial ordinary balance.
	_, err = db.Exec("UPDATE users SET balance=balance-1 WHERE id=$1", u.ID)
	require.NoError(t, err)
	require.Equal(t, 30.0, balance())
	billing := repository.NewUsageBillingRepository(ent, db)
	cmd := &service.UsageBillingCommand{RequestID: "text-usage-1", UserID: u.ID, APIKeyID: 1, Model: "text-fixture", InputTokens: 4, OutputTokens: 3, BalanceCost: 3}
	verifyTextUsageAdmission(t, db, svc, billing, a, cmd, tracked, handlerDone)
	require.Equal(t, 27.0, balance())
	detail, err := svc.TextDetail(ctx, a, false)
	require.NoError(t, err)
	require.Equal(t, 3.0, detail.Spent)
	require.Empty(t, detail.Code)
	require.Error(t, svc.RequestRefund(ctx, a.ID, u.ID, "used"))
	verifyExpiredTextUsage(t, db, svc, billing, b, cmd)
	require.Equal(t, 17.0, balance())
	refund := func(o *dbent.PaymentOrder) {
		plan, _, err := svc.PrepareRefund(ctx, o.ID, o.Amount, "unused", false, true)
		require.NoError(t, err)
		_, err = svc.ExecuteRefund(ctx, plan)
		require.NoError(t, err)
	}
	refund(b)
	require.Equal(t, service.OrderStatusRefunded, ent.PaymentOrder.GetX(ctx, b.ID).Status)
	require.Equal(t, 17.0, balance())
	c, cc := purchase(50, "unredeemed")
	require.NoError(t, svc.RequestRefund(ctx, c.ID, u.ID, "unused"))
	_, err = redeem.Redeem(ctx, u.ID, cc)
	require.Error(t, err)
	merchantStatus = "pending"
	refund(c)
	require.Equal(t, service.OrderStatusRefundPending, ent.PaymentOrder.GetX(ctx, c.ID).Status)
	event := map[string]any{"id": "ref_fixture", "status": "succeeded", "refund_currency": "USD", "refund_amount": 5000, "transaction": map[string]any{"id": "tran_" + c.OutTradeNo, "order": "ord_" + c.OutTradeNo, "amount_paid": 5000, "refunded_amount": 5000, "currency": "USD", "status": "refunded"}}
	transaction := event["transaction"].(map[string]any)
	transaction["status"], transaction["refunded_amount"] = "paid", nil
	queryTransaction = map[string]any{"id": transaction["id"], "order": transaction["order"], "amount_paid": 5000, "currency": "USD", "status": "paid", "type": "payment", "mode": "test"}
	require.Error(t, send("refund.created", event, true))
	require.Equal(t, service.OrderStatusRefundPending, ent.PaymentOrder.GetX(ctx, c.ID).Status)
	queryTransaction["status"], queryTransaction["refunded_amount"] = "refunded", 5000
	require.NoError(t, send("refund.created", event, true))
	require.Equal(t, service.OrderStatusRefunded, ent.PaymentOrder.GetX(ctx, c.ID).Status)
	queryTransaction = nil // A duplicate need not contact the merchant after settlement.
	require.NoError(t, send("refund.created", event, true))
	transaction["status"], transaction["refunded_amount"] = "refunded", 5000
	require.NoError(t, send("refund.created", event, true))
	_, err = redeem.Redeem(ctx, u.ID, cc)
	require.Error(t, err)
	d, _ := purchase(100, "expired")
	require.Error(t, svc.RequestRefund(ctx, d.ID, u.ID, "late"))
	require.Equal(t, int32(2), refunds.Load())

	// A lost refund reply keeps the hold; querying the original transaction releases it exactly once.
	e, ec := purchase(10, "lost-reply")
	_, err = redeem.Redeem(ctx, u.ID, ec)
	require.NoError(t, err)
	require.NoError(t, svc.RequestRefund(ctx, e.ID, u.ID, "unused"))
	merchantStatus = "disconnected"
	plan, _, err := svc.PrepareRefund(ctx, e.ID, e.Amount, "unused", false, true)
	require.NoError(t, err)
	_, err = svc.ExecuteRefund(ctx, plan)
	require.Error(t, err)
	require.Equal(t, service.OrderStatusRefundPending, ent.PaymentOrder.GetX(ctx, e.ID).Status)
	queryTransaction = map[string]any{"id": "tran_" + e.OutTradeNo, "order": "ord_" + e.OutTradeNo, "amount_paid": 1000, "refunded_amount": 1000, "currency": "USD", "status": "refunded"}
	got, err := svc.QueryAndFinalizeRefund(ctx, e.ID)
	require.NoError(t, err)
	require.True(t, got.Success)
	require.Equal(t, 17.0, balance())

	// Refused refund restores only the held lot. A merchant receipt cannot charge it twice.
	f, fc := purchase(20, "declined")
	_, err = redeem.Redeem(ctx, u.ID, fc)
	require.NoError(t, err)
	require.NoError(t, svc.RequestRefund(ctx, f.ID, u.ID, "unused"))
	merchantStatus = "failed"
	refund(f)
	require.Equal(t, service.OrderStatusRefundFailed, ent.PaymentOrder.GetX(ctx, f.ID).Status)
	require.Equal(t, 37.0, balance())
	require.NoError(t, svc.RequestRefund(ctx, f.ID, u.ID, "retry after explicit failure"))
	merchantStatus = "succeeded"
	refund(f)
	require.Equal(t, 17.0, balance())

	// Both operations lock the same account before touching its voucher and balance.
	g, gc := purchase(10, "race")
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() { <-start; _, err := redeem.Redeem(ctx, u.ID, gc); done <- err }()
	go func() { <-start; done <- svc.RequestRefund(ctx, g.ID, u.ID, "concurrent") }()
	close(start)
	err1, err2 := <-done, <-done
	require.True(t, err1 == nil || err2 == nil)
	require.Equal(t, service.OrderStatusRefundRequested, ent.PaymentOrder.GetX(ctx, g.ID).Status)
	require.Equal(t, 17.0, balance())
	refund(g)

	h, hc := purchase(10, "usage-detail")
	summary, err := svc.TextVoucherSummaries(ctx, []*dbent.PaymentOrder{h})
	require.NoError(t, err)
	require.Empty(t, summary[h.ID].Code)
	require.Nil(t, summary[h.ID].RedeemedAt)
	_, err = redeem.Redeem(ctx, u.ID, hc)
	require.NoError(t, err)
	verifyOrderUsage(t, db, svc, billing, a, h, cmd)
	t.Run("checkout recovery", func(t *testing.T) { verifyTextCheckoutRecovery(t, db, ent, svc, payConfig, u.ID, other.ID) })
	t.Run("Waffo", func(t *testing.T) { verifyWaffo(t, ent, svc, payConfig, redeem, other.ID, u.ID) })
	verifyRefundRecovery(t, ent, svc, redeem, purchase, &merchantStatus, &queryTransaction, &refunds)
	operator := ent.User.Create().SetEmail("orders-admin@example.invalid").SetUsername("operator").SetRole("admin").SetPasswordHash("fixture").SaveX(ctx)
	verifyOrderUsageHTTP(t, svc, users, u.ID, operator.ID, h.ID, hc)
	t.Run("Creem refund delivery order", func(t *testing.T) {
		for _, scenario := range []string{
			"refund first", "refund during payment lookup", "checkout unavailable", "taxed checkout unavailable",
			"refund found by buyer", "refund found by payment notice", "refund found during checkout outage",
			"refund after issuance", "refund after redemption", "local refund first",
		} {
			t.Run(scenario, func(t *testing.T) {
				initialBalance := balance()
				initialCodes := ent.RedeemCode.Query().CountX(ctx)
				res, err := svc.CreateOrder(ctx, service.CreateOrderRequest{
					UserID: u.ID, PurchaseKey: "creem-" + strings.ReplaceAll(scenario, " ", "-"), Amount: 10,
					OrderType: service.TextVoucherOrder, PaymentType: "creem",
					ReturnURL: "https://example.invalid/payment/result", SrcHost: "example.invalid",
				})
				require.NoError(t, err)
				trade := res.OutTradeNo
				order := map[string]any{
					"id": "ord_" + trade, "transaction": "tran_" + trade, "mode": "test",
					"updated_at": time.Now().UTC().Add(-time.Minute), "product": "prod_10", "currency": "USD",
					"amount": 1000, "sub_total": 1000, "amount_due": 1000, "amount_paid": 1000, "status": "paid", "type": "onetime",
				}
				checkoutLookup = map[string]any{"id": "ch_" + trade, "mode": "test", "request_id": trade, "product": "prod_10", "units": 1, "status": "completed", "order": order}
				paymentEvent := map[string]any{
					"id": checkoutLookup["id"], "request_id": trade, "status": "completed", "units": 1, "order": order,
					"product": map[string]any{"id": "prod_10", "billing_type": "onetime", "price": 1000, "currency": "USD"},
				}
				snapshot := map[string]any{"mode": "test", "id": order["transaction"], "order": order["id"], "status": "paid", "type": "payment", "amount_paid": 1000, "currency": "USD"}
				queryTransaction = snapshot
				refundEvent := map[string]any{
					"id": "ref_" + trade, "status": "succeeded", "refund_amount": 1000, "refund_currency": "USD",
					"transaction": snapshot, "checkout": map[string]any{"id": checkoutLookup["id"], "request_id": trade, "mode": "test"},
				}
				refunded := map[string]any{"mode": "test", "id": order["transaction"], "order": order["id"], "status": "refunded", "type": "payment", "amount_paid": 1000, "refunded_amount": 1000, "currency": "USD"}
				if scenario == "taxed checkout unavailable" || scenario == "refund found by buyer" {
					order["tax_amount"], order["amount_due"], order["amount_paid"] = 100, 1100, 1100
					snapshot["amount_paid"], refundEvent["refund_amount"] = 1100, 1100
					refunded["amount_paid"], refunded["refunded_amount"] = 1100, 1100
				}
				paymentNotice := func() error { return send("checkout.completed", paymentEvent, true) }
				refundNotice := func() error { return send("refund.created", refundEvent, true) }
				var issuedCode string
				switch scenario {
				case "refund found by buyer", "refund found by payment notice", "refund found during checkout outage":
					queryTransaction = refunded
					if scenario == "refund found during checkout outage" {
						afterTransactionRead = func() {
							// Only the payment already in flight has the original checkout and paid time.
							checkoutLookup = nil
							require.ErrorContains(t, refundNotice(), "wrong checkout query")
						}
					}
					if scenario == "refund found by buyer" {
						refunded["mode"] = "prod"
						_, err = svc.VerifyOrderByOutTradeNo(ctx, trade, u.ID)
						require.ErrorContains(t, err, "PAYMENT_MISMATCH")
						refunded["mode"] = "test"
						checked, err := svc.VerifyOrderByOutTradeNo(ctx, trade, u.ID)
						require.NoError(t, err)
						require.Equal(t, 11.0, checked.PayAmount)
					} else {
						require.NoError(t, paymentNotice())
					}
					closed := ent.PaymentOrder.GetX(ctx, res.OrderID)
					require.Equal(t, service.OrderStatusRefunded, closed.Status)
					require.NotNil(t, closed.PaidAt)
					require.Nil(t, closed.CompletedAt)
					require.Equal(t, initialCodes, ent.RedeemCode.Query().CountX(ctx))
				case "refund first":
					refundEvent["order"] = order
					refundEvent["refund_amount"] = 500
					require.Error(t, refundNotice())
					refundEvent["refund_amount"] = 1000
					snapshot["order"] = "another"
					require.Error(t, refundNotice())
					snapshot["order"] = order["id"]
					require.Equal(t, service.OrderStatusPending, ent.PaymentOrder.GetX(ctx, res.OrderID).Status)
					require.Error(t, refundNotice(), "the original transaction is still paid")
					require.Equal(t, service.OrderStatusRefundPending, ent.PaymentOrder.GetX(ctx, res.OrderID).Status)
					result, err := svc.QueryAndFinalizeRefund(ctx, res.OrderID)
					require.NoError(t, err)
					require.Equal(t, "pending", result.Warning)
					require.NoError(t, paymentNotice())
					require.Equal(t, initialCodes, ent.RedeemCode.Query().CountX(ctx))
					queryTransaction = refunded
					require.NoError(t, refundNotice())
				case "refund during payment lookup", "checkout unavailable", "taxed checkout unavailable":
					// The first merchant response is already in flight when the refund commits.
					original := checkoutLookup
					afterTransactionRead = func() {
						checkoutLookup = nil
						if scenario != "refund during payment lookup" {
							require.ErrorContains(t, refundNotice(), "wrong checkout query")
						} else {
							refundEvent["order"] = order
							queryTransaction = nil
							require.ErrorIs(t, refundNotice(), io.ErrUnexpectedEOF)
						}
					}
					require.NoError(t, paymentNotice())
					require.Equal(t, initialCodes, ent.RedeemCode.Query().CountX(ctx))
					require.Equal(t, service.OrderStatusRefundPending, ent.PaymentOrder.GetX(ctx, res.OrderID).Status)
					checkoutLookup = original
					queryTransaction = refunded
					if scenario == "taxed checkout unavailable" {
						order["tax_amount"] = 0
						_, err = svc.QueryAndFinalizeRefund(ctx, res.OrderID)
						require.Error(t, err, "the extra charge must match the original tax")
						require.Equal(t, service.OrderStatusRefundPending, ent.PaymentOrder.GetX(ctx, res.OrderID).Status)
						order["tax_amount"] = 100
					}
					result, err := svc.QueryAndFinalizeRefund(ctx, res.OrderID)
					require.NoError(t, err)
					require.True(t, result.Success)
				default:
					require.NoError(t, paymentNotice())
					issuedCode = ent.PaymentOrder.GetX(ctx, res.OrderID).RechargeCode
					require.NotEmpty(t, issuedCode)
					initialCodes++
					if scenario == "refund after redemption" {
						_, err = redeem.Redeem(ctx, u.ID, issuedCode)
						require.NoError(t, err)
						queryTransaction = refunded
						require.ErrorContains(t, refundNotice(), "REFUND_RECONCILIATION_REQUIRED")
						require.Equal(t, initialBalance+10, balance())
						return
					}
					if scenario == "local refund first" {
						require.NoError(t, svc.RequestRefund(ctx, res.OrderID, u.ID, "unused"))
					}
					queryTransaction = nil
					require.ErrorIs(t, refundNotice(), io.ErrUnexpectedEOF)
					held := ent.PaymentOrder.GetX(ctx, res.OrderID)
					require.Equal(t, service.OrderStatusRefundPending, held.Status)
					detail, err := svc.TextDetail(ctx, held, true)
					require.NoError(t, err)
					require.Empty(t, detail.Code)
					_, _, err = svc.PrepareRefund(ctx, res.OrderID, held.Amount, "retry", false, true)
					require.Error(t, err)
					_, err = redeem.Redeem(ctx, u.ID, issuedCode)
					require.Error(t, err)
					queryTransaction = refunded
					require.NoError(t, refundNotice())
				}
				checkoutLookup, queryTransaction = nil, nil
				require.NoError(t, refundNotice())
				delete(refundEvent, "checkout")
				require.NoError(t, refundNotice(), "a replay may carry only the transaction reference")
				require.NoError(t, paymentNotice())
				o, err := svc.VerifyOrderByOutTradeNo(ctx, trade, u.ID)
				require.NoError(t, err)
				require.Equal(t, service.OrderStatusRefunded, o.Status)
				require.NotNil(t, o.RefundAt)
				require.Equal(t, 10.0, o.RefundAmount)
				require.Nil(t, o.PayURL)
				detail, err := svc.TextDetail(ctx, o, true)
				require.NoError(t, err)
				require.Equal(t, "refund", detail.Reason)
				require.Empty(t, detail.Code)
				policy := service.ProvidePaymentService(ent, payment.NewRegistry(), nil, redeem, nil, payConfig, users, nil, nil, nil, &config.Config{TextVoucherUnredeemedFrom: *o.PaidAt})
				summary, err := policy.TextVoucherSummaries(ctx, []*dbent.PaymentOrder{o})
				require.NoError(t, err)
				require.True(t, summary[o.ID].RefundRequiresUnredeemed)
				require.Equal(t, initialCodes, ent.RedeemCode.Query().CountX(ctx))
				if issuedCode != "" {
					_, err = redeem.Redeem(ctx, u.ID, issuedCode)
					require.Error(t, err)
				}
				require.Equal(t, initialBalance, balance())
			})
		}
	})
	t.Run("unredeemed refunds", func(t *testing.T) {
		order, code := purchase(10, "policy-change")
		before := balance()
		_, err := redeem.Redeem(ctx, u.ID, code)
		require.NoError(t, err)
		detail, err := svc.TextDetail(ctx, order, true)
		require.NoError(t, err)
		require.True(t, detail.RefundEligible, "original policy covers unused points")

		cfg := &config.Config{TextVoucherUnredeemedFrom: *order.PaidAt}
		current := service.ProvidePaymentService(ent, payment.NewRegistry(), nil, redeem, nil, service.NewPaymentConfigService(ent, settings, nil), users, nil, nil, nil, cfg)
		summary, err := current.TextVoucherSummaries(ctx, []*dbent.PaymentOrder{order})
		require.NoError(t, err)
		require.True(t, summary[order.ID].RefundRequiresUnredeemed)
		require.False(t, summary[order.ID].RefundEligible)
		require.Equal(t, "redeemed", summary[order.ID].Reason)
		require.ErrorContains(t, current.RequestRefund(ctx, order.ID, u.ID, "unused"), "REFUND_INELIGIBLE")
		require.Equal(t, before+10, balance())
		require.Equal(t, service.OrderStatusCompleted, ent.PaymentOrder.GetX(ctx, order.ID).Status)
		require.NoError(t, svc.RequestRefund(ctx, order.ID, u.ID, "previous policy"))
		require.Equal(t, before, balance())

		unused, unusedCode := purchase(20, "new-unredeemed")
		detail, err = current.TextDetail(ctx, unused, true)
		require.NoError(t, err)
		require.True(t, detail.RefundRequiresUnredeemed)
		require.True(t, detail.RefundEligible)
		require.NoError(t, current.RequestRefund(ctx, unused.ID, u.ID, "unused"))
		_, err = redeem.Redeem(ctx, u.ID, unusedCode)
		require.Error(t, err)
		require.Equal(t, before, balance())

		race, raceCode := purchase(10, "new-policy-race")
		start := make(chan struct{})
		redeemed, requested := make(chan error, 1), make(chan error, 1)
		go func() { <-start; _, err := redeem.Redeem(ctx, u.ID, raceCode); redeemed <- err }()
		go func() { <-start; requested <- current.RequestRefund(ctx, race.ID, u.ID, "concurrent") }()
		close(start)
		redeemErr, refundErr := <-redeemed, <-requested
		require.NotEqual(t, redeemErr == nil, refundErr == nil)
		if redeemErr == nil {
			require.ErrorContains(t, refundErr, "REFUND_INELIGIBLE")
			require.Equal(t, service.OrderStatusCompleted, ent.PaymentOrder.GetX(ctx, race.ID).Status)
			require.Equal(t, before+10, balance())
		} else {
			require.Equal(t, service.OrderStatusRefundRequested, ent.PaymentOrder.GetX(ctx, race.ID).Status)
			require.Equal(t, before, balance())
		}
	})
}
