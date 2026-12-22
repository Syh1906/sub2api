package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type followClientUsers struct{ openAIRecordUsageUserRepoStub }

func (*followClientUsers) GetByID(_ context.Context, id int64) (*User, error) {
	return &User{ID: id}, nil
}

type unavailableTransactionStore struct{ FollowClientInFlightKVStore }

func (unavailableTransactionStore) Set(context.Context, string, []byte, time.Duration) error {
	return errors.New("store unavailable")
}

func TestFollowClientBillingRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name      string
		failWrite bool
	}{
		{"committed", false}, {"ledger_unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "customer-ref")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"model":"test-model","usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`))
			}))
			defer upstream.Close()
			account := newFollowClientProtocolTestAccount(upstream.URL, true)
			ledger := &openAIRecordUsageBillingRepoStub{}
			keys := &openAIRecordUsageAPIKeyQuotaStub{}
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(&openAIRecordUsageLogRepoStub{}, ledger, &followClientUsers{}, &openAIRecordUsageSubRepoStub{}, nil)
			svc.accountRepo = &openAIRecordUsageAccountRepoStub{account: account}
			base := newFollowClientProtocolTestService(t, nil)
			svc.billingService, svc.cfg, svc.httpUpstream, svc.resolver = base.billingService, base.cfg, base.httpUpstream, base.resolver
			tracker := NewFollowClientSettlementTracker(FollowClientSettlementOptions{QuotaUpdater: keys})
			svc.SetFollowClientSettlementTracker(tracker)
			group := &Group{ID: 42, Platform: PlatformOpenAI, RateMultiplier: 1, SubscriptionType: SubscriptionTypeSubscription}
			user := &User{ID: 20}
			key := &APIKey{ID: 11, UserID: user.ID, User: user, GroupID: &group.ID, Group: group, Quota: 20, RateLimit5h: 2}
			sub := &UserSubscription{ID: 90, UserID: user.ID, GroupID: group.ID}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			c.Set("api_key", key)
			c.Set("subscription", sub)
			res, err := svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
			require.NoError(t, err)
			require.False(t, res.DeferBillingToReconciler)
			_, ok, err := tracker.inFlightStore.Get(ctx, followClientInFlightKeyPrefix+res.RequestID)
			require.NoError(t, err)
			require.True(t, ok)
			if tc.failWrite {
				ledger.err = errors.New("ledger unavailable")
			}
			err = svc.RecordUsage(ctx, &OpenAIRecordUsageInput{Result: res, APIKey: key, Account: account, User: user, Subscription: sub, APIKeyService: keys, RequestPayloadHash: HashUsageRequestPayload(body)})
			original := ledger.lastCmd
			require.NotNil(t, original)
			require.NotNil(t, original.UsageLog)
			require.Positive(t, original.SubscriptionCost)
			require.Equal(t, original.SubscriptionCost, original.APIKeyQuotaCost)
			require.Equal(t, original.SubscriptionCost, original.APIKeyRateLimitCost)
			if tc.failWrite {
				require.ErrorIs(t, err, ledger.err)
				ledger.err = nil
				account.Extra[OpenAIFollowClientProtocolExtraKey] = false
				key.GroupID = nil
				group.RateMultiplier = 4
				svc.billingService.pricingService.pricingData["test-model"] = &LiteLLMModelPricing{InputCostPerToken: 5, OutputCostPerToken: 7}
				outcome, err := tracker.ReconcileOnce(context.Background(), res.RequestID, "", nil, svc.settleFollowClientReconciledUsage)
				require.NoError(t, err)
				require.Equal(t, ReconcileOutcomeSettledActual, outcome)
				require.Equal(t, 2, ledger.calls)
				require.Equal(t, original.RequestFingerprint, ledger.lastCmd.RequestFingerprint)
				require.Equal(t, original.SubscriptionCost, ledger.lastCmd.SubscriptionCost)
				require.Equal(t, sub.ID, *ledger.lastCmd.SubscriptionID)
				require.Zero(t, ledger.lastCmd.BalanceCost)
				require.Equal(t, "customer-ref", *ledger.lastCmd.UsageLog.ClientRequestID)
				require.Equal(t, int64(42), *ledger.lastCmd.UsageLog.GroupID)
				_, err = tracker.ReconcileOnce(ctx, res.RequestID, "", nil, svc.settleFollowClientReconciledUsage)
				require.NoError(t, err)
				require.Equal(t, 2, ledger.calls)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, ledger.calls)
			}
			_, ok, err = tracker.inFlightStore.Get(ctx, followClientInFlightKeyPrefix+res.RequestID)
			require.NoError(t, err)
			require.False(t, ok)
			_, ok, err = tracker.GetPending(ctx, res.RequestID)
			require.NoError(t, err)
			require.False(t, ok)
			drain, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			require.NoError(t, tracker.Drain(drain))
		})
	}
}

func TestFollowClientNonStreamingMissingUsageAndUnavailableJournal(t *testing.T) {
	for _, chat := range []bool{true, false} {
		body := []byte(`{"model":"test-model","service_tier":"priority","input":"hi"}`)
		path := "/v1/responses"
		if chat {
			body = []byte(`{"model":"test-model","service_tier":"priority","messages":[{"role":"user","content":"hi"}]}`)
			path = "/v1/chat/completions"
		}
		t.Run(path, func(t *testing.T) {
			calls := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- struct{}{}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"resp_1","model":"test-model","service_tier":"default","status":"completed","output":[],"choices":[]}`))
			}))
			defer server.Close()
			svc := newFollowClientProtocolTestService(t, nil)
			account := newFollowClientProtocolTestAccount(server.URL, true)
			ctx := context.Background()
			call := func(w *httptest.ResponseRecorder) (*OpenAIForwardResult, error) {
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				c.Set("api_key", &APIKey{ID: 3, UserID: 4})
				if chat {
					return svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
				}
				return svc.Forward(ctx, c, account, body)
			}
			w := httptest.NewRecorder()
			res, err := call(w)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, w.Code)
			require.True(t, res.DeferBillingToReconciler)
			pending, ok, err := svc.followClientSettlement.GetPending(ctx, res.RequestID)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, "default", optionalStringValue(pending.InFlight.Billing.ServiceTier))
			svc.followClientSettlement.inFlightStore = unavailableTransactionStore{}
			w = httptest.NewRecorder()
			_, err = call(w)
			require.ErrorContains(t, err, "store unavailable")
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Len(t, calls, 1)
		})
	}
}

