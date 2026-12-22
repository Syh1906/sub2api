package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newTestPricingServiceWithModels(models map[string]*LiteLLMModelPricing) *PricingService {
	ps := &PricingService{
		pricingData: make(map[string]*LiteLLMModelPricing, len(models)),
	}
	for k, v := range models {
		ps.pricingData[k] = v
	}
	return ps
}

func TestFollowClientProtocol_DeterministicPricingGate_RejectsFuzzyFallbackAndAllowsLowMultiplierTrialGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-p1","object":"chat.completion","model":"known-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer upstream.Close()

	pricingSvc := newTestPricingServiceWithModels(map[string]*LiteLLMModelPricing{
		"known-model": {
			InputCostPerToken:  0.000001,
			OutputCostPerToken: 0.000002,
		},
		// Intentional zero-priced entry: must be rejected by positive-price gate.
		"zero-model": {
			InputCostPerToken:  0,
			OutputCostPerToken: 0,
		},
	})
	billingSvc := NewBillingService(&config.Config{}, pricingSvc)
	resolver := NewModelPricingResolver(nil, billingSvc)

	svc := newFollowClientProtocolTestService(t, nil)
	svc.billingService = billingSvc
	svc.resolver = resolver
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	commercialGroup := &Group{ID: 10, Name: "commercial", Platform: PlatformOpenAI, RateMultiplier: 0.3}
	trialGroup := &Group{
		ID:             11,
		Name:           "trial-low-rate",
		Platform:       PlatformOpenAI,
		RateMultiplier: 0.001, // Independent ×0.001 low-multiplier trial group
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"known-model"}},
	}

	// 1. Unknown model matching a well-known family prefix ("claude-unknown-999" / "deepseek-unknown-999")
	//    must NOT fall back to BillingService.getFallbackPricing — rejected with HTTP 422 before calling upstream!
	for _, unknownModel := range []string{"claude-unknown-999", "deepseek-unknown-999", "zero-model"} {
		t.Run("rejects_"+unknownModel, func(t *testing.T) {
			raw := []byte(`{"model":"` + unknownModel + `","messages":[{"role":"user","content":"hi"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
			c.Set("api_key", &APIKey{ID: 1, GroupID: &commercialGroup.ID, Group: commercialGroup})

			_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, raw, "", "")
			require.ErrorIs(t, err, ErrFollowClientProtocolPricingUnavailable)
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			require.Contains(t, rec.Body.String(), "model_pricing_unavailable")
			require.Zero(t, upstreamCalls.Load(), "missing/fuzzy/zero pricing must reject BEFORE contacting upstream")
		})
	}

	// 2. Exact identified positive pricing passes on BOTH commercial group and ×0.001 trial group.
	for _, grp := range []*Group{commercialGroup, trialGroup} {
		t.Run("allows_known_model_in_"+grp.Name, func(t *testing.T) {
			raw := []byte(`{"model":"known-model","messages":[{"role":"user","content":"hi"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
			c.Set("api_key", &APIKey{ID: 2, GroupID: &grp.ID, Group: grp})

			res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, raw, "", "")
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Equal(t, http.StatusOK, rec.Code)
		})
	}
	require.EqualValues(t, 2, upstreamCalls.Load())
}

func TestFollowClientProtocol_TransactionIDOverwriteAndSettlementLifecycle(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var receivedTxID string
	var statusToReturn atomic.Int32
	statusToReturn.Store(http.StatusOK)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedTxID = r.Header.Get(BillingTransactionIDHeader)
		if statusToReturn.Load() != http.StatusOK {
			w.WriteHeader(int(statusToReturn.Load()))
			_, _ = w.Write([]byte(`{"error":{"message":"err"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-tx","object":"chat.completion","model":"upstream-alias-name","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`))
	}))
	defer upstream.Close()

	inFlightStore := NewMemoryFollowClientInFlightKVStore()
	pendingStore := NewMemoryFollowClientInFlightKVStore()
	tracker := NewFollowClientSettlementTracker(FollowClientSettlementOptions{
		InFlightStore:                inFlightStore,
		PendingStore:                 pendingStore,
		DisconnectOutputFloorBilling: true,
		AbuseMonitor:                 NewDisconnectAbuseMonitor(10*time.Minute, 2, 10),
	})

	svc := newFollowClientProtocolTestService(t, nil)
	svc.followClientSettlement = tracker
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	// Spoofed X-Billing-Transaction-Id from client must be overwritten before leaving Sub.
	raw := []byte(`{"model":"standard-model","messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	c.Request.Header.Set(BillingTransactionIDHeader, "client-spoofed-tx")
	c.Set("api_key", &APIKey{ID: 77, UserID: 9})

	res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, raw, "", "")
	require.NoError(t, err)
	require.NotEmpty(t, receivedTxID)
	require.NotEqual(t, "client-spoofed-tx", receivedTxID)
	require.Equal(t, receivedTxID, res.RequestID, "normal settlement request_id must match X-Billing-Transaction-Id")

	// Forward returns before the asynchronous ledger write. A restart in this
	// window must still recover the transaction.
	restarted := NewFollowClientSettlementTracker(FollowClientSettlementOptions{
		InFlightStore: inFlightStore, PendingStore: pendingStore,
	})
	n, err := restarted.RecoverOrphanedInFlight(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	_, exists, err := restarted.GetPending(context.Background(), receivedTxID)
	require.NoError(t, err)
	require.True(t, exists)
}

func TestFollowClientProtocol_ReconcilerRestartRecoveryAndTieredDisconnect(t *testing.T) {
	ctx := context.Background()
	inFlightStore := NewMemoryFollowClientInFlightKVStore()
	pendingStore := NewMemoryFollowClientInFlightKVStore()
	tracker := NewFollowClientSettlementTracker(FollowClientSettlementOptions{
		InFlightStore:                inFlightStore,
		PendingStore:                 pendingStore,
		ReconcileMaxAge:              20 * time.Minute,
		DisconnectOutputFloorBilling: true,
		AbuseMonitor:                 NewDisconnectAbuseMonitor(10*time.Minute, 2, 5),
	})

	// Simulate an orphaned in-flight record left behind after process restart.
	orphan := FollowClientInFlightRecord{
		TransactionID:       "tx_orphan_1",
		SourceAPIKeyID:      88,
		UserID:              12,
		GroupID:             3,
		AccountID:           9101,
		UpstreamBaseURL:     "http://receipt.local",
		InboundEndpoint:     "/v1/chat/completions",
		RequestPayloadHash:  "hash_abc",
		Stream:              true,
		ObservedOutputBytes: 400,
		ObservedOutputRunes: 120,
		PricingSnapshot: FollowClientProtocolPricingSnapshot{
			PricingAt:           time.Now().Add(-time.Minute),
			RequestedModel:      "standard-model",
			GroupID:             3,
			BaseMultiplier:      0.3,
			EffectiveMultiplier: 0.3,
			PeakFactor:          1.0,
		},
	}
	require.NoError(t, tracker.BeginInFlight(ctx, orphan))

	// Restart recovery moves orphan from Redis short-TTL in-flight store to independent pending store (no 0-token usage_logs).
	tracker = NewFollowClientSettlementTracker(FollowClientSettlementOptions{
		InFlightStore: inFlightStore, PendingStore: pendingStore,
		ReconcileMaxAge: 20 * time.Minute, DisconnectOutputFloorBilling: true,
		AbuseMonitor: NewDisconnectAbuseMonitor(10*time.Minute, 2, 5),
	})
	recovered, err := tracker.RecoverOrphanedInFlight(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)

	// 1. Receipt returns in_progress -> backoff retry.
	mockReceipt := &UpstreamBillingReceipt{CorrelationID: "tx_orphan_1", Status: "in_progress", Confirmed: false}
	var fetchErr error
	receiptServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer internal-key", r.Header.Get("Authorization"))
		if errors.Is(fetchErr, ErrUpstreamReceiptNotFound) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mockReceipt)
	}))
	defer receiptServer.Close()

	// Update stored pending record to point at our test receipt server.
	pRec, ok, err := tracker.GetPending(ctx, "tx_orphan_1")
	require.NoError(t, err)
	require.True(t, ok)
	pRec.InFlight.UpstreamBaseURL = receiptServer.URL
	rawP, _ := json.Marshal(pRec)
	require.NoError(t, pendingStore.Set(ctx, followClientPendingKeyPrefix+"tx_orphan_1", rawP, time.Hour))

	fetcher := &HTTPUpstreamReceiptFetcher{Client: receiptServer.Client()}
	var settledCount int
	var lastSettledUsage OpenAIUsage
	var lastSettledTx string
	var lastSettledSnapshot FollowClientProtocolPricingSnapshot
	settleOnce := func(_ context.Context, rec FollowClientInFlightRecord, usage OpenAIUsage, _ string) error {
		settledCount++
		lastSettledUsage = usage
		lastSettledTx = rec.TransactionID
		lastSettledSnapshot = rec.PricingSnapshot
		return nil
	}

	outcome, err := tracker.ReconcileOnce(ctx, "tx_orphan_1", "internal-key", fetcher, settleOnce)
	require.NoError(t, err)
	require.Equal(t, ReconcileOutcomeBackoffRetry, outcome)
	require.Zero(t, settledCount)

	// 2. Receipt confirms completed with actual usage -> settles once using pre-call PricingSnapshot and same txID!
	mockReceipt = &UpstreamBillingReceipt{
		CorrelationID: "tx_orphan_1",
		Status:        "completed",
		Confirmed:     true,
		UsageSource:   "actual",
		Usage: &UpstreamBillingReceiptUsage{
			PromptTokens:        214,
			CompletionTokens:    52,
			TotalTokens:         266,
			CachedTokens:        100,
			CacheCreationTokens: 10,
		},
	}
	outcome, err = tracker.ReconcileOnce(ctx, "tx_orphan_1", "internal-key", fetcher, settleOnce)
	require.NoError(t, err)
	require.Equal(t, ReconcileOutcomeSettledActual, outcome)
	require.Equal(t, 1, settledCount)
	require.Equal(t, "tx_orphan_1", lastSettledTx)
	require.Equal(t, 214, lastSettledUsage.InputTokens)
	require.Equal(t, 52, lastSettledUsage.OutputTokens)
	require.Equal(t, 100, lastSettledUsage.CacheReadInputTokens)
	require.InDelta(t, 0.3, lastSettledSnapshot.EffectiveMultiplier, 1e-9)

	// Duplicate reconcile call after deletion is a no-op (no double billing).
	outcome, err = tracker.ReconcileOnce(ctx, "tx_orphan_1", "internal-key", fetcher, settleOnce)
	require.NoError(t, err)
	require.Equal(t, ReconcileOutcomeClosedUnbilled, outcome)
	require.Equal(t, 1, settledCount)

	// 3. Receipt returns 404 (upstream never received request) -> closed unbilled without charging.
	neverSent := orphan
	neverSent.TransactionID = "tx_404"
	neverSent.ObservedOutputBytes, neverSent.ObservedOutputRunes = 0, 0
	neverSent.UpstreamBaseURL = receiptServer.URL
	require.NoError(t, tracker.MoveToPendingReconciliation(ctx, neverSent, "transport_error"))
	fetchErr = ErrUpstreamReceiptNotFound
	outcome, err = tracker.ReconcileOnce(ctx, "tx_404", "internal-key", fetcher, settleOnce)
	require.NoError(t, err)
	require.Equal(t, ReconcileOutcomeClosedUnbilled, outcome)
	require.Equal(t, 1, settledCount)

	delivered := orphan
	delivered.TransactionID = "tx_missing_after_output"
	delivered.UpstreamBaseURL = receiptServer.URL
	require.NoError(t, tracker.MoveToPendingReconciliation(ctx, delivered, "transport_error"))
	outcome, err = tracker.ReconcileOnce(ctx, delivered.TransactionID, "internal-key", fetcher, settleOnce)
	require.ErrorIs(t, err, ErrUpstreamReceiptNotFound)
	require.Equal(t, ReconcileOutcomeBackoffRetry, outcome)
	_, ok, err = tracker.GetPending(ctx, delivered.TransactionID)
	require.NoError(t, err)
	require.True(t, ok)

	// 4. Layer 2: confirmed upstream canceled WITHOUT usage -> no blind input charge; conservative output floor only + risk monitoring; does not pile up manual queue.
	fetchErr = nil
	mockReceipt = &UpstreamBillingReceipt{
		CorrelationID: "tx_abort_1",
		Status:        "canceled",
		Confirmed:     true,
		UsageSource:   "none",
	}
	abort1 := orphan
	abort1.TransactionID = "tx_abort_1"
	abort1.UpstreamBaseURL = receiptServer.URL
	abort1.ObservedOutputBytes = 400
	abort1.ObservedOutputRunes = 100 // floor(100/4) = 25 conservative output tokens
	require.NoError(t, tracker.MoveToPendingReconciliation(ctx, abort1, "client_disconnect_without_usage"))
	outcome, err = tracker.ReconcileOnce(ctx, "tx_abort_1", "internal-key", fetcher, settleOnce)
	require.NoError(t, err)
	require.Equal(t, ReconcileOutcomeSettledOutputFloor, outcome)
	require.Equal(t, 2, settledCount)
	require.Zero(t, lastSettledUsage.InputTokens, "must NEVER blind-bill input tokens when cache hit data is unknown")
	require.Equal(t, 25, lastSettledUsage.OutputTokens)
	_, stillPending, err := tracker.GetPending(ctx, "tx_abort_1")
	require.NoError(t, err)
	require.False(t, stillPending, "confirmed Layer-2 disconnect closes terminally without piling up manual review queue")

	// Second high-output abort on the same source key triggers abuse risk monitor.
	abort2 := abort1
	abort2.TransactionID = "tx_abort_2"
	_, riskTriggered, err := tracker.HandleConfirmedDisconnectWithoutUsage(ctx, abort2, settleOnce)
	require.NoError(t, err)
	require.True(t, riskTriggered, "repeated high-output disconnects on same source key must trigger risk threshold")
}

func TestFollowClientProtocol_CatalogSyncDebounceSellableIntersectionAndBasePricing(t *testing.T) {
	ctx := context.Background()
	var mode atomic.Int32 // 0=valid catalog, 1=empty catalog, 2=500 error

	catalogServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/models", r.URL.Path)
		require.Equal(t, "1", r.URL.Query().Get("include_protocols"))
		require.Equal(t, "Bearer upstream-internal-key", r.Header.Get("Authorization"))
		switch mode.Load() {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
			return
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object":"list",
			"data":[
				{
					"id":"deepseek-v4-chat",
					"supported_protocols":["chat_completions","responses"],
					"pricing":{"input":0.28,"output":0.42,"cache_read":0.028,"cache_write":0,"unit":"per_1m_tokens","currency":"USD"}
				},
				{
					"id":"deepseek-unpriced-new",
					"supported_protocols":["chat_completions"]
				},
				{
					"id":"blocked-other-family",
					"supported_protocols":["chat_completions","responses"]
				}
			]
		}`))
	}))
	defer catalogServer.Close()

	account := newFollowClientProtocolTestAccount(catalogServer.URL, true)
	syncer := NewFollowClientCatalogSync(catalogServer.Client())

	// 1. Initial sync succeeds and captures formal supply snapshot.
	snap, err := syncer.SyncGroupSnapshot(ctx, 20, account)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.Len(t, snap.Models, 3)

	// 2. Empty list response must NOT clear the online snapshot (anti-empty debounce).
	mode.Store(1)
	kept, err := syncer.SyncGroupSnapshot(ctx, 20, account)
	require.Error(t, err)
	require.NotNil(t, kept)
	require.Len(t, kept.Models, 3, "empty list must retain previous valid snapshot")

	// 3. Upstream 500 error also retains previous valid snapshot.
	mode.Store(2)
	kept, err = syncer.SyncGroupSnapshot(ctx, 20, account)
	require.Error(t, err)
	require.NotNil(t, kept)
	require.Len(t, kept.Models, 3)

	// 4. Sellable intersection = formal supply ∩ group allowlist (deepseek-*) ∩ site protocols ∩ deterministic positive pricing.
	pricingSvc := newTestPricingServiceWithModels(map[string]*LiteLLMModelPricing{
		"deepseek-v4-chat": {InputCostPerToken: 0.28 / 1e6, OutputCostPerToken: 0.42 / 1e6},
	})
	billingSvc := NewBillingService(&config.Config{}, pricingSvc)
	svc := newFollowClientProtocolTestService(t, nil)
	svc.billingService = billingSvc
	svc.resolver = NewModelPricingResolver(nil, billingSvc)

	group := &Group{
		ID:             20,
		Name:           "deepseek-series",
		Platform:       PlatformOpenAI,
		RateMultiplier: 0.3,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"deepseek-*"}},
	}
	sellable := syncer.FilterSellableModels(ctx, group, svc)
	require.Len(t, sellable, 1, "only formally supplied + allowlisted + deterministically priced models are sellable")
	require.Equal(t, "deepseek-v4-chat", sellable[0].ID)
	require.Equal(t, []string{"chat_completions", "responses"}, sellable[0].SupportedProtocols)

	// 5. One-way base pricing extraction converts per_1m_tokens USD into per-token reference pricing.
	refPrice, ok := ExtractReferenceBasePricing(sellable[0].Pricing)
	require.True(t, ok)
	require.InDelta(t, 0.28/1e6, refPrice.InputCostPerToken, 1e-12)
	require.InDelta(t, 0.42/1e6, refPrice.OutputCostPerToken, 1e-12)
	require.InDelta(t, 0.028/1e6, refPrice.CacheReadInputTokenCost, 1e-12)
}

