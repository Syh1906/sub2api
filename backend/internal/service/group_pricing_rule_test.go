//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestListPlazaGroupsOfficialAtRequestTime(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	channels := []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{10, 20},
		ModelMapping: map[string]map[string]string{PlatformOpenAI: {model: model}}}}
	q := (*PricingService)(nil).OfficialQuote(model)
	groups := []Group{
		{ID: 10, Platform: PlatformOpenAI, RateMultiplier: .3},
		{ID: 20, Platform: PlatformOpenAI, RateMultiplier: .3, ModelPricing: []ChannelModelPricing{q.Base.card(PlatformOpenAI, model)}},
	}
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformOpenAI, 20: PlatformOpenAI}, newStubPricingServiceFromJSON(t, `{"deepseek-v4.1-flash":{"input_cost_per_token":0.00000015,"output_cost_per_token":0.0000006,"cache_read_input_token_cost":0.000000003}}`))
	for _, hour := range []int{0, 1, 3, 4, 5, 6, 9, 10} {
		at := time.Date(2026, 12, 21, hour, 0, 0, 0, time.UTC)
		offers, err := svc.listGroupsAt(context.Background(), at)
		require.NoError(t, err)
		require.Len(t, offers, 2)
		expected := .15
		if hour == 1 || hour == 3 || hour == 6 || hour == 9 {
			expected = .3
		}
		for _, offer := range offers {
			require.Len(t, offer.Models, 1)
			m := offer.Models[0]
			require.NotNil(t, m.Pricing)
			require.NotNil(t, m.OfficialPricing)
			require.NotNil(t, m.VendorReference)
			require.InDelta(t, expected, *m.OfficialPricing.InputPrice*1e6, 1e-10)
			require.InDelta(t, expected, *m.VendorReference.Input*1e6, 1e-10)
			site := (*m.Pricing.InputPrice + *m.Pricing.OutputPrice) * offer.RateMultiplier
			ref := *m.OfficialPricing.InputPrice + *m.OfficialPricing.OutputPrice
			require.InDelta(t, .3, site/ref, 1e-10)
		}
	}
}

func TestGroupPriceRulePeakFactorMatchesGateway(t *testing.T) {
	const model = "example-model"
	at := time.Date(2026, 12, 21, 1, 30, 0, 0, time.UTC)
	channels := []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{10},
		ModelMapping: map[string]map[string]string{PlatformOpenAI: {model: model}}}}
	price, free := 1e-6, 0.0
	group := Group{ID: 10, Platform: PlatformOpenAI, RateMultiplier: .3, SubscriptionType: SubscriptionTypeSubscription,
		PeakRateEnabled: true, PeakStart: "00:00", PeakEnd: "23:59", ImageRateIndependent: true, ImageRateMultiplier: .8,
		ModelPricing: []ChannelModelPricing{{Models: []string{model}, GroupRule: &GroupPriceRule{Kind: "usage"}, BillingMode: BillingModeToken, InputPrice: &price, OutputPrice: &price, CacheReadPrice: &free}}}
	for _, factor := range []float64{2, 0, 1} {
		group.PeakRateMultiplier = factor
		catalog := newStubPricingServiceFromJSON(t, `{"example-model":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000004}}`)
		svc := newPlazaServiceWithBilling(channels, []Group{group}, map[int64]string{10: PlatformOpenAI}, catalog)
		offers, err := svc.listGroupsAt(context.Background(), at)
		require.NoError(t, err)
		require.Len(t, offers, 1)
		require.Equal(t, factor, offers[0].PeakFactor)
		key := &APIKey{GroupID: &group.ID, Group: &group}
		text, image := computePeakAwareMultipliers(key, group.RateMultiplier, at)
		require.Equal(t, .8, image)
		quote := *offers[0].Models[0].Pricing.InputPrice * 1e6 * offers[0].RateMultiplier * offers[0].PeakFactor
		require.InDelta(t, .3*factor, quote, 1e-10)
		gw := &GatewayService{billingService: svc.billingService, resolver: svc.resolver}
		ai := &OpenAIGatewayService{billingService: svc.billingService, resolver: svc.resolver}
		gc := gw.calculateRecordUsageCost(context.Background(), &ForwardResult{Model: model, Usage: ClaudeUsage{InputTokens: 1000000}}, key, model, text, image, at)
		ac, err := ai.calculateOpenAIRecordUsageCost(context.Background(), &OpenAIForwardResult{Model: model}, key, []string{model}, text, image, 1, .3, UsageTokens{InputTokens: 1000000}, "", nil, false, at)
		require.NoError(t, err)
		require.InDelta(t, quote, gc.ActualCost, 1e-10)
		require.InDelta(t, quote, ac.ActualCost, 1e-10)
	}
}

