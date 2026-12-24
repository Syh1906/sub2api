package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type followCatalogAccounts struct {
	AccountRepository
	list []Account
}

func (r *followCatalogAccounts) ListSchedulableByPlatform(context.Context, string) ([]Account, error) {
	return r.list, nil
}

type followCatalogGroups struct {
	GroupRepository
	group Group
}

func (r *followCatalogGroups) ListActive(context.Context) ([]Group, error) {
	return []Group{r.group}, nil
}

type followCatalogChannels struct{ ChannelRepository }

func (r followCatalogChannels) ListAll(context.Context) ([]Channel, error) { return nil, nil }

type followFusionCatalog struct{ *ChannelService }

func (c followFusionCatalog) CompositeClientModels(context.Context, *Group) ([]ClientModel, error) {
	panic("unexpected composite directory")
}

func TestFollowClientCatalogRefreshAndDispatch(t *testing.T) {
	ctx := context.Background()
	var offline atomic.Bool
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"test-model","supported_protocols":["chat_completions"]},{"id":"standard-model","supported_protocols":["responses"]}]}`)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"standard-model","supported_protocols":["responses"]}]}`)
	}))
	defer second.Close()
	g := &Group{ID: 20, Platform: PlatformOpenAI, RateMultiplier: 1}
	a, b := newFollowClientProtocolTestAccount(first.URL, true), newFollowClientProtocolTestAccount(second.URL, true)
	a.ID, b.ID = 10, 11
	a.Schedulable, b.Schedulable = true, true
	a.GroupIDs = []int64{20, 21}
	b.GroupIDs = []int64{20}
	a.Extra["openai_passthrough_model_filter"] = true
	a.Credentials["model_mapping"] = map[string]any{"test-model": "test-model"}
	svc := newFollowClientProtocolTestService(t, nil)
	repo := &followCatalogAccounts{list: []Account{*a, *b}}
	svc.accountRepo = repo
	svc.syncFollowClientCatalogOnce(ctx)
	items, ok := svc.FollowClientCatalogSellableModels(ctx, g)
	require.True(t, ok)
	require.Len(t, items, 2)
	require.Len(t, svc.followClientCatalog.GetGroupSnapshot(21).Models, 1)
	items[0].SupportedProtocols[0] = "mutated"
	channels := &ChannelService{}
	channels.SetFollowClientCatalogProvider(svc)
	keys := &APIKeyService{fusionCatalog: followFusionCatalog{channels}}
	directories, err := keys.fusionDirectories(ctx, []*APIKey{{Group: g}})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"test-model": {"chat_completions"}, "standard-model": {"responses"}}, directories[g.ID])

	// The transport capability can be Chat for a Responses request.
	// Both scheduler implementations must use the input protocol.
	scheduler := &defaultOpenAIAccountScheduler{service: svc}
	for _, tt := range []struct {
		account         *Account
		model, protocol string
		want            bool
	}{
		{a, "test-model", "chat_completions", true},
		{a, "test-model", "responses", false},
		{b, "test-model", "chat_completions", false},
		{b, "standard-model", "responses", true},
	} {
		callCtx := svc.withFollowClientSupply(WithFollowClientRequest(ctx, tt.model, tt.protocol, &APIKey{Group: g, GroupID: &g.ID}), &g.ID)
		req := OpenAIAccountScheduleRequest{GroupID: &g.ID, Platform: g.Platform, RequestedModel: tt.model, RequiredCapability: OpenAIEndpointCapabilityChatCompletions}
		accepted, reason := scheduler.isAccountRequestCompatibleReason(callCtx, tt.account, req)
		require.Equal(t, tt.want, accepted, reason)
		legacyReason := openAICompatibleAccountEligibilityFailureReasonBeforeProfit(callCtx, tt.account, g.Platform, tt.model, false, req.RequiredCapability)
		require.Equal(t, tt.want, legacyReason == "", legacyReason)
	}

	g.CodexModelsManifestConfig = GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{b.ID}}
	pinned, ok := svc.FollowClientCatalogSellableModels(ctx, g)
	require.True(t, ok)
	require.Len(t, pinned, 1)
	require.Equal(t, "standard-model", pinned[0].ID)
	g.CodexModelsManifestConfig.Enabled = false
	offline.Store(true)
	a.UpdatedAt = time.Now()
	direct := newFollowClientProtocolTestAccount("", false)
	direct.ID, direct.GroupIDs = 12, []int64{20}
	direct.Credentials["model_mapping"] = map[string]any{"ordinary": "ordinary"}
	repo.list = []Account{*a, *direct}
	svc.syncFollowClientCatalogOnce(ctx)
	items, ok = svc.FollowClientCatalogSellableModels(ctx, g)
	require.True(t, ok)
	require.Len(t, items, 2)
	require.Equal(t, "test-model", items[0].ID)
	require.Equal(t, "ordinary", items[1].ID)
	repo.list = []Account{*direct}
	svc.syncFollowClientCatalogOnce(ctx)
	_, ok = svc.FollowClientCatalogSellableModels(ctx, g)
	require.False(t, ok, "removing the last aggregate binding must restore direct discovery")
	repo.list = []Account{*a}
	svc.syncFollowClientCatalogOnce(ctx)
	items, ok = svc.FollowClientCatalogSellableModels(ctx, g)
	require.True(t, ok)
	require.Empty(t, items, "a failed first refresh must not serve defaults or an old binding")
	a.Extra[OpenAIFollowClientProtocolExtraKey] = false
	svc.syncFollowClientCatalogOnce(ctx)
	_, ok = svc.FollowClientCatalogSellableModels(ctx, g)
	require.False(t, ok)
}