func TestFollowClientProtocol_RecordUsageLocksExternalModelAndSkipsResponseModelRepricing(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	userRepo := &openAIRecordUsageUserRepoStub{}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
	pricingSvc := newTestPricingServiceWithModels(map[string]*LiteLLMModelPricing{
		"pricey-standard": {InputCostPerToken: 10.0 / 1e6, OutputCostPerToken: 20.0 / 1e6},
		"cheap-alias":     {InputCostPerToken: 1.0 / 1e6, OutputCostPerToken: 2.0 / 1e6},
	})
	svc.billingService = NewBillingService(&config.Config{}, pricingSvc)
	svc.resolver = NewModelPricingResolver(nil, svc.billingService)

	tokens := UsageTokens{InputTokens: 20, OutputTokens: 10}
	rate := 1.0
	if svc.cfg != nil && svc.cfg.Default.RateMultiplier > 0 {
		rate = svc.cfg.Default.RateMultiplier
	}
	expectedCost, err := svc.billingService.CalculateCost("pricey-standard", tokens, rate)
	require.NoError(t, err)

	// Populate BOTH ctxkey.RequestID and ctxkey.ClientRequestID to verify tx_ forced dedup key wins over both.
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "local-req-123")
	ctx = context.WithValue(ctx, ctxkey.ClientRequestID, "client-req-456")

	err = svc.RecordUsage(ctx, &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID:             "tx_abcdef0123456789abcdef0123456789",
			Model:                 "pricey-standard",
			UpstreamModel:         "vendor-internal-alias",
			UpstreamResponseModel: "cheap-alias",
			Usage:                 OpenAIUsage{InputTokens: 20, OutputTokens: 10},
			Duration:              time.Second,
		},
		APIKey: &APIKey{ID: 10},
		User:   &User{ID: 20},
		Account: &Account{
			ID:       30,
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Extra: map[string]any{
				OpenAIFollowClientProtocolExtraKey: true,
			},
		},
		ChannelUsageFields: ChannelUsageFields{
			ChannelID:          9,
			OriginalModel:      "pricey-standard",
			ChannelMappedModel: "vendor-internal-alias",
			BillingModelSource: BillingModelSourceResponse,
		},
	})

	require.NoError(t, err)
	require.NotNil(t, usageRepo.lastLog)
	// Billing stays strictly locked on client-requested external model ("pricey-standard");
	// response_model secondary repricing is skipped and tx_ dedup ID wins over ctx RequestID/ClientRequestID.
	require.InDelta(t, expectedCost.ActualCost, usageRepo.lastLog.ActualCost, 1e-12)
	require.InDelta(t, expectedCost.ActualCost, userRepo.lastAmount, 1e-12)
	require.Equal(t, "pricey-standard", usageRepo.lastLog.Model)
	require.Equal(t, "tx_abcdef0123456789abcdef0123456789", usageRepo.lastLog.RequestID)
}

