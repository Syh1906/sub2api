package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type groupModelsChannelRepoStub struct {
	ChannelRepository
	channels []Channel
}

func (r groupModelsChannelRepoStub) ListAll(context.Context) ([]Channel, error) {
	return r.channels, nil
}

type groupModelsAccountRepoStub struct {
	AccountRepository
	byGroup map[int64][]Account
	errByID map[int64]error
}

func (r groupModelsAccountRepoStub) ListByGroup(_ context.Context, groupID int64) ([]Account, error) {
	if err, ok := r.errByID[groupID]; ok {
		return nil, err
	}
	return r.byGroup[groupID], nil
}

type groupModelsCompositeRouteRepoStub struct {
	CompositeModelRouteRepository
	byGroup map[int64][]CompositeModelRoute
}

func (r groupModelsCompositeRouteRepoStub) ListByGroup(_ context.Context, groupID int64, includeDisabled bool) ([]CompositeModelRoute, error) {
	routes := r.byGroup[groupID]
	if includeDisabled {
		return routes, nil
	}
	out := make([]CompositeModelRoute, 0, len(routes))
	for _, rt := range routes {
		if rt.Enabled {
			out = append(out, rt)
		}
	}
	return out, nil
}

type groupModelsFollowClientStub struct {
	byGroup map[int64][]UpstreamDeliverableModel
}

func (s groupModelsFollowClientStub) FollowClientCatalogSellableModels(_ context.Context, group *Group) ([]UpstreamDeliverableModel, bool) {
	if group == nil {
		return nil, false
	}
	items, ok := s.byGroup[group.ID]
	return items, ok
}

func TestFetchUpstreamDeliverableCatalogRequestsExplicitIncludeAndMergesCapabilities(t *testing.T) {
	var seenQueries []string
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.RawQuery)
		fmt.Fprint(w, `{"data":[{
			"id":"demo-code",
			"supported_protocols":["chat_completions","responses"],
			"context_length":200000,
			"max_output_tokens":64000,
			"input_modalities":["text","image"],
			"reasoning":true,
			"supported_reasoning_levels":["none","low","medium","high","xhigh"],
			"capabilities":{"vision":true,"reasoning":true},
			"modalities":{"input":["text","image"],"output":["text"]}
		}]}`)
	}))
	defer first.Close()

	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.RawQuery)
		fmt.Fprint(w, `{"data":[{
			"id":"demo-code",
			"supported_protocols":["chat_completions"],
			"context_length":128000,
			"max_output_tokens":32000,
			"input_modalities":["text"],
			"reasoning":true,
			"supported_reasoning_levels":["low","medium","high"],
			"capabilities":{"vision":false,"reasoning":true},
			"modalities":{"input":["text"],"output":["text"]}
		}]}`)
	}))
	defer second.Close()

	syncer := NewFollowClientCatalogSync(nil)
	m1, err := syncer.FetchUpstreamDeliverableCatalog(context.Background(), first.URL, "k1")
	require.NoError(t, err)
	require.Len(t, m1, 1)
	require.Equal(t, int64(200000), m1[0].ContextLength)
	require.Equal(t, int64(64000), m1[0].MaxOutputTokens)
	require.Equal(t, []string{"text", "image"}, m1[0].InputModalities)
	require.NotNil(t, m1[0].Reasoning)
	require.True(t, *m1[0].Reasoning)
	require.Equal(t, []string{"none", "low", "medium", "high", "xhigh"}, m1[0].SupportedReasoningLevels)

	m2, err := syncer.FetchUpstreamDeliverableCatalog(context.Background(), second.URL, "k2")
	require.NoError(t, err)
	require.Len(t, seenQueries, 2)
	wantInclude := []string{
		"context_length",
		"max_output_tokens",
		"input_modalities",
		"reasoning",
		"supported_reasoning_levels",
		"capabilities",
		"modalities",
	}
	for _, q := range seenQueries {
		parsed, err := url.ParseQuery(q)
		require.NoError(t, err)
		require.Equal(t, "1", parsed.Get("include_protocols"))
		require.ElementsMatch(t, wantInclude, splitCSVQuery(parsed.Get("include")))
	}

	snap := newGroupCatalog(10)
	snap.addAccount(1, &accountCatalog{models: m1})
	snap.addAccount(2, &accountCatalog{models: m2})
	require.Len(t, snap.Models, 1)
	merged := snap.Models[0]
	require.Equal(t, int64(128000), merged.ContextLength)
	require.Equal(t, int64(32000), merged.MaxOutputTokens)
	require.Equal(t, []string{"text"}, merged.InputModalities)
	require.Equal(t, []string{"low", "medium", "high"}, merged.SupportedReasoningLevels)
	require.NotNil(t, merged.Capabilities)
	require.NotNil(t, merged.Capabilities.Vision)
	require.False(t, *merged.Capabilities.Vision)
}