func TestGroupPriceRuleQuoteLifetime(t *testing.T) {
	at := time.Date(2026, 12, 21, 1, 0, 10, 500000000, time.UTC)
	const model = "sample"
	basic, timed := 1e-6, 2e-6
	rule := &GroupPriceRule{Kind: "usage", Timezone: "Asia/Shanghai", Periods: []GroupPricePeriod{
		{Start: "09:00:30", End: "09:00:45", Prices: PricingInterval{InputPrice: &timed}},
	}}
	groups := []Group{{ID: 10, Platform: PlatformOpenAI, ModelPricing: []ChannelModelPricing{{
		Models: []string{model}, BillingMode: BillingModeToken, InputPrice: &basic, GroupRule: rule,
	}}}}
	channels := []Channel{{ID: 1, Status: StatusActive, GroupIDs: []int64{10},
		ModelMapping: map[string]map[string]string{PlatformOpenAI: {model: model}}}}
	catalog := newStubPricingServiceFromJSON(t, `{"sample":{"input_cost_per_token":0.000002,"output_cost_per_token":0.000004}}`)
	svc := newPlazaServiceWithBilling(channels, groups, map[int64]string{10: PlatformOpenAI}, catalog)
	check := func(after int, price float64, ms int64) {
		t.Helper()
		offers, err := svc.listGroupsAt(t.Context(), at.Add(time.Duration(after)*time.Millisecond))
		require.NoError(t, err)
		require.Equal(t, ms, offers[0].QuoteValidMS)
		require.Equal(t, price, *offers[0].Models[0].Pricing.InputPrice)
	}
	check(0, basic, 19500)
	check(19500, timed, 15000)
	check(34500, basic, 3555000)
}

func TestGroupPriceRuleSurvivesRateUpdateAndAuthCache(t *testing.T) {
	ctx := context.Background()
	group := &Group{ID: 10, Name: "sample", Platform: PlatformOpenAI, Status: StatusActive}
	repo := &groupRepoStubForAdmin{getByID: group}
	svc := &adminServiceImpl{groupRepo: repo}
	var prices []ChannelModelPricing
	require.NoError(t, json.Unmarshal([]byte(`[{
		"models":["tiered"],"billing_mode":"token","input_price":0.000001,"output_price":0.000002,"cache_read_price":0,
		"intervals":[
			{"min_tokens":0,"max_tokens":128000,"input_price":0.000001,"output_price":0.000002,"cache_read_price":0},
			{"min_tokens":128000,"max_tokens":null,"input_price":0.000002,"output_price":0.000004,"cache_read_price":0}
		],
		"group_rule":{"kind":"context","timezone":"UTC","periods":[
			{"start":"09:00","end":"12:00","prices":{"input_price":0.000003,"output_price":0.000006,"cache_read_price":0}}
		]}
	}]`), &prices))
	_, err := svc.UpdateGroup(ctx, group.ID, &UpdateGroupInput{ModelPricing: &prices})
	require.NoError(t, err)
	repo.getByID = repo.updated
	rate := .3
	_, err = svc.UpdateGroup(ctx, group.ID, &UpdateGroupInput{RateMultiplier: &rate})
	require.NoError(t, err)
	auth := &APIKeyService{}
	key := &APIKey{ID: 1, GroupID: &group.ID, Group: repo.updated, User: &User{ID: 1}}
	raw, err := json.Marshal(auth.snapshotFromAPIKey(ctx, key))
	require.NoError(t, err)
	var entry APIKeyAuthCacheEntry
	require.NoError(t, json.Unmarshal(raw, &entry.Snapshot))
	cached, used, err := auth.applyAuthCacheEntry("", &entry)
	require.NoError(t, err)
	require.True(t, used)
	require.Equal(t, rate, cached.Group.RateMultiplier)
	require.Len(t, cached.Group.ModelPricing, 1)
	require.Equal(t, prices[0].Intervals, cached.Group.ModelPricing[0].Intervals)
	require.Equal(t, prices[0].GroupRule, cached.Group.ModelPricing[0].GroupRule)
}

