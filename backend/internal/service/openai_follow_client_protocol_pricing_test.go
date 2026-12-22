package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func followClientPriceSnapshot(t *testing.T, svc *OpenAIGatewayService, group *Group, model string, at time.Time) FollowClientProtocolPricingSnapshot {
	t.Helper()
	key := &APIKey{GroupID: &group.ID, Group: group}
	v := svc.CheckFollowClientProtocolDeterministicPricingAt(context.Background(), model, key, at, false)
	require.True(t, v.Allowed, v.Reason)
	return v.Snapshot
}

func assertFollowClientPrice(t *testing.T, svc *OpenAIGatewayService, snapshot FollowClientProtocolPricingSnapshot, input int, want float64) {
	t.Helper()
	raw, err := json.Marshal(FollowClientInFlightRecord{PricingSnapshot: snapshot})
	require.NoError(t, err)
	var recovered FollowClientInFlightRecord
	require.NoError(t, json.Unmarshal(raw, &recovered))
	for _, card := range []FollowClientProtocolPricingSnapshot{snapshot, recovered.PricingSnapshot} {
		cost, err := svc.CalculateFollowClientSnapshotCost(context.Background(), card, UsageTokens{InputTokens: input}, "", "", nil, false)
		require.NoError(t, err)
		require.InDelta(t, want, cost.ActualCost, 1e-12)
	}
}

func TestFollowClientProtocol_PricingGroupRules(t *testing.T) {
	svc := newFollowClientProtocolTestService(t, nil)
	at := time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC)
	low, high, zero, limit := 1e-6, 4e-6, 0.0, 500
	base := ChannelModelPricing{Models: []string{"test-model"}, BillingMode: BillingModeToken,
		InputPrice: &low, OutputPrice: &low, CacheReadPrice: &zero, GroupRule: &GroupPriceRule{Kind: "usage"}}
	group := &Group{ID: 1, Platform: PlatformOpenAI, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{base}}
	check := func(t *testing.T, now time.Time, expected float64) {
		t.Helper()
		snapshot := followClientPriceSnapshot(t, svc, group, "test-model", now)
		assertFollowClientPrice(t, svc, snapshot, 1000, expected)
	}
	t.Run("no_period", func(t *testing.T) { check(t, at, .001) })
	base.GroupRule.Timezone = "UTC"
	base.GroupRule.Periods = []GroupPricePeriod{{Start: "08:00", End: "09:00", Prices: PricingInterval{
		InputPrice: &high, OutputPrice: &high, CacheReadPrice: &zero,
	}}}
	t.Run("active_period", func(t *testing.T) { check(t, at, .004) })
	t.Run("outside_period", func(t *testing.T) { check(t, at.Add(time.Hour), .001) })
	t.Run("fixed", func(t *testing.T) {
		price := .25
		group.ModelPricing[0] = ChannelModelPricing{Models: base.Models, BillingMode: BillingModePerRequest,
			PerRequestPrice: &price, GroupRule: &GroupPriceRule{Kind: "fixed"}}
		check(t, at, .25)
	})
	t.Run("context", func(t *testing.T) {
		card := base
		card.GroupRule = &GroupPriceRule{Kind: "context"}
		card.Intervals = []PricingInterval{
			{MaxTokens: &limit, InputPrice: &low, OutputPrice: &low, CacheReadPrice: &zero},
			{MinTokens: limit, InputPrice: new(high), OutputPrice: &high, CacheReadPrice: &zero},
		}
		group.ModelPricing[0] = card
		snap := followClientPriceSnapshot(t, svc, group, "test-model", at)
		*group.ModelPricing[0].Intervals[1].InputPrice = low
		assertFollowClientPrice(t, svc, snap, 500, .0005)
		assertFollowClientPrice(t, svc, snap, 1000, .004)
	})
	t.Run("official", func(t *testing.T) {
		group.ModelPricing[0] = ChannelModelPricing{Models: base.Models, BillingMode: BillingModeToken,
			InputPrice: &low, OutputPrice: &low, GroupRule: &GroupPriceRule{Kind: "official"}}
		entry := svc.billingService.pricingService.pricingData["test-model"]
		entry.vendorReference = &VendorPriceReference{Input: &high, Output: &high}
		entry.LongContextInputTokenThreshold = 1000
		entry.LongContextInputCostMultiplier = 2
		snap := followClientPriceSnapshot(t, svc, group, "test-model", at)
		entry.vendorReference = nil
		entry.LongContextInputCostMultiplier = 1
		assertFollowClientPrice(t, svc, snap, 1000, .004)
		assertFollowClientPrice(t, svc, snap, 2000, .016)
		check(t, at, .001)
	})
}