func TestListGroupModelsPriorityPolicyAndEmptyGroups(t *testing.T) {
	pricingJSON := []byte(`{
		"deepseek-v4-flash": {
			"mode": "chat",
			"input_cost_per_token": 0.00000015,
			"output_cost_per_token": 0.0000006,
			"max_input_tokens": 1048576,
			"max_output_tokens": 393216,
			"supports_vision": false,
			"supports_reasoning": true
		},
		"claude-sonnet-4-6": {
			"mode": "chat",
			"input_cost_per_token": 0.000003,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 1000000,
			"max_output_tokens": 64000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gpt-image-2": {
			"mode": "image_generation",
			"output_cost_per_image": 0.04,
			"max_input_tokens": 32000,
			"max_output_tokens": 4096
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed

	acct1 := Account{ID: 101, Platform: PlatformAnthropic, Status: StatusActive, Schedulable: true, Credentials: map[string]any{}, Extra: map[string]any{}}
	tTrue := true
	acct1.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"claude-sonnet-4-6": {
				ID:                       "claude-sonnet-4-6",
				ContextWindow:            200000,
				MaxOutputTokens:          32000,
				InputModalities:          []string{"text", "image"},
				Reasoning:                &tTrue,
				SupportedReasoningLevels: []string{"low", "medium", "high", "max"},
			},
		},
	})

	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{
			{
				ID:       1,
				Name:     "ch-main",
				Status:   StatusActive,
				GroupIDs: []int64{1, 2, 3},
				ModelPricing: []ChannelModelPricing{
					{Platform: PlatformOpenAI, Models: []string{"deepseek-v4-flash", "gpt-image-2", "unknown-custom-model"}},
					{Platform: PlatformAnthropic, Models: []string{"claude-sonnet-4-6"}},
				},
			},
		},
	}

	acctRepo := groupModelsAccountRepoStub{
		byGroup: map[int64][]Account{
			2: {acct1},
		},
	}
	plaza := NewModelPlazaService(chRepo, nil, acctRepo, nil, pricingSvc, nil, nil)
	fFalse := false
	plaza.SetFollowClientCatalogProvider(groupModelsFollowClientStub{
		byGroup: map[int64][]UpstreamDeliverableModel{
			3: {
				{
					ID:                       "demo-vision",
					SupportedProtocols:       []string{"chat_completions", "responses"},
					ContextLength:            128000,
					MaxOutputTokens:          16000,
					InputModalities:          []string{"text", "image"},
					Reasoning:                &fFalse,
					SupportedReasoningLevels: []string{"high"},
				},
			},
		},
	})

	groups := []Group{
		{
			ID:                          1,
			Name:                        "DeepSeek Deny Max",
			Platform:                    PlatformOpenAI,
			SubscriptionType:            SubscriptionTypeStandard,
			RateMultiplier:              0.5,
			MaxReasoningEffort:          "high",
			MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
		},
		{
			ID:                          2,
			Name:                        "Claude Mapped Deny",
			Platform:                    PlatformAnthropic,
			SubscriptionType:            SubscriptionTypeSubscription,
			IsExclusive:                 true,
			RateMultiplier:              1.0,
			MaxReasoningEffort:          "high",
			MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDowngrade,
			ReasoningEffortMappings: []ReasoningEffortMapping{
				{From: "low", To: ReasoningEffortMappingDeny, MatchType: "exact", Model: "claude-sonnet-4-6"},
			},
		},
		{
			ID:               3,
			Name:             "Follow Client",
			Platform:         PlatformOpenAI,
			SubscriptionType: SubscriptionTypeStandard,
			RateMultiplier:   0.3,
		},
		{
			ID:               4,
			Name:             "Empty Visible Group",
			Platform:         PlatformOpenAI,
			SubscriptionType: SubscriptionTypeStandard,
			RateMultiplier:   0.8,
		},
	}

	result, err := plaza.listGroupModelsAt(context.Background(), groups, time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, result, 4)

	byID := make(map[int64]GroupModelCatalogGroup, len(result))
	for _, g := range result {
		byID[g.ID] = g
	}

	// Group 1: deepseek-v4-flash clipped by over_limit=deny (max removed); gpt-image-2 stays nil; unknown stays nil.
	g1Models := make(map[string]GroupModelCatalogModel)
	for _, m := range byID[1].Models {
		g1Models[m.Name] = m
	}
	ds, ok := g1Models["deepseek-v4-flash"]
	require.True(t, ok)
	require.NotNil(t, ds.RecommendedContextTokens)
	require.Equal(t, int64(1048576), *ds.RecommendedContextTokens)
	require.NotNil(t, ds.MaxOutputTokens)
	require.Equal(t, int64(393216), *ds.MaxOutputTokens)
	require.NotNil(t, ds.SupportsVision)
	require.False(t, *ds.SupportsVision)
	require.NotNil(t, ds.ReasoningSupported)
	require.True(t, *ds.ReasoningSupported)
	require.Equal(t, []string{"low", "high"}, ds.SupportedReasoningLevels)

	img, ok := g1Models["gpt-image-2"]
	require.True(t, ok)
	require.Nil(t, img.RecommendedContextTokens)
	require.Nil(t, img.MaxOutputTokens)
	require.Nil(t, img.ReasoningSupported)
	require.Nil(t, img.SupportsVision)

	unk, ok := g1Models["unknown-custom-model"]
	require.True(t, ok)
	require.Nil(t, unk.RecommendedContextTokens)
	require.Nil(t, unk.MaxOutputTokens)
	require.Nil(t, unk.ReasoningSupported)
	require.Nil(t, unk.SupportsVision)

	// Group 2: account metadata wins over pricing JSON (200k/32k vs 1M/64k); mapping denies "low"; over_limit=downgrade keeps "max".
	require.Len(t, byID[2].Models, 1)
	cl := byID[2].Models[0]
	require.Equal(t, int64(200000), *cl.RecommendedContextTokens)
	require.Equal(t, int64(32000), *cl.MaxOutputTokens)
	require.NotNil(t, cl.SupportsVision)
	require.True(t, *cl.SupportsVision)
	require.Equal(t, []string{"medium", "high", "max"}, cl.SupportedReasoningLevels)

	// Group 3: follow-client upstream card wins; reasoning=false clears levels.
	require.Len(t, byID[3].Models, 1)
	vis := byID[3].Models[0]
	require.Equal(t, "demo-vision", vis.Name)
	require.Equal(t, int64(128000), *vis.RecommendedContextTokens)
	require.Equal(t, int64(16000), *vis.MaxOutputTokens)
	require.NotNil(t, vis.SupportsVision)
	require.True(t, *vis.SupportsVision)
	require.NotNil(t, vis.ReasoningSupported)
	require.False(t, *vis.ReasoningSupported)
	require.Nil(t, vis.SupportedReasoningLevels)

	// Group 4: empty visible group is preserved.
	require.Empty(t, byID[4].Models)
}

func splitCSVQuery(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == ',' {
			if i > start {
				out = append(out, raw[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func TestListGroupModelsAllowlistFiltersOrdinaryAndCompositeGroups(t *testing.T) {
	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{
			{
				ID:       1,
				Name:     "ch",
				Status:   StatusActive,
				GroupIDs: []int64{1, 2, 3},
				ModelPricing: []ChannelModelPricing{
					{Platform: PlatformOpenAI, Models: []string{"demo-code", "demo-chat", "gpt-5.4"}},
					{Platform: PlatformAnthropic, Models: []string{"claude-sonnet-4-6", "claude-opus-4-6"}},
				},
			},
		},
	}
	plaza := NewModelPlazaService(chRepo, nil, nil, nil, nil, nil, nil)
	groups := []Group{
		{
			ID:             1,
			Name:           "Exact Allow",
			Platform:       PlatformOpenAI,
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"demo-chat"}},
		},
		{
			ID:             2,
			Name:           "Composite Wildcard",
			Platform:       PlatformComposite,
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"claude-sonnet-*"}},
		},
		{
			ID:             3,
			Name:           "All Filtered",
			Platform:       PlatformOpenAI,
			ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"non-existent"}},
		},
	}

	got, err := plaza.ListGroupModels(context.Background(), groups)
	require.NoError(t, err)
	require.Len(t, got, 3)

	require.Len(t, got[0].Models, 1)
	require.Equal(t, "demo-chat", got[0].Models[0].Name)

	require.Len(t, got[1].Models, 1)
	require.Equal(t, "claude-sonnet-4-6", got[1].Models[0].Name)

	require.Empty(t, got[2].Models)
}

func TestFollowClientCatalogOrderIndependentConflictsAndTolerantDecode(t *testing.T) {
	tTrue := true
	fFalse := false

	// 3 accounts with [low], [high], [low]: all permutations must stay conflicted (empty) and block fallback.
	cards := []UpstreamDeliverableModel{
		{
			ID:                       "gpt-5.4",
			SupportedProtocols:       []string{"responses"},
			InputModalities:          []string{"text", "image"},
			Reasoning:                &tTrue,
			SupportedReasoningLevels: []string{"low"},
		},
		{
			ID:                       "gpt-5.4",
			SupportedProtocols:       []string{"responses"},
			Modalities:               &UpstreamDeliverableModalities{Input: []string{"text"}},
			Reasoning:                &tTrue,
			SupportedReasoningLevels: []string{"high"},
		},
		{
			ID:                       "gpt-5.4",
			SupportedProtocols:       []string{"responses"},
			Capabilities:             &UpstreamDeliverableCapabilities{Vision: &tTrue, Reasoning: &fFalse},
			SupportedReasoningLevels: []string{"low"},
		},
	}

	orders := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, perm := range orders {
		snap := newGroupCatalog(10)
		for idx, ci := range perm {
			snap.addAccount(int64(idx+1), &accountCatalog{models: []UpstreamDeliverableModel{cards[ci]}})
		}
		require.Len(t, snap.Models, 1)
		merged := snap.Models[0]
		require.True(t, merged.visionConflict, "perm %v should record visionConflict", perm)
		require.True(t, merged.reasoningLevelsConflict, "perm %v should record reasoningLevelsConflict", perm)
		require.Nil(t, merged.levelsResolved, "perm %v should keep levelsResolved nil", perm)
		require.Nil(t, merged.SupportedReasoningLevels, "perm %v should keep SupportedReasoningLevels nil", perm)

		// Applying merged card must keep conflicted fields nil even with family fallback.
		dst := GroupModelCatalogModel{Name: "gpt-5.4", Platform: PlatformOpenAI}
		var locks capabilityLocks
		applyUpstreamDeliverableCapabilities(&dst, &merged, &locks)
		applyCatalogFallbackCapabilities(&dst, nil, "gpt-5.4", locks)
		require.Nil(t, dst.SupportsVision, "perm %v vision must not be overwritten by fallback", perm)
		require.Nil(t, dst.SupportedReasoningLevels, "perm %v levels must not be overwritten by fallback", perm)
	}

	// Legacy card with capabilities.reasoning=false and no top-level reasoning stays unknown (allows fallback).
	legacy := UpstreamDeliverableModel{
		ID:                 "gpt-5.4",
		SupportedProtocols: []string{"responses"},
		Capabilities:       &UpstreamDeliverableCapabilities{Reasoning: &fFalse},
	}
	require.Nil(t, effectiveDeliverableReasoning(legacy))
	plaza := NewModelPlazaService(nil, nil, nil, nil, nil, nil, nil)
	plaza.SetFollowClientCatalogProvider(groupModelsFollowClientStub{
		byGroup: map[int64][]UpstreamDeliverableModel{
			20: {legacy},
			21: {
				{ID: "Demo-Code", SupportedProtocols: []string{"chat_completions"}, ContextLength: 100000},
				{ID: "demo-code", SupportedProtocols: []string{"chat_completions"}, ContextLength: 200000},
			},
		},
	})
	groups := []Group{
		{ID: 20, Name: "Legacy Card", Platform: PlatformOpenAI},
		{ID: 21, Name: "Case Sensitive", Platform: PlatformOpenAI},
	}
	res, err := plaza.ListGroupModels(context.Background(), groups)
	require.NoError(t, err)
	require.NotNil(t, res[0].Models[0].ReasoningSupported)
	require.True(t, *res[0].Models[0].ReasoningSupported)
	require.NotEmpty(t, res[0].Models[0].SupportedReasoningLevels)

	caseModels := make(map[string]GroupModelCatalogModel)
	for _, m := range res[1].Models {
		caseModels[m.Name] = m
	}
	require.Equal(t, int64(100000), *caseModels["Demo-Code"].RecommendedContextTokens)
	require.Equal(t, int64(200000), *caseModels["demo-code"].RecommendedContextTokens)

	// Tolerant decode: object-array supported_reasoning_levels and malformed optional fields never fail sync.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{
			"id":"obj-levels",
			"supported_protocols":["chat_completions"],
			"context_length":"not-a-number",
			"max_output_tokens":32000,
			"input_modalities":["text",123,"image"],
			"reasoning":"yes",
			"supported_reasoning_levels":[{"effort":"low"},42,{"effort":"high"}],
			"capabilities":{"vision":true,"reasoning":"bad"},
			"modalities":{"input":"not-an-array"}
		}]}`)
	}))
	defer srv.Close()

	syncer := NewFollowClientCatalogSync(nil)
	decoded, err := syncer.FetchUpstreamDeliverableCatalog(context.Background(), srv.URL, "k")
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.Equal(t, int64(0), decoded[0].ContextLength)
	require.Equal(t, int64(32000), decoded[0].MaxOutputTokens)
	require.Equal(t, []string{"text", "image"}, decoded[0].InputModalities)
	require.Nil(t, decoded[0].Reasoning)
	require.Equal(t, []string{"low", "high"}, decoded[0].SupportedReasoningLevels)
	require.NotNil(t, decoded[0].Capabilities)
	require.NotNil(t, decoded[0].Capabilities.Vision)
	require.True(t, *decoded[0].Capabilities.Vision)
	require.Nil(t, decoded[0].Capabilities.Reasoning)
}