func TestGroupPriceRuleRejectsInvalidPeriods(t *testing.T) {
	price := 1e-6
	period := GroupPricePeriod{Start: "09:00", End: "00:00", Prices: PricingInterval{InputPrice: &price, OutputPrice: &price, CacheReadPrice: &price}}
	p := ChannelModelPricing{Models: []string{"text"}, BillingMode: BillingModeToken, InputPrice: &price, OutputPrice: &price, CacheReadPrice: &price,
		GroupRule: &GroupPriceRule{Kind: "usage", Timezone: "UTC", Periods: []GroupPricePeriod{period}}}
	check := func() error {
		_, err := normalizeGroupModelPricing(PlatformOpenAI, []ChannelModelPricing{p})
		return err
	}
	require.NoError(t, check())
	p.GroupRule.Periods[0].Start = "00:00"
	require.Error(t, check())
	p.GroupRule.Periods[0].Start = "00:00:00"
	require.Error(t, check())
	p.GroupRule.Periods[0] = period
	p.GroupRule.Periods[0].Resolutions = []PricingInterval{{TierLabel: "2K", PerRequestPrice: &price}}
	require.Error(t, check())
}

func TestGroupPriceRuleMappedRequest(t *testing.T) {
	const name, target = "public-alias", "deepseek-v4.1-flash"
	at := time.Date(2026, 12, 21, 1, 30, 0, 0, time.UTC)
	ctx := context.Background()
	price := 1.0
	rule := ChannelModelPricing{Models: []string{name}, BillingMode: BillingModePerRequest, PerRequestPrice: &price, GroupRule: &GroupPriceRule{Kind: "fixed"}}
	rows, err := (&adminServiceImpl{}).prepareGroupPrices(PlatformOpenAI, []ChannelModelPricing{rule}, nil)
	require.NoError(t, err)
	g := &Group{ID: 10, Platform: PlatformOpenAI, ModelPricing: rows, RateMultiplier: .3, ImageRateIndependent: true, ImageRateMultiplier: .8}
	key := &APIKey{GroupID: &g.ID, Group: g}
	bs := newTestBillingService()
	resolver := NewModelPricingResolver(nil, bs)
	generic := &GatewayService{billingService: bs, resolver: resolver}
	openAI := &OpenAIGatewayService{billingService: bs, resolver: resolver}
	fields := ChannelUsageFields{BillingModelSource: BillingModelSourceChannelMapped, OriginalModel: name, ChannelMappedModel: target}
	result := &ForwardResult{Model: target, Usage: ClaudeUsage{InputTokens: 1000000}}
	ai := &OpenAIForwardResult{Model: target}
	quote := PlazaModel{Name: name, Platform: PlatformOpenAI}
	(&ModelPlazaService{billingService: bs, resolver: resolver}).fillDisplayPricingAt(ctx, &quote, g, at)
	require.Equal(t, price, *quote.Pricing.PerRequestPrice)
	check := func(images int, expected float64) {
		t.Helper()
		result.ImageCount, ai.ImageCount = images, images
		model := generic.recordUsageBillingModel(ctx, key, result, fields)
		require.Equal(t, name, model)
		candidates := openAIUsageBillingModels(key, ai, fields)
		require.Equal(t, name, firstUsageBillingModel(candidates))
		text, image := computePeakAwareMultipliers(key, g.RateMultiplier, at)
		gc := generic.calculateRecordUsageCost(ctx, result, key, model, text, image, at)
		ac, err := openAI.calculateOpenAIRecordUsageCost(ctx, ai, key, candidates, text, image, 1, g.RateMultiplier, UsageTokens{InputTokens: 1000000}, "", nil, false, at)
		require.NoError(t, err)
		require.InDelta(t, expected, gc.ActualCost, 1e-10)
		require.InDelta(t, expected, ac.ActualCost, 1e-10)
	}
	check(0, .3)
	price = .4
	g.ModelPricing[0].PerRequestPrice = &price
	check(3, .32)
	g.ModelPricing[0].BillingMode = BillingModeImage
	check(3, .96)
	check(0, 0)
	g.ModelPricing[0].GroupRule = nil
	require.Equal(t, target, generic.recordUsageBillingModel(ctx, key, result, fields))
	require.Equal(t, target, firstUsageBillingModel(openAIUsageBillingModels(key, ai, fields)))
}