func TestFollowClientProtocol_PricingVersionMustMatch(t *testing.T) {
	svc := newFollowClientProtocolTestService(t, nil)
	group := &Group{ID: 1, Platform: PlatformOpenAI, RateMultiplier: 1}
	key := &APIKey{GroupID: &group.ID, Group: group}
	for _, model := range []string{"test-model-20260101", "test-model-v1:0", "other/test-model"} {
		v := svc.CheckFollowClientProtocolDeterministicPricing(context.Background(), model, key)
		require.False(t, v.Allowed, model)
	}
}

func TestFollowClientProtocol_PricingCatalogScope(t *testing.T) {
	svc := newFollowClientProtocolTestService(t, nil)
	group := &Group{ID: 1, Platform: PlatformOpenAI, RateMultiplier: .5,
		ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"deepseek-*", "test-model"}}}
	key := &APIKey{GroupID: &group.ID, Group: group}
	const name = "deepseek-new"
	input := 6.0
	ref := &UpstreamDeliverablePricing{Input: &input, Output: 8, Unit: "per_1m_tokens", Currency: "USD"}
	publish := func() {
		snap := newGroupCatalog(group.ID)
		snap.addAccount(1, &accountCatalog{models: []UpstreamDeliverableModel{
			{ID: name, SupportedProtocols: []string{"responses"}, Pricing: ref},
			{ID: "test-model", SupportedProtocols: []string{"responses"}, Pricing: ref},
			{ID: "excluded", SupportedProtocols: []string{"responses"}, Pricing: ref},
		}})
		svc.followClientCatalog.snapshots[group.ID] = snap
	}
	publish()
	at := time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC)
	frozen := followClientPriceSnapshot(t, svc, group, name, at)
	require.Equal(t, DeterministicPricingSourceReference, frozen.Source)
	require.False(t, svc.CheckFollowClientProtocolDeterministicPricing(context.Background(), "excluded", key).Allowed)
	other := &Group{ID: 2, Platform: PlatformOpenAI, RateMultiplier: .5}
	require.False(t, svc.CheckFollowClientProtocolDeterministicPricing(context.Background(), name, &APIKey{Group: other, GroupID: &other.ID}).Allowed)
	assertFollowClientPrice(t, svc, followClientPriceSnapshot(t, svc, group, "test-model", at), 1000, .003)
	override := 2e-6
	group.ModelPricing = []ChannelModelPricing{{Models: []string{name}, InputPrice: &override, OutputPrice: &override}}
	groupSnap := followClientPriceSnapshot(t, svc, group, name, at)
	override = 0
	require.False(t, svc.CheckFollowClientProtocolDeterministicPricing(context.Background(), name, key).Allowed)
	assertFollowClientPrice(t, svc, groupSnap, 1000, .001)
	group.ModelPricing = nil
	ref = &UpstreamDeliverablePricing{Input: &input, Output: 8, Unit: "unknown", Currency: "USD"}
	publish()
	require.False(t, svc.CheckFollowClientProtocolDeterministicPricing(context.Background(), name, key).Allowed)
	assertFollowClientPrice(t, svc, frozen, 1000, .003)
	assertFollowClientPrice(t, svc, followClientPriceSnapshot(t, svc, group, "test-model", at), 1000, .0005)
}

func TestFollowClientProtocol_PricingCatalogLadder(t *testing.T) {
	svc := newFollowClientProtocolTestService(t, nil)
	group := &Group{ID: 1, Platform: PlatformOpenAI, RateMultiplier: .5, LongContextPricingEnabled: true}
	price := svc.billingService.pricingService.pricingData["test-model"]
	price.LongContextInputTokenThreshold = 500
	price.LongContextInputCostMultiplier = 3
	snapshot := followClientPriceSnapshot(t, svc, group, "test-model", time.Now())
	price.LongContextInputCostMultiplier = 1
	group.LongContextPricingEnabled = false
	assertFollowClientPrice(t, svc, snapshot, 500, .00025)
	assertFollowClientPrice(t, svc, snapshot, 1000, .0015)
}

func TestFollowClientProtocol_PricingChannelSchedule(t *testing.T) {
	svc := newFollowClientProtocolTestService(t, nil)
	base := 1e-6
	group := &Group{ID: 100, Platform: PlatformOpenAI, RateMultiplier: .5}
	channel := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{group.ID}, ModelPricing: []ChannelModelPricing{{
		Platform: group.Platform, Models: []string{"test-model"}, BillingMode: BillingModeToken,
		InputPrice: &base, OutputPrice: &base, TimePricing: &ChannelTimePricing{
			Timezone: "UTC", Periods: []ChannelTimePricingPeriod{{StartTime: "08:00", EndTime: "09:00", Multiplier: 4}},
		},
	}}}
	svc.resolver.channelService = &ChannelService{}
	svc.resolver.channelService.cache.Store(populateChannelCache([]Channel{channel}, map[int64]string{group.ID: group.Platform}))
	snap := followClientPriceSnapshot(t, svc, group, "test-model", time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC))
	group.RateMultiplier = 2
	assertFollowClientPrice(t, svc, snap, 1000, .002)
}