func TestListGroupModelsAccountConflictsFiltersMixedSchedulingAndErrors(t *testing.T) {
	tTrue := true
	fFalse := false

	pricingJSON := []byte(`{
		"gpt-5.4": {
			"mode": "chat",
			"input_cost_per_token": 0.0000025,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 1000000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gemini-3-flash-preview": {
			"mode": "chat",
			"input_cost_per_token": 0.0000005,
			"output_cost_per_token": 0.000003,
			"max_input_tokens": 1000000,
			"max_output_tokens": 65536
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed

	acctA := Account{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
	acctA.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {
				ID:                       "gpt-5.4",
				ContextWindow:            200000,
				MaxOutputTokens:          32000,
				InputModalities:          []string{"image"},
				Reasoning:                &tTrue,
				SupportedReasoningLevels: []string{"low"},
			},
		},
	})
	acctB := Account{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
	acctB.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {
				ID:                       "gpt-5.4",
				ContextWindow:            0, // unknown in second account
				MaxOutputTokens:          0, // unknown in second account
				InputModalities:          []string{"text"},
				Reasoning:                &fFalse,
				SupportedReasoningLevels: nil,
			},
		},
	})
	// Active but unschedulable account must be ignored (must not lower limits).
	acctDisabled := Account{ID: 3, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: false, Extra: map[string]any{}}
	acctDisabled.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {
				ID:              "gpt-5.4",
				ContextWindow:   8000,
				MaxOutputTokens: 1024,
			},
		},
	})
	// Antigravity account with mixed scheduling enabled serves Gemini group.
	acctAG := Account{
		ID:          4,
		Platform:    PlatformAntigravity,
		Status:      StatusActive,
		Schedulable: true,
		Extra:       map[string]any{"mixed_scheduling": true},
	}
	acctAG.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gemini-3-flash-preview": {
				ID:              "gemini-3-flash-preview",
				ContextWindow:   500000,
				MaxOutputTokens: 32768,
			},
		},
	})
	// Direct account inside a mixed follow-client group.
	acctDirect := Account{ID: 5, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
	acctDirect.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {
				ID:              "gpt-5.4",
				ContextWindow:   256000,
				MaxOutputTokens: 16384,
			},
		},
	})

	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{
			{
				ID:       1,
				Name:     "ch",
				Status:   StatusActive,
				GroupIDs: []int64{1, 2, 4},
				ModelPricing: []ChannelModelPricing{
					{Platform: PlatformOpenAI, Models: []string{"gpt-5.4"}},
					{Platform: PlatformGemini, Models: []string{"gemini-3-flash-preview"}},
				},
			},
		},
	}
	acctRepo := groupModelsAccountRepoStub{
		byGroup: map[int64][]Account{
			1: {acctA, acctB, acctDisabled},
			2: {acctAG},
			3: {acctDirect},
		},
		errByID: map[int64]error{
			4: errors.New("db unavailable"),
		},
	}

	plaza := NewModelPlazaService(chRepo, nil, acctRepo, nil, pricingSvc, nil, nil)
	plaza.SetFollowClientCatalogProvider(groupModelsFollowClientStub{
		byGroup: map[int64][]UpstreamDeliverableModel{
			3: {
				{ID: "gpt-5.4", SupportedProtocols: []string{"responses"}, direct: true},
				{ID: "agg-only", SupportedProtocols: []string{"chat_completions"}, ContextLength: 64000},
			},
		},
	})

	groups := []Group{
		{ID: 1, Name: "Conflicts", Platform: PlatformOpenAI},
		{ID: 2, Name: "Gemini Mixed", Platform: PlatformGemini},
		{ID: 3, Name: "Mixed Follow Client", Platform: PlatformOpenAI},
		{ID: 4, Name: "Account Load Error", Platform: PlatformOpenAI},
	}
	res, err := plaza.ListGroupModels(context.Background(), groups)
	require.NoError(t, err)

	// Group 1: conflicts lock vision/reasoning/levels to nil; partial unknown keeps context/output nil (catalog 1M/128K > known 200K/32K).
	m1 := res[0].Models[0]
	require.Nil(t, m1.SupportsVision)
	require.Nil(t, m1.ReasoningSupported)
	require.Nil(t, m1.SupportedReasoningLevels)
	require.Nil(t, m1.RecommendedContextTokens)
	require.Nil(t, m1.MaxOutputTokens)

	// Group 2: Antigravity mixed scheduling account provides Gemini limits.
	m2 := res[1].Models[0]
	require.NotNil(t, m2.RecommendedContextTokens)
	require.Equal(t, int64(500000), *m2.RecommendedContextTokens)
	require.NotNil(t, m2.MaxOutputTokens)
	require.Equal(t, int64(32768), *m2.MaxOutputTokens)

	// Group 3: direct model in mixed follow-client group uses account metadata; aggregate-only uses catalog card.
	g3Models := make(map[string]GroupModelCatalogModel)
	for _, m := range res[2].Models {
		g3Models[m.Name] = m
	}
	require.Equal(t, int64(256000), *g3Models["gpt-5.4"].RecommendedContextTokens)
	require.Equal(t, int64(16384), *g3Models["gpt-5.4"].MaxOutputTokens)
	require.Equal(t, int64(64000), *g3Models["agg-only"].RecommendedContextTokens)

	// Group 4: ListByGroup error degrades gracefully to pricing catalog fallback.
	m4 := res[3].Models[0]
	require.NotNil(t, m4.RecommendedContextTokens)
	require.Equal(t, int64(1000000), *m4.RecommendedContextTokens)
}

func TestListGroupModelsChannelMappingAndCompositeRoutesPolicy(t *testing.T) {
	pricingJSON := []byte(`{
		"claude-sonnet-4-6": {
			"mode": "chat",
			"input_cost_per_token": 0.000003,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 200000,
			"max_output_tokens": 64000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gpt-5.6-sol": {
			"mode": "chat",
			"input_cost_per_token": 0.000002,
			"output_cost_per_token": 0.00001,
			"max_input_tokens": 400000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed

	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{
			{
				ID:       1,
				Name:     "mapped",
				Status:   StatusActive,
				GroupIDs: []int64{1},
				ModelMapping: map[string]map[string]string{
					PlatformAnthropic: {"demo-code": "claude-sonnet-4-6"},
				},
			},
		},
	}
	routeRepo := groupModelsCompositeRouteRepoStub{
		byGroup: map[int64][]CompositeModelRoute{
			2: {
				{
					GroupID:        2,
					PublicModel:    "alias-claude",
					MatchType:      CompositeRouteMatchExact,
					TargetPlatform: PlatformAnthropic,
					UpstreamModel:  "claude-sonnet-4-6",
					Endpoint:       CompositeRouteEndpointAny,
					Enabled:        true,
				},
				{
					GroupID:        2,
					PublicModel:    "alias-sol",
					MatchType:      CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI,
					UpstreamModel:  "gpt-5.6-sol",
					Endpoint:       CompositeRouteEndpointAny,
					Enabled:        true,
				},
				{
					GroupID:        2,
					PublicModel:    "alias-blocked",
					MatchType:      CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI,
					UpstreamModel:  "gpt-5.6-sol",
					Endpoint:       CompositeRouteEndpointAny,
					Enabled:        true,
				},
			},
			3: {
				{
					GroupID:        3,
					PublicModel:    "alias-sol",
					MatchType:      CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI,
					UpstreamModel:  "gpt-5.6-sol",
					Endpoint:       CompositeRouteEndpointAny,
					Enabled:        true,
				},
			},
		},
	}

	plaza := NewModelPlazaService(chRepo, nil, nil, routeRepo, pricingSvc, nil, nil)
	groups := []Group{
		{ID: 1, Name: "Channel Mapped", Platform: PlatformAnthropic},
		{
			ID:                          2,
			Name:                        "Composite Minimal Deny",
			Platform:                    PlatformComposite,
			ModelAllowlist:              GroupModelAllowlist{Enabled: true, Models: []string{"alias-claude", "alias-sol"}},
			MaxReasoningEffort:          "minimal",
			MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
		},
		{
			ID:                          3,
			Name:                        "Composite High Deny Ultra",
			Platform:                    PlatformComposite,
			MaxReasoningEffort:          "high",
			MaxReasoningEffortOverLimit: ReasoningEffortOverLimitDeny,
		},
	}

	res, err := plaza.ListGroupModels(context.Background(), groups)
	require.NoError(t, err)

	// Group 1: channel alias resolves capabilities from mapped target claude-sonnet-4-6.
	require.Len(t, res[0].Models, 1)
	require.Equal(t, "demo-code", res[0].Models[0].Name)
	require.Equal(t, int64(200000), *res[0].Models[0].RecommendedContextTokens)
	require.Equal(t, []string{"low", "medium", "high", "max"}, res[0].Models[0].SupportedReasoningLevels)

	// Group 2: Anthropic target maps minimal ceiling to low (keeps "low"); OpenAI target denies levels > minimal; allowlist drops alias-blocked.
	g2Models := make(map[string]GroupModelCatalogModel)
	for _, m := range res[1].Models {
		g2Models[m.Name] = m
	}
	require.Contains(t, g2Models, "alias-claude")
	require.Contains(t, g2Models, "alias-sol")
	require.NotContains(t, g2Models, "alias-blocked")
	require.Equal(t, []string{"low"}, g2Models["alias-claude"].SupportedReasoningLevels)
	// Matches ApplyReasoningEffortPolicy: ultra is not recognized by reasoningEffortRank, so it is not denied.
	require.NotNil(t, g2Models["alias-sol"].ReasoningSupported)
	require.True(t, *g2Models["alias-sol"].ReasoningSupported)
	require.Equal(t, []string{"ultra"}, g2Models["alias-sol"].SupportedReasoningLevels)

	// Group 3: high + deny removes xhigh and max, keeping ultra to stay aligned with ApplyReasoningEffortPolicy.
	require.Len(t, res[2].Models, 1)
	require.Equal(t, []string{"low", "medium", "high", "ultra"}, res[2].Models[0].SupportedReasoningLevels)
}

func TestFallbackFamilyReasoningLevelsAndPricingMetadataIsolation(t *testing.T) {
	fFalse := false

	// GPT-5 explicit negative flags strip corresponding tiers.
	gptLevels, known := fallbackFamilyReasoningLevels("gpt-5.4", &LiteLLMModelMetadata{
		SupportsLowReasoning:   &fFalse,
		SupportsXHighReasoning: &fFalse,
	})
	require.True(t, known)
	require.Equal(t, []string{"medium", "high"}, gptLevels)

	// Grok non-reasoning & media models.
	require.True(t, isNonDialogueCatalogModel("grok-imagine-image", nil))
	require.True(t, isNonDialogueCatalogModel("grok-video-1.5", nil))
	grokLevels, known := fallbackFamilyReasoningLevels("grok-3", nil)
	require.True(t, known)
	require.Empty(t, grokLevels)

	// Gemini 3+ tier models and fixed-tier suffix exclusion.
	levels, known := fallbackFamilyReasoningLevels("gemini-3-flash-preview", nil)
	require.True(t, known)
	require.Equal(t, []string{"minimal", "low", "medium", "high"}, levels)

	levels, known = fallbackFamilyReasoningLevels("gemini-3.1-pro-preview", nil)
	require.True(t, known)
	require.Equal(t, []string{"low", "medium", "high"}, levels)

	levels, known = fallbackFamilyReasoningLevels("gemini-4-carbon", nil)
	require.True(t, known)
	require.Equal(t, []string{"low", "medium", "high"}, levels)

	levels, known = fallbackFamilyReasoningLevels("gemini-3-pro-preview", nil)
	require.True(t, known)
	require.Equal(t, []string{"low", "high"}, levels)

	_, known = fallbackFamilyReasoningLevels("gemini-3.1-pro-high", nil)
	require.False(t, known)

	// DeepSeek pro matches comment and o-series enforces '-' boundary.
	levels, known = fallbackFamilyReasoningLevels("deepseek-pro", nil)
	require.True(t, known)
	require.Equal(t, []string{"low", "high", "max"}, levels)

	_, known = fallbackFamilyReasoningLevels("o10-experimental", nil)
	require.False(t, known)
	levels, known = fallbackFamilyReasoningLevels("o3-mini", nil)
	require.True(t, known)
	require.Equal(t, []string{"low", "medium", "high"}, levels)

	// reasoningLevelsFromCatalogFlags must not fabricate levels from only false flags.
	require.Nil(t, reasoningLevelsFromCatalogFlags(&LiteLLMModelMetadata{
		SupportsLowReasoning:   &fFalse,
		SupportsXHighReasoning: &fFalse,
	}))

	// Malformed optional display metadata in pricing JSON must NOT drop valid pricing entry.
	pricingJSON := []byte(`{
		"demo-priced": {
			"mode": "chat",
			"input_cost_per_token": 0.000001,
			"output_cost_per_token": 0.000002,
			"max_tokens": "bad-string",
			"supported_modalities": "not-an-array",
			"supports_vision": 123,
			"max_input_tokens": 128000
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed
	require.Contains(t, parsed, "demo-priced")
	require.InDelta(t, 0.000001, parsed["demo-priced"].InputCostPerToken, 1e-12)
	meta := pricingSvc.GetModelMetadata("demo-priced")
	require.NotNil(t, meta)
	require.Equal(t, int64(128000), meta.ContextWindow)
	require.Equal(t, int64(0), meta.MaxOutputTokens)
	require.Nil(t, meta.SupportsVision)
	require.Nil(t, meta.SupportedModalities)
}

func TestFollowClientCatalogOptionalBoolNullAndCoreDecodeFailure(t *testing.T) {
	// JSON null must decode to nil (unknown), never &false, in both pricing and follow-client paths.
	pricingJSON := []byte(`{
		"null-meta": {
			"mode": "chat",
			"input_cost_per_token": 0.000001,
			"output_cost_per_token": 0.000002,
			"supports_vision": null,
			"supports_reasoning": null
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed
	meta := pricingSvc.GetModelMetadata("null-meta")
	require.NotNil(t, meta)
	require.Nil(t, meta.SupportsVision)
	require.Nil(t, meta.SupportsReasoning)

	srvNull := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{
			"id":"null-card",
			"supported_protocols":["chat_completions"],
			"reasoning":null,
			"capabilities":{"vision":null,"reasoning":null}
		}]}`)
	}))
	defer srvNull.Close()

	syncer := NewFollowClientCatalogSync(nil)
	decoded, err := syncer.FetchUpstreamDeliverableCatalog(context.Background(), srvNull.URL, "k")
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.Nil(t, decoded[0].Reasoning)
	require.Nil(t, decoded[0].Capabilities)

	// Malformed core field (supported_protocols) must fail decode so fetchAccount retains previous snapshot.
	broken := false
	srvCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !broken {
			fmt.Fprint(w, `{"data":[{"id":"stable","supported_protocols":["chat_completions"]}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[
			{"id":"stable","supported_protocols":["chat_completions"]},
			{"id":"bad","supported_protocols":"not-an-array"}
		]}`)
	}))
	defer srvCore.Close()

	acct := newFollowClientProtocolTestAccount(srvCore.URL, true)
	prev, err := syncer.fetchAccount(context.Background(), acct, nil)
	require.NoError(t, err)
	require.Len(t, prev.models, 1)

	broken = true
	kept, err := syncer.fetchAccount(context.Background(), acct, prev)
	require.Error(t, err)
	require.NotNil(t, kept)
	require.Len(t, kept.models, 1)
	require.Equal(t, "stable", kept.models[0].ID)
	require.Equal(t, 1, kept.errors)
}

func TestListGroupModelsAccountConflictWithMissingAccountAndUnschedulableIsolation(t *testing.T) {
	tTrue := true
	fFalse := false

	// Missing/nil account sitting between conflicting accounts must NOT mask conflicts in any order.
	base := []accountMetadataCache{
		{
			account: &Account{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
			snapshot: &UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
				"gpt-5.4": {ID: "gpt-5.4", Reasoning: &tTrue, SupportedReasoningLevels: []string{"low"}, InputModalities: []string{"image"}},
			}},
		},
		{
			account: &Account{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
			snapshot: &UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
				"gpt-5.4": {ID: "gpt-5.4", Reasoning: nil, InputModalities: nil},
			}},
		},
		{
			account: &Account{ID: 3, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
			snapshot: &UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
				"gpt-5.4": {ID: "gpt-5.4", Reasoning: &fFalse, InputModalities: []string{"text"}},
			}},
		},
	}
	perms := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	for _, perm := range perms {
		ordered := []accountMetadataCache{base[perm[0]], base[perm[1]], base[perm[2]]}
		got, ok := resolveGroupAccountsModelMetadata(ordered, PlatformOpenAI, "gpt-5.4", "gpt-5.4")
		require.True(t, ok)
		require.True(t, got.reasoningConflict, "perm %v should report reasoningConflict", perm)
		require.True(t, got.levelsConflict, "perm %v should report levelsConflict", perm)
		require.True(t, got.inputModalitiesConflict, "perm %v should report inputModalitiesConflict", perm)
		require.Nil(t, got.meta.Reasoning)
		require.Nil(t, got.meta.SupportedReasoningLevels)
		require.Nil(t, got.meta.InputModalities)
	}

	// Empty levels intersection across declared reasoning=true accounts must lock levelsConflict even with nil account.
	levelBase := []accountMetadataCache{
		{
			account: &Account{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
			snapshot: &UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
				"gpt-5.4": {ID: "gpt-5.4", Reasoning: &tTrue, SupportedReasoningLevels: []string{"low"}},
			}},
		},
		{
			account: &Account{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
			snapshot: &UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
				"gpt-5.4": {ID: "gpt-5.4", Reasoning: nil},
			}},
		},
		{
			account: &Account{ID: 3, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
			snapshot: &UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
				"gpt-5.4": {ID: "gpt-5.4", Reasoning: &tTrue, SupportedReasoningLevels: []string{"high"}},
			}},
		},
	}
	for _, perm := range perms {
		ordered := []accountMetadataCache{levelBase[perm[0]], levelBase[perm[1]], levelBase[perm[2]]}
		got, ok := resolveGroupAccountsModelMetadata(ordered, PlatformOpenAI, "gpt-5.4", "gpt-5.4")
		require.True(t, ok)
		require.False(t, got.reasoningConflict)
		require.True(t, got.levelsConflict, "perm %v should report levelsConflict", perm)
		require.Nil(t, got.meta.SupportedReasoningLevels)
	}

	// Active+schedulable 128K/32K with active+unschedulable 8K/1K must yield exactly 128K/32K.
	acctOK := Account{ID: 10, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
	acctOK.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {ID: "gpt-5.4", ContextWindow: 128000, MaxOutputTokens: 32000},
		},
	})
	acctOff := Account{ID: 11, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: false, Extra: map[string]any{}}
	acctOff.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {ID: "gpt-5.4", ContextWindow: 8000, MaxOutputTokens: 1024},
		},
	})
	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{{
			ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{1},
			ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-5.4"}}},
		}},
	}
	acctRepo := groupModelsAccountRepoStub{byGroup: map[int64][]Account{1: {acctOK, acctOff}}}
	plaza := NewModelPlazaService(chRepo, nil, acctRepo, nil, nil, nil, nil)
	res, err := plaza.ListGroupModels(context.Background(), []Group{{ID: 1, Name: "G", Platform: PlatformOpenAI}})
	require.NoError(t, err)
	require.Equal(t, int64(128000), *res[0].Models[0].RecommendedContextTokens)
	require.Equal(t, int64(32000), *res[0].Models[0].MaxOutputTokens)

	// Mixed-scheduling Antigravity account must reject non-Gemini model lookup.
	acctAG := &Account{ID: 12, Platform: PlatformAntigravity, Status: StatusActive, Schedulable: true, Extra: map[string]any{"mixed_scheduling": true}}
	require.True(t, accountMatchesTargetPlatform(acctAG, PlatformGemini, "gemini-3-flash-preview"))
	require.False(t, accountMatchesTargetPlatform(acctAG, PlatformGemini, "gpt-5.4"))
}

func TestListGroupModelsMixedFollowClientDirectLimitsAndFollowClientExclusion(t *testing.T) {
	pricingJSON := []byte(`{
		"gpt-5.4": {
			"mode": "chat",
			"input_cost_per_token": 0.0000025,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 1000000,
			"max_output_tokens": 128000
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed

	// Follow-client account with stale small metadata must be ignored for direct supply.
	acctFollow := Account{
		ID:          1,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"api_key": "sk-follow"},
		Extra:       map[string]any{OpenAIFollowClientProtocolExtraKey: true},
	}
	acctFollow.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {ID: "gpt-5.4", ContextWindow: 4000, MaxOutputTokens: 512},
		},
	})
	acctDirectKnown := Account{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
	acctDirectKnown.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {ID: "gpt-5.4", ContextWindow: 200000, MaxOutputTokens: 32000},
		},
	})
	acctDirectUnknown := Account{ID: 3, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
	acctDirectUnknown.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{
		Models: map[string]UpstreamModelMetadata{
			"gpt-5.4": {ID: "gpt-5.4", ContextWindow: 0, MaxOutputTokens: 0},
		},
	})

	acctRepo := groupModelsAccountRepoStub{
		byGroup: map[int64][]Account{
			1: {acctFollow, acctDirectKnown, acctDirectUnknown},
			2: {acctFollow, acctDirectKnown},
		},
	}
	plaza := NewModelPlazaService(nil, nil, acctRepo, nil, pricingSvc, nil, nil)
	plaza.SetFollowClientCatalogProvider(groupModelsFollowClientStub{
		byGroup: map[int64][]UpstreamDeliverableModel{
			1: {{ID: "gpt-5.4", SupportedProtocols: []string{"responses"}, ContextLength: 500000, MaxOutputTokens: 128000, direct: true}},
			2: {{ID: "gpt-5.4", SupportedProtocols: []string{"responses"}, ContextLength: 500000, MaxOutputTokens: 128000, direct: true}},
		},
	})

	res, err := plaza.ListGroupModels(context.Background(), []Group{
		{ID: 1, Name: "Mixed Partial Unknown", Platform: PlatformOpenAI},
		{ID: 2, Name: "Mixed Known Smaller", Platform: PlatformOpenAI},
	})
	require.NoError(t, err)

	// Group 1: follow 128K + direct (32K, unknown) -> cleared to nil (and catalog 128K > 32K blocked).
	require.Nil(t, res[0].Models[0].RecommendedContextTokens)
	require.Nil(t, res[0].Models[0].MaxOutputTokens)

	// Group 2: follow 128K + direct 32K (follow-client stale 512 ignored) -> clamped to 32K / 200K.
	require.NotNil(t, res[1].Models[0].RecommendedContextTokens)
	require.Equal(t, int64(200000), *res[1].Models[0].RecommendedContextTokens)
	require.NotNil(t, res[1].Models[0].MaxOutputTokens)
	require.Equal(t, int64(32000), *res[1].Models[0].MaxOutputTokens)
}