func TestFollowClientCatalogReferencePricingAndPlaza(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"new-model","supported_protocols":["chat_completions"],"pricing":{"unit":"per_1m_tokens","currency":"USD","input":2,"output":4,"cache_read":0.5}}]}`)
	}))
	defer upstream.Close()
	svc := newFollowClientProtocolTestService(t, nil)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)
	group := Group{ID: 55, Platform: PlatformOpenAI, RateMultiplier: 0.3, Status: StatusActive}
	snap, err := svc.followClientCatalog.SyncGroupSnapshot(ctx, group.ID, account)
	require.NoError(t, err)
	*snap.Models[0].Pricing.Input = 80
	require.Nil(t, svc.followClientCatalog.ReferenceBasePricing(56, "new-model"))
	require.Nil(t, svc.followClientCatalog.ReferenceBasePricing(55, "new-model-20260101"))
	p := svc.followClientCatalog.ReferenceBasePricing(55, "new-model")
	require.NotNil(t, p)
	require.InDelta(t, 2e-6, p.InputCostPerToken, 1e-12)
	require.InDelta(t, 0.5e-6, p.CacheReadInputTokenCost, 1e-12)
	p.InputCostPerToken = 99
	groups := &followCatalogGroups{group: group}
	plaza := NewModelPlazaService(followCatalogChannels{}, groups, nil, nil, svc.billingService.pricingService, svc.billingService, svc.resolver)
	plaza.SetFollowClientCatalogProvider(svc)
	for _, want := range []float64{2e-6, 9e-6} {
		if want == 9e-6 {
			groups.group.ModelPricing = []ChannelModelPricing{{Models: []string{"new-model"}, BillingMode: BillingModeToken, InputPrice: new(want), OutputPrice: new(10e-6)}}
		}
		rows, err := plaza.ListGroups(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Len(t, rows[0].Models, 1)
		m := rows[0].Models[0]
		require.Equal(t, []string{"chat_completions"}, m.SupportedProtocols)
		require.NotNil(t, m.Pricing)
		require.NotNil(t, m.OfficialPricing)
		require.InDelta(t, 2e-6, *m.OfficialPricing.InputPrice, 1e-12)
		require.InDelta(t, want, *m.Pricing.InputPrice, 1e-12)
	}
	require.Nil(t, svc.billingService.pricingService.GetIdentifiedModelPricing("new-model"))
	for _, bad := range []UpstreamDeliverablePricing{
		{Input: new(2.0), Output: 4, Unit: "per_1m_tokens", Currency: "CNY"},
		{Input: new(2.0), Output: 4, Unit: "per_1k_tokens", Currency: "USD"},
		{Input: new(2.0), Unit: "per_1m_tokens", Currency: "USD"},
		{Input: new(2.0), Output: 4},
	} {
		_, ok := ExtractReferenceBasePricing(&bad)
		require.False(t, ok)
	}
}

func TestFollowClientCatalogSchedulerSelectsSameModelByProtocol(t *testing.T) {
	ctx := context.Background()
	groupID := int64(99)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto := "chat_completions"
		if r.URL.Path == "/b/v1/models" {
			proto = "responses"
		}
		fmt.Fprintf(w, `{"data":[{"id":"test-model","supported_protocols":[%q]}]}`, proto)
	}))
	defer upstream.Close()
	a, b := newFollowClientProtocolTestAccount(upstream.URL+"/a", true), newFollowClientProtocolTestAccount(upstream.URL+"/b", true)
	a.ID, b.ID = 101, 102
	for _, acct := range []*Account{a, b} {
		acct.GroupIDs = []int64{groupID}
		acct.Schedulable = true
		acct.Concurrency = 1
		acct.Extra["openai_passthrough_model_filter"] = true
		acct.Credentials["model_mapping"] = map[string]any{"test-model": "test-model"}
	}
	repo := schedulerTestOpenAIAccountRepo{accounts: []Account{*a, *b}}
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	for _, advanced := range []string{"false", "true"} {
		resetOpenAIAdvancedSchedulerSettingCacheForTest()
		svc := newFollowClientProtocolTestService(t, newOpenAIAdvancedSchedulerRateLimitService(advanced))
		svc.accountRepo = repo
		svc.cache = &schedulerTestGatewayCache{}
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{})
		svc.syncFollowClientCatalogOnce(ctx)
		rows, ok := svc.FollowClientCatalogSellableModels(ctx, &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1})
		require.True(t, ok)
		require.Len(t, rows, 1)
		require.ElementsMatch(t, []string{"responses", "chat_completions"}, rows[0].SupportedProtocols)
		for _, tc := range []struct {
			proto    string
			expected int64
		}{{"chat_completions", 101}, {"responses", 102}} {
			req := WithFollowClientRequest(ctx, "test-model", tc.proto, &APIKey{Group: &Group{ID: groupID, Platform: PlatformOpenAI, RateMultiplier: 1}, GroupID: &groupID})
			selection, _, err := svc.SelectAccountWithSchedulerForCapability(req, &groupID, "", "sticky", "legacy-channel-alias", nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, false)
			require.NoError(t, err)
			require.NotNil(t, selection)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			require.Equal(t, tc.expected, selection.Account.ID, advanced)
		}
	}
}

func TestFollowClientCatalogColdStartDoesNotAdvertiseDefaultModels(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	respond := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-respond:
			fmt.Fprint(w, `{"data":[{"id":"test-model","supported_protocols":["chat_completions"]}]}`)
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	svc := newFollowClientProtocolTestService(t, nil)
	group := &Group{ID: 66, Platform: PlatformOpenAI, RateMultiplier: 1}
	acct := newFollowClientProtocolTestAccount(upstream.URL, true)
	acct.GroupIDs = []int64{group.ID, 67}
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.followClientCatalog.refresh(run, []Account{*acct})
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("catalog fetch did not start")
	}
	for _, id := range acct.GroupIDs {
		group.ID = id
		models, ok := svc.FollowClientCatalogSellableModels(ctx, group)
		require.True(t, ok)
		require.Empty(t, models)
	}
	close(respond)
	<-done
	models, ok := svc.FollowClientCatalogSellableModels(ctx, group)
	require.True(t, ok)
	require.Len(t, models, 1)
	svc.followClientCatalog.prepareGroups([]Account{*acct})
	retained, ok := svc.FollowClientCatalogSellableModels(ctx, group)
	require.True(t, ok)
	require.Equal(t, models, retained)
}

func TestFollowClientCatalogDirectAndAggregateShareModel(t *testing.T) {
	ctx := context.Background()
	group := &Group{ID: 70, Platform: PlatformOpenAI, RateMultiplier: 1}
	key := &APIKey{GroupID: &group.ID, Group: group}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[
            {"id":"shared","supported_protocols":["chat_completions"],"pricing":{"unit":"per_1m_tokens","currency":"USD","input":7,"output":9}},
            {"id":"direct-only","supported_protocols":["chat_completions"]}
        ]}`)
	}))
	defer upstream.Close()
	aggregate := newFollowClientProtocolTestAccount(upstream.URL, true)
	direct := newFollowClientProtocolTestAccount("", false)
	aggregate.ID, direct.ID = 31, 32
	direct.Priority = 10
	direct.Credentials["model_mapping"] = map[string]any{"shared": "shared", "direct-only": "direct-only"}
	for _, acct := range []*Account{aggregate, direct} {
		acct.Schedulable = true
		acct.Concurrency = 1
		acct.GroupIDs = []int64{group.ID}
	}
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	for _, advanced := range []string{"false", "true"} {
		resetOpenAIAdvancedSchedulerSettingCacheForTest()
		svc := newFollowClientProtocolTestService(t, newOpenAIAdvancedSchedulerRateLimitService(advanced))
		svc.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*aggregate, *direct}}
		svc.cache = &schedulerTestGatewayCache{}
		svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{})
		svc.syncFollowClientCatalogOnce(ctx)
		channels := &ChannelService{}
		channels.SetFollowClientCatalogProvider(svc)
		protocols, ok := channels.FusionModelProtocols(ctx, group)
		require.True(t, ok)
		for _, id := range []string{"shared", "direct-only"} {
			require.ElementsMatch(t, []string{"chat_completions", "responses"}, protocols[id])
		}
		visible, ok := svc.FollowClientCatalogSellableModels(ctx, group)
		require.True(t, ok)
		require.Len(t, visible, 2)
		for _, m := range visible {
			require.Nil(t, m.Pricing, "a single directory row cannot quote the aggregate rate for direct traffic")
			require.False(t, m.useReferencePrice)
		}
		require.True(t, svc.CheckFollowClientProtocolDeterministicPricing(ctx, "shared", key).Allowed)
		require.False(t, svc.CheckFollowClientProtocolDeterministicPricing(ctx, "direct-only", key).Allowed)
		for _, tt := range []struct {
			model, protocol string
			want            int64
		}{
			{"shared", "responses", direct.ID},
			{"direct-only", "chat_completions", direct.ID},
		} {
			req := WithFollowClientRequest(ctx, tt.model, tt.protocol, key)
			sel, _, err := svc.SelectAccountWithSchedulerForCapability(req, &group.ID, "", "", tt.model, nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, false)
			require.NoError(t, err)
			require.NotNil(t, sel)
			if sel.ReleaseFunc != nil {
				sel.ReleaseFunc()
			}
			require.Equal(t, tt.want, sel.Account.ID, advanced)
		}
		// Without a direct alternative the standard pricing rejection must
		// still be returned, rather than a scheduler availability error.
		svc.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*aggregate}}
		svc.syncFollowClientCatalogOnce(ctx)
		req := WithFollowClientRequest(ctx, "direct-only", "chat_completions", key)
		sel, _, err := svc.SelectAccountWithSchedulerForCapability(req, &group.ID, "", "", "direct-only", nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, false)
		require.NoError(t, err)
		require.NotNil(t, sel)
		if sel.ReleaseFunc != nil {
			sel.ReleaseFunc()
		}
		require.Equal(t, aggregate.ID, sel.Account.ID)
		raw := []byte(`{"model":"direct-only","messages":[{"role":"user","content":"hello"}]}`)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequestWithContext(req, http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
		c.Set("api_key", key)
		_, err = svc.ForwardAsChatCompletions(req, c, sel.Account, raw, "", "")
		require.ErrorIs(t, err, ErrFollowClientProtocolPricingUnavailable)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code)

	}
}