func TestFollowClientProtocol_FrozenPricingSnapshotImmuneToMidFlightPriceAndGroupChange(t *testing.T) {
	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	userRepo := &openAIRecordUsageUserRepoStub{}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)

	pricingSvc := newTestPricingServiceWithModels(map[string]*LiteLLMModelPricing{
		"stable-model": {InputCostPerToken: 2.0 / 1e6, OutputCostPerToken: 4.0 / 1e6},
	})
	svc.billingService = NewBillingService(&config.Config{}, pricingSvc)
	svc.resolver = NewModelPricingResolver(nil, svc.billingService)

	group := &Group{ID: 77, Name: "commercial", Platform: PlatformOpenAI, RateMultiplier: 0.5}
	apiKey := &APIKey{ID: 11, UserID: 21, GroupID: &group.ID, Group: group}

	// Capture deterministic verdict + frozen snapshot before upstream call.
	pricingAt := time.Now()
	verdict := svc.CheckFollowClientProtocolDeterministicPricingAt(context.Background(), "stable-model", apiKey, pricingAt, false)
	require.True(t, verdict.Allowed)
	snapshot := verdict.Snapshot

	// Mutate BOTH catalog pricing (10x increase) AND group multiplier (4x increase) mid-flight!
	pricingSvc.pricingData["stable-model"] = &LiteLLMModelPricing{
		InputCostPerToken:  20.0 / 1e6,
		OutputCostPerToken: 40.0 / 1e6,
	}
	group.RateMultiplier = 2.0

	err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{
			RequestID:       "tx_frozen00000000000000000000000001",
			Model:           "stable-model",
			Usage:           OpenAIUsage{InputTokens: 1000, OutputTokens: 500},
			Duration:        time.Second,
			PricingSnapshot: &snapshot,
		},
		APIKey: apiKey,
		User:   &User{ID: 21},
		Account: &Account{
			ID:       31,
			Platform: PlatformOpenAI,
			Type:     AccountTypeAPIKey,
			Extra:    map[string]any{OpenAIFollowClientProtocolExtraKey: true},
		},
		ChannelUsageFields: ChannelUsageFields{OriginalModel: "stable-model"},
	})
	require.NoError(t, err)
	require.NotNil(t, usageRepo.lastLog)
	// Expected = (1000 * 2/1e6 + 500 * 4/1e6) * 0.5 = 0.004 * 0.5 = 0.002 (frozen pre-dispatch rule!)
	require.InDelta(t, 0.002, usageRepo.lastLog.ActualCost, 1e-12)
	require.InDelta(t, 0.5, usageRepo.lastLog.RateMultiplier, 1e-12)
}