func TestGroupPriceRuleCatalogRefresh(t *testing.T) {
	const model = "gpt-4.1"
	catalog := newStubPricingServiceFromJSON(t, `{"gpt-4.1":{"source":"https://developers.openai.com/api/docs/models/gpt-4.1","litellm_provider":"openai","input_cost_per_token":0.000002,"output_cost_per_token":0.000008}}`)
	admin := &adminServiceImpl{pricingService: catalog}
	p := ChannelModelPricing{Models: []string{model}, BillingMode: BillingModeToken, GroupRule: &GroupPriceRule{Kind: "official"}}
	rows, err := admin.prepareGroupPrices(PlatformOpenAI, []ChannelModelPricing{p}, nil)
	require.NoError(t, err)
	require.Equal(t, 2e-6, *rows[0].InputPrice)
	bs := newTestBillingService()
	bs.pricingService = catalog
	r := NewModelPricingResolver(nil, bs)
	g := Group{ID: 10, Platform: PlatformOpenAI, ModelPricing: rows}
	fee := func() float64 {
		cost, err := bs.CalculateCostUnified(CostInput{Ctx: context.Background(), Model: model, Group: &g, GroupID: &g.ID, Resolver: r, RateMultiplier: .3, Tokens: UsageTokens{InputTokens: 100}})
		require.NoError(t, err)
		return cost.ActualCost
	}
	require.InDelta(t, .00006, fee(), 1e-12)
	updated := 4e-6
	catalog.mu.Lock()
	catalog.pricingData[model].vendorReference.Input = &updated
	catalog.mu.Unlock()
	require.InDelta(t, .00012, fee(), 1e-12)
	stillSaved, err := admin.prepareGroupPrices(PlatformOpenAI, rows, rows)
	require.NoError(t, err)
	require.Equal(t, 2e-6, *stillSaved[0].InputPrice)
	catalog.mu.Lock()
	delete(catalog.pricingData, model)
	catalog.mu.Unlock()
	require.InDelta(t, .00006, fee(), 1e-12)
}