func TestListGroupModelsCompositeCrossPlatformOverrideMultiEndpointWildcardAndPolicyModel(t *testing.T) {
	pricingJSON := []byte(`{
		"claude-sonnet-4-6": {
			"mode": "chat",
			"input_cost_per_token": 0.000003,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 200000,
			"max_output_tokens": 64000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gpt-5.4": {
			"mode": "chat",
			"input_cost_per_token": 0.0000025,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 400000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gpt-5.6-sol": {
			"mode": "chat",
			"input_cost_per_token": 0.000002,
			"output_cost_per_token": 0.00001,
			"max_input_tokens": 400000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed

	// Wildcard channel mapping (longest prefix wins, ignores wildcard target).
	ch := &Channel{
		ModelMapping: map[string]map[string]string{
			PlatformAnthropic: {
				"demo-*":      "gpt-5.4",
				"demo-code-*": "claude-sonnet-4-6",
				"demo-self-*": "*",
			},
		},
	}
	require.Equal(t, "claude-sonnet-4-6", channelModelMappingTarget(ch, PlatformAnthropic, "demo-code-v1"))
	require.Equal(t, "gpt-5.4", channelModelMappingTarget(ch, PlatformAnthropic, "demo-chat"))
	require.Equal(t, "", channelModelMappingTarget(ch, PlatformAnthropic, "demo-self-1"))

	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{{
			ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{1},
			ModelPricing: []ChannelModelPricing{
				{Platform: PlatformOpenAI, Models: []string{"demo-override"}},
			},
		}},
	}
	routeRepo := groupModelsCompositeRouteRepoStub{
		byGroup: map[int64][]CompositeModelRoute{
			1: {
				// EndpointAny overrides channel openai model to anthropic -> single anthropic row, no ghost openai row.
				{
					GroupID: 1, PublicModel: "demo-override", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-sonnet-4-6",
					Endpoint: CompositeRouteEndpointAny, Enabled: true,
				},
				// Same public model routed per endpoint to openai & anthropic -> two rows with distinct capabilities.
				{
					GroupID: 1, PublicModel: "dual-model", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.4",
					Endpoint: CompositeRouteEndpointChatCompletions, Enabled: true,
				},
				{
					GroupID: 1, PublicModel: "dual-model", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-sonnet-4-6",
					Endpoint: CompositeRouteEndpointMessages, Enabled: true,
				},
			},
			2: {
				// Policy mapping targets rewritten upstream model name gpt-5.6-sol.
				{
					GroupID: 2, PublicModel: "alias-sol", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.6-sol",
					Endpoint: CompositeRouteEndpointAny, Enabled: true,
				},
			},
		},
	}

	plaza := NewModelPlazaService(chRepo, nil, nil, routeRepo, pricingSvc, nil, nil)
	res, err := plaza.ListGroupModels(context.Background(), []Group{
		{ID: 1, Name: "Composite Routing", Platform: PlatformComposite},
		{
			ID:       2,
			Name:     "Composite Upstream Policy",
			Platform: PlatformComposite,
			ReasoningEffortMappings: []ReasoningEffortMapping{
				{From: "high", To: ReasoningEffortMappingDeny, MatchType: "exact", Model: "gpt-5.6-sol"},
			},
		},
	})
	require.NoError(t, err)

	// Group 1 assertions.
	require.Len(t, res[0].Models, 3)
	type key struct{ name, platform string }
	g1 := make(map[key]GroupModelCatalogModel, len(res[0].Models))
	for _, m := range res[0].Models {
		g1[key{m.Name, m.Platform}] = m
	}
	require.NotContains(t, g1, key{"demo-override", PlatformOpenAI})
	ov, ok := g1[key{"demo-override", PlatformAnthropic}]
	require.True(t, ok)
	require.Equal(t, int64(200000), *ov.RecommendedContextTokens)

	dualOpenAI, ok := g1[key{"dual-model", PlatformOpenAI}]
	require.True(t, ok)
	require.Equal(t, int64(400000), *dualOpenAI.RecommendedContextTokens)
	require.Equal(t, []string{CompositeRouteEndpointChatCompletions}, dualOpenAI.SupportedProtocols)

	dualAnthropic, ok := g1[key{"dual-model", PlatformAnthropic}]
	require.True(t, ok)
	require.Equal(t, int64(200000), *dualAnthropic.RecommendedContextTokens)
	require.Equal(t, []string{CompositeRouteEndpointMessages}, dualAnthropic.SupportedProtocols)

	// Group 2 assertion: high is denied because policyModel is rewritten upstream name gpt-5.6-sol.
	require.Len(t, res[1].Models, 1)
	require.NotContains(t, res[1].Models[0].SupportedReasoningLevels, "high")
	require.Contains(t, res[1].Models[0].SupportedReasoningLevels, "medium")
}

func TestListGroupModels_PartialUnknownDoesNotOverrideExplicitDenialOrSubset(t *testing.T) {
	// Account A explicitly denies reasoning and vision; Account B is an incomplete snapshot with only context window.
	// Catalog/family fallback must NOT overwrite Account A's explicit denial with positive capabilities.
	pricingJSON := []byte(`{
		"gpt-5.4": {
			"mode": "chat",
			"input_cost_per_token": 0.0000025,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 400000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gpt-5.2": {
			"mode": "chat",
			"input_cost_per_token": 0.000002,
			"output_cost_per_token": 0.00001,
			"max_input_tokens": 400000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed

	mkAcct := func(id int64, models map[string]UpstreamModelMetadata) Account {
		acct := Account{ID: id, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Extra: map[string]any{}}
		acct.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: models})
		return acct
	}

	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{{
			ID: 1, Name: "ch", Status: StatusActive, GroupIDs: []int64{1, 2},
			ModelPricing: []ChannelModelPricing{
				{Platform: PlatformOpenAI, Models: []string{"gpt-5.4", "gpt-5.2"}},
			},
		}},
	}
	acctRepo := groupModelsAccountRepoStub{
		byGroup: map[int64][]Account{
			1: {
				mkAcct(10, map[string]UpstreamModelMetadata{
					"gpt-5.4": {
						ID:              "gpt-5.4",
						ContextWindow:   256000,
						MaxOutputTokens: 64000,
						Reasoning:       boolPtr(false),
						InputModalities: []string{"text"},
					},
				}),
				mkAcct(11, map[string]UpstreamModelMetadata{
					"gpt-5.4": {
						ID:            "gpt-5.4",
						ContextWindow: 256000,
					},
				}),
			},
			2: {
				mkAcct(20, map[string]UpstreamModelMetadata{
					"gpt-5.2": {
						ID:                       "gpt-5.2",
						ContextWindow:            256000,
						MaxOutputTokens:          64000,
						Reasoning:                boolPtr(true),
						SupportedReasoningLevels: []string{"low", "medium"},
					},
				}),
				mkAcct(21, map[string]UpstreamModelMetadata{
					"gpt-5.2": {
						ID:            "gpt-5.2",
						ContextWindow: 256000,
					},
				}),
			},
		},
	}

	plaza := NewModelPlazaService(chRepo, nil, acctRepo, nil, pricingSvc, nil, nil)
	res, err := plaza.ListGroupModels(context.Background(), []Group{
		{ID: 1, Name: "Explicit Denial + Partial Unknown", Platform: PlatformOpenAI},
		{ID: 2, Name: "Known Subset + Partial Unknown", Platform: PlatformOpenAI},
	})
	require.NoError(t, err)

	// Group 1: gpt-5.4 must NOT get vision=true or reasoning levels from catalog/family fallback.
	var g1Model GroupModelCatalogModel
	for _, m := range res[0].Models {
		if m.Name == "gpt-5.4" {
			g1Model = m
		}
	}
	require.Nil(t, g1Model.SupportsVision)
	require.Nil(t, g1Model.ReasoningSupported)
	require.Empty(t, g1Model.SupportedReasoningLevels)

	// Group 2: gpt-5.2 must NOT backfill broader GPT family levels (e.g. high/xhigh) when one account only declared [low, medium].
	var g2Model GroupModelCatalogModel
	for _, m := range res[1].Models {
		if m.Name == "gpt-5.2" {
			g2Model = m
		}
	}
	require.Empty(t, g2Model.SupportedReasoningLevels)
}