func TestFollowClientProtocol_FailClosedNilPricingZeroMultiplierImageOnlyAndResponsesGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	// 1. Nil billingService + nil resolver MUST fail closed (422), never fail open.
	nilPricingSvc := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: &plainHTTPUpstream{client: upstream.Client()},
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	raw := []byte(`{"model":"any-model","input":"hi"}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(raw))
	_, err := nilPricingSvc.Forward(c.Request.Context(), c, account, raw)
	require.ErrorIs(t, err, ErrFollowClientProtocolPricingUnavailable)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// 2. Zero-multiplier group & image-only catalog entry on text route MUST be rejected (422).
	svc := newFollowClientProtocolTestService(t, nil)
	svc.billingService.pricingService.pricingData["image-only-model"] = &LiteLLMModelPricing{
		OutputCostPerImage: 0.04,
		TokenPricingAbsent: true,
	}
	zeroGroup := &Group{ID: 99, Platform: PlatformOpenAI, RateMultiplier: 0}
	vZero := svc.CheckFollowClientProtocolDeterministicPricingAt(context.Background(), "test-model", &APIKey{GroupID: &zeroGroup.ID, Group: zeroGroup}, time.Now(), false)
	require.False(t, vZero.Allowed)
	require.Equal(t, "non_positive_group_multiplier", vZero.Reason)

	normalGroup := &Group{ID: 100, Platform: PlatformOpenAI, RateMultiplier: 0.3}
	vImgOnText := svc.CheckFollowClientProtocolDeterministicPricingAt(context.Background(), "image-only-model", &APIKey{GroupID: &normalGroup.ID, Group: normalGroup}, time.Now(), false)
	require.False(t, vImgOnText.Allowed)
	require.Zero(t, upstreamCalls.Load())
}

type failingAfterFirstWriteResponseWriter struct {
	gin.ResponseWriter
	writes int
}

func (w *failingAfterFirstWriteResponseWriter) WriteString(s string) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, errors.New("broken pipe")
	}
	return w.ResponseWriter.WriteString(s)
}

func TestFollowClientProtocol_WriteErrorCancelsUpstreamDefersBillingAndAbuseBlocksKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstreamCanceled := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("test server does not support flushing")
			return
		}
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-d1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"delivered\"}}]}\n"))
		flusher.Flush()
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-d1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"undelivered-huge-chunk\"}}]}\n"))
		flusher.Flush()
		select {
		case <-r.Context().Done():
			upstreamCanceled <- struct{}{}
		case <-time.After(2 * time.Second):
		}
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	tracker := NewFollowClientSettlementTracker(FollowClientSettlementOptions{
		AbuseMonitor: NewDisconnectAbuseMonitor(10*time.Minute, 2, 1),
	})
	svc.SetFollowClientSettlementTracker(tracker)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Writer = &failingAfterFirstWriteResponseWriter{ResponseWriter: c.Writer}
	raw := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	c.Set("api_key", &APIKey{ID: 707, UserID: 808})

	res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, raw, "", "")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, res.ClientDisconnect)
	require.True(t, res.DeferBillingToReconciler, "disconnect without usage must defer billing to reconciler and NOT write 0-token usage_logs")

	select {
	case <-upstreamCanceled:
	case <-time.After(time.Second):
		t.Fatal("expected write error to cancel upstream immediately")
	}

	pending, ok, err := tracker.GetPending(context.Background(), res.RequestID)
	require.NoError(t, err)
	require.True(t, ok)
	// Only the first delivered chunk ("delivered", 9 bytes) should be counted, NOT "undelivered-huge-chunk".
	require.EqualValues(t, len("delivered"), pending.InFlight.ObservedOutputBytes)

	// Trigger abuse monitor threshold (2 disconnects) -> subsequent call from source key 707 is blocked with 429 before upstream!
	tracker.abuseMonitor.RecordAndCheck(707, 10, time.Now())
	tracker.abuseMonitor.RecordAndCheck(707, 10, time.Now())

	recBlocked := httptest.NewRecorder()
	cBlocked, _ := gin.CreateTestContext(recBlocked)
	cBlocked.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	cBlocked.Set("api_key", &APIKey{ID: 707, UserID: 808})
	_, blockedErr := svc.ForwardAsChatCompletions(cBlocked.Request.Context(), cBlocked, account, raw, "", "")
	require.Error(t, blockedErr)
	require.Equal(t, http.StatusTooManyRequests, recBlocked.Code)
}

func TestFollowClientProtocol_UnifiedCatalogDrivesModelPlazaAndFusionModels(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"deepseek-v4","supported_protocols":["chat_completions","responses"]},
			{"id":"unpriced-model","supported_protocols":["chat_completions"]}
		]}`))
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	svc.billingService.pricingService.pricingData["deepseek-v4"] = &LiteLLMModelPricing{
		InputCostPerToken:  0.28 / 1e6,
		OutputCostPerToken: 0.42 / 1e6,
	}
	syncer := NewFollowClientCatalogSync(upstream.Client())
	svc.SetFollowClientCatalogSync(syncer)

	group := &Group{
		ID:             55,
		Name:           "deepseek-series",
		Platform:       PlatformOpenAI,
		Status:         StatusActive,
		RateMultiplier: 0.3,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"deepseek-*"}},
	}
	acct := newFollowClientProtocolTestAccount(upstream.URL, true)
	_, err := syncer.SyncGroupSnapshot(ctx, group.ID, acct)
	require.NoError(t, err)

	// 1. Fusion Key catalog uses the synced sellable intersection.
	chSvc := &ChannelService{}
	chSvc.SetFollowClientCatalogProvider(svc)
	fusionModels, err := chSvc.FusionModels(ctx, group)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"deepseek-v4": PlatformOpenAI}, fusionModels)
}