func TestGroupPriceRuleBilling(t *testing.T) {
	at := time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC)
	off := at.Add(2 * time.Hour)
	price := func(x float64) *float64 { return &x }
	group := &Group{ID: 1, Platform: PlatformOpenAI, RateMultiplier: .3}
	const name = "deepseek-v4.1-flash"
	bs := newTestBillingService()
	resolver := NewModelPricingResolver(nil, bs)
	admin := &adminServiceImpl{}
	use := func(p ChannelModelPricing) {
		p.Models = []string{name}
		rows, err := admin.prepareGroupPrices(PlatformOpenAI, []ChannelModelPricing{p}, nil)
		require.NoError(t, err)
		group.ModelPricing = rows
	}
	fee := func(now time.Time, tokens int, tier string) float64 {
		cost, err := bs.CalculateCostUnified(CostInput{Ctx: context.Background(), Group: group, GroupID: &group.ID, Model: name, RateMultiplier: .3, Resolver: resolver, PricingAt: now, Tokens: UsageTokens{InputTokens: tokens}, RequestCount: 3, SizeTier: tier})
		require.NoError(t, err)
		return cost.ActualCost
	}
	view := func(now time.Time) *ChannelModelPricing {
		m := PlazaModel{Name: name, Platform: PlatformOpenAI}
		(&ModelPlazaService{billingService: bs, resolver: resolver}).fillDisplayPricingAt(context.Background(), &m, group, now)
		return m.Pricing
	}
	use(ChannelModelPricing{BillingMode: BillingModeToken, GroupRule: &GroupPriceRule{Kind: "official"}})
	for _, now := range []time.Time{at, off, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC), time.Date(2027, 2, 8, 8, 0, 0, 0, time.UTC)} {
		expected := .15
		if now == at {
			expected = .30
		}
		quote := bs.pricingService.officialQuoteAt(name, now)
		require.InDelta(t, expected, *quote.current().Input*1e6, 1e-10)
		require.InDelta(t, expected*.3, fee(now, 1000000, ""), 1e-10)
		require.InDelta(t, *quote.current().Input, *view(now).InputPrice, 1e-14)
	}
	period := GroupPricePeriod{Start: "14:00", End: "18:00", WeekdaysOnly: true, Prices: PricingInterval{InputPrice: price(3e-6), OutputPrice: price(8e-6), CacheReadPrice: price(0)}}
	rule := &GroupPriceRule{Kind: "context", Timezone: "Asia/Shanghai", Periods: []GroupPricePeriod{period}}
	limit := 128000
	p := ChannelModelPricing{BillingMode: BillingModeToken, GroupRule: rule, InputPrice: price(1e-6), OutputPrice: price(4e-6), CacheReadPrice: price(0),
		Intervals: []PricingInterval{{MaxTokens: &limit, InputPrice: price(1e-6), OutputPrice: price(4e-6), CacheReadPrice: price(0)}, {MinTokens: limit, InputPrice: price(2e-6), OutputPrice: price(8e-6), CacheReadPrice: price(0)}}}
	use(p)
	require.InDelta(t, .0384, fee(off, limit, ""), 1e-10)
	require.InDelta(t, .0768006, fee(off, limit+1, ""), 1e-10)
	require.InDelta(t, .1152009, fee(at, limit+1, ""), 1e-10)
	require.Len(t, view(off).Intervals, 2)
	require.Empty(t, view(at).Intervals)
	require.Equal(t, 3e-6, *view(at).InputPrice)
	require.InDelta(t, .0768006, fee(at.AddDate(0, 0, 5), limit+1, ""), 1e-10)
	rule.Kind = "usage"
	p.Intervals = nil
	use(p)
	require.InDelta(t, .30, fee(off, 1000000, ""), 1e-10)
	rule.Kind = "fixed"
	rule.Periods[0].Prices = PricingInterval{PerRequestPrice: price(.6)}
	p = ChannelModelPricing{BillingMode: BillingModePerRequest, GroupRule: rule, PerRequestPrice: price(.1)}
	use(p)
	require.InDelta(t, .03, fee(off, 0, "1K"), 1e-10)
	require.InDelta(t, .18, fee(at, 0, "1K"), 1e-10)
	rule.Kind = "resolution"
	p.PerRequestPrice = nil
	p.Intervals = []PricingInterval{{TierLabel: "1K", PerRequestPrice: price(0)}, {TierLabel: "2K", PerRequestPrice: price(.2)}, {TierLabel: "4K", PerRequestPrice: price(.4)}}
	rule.Periods[0].Resolutions = append([]PricingInterval(nil), p.Intervals...)
	rule.Periods[0].Resolutions[1].PerRequestPrice = price(.5)
	use(p)
	require.Zero(t, fee(off, 0, "1K"))
	require.InDelta(t, .06, fee(off, 0, "2048x2048"), 1e-10)
	require.InDelta(t, .15, fee(at, 0, "2K"), 1e-10)
	require.Equal(t, .5, *view(at).Intervals[1].PerRequestPrice)
	p.BillingMode = BillingModeImage
	use(p)
	require.InDelta(t, .36, fee(at, 0, "4K"), 1e-10)
	p.Intervals = p.Intervals[1:2]
	use(p)
	require.InDelta(t, .18, fee(off, 0, "4K"), 1e-10)
	require.Len(t, view(off).Intervals, 3)
	require.Equal(t, .2, *view(off).Intervals[2].PerRequestPrice)
	require.Nil(t, view(off).GroupRule)
	rule.Periods = append(rule.Periods, rule.Periods[0])
	p.Models = []string{name}
	_, err := normalizeGroupModelPricing(PlatformOpenAI, []ChannelModelPricing{p})
	require.Error(t, err)
	_, err = admin.prepareGroupPrices(PlatformOpenAI, []ChannelModelPricing{{Models: []string{"unknown"}, BillingMode: BillingModeToken, GroupRule: &GroupPriceRule{Kind: "official"}}}, nil)
	require.Error(t, err)
}