func TestListGroupModels_CompositeMediaRoutesSecondaryChannelMappingAndSamePlatformMultiTarget(t *testing.T) {
	pricingJSON := []byte(`{
		"gpt-5.4": {
			"mode": "chat",
			"input_cost_per_token": 0.0000025,
			"output_cost_per_token": 0.000015,
			"max_input_tokens": 400000,
			"max_output_tokens": 128000,
			"supports_vision": true,
			"supports_reasoning": true
		},
		"gpt-5.2": {
			"mode": "chat",
			"input_cost_per_token": 0.000002,
			"output_cost_per_token": 0.00001,
			"max_input_tokens": 200000,
			"max_output_tokens": 64000,
			"supports_vision": false,
			"supports_reasoning": true
		}
	}`)
	pricingSvc := NewPricingService(nil, nil)
	parsed, err := pricingSvc.parsePricingData(pricingJSON)
	require.NoError(t, err)
	pricingSvc.pricingData = parsed
	chRepo := groupModelsChannelRepoStub{
		channels: []Channel{{
			ID: 1, Name: "ch-a", Status: StatusActive, GroupIDs: []int64{1, 2},
			ModelPricing: []ChannelModelPricing{
				{Platform: PlatformOpenAI, Models: []string{"wild-chat"}},
			},
			ModelMapping: map[string]map[string]string{
				PlatformOpenAI: {
					"provider-alias": "gpt-5.4",
					"wild-*":         "gpt-5.2",
				},
			},
		}},
	}
	routeRepo := groupModelsCompositeRouteRepoStub{
		byGroup: map[int64][]CompositeModelRoute{
			1: {
				// Media-only exact routes (images & embeddings) must remain visible with nil dialogue capabilities.
				{
					GroupID: 1, PublicModel: "image-alias", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-image-1",
					Endpoint: CompositeRouteEndpointImages, Enabled: true,
				},
				{
					GroupID: 1, PublicModel: "embed-alias", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "custom-embed-v1",
					Endpoint: CompositeRouteEndpointEmbeddings, Enabled: true,
				},
				// Composite rewrite demo-code -> provider-alias, then channel maps provider-alias -> gpt-5.4.
				// Policy denies high on provider-alias (rewritten composite target, before channel mapping).
				{
					GroupID: 1, PublicModel: "demo-code", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "provider-alias",
					Endpoint: CompositeRouteEndpointAny, Enabled: true,
				},
				// Same-platform multi-endpoint routes pointing to two distinct upstream models -> conservative merge.
				{
					GroupID: 1, PublicModel: "split-openai", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.4",
					Endpoint: CompositeRouteEndpointChatCompletions, Enabled: true,
				},
				{
					GroupID: 1, PublicModel: "split-openai", MatchType: CompositeRouteMatchExact,
					TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.2",
					Endpoint: CompositeRouteEndpointResponses, Enabled: true,
				},
			},
		},
	}

	plaza := NewModelPlazaService(chRepo, nil, nil, routeRepo, pricingSvc, nil, nil)
	res, err := plaza.ListGroupModels(context.Background(), []Group{
		{
			ID:       1,
			Name:     "Composite Advanced",
			Platform: PlatformComposite,
			ReasoningEffortMappings: []ReasoningEffortMapping{
				{From: "high", To: ReasoningEffortMappingDeny, MatchType: "exact", Model: "provider-alias"},
			},
		},
		{
			ID:       2,
			Name:     "Non-Overlapping Wildcard E2E",
			Platform: PlatformOpenAI,
		},
	})
	require.NoError(t, err)

	byName := make(map[string]GroupModelCatalogModel, len(res[0].Models))
	for _, m := range res[0].Models {
		byName[m.Name] = m
	}

	// Media/embedding routes appear with nil dialogue capabilities and no fabricated text protocols.
	img, ok := byName["image-alias"]
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, img.Platform)
	require.Empty(t, img.SupportedProtocols)
	require.Nil(t, img.RecommendedContextTokens)
	require.Nil(t, img.MaxOutputTokens)
	require.Nil(t, img.SupportsVision)
	require.Nil(t, img.ReasoningSupported)

	emb, ok := byName["embed-alias"]
	require.True(t, ok)
	require.Equal(t, PlatformOpenAI, emb.Platform)
	require.Empty(t, emb.SupportedProtocols)
	require.Nil(t, emb.RecommendedContextTokens)

	// Composite -> channel secondary mapping resolves gpt-5.4 metadata while preserving policyModel=provider-alias.
	demo, ok := byName["demo-code"]
	require.True(t, ok)
	require.NotNil(t, demo.RecommendedContextTokens)
	require.Equal(t, int64(400000), *demo.RecommendedContextTokens)
	require.NotNil(t, demo.SupportsVision)
	require.True(t, *demo.SupportsVision)
	require.NotContains(t, demo.SupportedReasoningLevels, "high")
	require.Contains(t, demo.SupportedReasoningLevels, "medium")

	// Same-platform multi-endpoint merge: min context=200K, min output=64K, vision conflict=nil, shared reasoning levels preserved.
	split, ok := byName["split-openai"]
	require.True(t, ok)
	require.NotNil(t, split.RecommendedContextTokens)
	require.Equal(t, int64(200000), *split.RecommendedContextTokens)
	require.NotNil(t, split.MaxOutputTokens)
	require.Equal(t, int64(64000), *split.MaxOutputTokens)
	require.Nil(t, split.SupportsVision)
	require.NotNil(t, split.ReasoningSupported)
	require.True(t, *split.ReasoningSupported)
	require.NotEmpty(t, split.SupportedReasoningLevels)

	// Group 2: valid non-overlapping wildcard channel mapping resolves gpt-5.2 metadata end-to-end.
	g2ByName := make(map[string]GroupModelCatalogModel, len(res[1].Models))
	for _, m := range res[1].Models {
		g2ByName[m.Name] = m
	}
	wildChat, ok := g2ByName["wild-chat"]
	require.True(t, ok)
	require.NotNil(t, wildChat.RecommendedContextTokens)
	require.Equal(t, int64(200000), *wildChat.RecommendedContextTokens)
	require.NotNil(t, wildChat.SupportsVision)
	require.False(t, *wildChat.SupportsVision)
}