func TestFollowClientPendingRetryPreservesConfirmedUsage(t *testing.T) {
	ctx := context.Background()
	journal := NewMemoryFollowClientInFlightKVStore()
	store := NewMemoryFollowClientInFlightKVStore()
	opts := FollowClientSettlementOptions{InFlightStore: journal, PendingStore: store}
	tracker := NewFollowClientSettlementTracker(opts)
	tx := FollowClientInFlightRecord{TransactionID: "tx_recover"}
	require.NoError(t, tracker.BeginInFlight(ctx, tx))
	key := followClientInFlightKeyPrefix + tx.TransactionID
	old, ok, err := journal.Get(ctx, key)
	require.NoError(t, err)
	require.True(t, ok)
	tracker.pendingStore = unavailableTransactionStore{}
	tx.ConfirmedUsage = &OpenAIUsage{InputTokens: 100, OutputTokens: 21}
	require.ErrorContains(t, tracker.MoveToPendingReconciliation(ctx, tx, "ledger_write_failed"), "store unavailable")
	tracker.pendingStore = store
	require.NoError(t, tracker.retryPendingWrites(ctx))
	// 模拟待核对记录已写入、原在途记录尚未删除时进程退出。
	require.NoError(t, journal.Set(ctx, key, old, time.Minute))
	restarted := NewFollowClientSettlementTracker(opts)
	n, err := restarted.RecoverOrphanedInFlight(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	recovered, ok, err := restarted.GetPending(ctx, tx.TransactionID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, tx.ConfirmedUsage, recovered.InFlight.ConfirmedUsage)
}

type cancelOnFlush struct {
	gin.ResponseWriter
	cancel context.CancelFunc
}

func (w cancelOnFlush) Flush() {
	w.ResponseWriter.Flush()
	w.cancel()
}
func TestFollowClientCancelWhileWaitingForNextEvent(t *testing.T) {
	for _, chat := range []bool{true, false} {
		path := "/v1/responses"
		body := []byte(`{"model":"test-model","input":"hi","stream":true}`)
		event := `data: {"type":"response.output_text.delta","delta":"hello"}`
		if chat {
			path = "/v1/chat/completions"
			body = []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			event = `data: {"choices":[{"delta":{"content":"hello"}}]}`
		}
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(event + "\n"))
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
					return
				}
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			svc := newFollowClientProtocolTestService(t, nil)
			account := newFollowClientProtocolTestAccount(server.URL, true)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
			c.Writer = cancelOnFlush{c.Writer, cancel}
			c.Set("api_key", &APIKey{ID: 7, UserID: 9})
			var r *OpenAIForwardResult
			var err error
			if chat {
				r, err = svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
			} else {
				r, err = svc.Forward(ctx, c, account, body)
			}
			require.NoError(t, err)
			require.True(t, r.ClientDisconnect)
			p, ok, err := svc.followClientSettlement.GetPending(context.Background(), r.RequestID)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, "client_disconnect_without_usage", p.Reason)
			require.EqualValues(t, 5, p.InFlight.ObservedOutputBytes)
		})
	}
}

func TestFollowClientHTTPClientProxy(t *testing.T) {
	client, err := newFollowClientHTTPClient(" ", 0)
	require.NoError(t, err)
	require.Nil(t, client.Transport)
	require.Equal(t, 10*time.Second, client.Timeout)

	client, err = newFollowClientHTTPClient("http://proxy.example:3128", time.Second)
	require.NoError(t, err)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	proxy, err := transport.Proxy(nil)
	require.NoError(t, err)
	require.Equal(t, "proxy.example:3128", proxy.Host)

	client, err = newFollowClientHTTPClient("missing-scheme", time.Second)
	require.Error(t, err)
	require.Nil(t, client)
}
