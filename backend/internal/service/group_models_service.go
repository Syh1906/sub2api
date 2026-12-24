package service

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
)

// GroupModelCatalogModel 描述单个分组下可供用户查看的模型及客户端配置参数。
// 能力字段采用指针三态：nil 表示未知，false 表示明确不支持，true 表示明确支持。
type GroupModelCatalogModel struct {
	Name                     string
	Platform                 string
	SupportedProtocols       []string
	RecommendedContextTokens *int64
	MaxOutputTokens          *int64
	ReasoningSupported       *bool
	SupportedReasoningLevels []string
	SupportsVision           *bool
}

// GroupModelCatalogGroup 描述面向用户的单个可见分组及其组内模型对照信息。
type GroupModelCatalogGroup struct {
	ID                        int64
	Name                      string
	Description               string
	I18n                      GroupI18n
	Platform                  string
	SubscriptionType          string
	IsExclusive               bool
	RateMultiplier            float64
	PeakRateEnabled           bool
	PeakStart                 string
	PeakEnd                   string
	PeakRateMultiplier        float64
	PeakFactor                float64
	AllowMessagesDispatch     bool
	ClaudeCodeOnly            bool
	AllowBatchImageGeneration bool
	Models                    []GroupModelCatalogModel
}

var canonicalReasoningLevelOrder = []string{
	"none",
	"minimal",
	"low",
	"medium",
	"high",
	"xhigh",
	"max",
	"ultra",
}

var canonicalReasoningLevelRank = func() map[string]int {
	rank := make(map[string]int, len(canonicalReasoningLevelOrder))
	for i, lvl := range canonicalReasoningLevelOrder {
		rank[lvl] = i
	}
	return rank
}()

type groupModelTarget struct {
	targetPlatform  string
	targetModel     string
	policyModel     string
	nonDialogueOnly bool
}

type accountMetadataCache struct {
	account  *Account
	snapshot *UpstreamModelMetadataSnapshot
}

type groupAccountModelMetadata struct {
	meta                    UpstreamModelMetadata
	reasoningConflict       bool
	levelsConflict          bool
	hasKnownLevels          bool
	inputModalitiesConflict bool
	hasVisionTrue           bool
	hasVisionFalse          bool
	hasReasoningTrue        bool
	hasReasoningFalse       bool
	minKnownContext         int64
	minKnownOutput          int64
	contextPartialUnknown   bool
	maxOutPartialUnknown    bool
}

type capabilityLocks struct {
	visionConflict    bool
	reasoningConflict bool
	levelsConflict    bool
	minKnownContext   int64
	minKnownOutput    int64
}

// ListGroupModels 按调用方提供的可见分组列表聚合组内模型与客户端配置参数。
// 保留当前暂无发布模型的可见分组，避免与分组可用列表脱节。
func (s *ModelPlazaService) ListGroupModels(ctx context.Context, groups []Group) ([]GroupModelCatalogGroup, error) {
	return s.listGroupModelsAt(ctx, groups, time.Now())
}

func (s *ModelPlazaService) listGroupModelsAt(ctx context.Context, groups []Group, now time.Time) ([]GroupModelCatalogGroup, error) {
	if len(groups) == 0 {
		return []GroupModelCatalogGroup{}, nil
	}

	var channels []Channel
	if s.channelRepo != nil {
		var err error
		channels, err = s.sortedChannels(ctx)
		if err != nil {
			return nil, err
		}
	}

	byGroup := make(map[int64]*GroupModelCatalogGroup, len(groups))
	groupEnt := make(map[int64]*Group, len(groups))
	order := make([]int64, 0, len(groups))
	for i := range groups {
		g := &groups[i]
		if _, exists := byGroup[g.ID]; exists {
			continue
		}
		byGroup[g.ID] = &GroupModelCatalogGroup{
			ID:                        g.ID,
			Name:                      g.Name,
			Description:               g.Description,
			I18n:                      g.I18n,
			Platform:                  g.Platform,
			SubscriptionType:          g.SubscriptionType,
			IsExclusive:               g.IsExclusive,
			RateMultiplier:            g.RateMultiplier,
			PeakRateEnabled:           g.PeakRateEnabled,
			PeakStart:                 g.PeakStart,
			PeakEnd:                   g.PeakEnd,
			PeakRateMultiplier:        g.PeakRateMultiplier,
			PeakFactor:                g.PeakMultiplierAt(now),
			AllowMessagesDispatch:     g.AllowMessagesDispatch,
			ClaudeCodeOnly:            g.ClaudeCodeOnly,
			AllowBatchImageGeneration: g.AllowBatchImageGeneration,
			Models:                    []GroupModelCatalogModel{},
		}
		groupEnt[g.ID] = g
		order = append(order, g.ID)
	}

	type modelKey struct {
		platform string
		name     string
	}
	type channelModelEntry struct {
		platform    string
		targetModel string
	}
	modelIdx := make(map[int64]map[modelKey]int, len(order))
	modelTargets := make(map[int64]map[modelKey][]groupModelTarget, len(order))
	groupChannels := make(map[int64][]*Channel, len(order))
	compositeChannelEntries := make(map[int64]map[string][]channelModelEntry)
	compositeCandidateOrder := make(map[int64][]string)
	compositeCandidateSeen := make(map[int64]map[string]struct{})
	addCompositeCandidate := func(gid int64, name string) {
		if name == "" {
			return
		}
		seen := compositeCandidateSeen[gid]
		if seen == nil {
			seen = make(map[string]struct{})
			compositeCandidateSeen[gid] = seen
		}
		if _, exists := seen[name]; exists {
			return
		}
		seen[name] = struct{}{}
		compositeCandidateOrder[gid] = append(compositeCandidateOrder[gid], name)
	}

	for i := range channels {
		ch := &channels[i]
		if ch.Status != StatusActive {
			continue
		}
		ch.normalizeBillingModelSource()
		supported := ch.SupportedModels()
		for _, gid := range ch.GroupIDs {
			g := groupEnt[gid]
			pg, ok := byGroup[gid]
			if !ok || g == nil {
				continue
			}
			groupChannels[gid] = append(groupChannels[gid], ch)
			idx := modelIdx[gid]
			if idx == nil {
				idx = make(map[modelKey]int, len(supported))
				modelIdx[gid] = idx
				modelTargets[gid] = make(map[modelKey][]groupModelTarget, len(supported))
			}
			for j := range supported {
				m := supported[j]
				if pg.Platform == PlatformComposite {
					if !isConcreteRequestPlatform(m.Platform) {
						continue
					}
				} else if m.Platform != pg.Platform {
					continue
				}
				if !g.ModelAllowlist.Allows(m.Name) {
					continue
				}
				targetModel := channelModelMappingTarget(ch, m.Platform, m.Name)
				if targetModel == "" {
					targetModel = m.Name
				}
				if pg.Platform == PlatformComposite {
					addCompositeCandidate(gid, m.Name)
					byName := compositeChannelEntries[gid]
					if byName == nil {
						byName = make(map[string][]channelModelEntry)
						compositeChannelEntries[gid] = byName
					}
					alreadyHas := false
					for _, ce := range byName[m.Name] {
						if ce.platform == m.Platform {
							alreadyHas = true
							break
						}
					}
					if !alreadyHas {
						byName[m.Name] = append(byName[m.Name], channelModelEntry{
							platform:    m.Platform,
							targetModel: targetModel,
						})
					}
					continue
				}
				key := modelKey{platform: m.Platform, name: m.Name}
				if _, seen := idx[key]; seen {
					continue
				}
				idx[key] = len(pg.Models)
				modelTargets[gid][key] = []groupModelTarget{{
					targetPlatform: m.Platform,
					targetModel:    targetModel,
					policyModel:    m.Name,
				}}
				pg.Models = append(pg.Models, GroupModelCatalogModel{
					Name:     m.Name,
					Platform: m.Platform,
				})
			}
		}
	}

	// follow-client 分组以动态目录快照为唯一来源，并保留上游返回的模型能力字段。
	followClientCards := make(map[int64]map[string]UpstreamDeliverableModel)
	followClientHasDirect := make(map[int64]bool)
	if s.followClientCatalog != nil {
		for _, gid := range order {
			g := groupEnt[gid]
			pg := byGroup[gid]
			if g == nil || pg == nil {
				continue
			}
			sellable, ok := s.followClientCatalog.FollowClientCatalogSellableModels(ctx, g)
			if !ok {
				continue
			}
			cards := make(map[string]UpstreamDeliverableModel, len(sellable))
			synced := make([]GroupModelCatalogModel, 0, len(sellable))
			hasDirect := false
			for _, item := range sellable {
				cards[item.ID] = item
				if item.direct {
					hasDirect = true
				}
				synced = append(synced, GroupModelCatalogModel{
					Name:               item.ID,
					Platform:           g.Platform,
					SupportedProtocols: slices.Clone(item.SupportedProtocols),
				})
			}
			pg.Models = synced
			followClientCards[gid] = cards
			followClientHasDirect[gid] = hasDirect
		}
	}

	allEndpoints := []string{
		CompositeRouteEndpointChatCompletions,
		CompositeRouteEndpointResponses,
		CompositeRouteEndpointMessages,
		CompositeRouteEndpointGemini,
	}

	out := make([]GroupModelCatalogGroup, 0, len(order))
	for _, gid := range order {
		g := groupEnt[gid]
		pg := byGroup[gid]
		if g == nil || pg == nil {
			continue
		}

		cards := followClientCards[gid]
		if g.Platform == PlatformComposite && cards == nil {
			var compositeRoutes []CompositeModelRoute
			if s.compositeRouteRepo != nil {
				routes, err := s.compositeRouteRepo.ListByGroup(ctx, gid, false)
				if err != nil {
					slog.Warn("group_models_composite_routes_failed", "group_id", gid, "error", err)
				} else {
					compositeRoutes = routes
					for _, r := range compositeRoutes {
						if !r.Enabled || r.MatchType != CompositeRouteMatchExact {
							continue
						}
						id := strings.TrimSpace(r.PublicModel)
						if id == "" || !g.ModelAllowlist.Allows(id) {
							continue
						}
						addCompositeCandidate(gid, id)
					}
				}
			}

			if modelTargets[gid] == nil {
				modelTargets[gid] = make(map[modelKey][]groupModelTarget)
			}
			pg.Models = pg.Models[:0]
			for _, publicName := range compositeCandidateOrder[gid] {
				chanEntries := compositeChannelEntries[gid][publicName]
				protocolsByPlatform := make(map[string][]string)
				targetsByPlatform := make(map[string][]groupModelTarget)
				allEndpointsMatchedRoute := true

				for _, endpoint := range allEndpoints {
					if route, ok := matchCompositeRoute(compositeRoutes, publicName, endpoint); ok {
						targetPlatform := strings.TrimSpace(route.TargetPlatform)
						upstreamModel := strings.TrimSpace(route.UpstreamModel)
						if upstreamModel == "" {
							upstreamModel = publicName
						}
						if !isConcreteRequestPlatform(targetPlatform) || nonTextModel(upstreamModel) {
							continue
						}
						if !slices.Contains(TextModelProtocols(g, targetPlatform, publicName), endpoint) {
							continue
						}
						targetModel := upstreamModel
						if mapped := resolveGroupChannelModelMapping(groupChannels[gid], targetPlatform, upstreamModel); mapped != "" {
							targetModel = mapped
						}
						protocolsByPlatform[targetPlatform] = append(protocolsByPlatform[targetPlatform], endpoint)
						targetsByPlatform[targetPlatform] = appendUniqueGroupModelTarget(targetsByPlatform[targetPlatform], groupModelTarget{
							targetPlatform: targetPlatform,
							targetModel:    targetModel,
							policyModel:    upstreamModel,
						})
						continue
					}
					allEndpointsMatchedRoute = false
					for _, ce := range chanEntries {
						if !slices.Contains(TextModelProtocols(g, ce.platform, publicName), endpoint) {
							continue
						}
						protocolsByPlatform[ce.platform] = append(protocolsByPlatform[ce.platform], endpoint)
						targetsByPlatform[ce.platform] = appendUniqueGroupModelTarget(targetsByPlatform[ce.platform], groupModelTarget{
							targetPlatform: ce.platform,
							targetModel:    ce.targetModel,
							policyModel:    publicName,
						})
					}
				}

				if len(protocolsByPlatform) == 0 {
					// 保留渠道中的非对话模型以及仅通过非对话端点（images/embeddings）或非对话目标发布的精确复合路由。
					nonTextByPlatform := make(map[string]groupModelTarget)
					for _, r := range compositeRoutes {
						if !r.Enabled || r.MatchType != CompositeRouteMatchExact {
							continue
						}
						if !strings.EqualFold(strings.TrimSpace(r.PublicModel), publicName) {
							continue
						}
						targetPlatform := strings.TrimSpace(r.TargetPlatform)
						if !isConcreteRequestPlatform(targetPlatform) {
							continue
						}
						upstreamModel := strings.TrimSpace(r.UpstreamModel)
						if upstreamModel == "" {
							upstreamModel = publicName
						}
						isMediaEndpoint := r.Endpoint == CompositeRouteEndpointImages || r.Endpoint == CompositeRouteEndpointEmbeddings
						if !isMediaEndpoint && !nonTextModel(upstreamModel) {
							continue
						}
						if _, exists := nonTextByPlatform[targetPlatform]; exists {
							continue
						}
						targetModel := upstreamModel
						if mapped := resolveGroupChannelModelMapping(groupChannels[gid], targetPlatform, upstreamModel); mapped != "" {
							targetModel = mapped
						}
						nonTextByPlatform[targetPlatform] = groupModelTarget{
							targetPlatform:  targetPlatform,
							targetModel:     targetModel,
							policyModel:     upstreamModel,
							nonDialogueOnly: true,
						}
					}
					if !allEndpointsMatchedRoute {
						for _, ce := range chanEntries {
							if !nonTextModel(publicName) && !nonTextModel(ce.targetModel) {
								continue
							}
							if _, exists := nonTextByPlatform[ce.platform]; exists {
								continue
							}
							nonTextByPlatform[ce.platform] = groupModelTarget{
								targetPlatform:  ce.platform,
								targetModel:     ce.targetModel,
								policyModel:     publicName,
								nonDialogueOnly: true,
							}
						}
					}
					if len(nonTextByPlatform) > 0 {
						platforms := make([]string, 0, len(nonTextByPlatform))
						for p := range nonTextByPlatform {
							platforms = append(platforms, p)
						}
						sort.Strings(platforms)
						for _, p := range platforms {
							key := modelKey{platform: p, name: publicName}
							modelTargets[gid][key] = []groupModelTarget{nonTextByPlatform[p]}
							pg.Models = append(pg.Models, GroupModelCatalogModel{
								Name:     publicName,
								Platform: p,
							})
						}
					}
					continue
				}

				platforms := make([]string, 0, len(protocolsByPlatform))
				for p := range protocolsByPlatform {
					platforms = append(platforms, p)
				}
				sort.Strings(platforms)
				for _, p := range platforms {
					key := modelKey{platform: p, name: publicName}
					modelTargets[gid][key] = targetsByPlatform[p]
					pg.Models = append(pg.Models, GroupModelCatalogModel{
						Name:               publicName,
						Platform:           p,
						SupportedProtocols: protocolsByPlatform[p],
					})
				}
			}
		}

		sort.SliceStable(pg.Models, func(i, j int) bool {
			if pg.Models[i].Name != pg.Models[j].Name {
				return pg.Models[i].Name < pg.Models[j].Name
			}
			return pg.Models[i].Platform < pg.Models[j].Platform
		})

		var groupAccounts []accountMetadataCache
		if len(pg.Models) > 0 && (cards == nil || followClientHasDirect[gid]) && s.accountRepo != nil {
			loaded, err := s.accountRepo.ListByGroup(ctx, gid)
			if err != nil {
				slog.Warn("group_models_accounts_failed", "group_id", gid, "error", err)
			} else {
				active := filterActiveSchedulableAccounts(loaded)
				if cards != nil {
					active = filterDirectAccounts(active)
				}
				groupAccounts = buildAccountMetadataCaches(active)
			}
		}

		targetsMap := modelTargets[gid]
		for j := range pg.Models {
			m := &pg.Models[j]
			targets := []groupModelTarget{{targetPlatform: m.Platform, targetModel: m.Name, policyModel: m.Name}}
			if targetsMap != nil {
				if existing, ok := targetsMap[modelKey{platform: m.Platform, name: m.Name}]; ok && len(existing) > 0 {
					targets = existing
				}
			}
			if targets[0].nonDialogueOnly {
				continue
			}
			if len(m.SupportedProtocols) == 0 {
				m.SupportedProtocols = TextModelProtocols(g, targets[0].targetPlatform, m.Name)
			}
			var upstreamCard *UpstreamDeliverableModel
			if cards != nil {
				if card, ok := cards[m.Name]; ok {
					upstreamCard = &card
				}
			}
			var acctCaches []accountMetadataCache
			if cards == nil || (upstreamCard != nil && upstreamCard.direct) {
				acctCaches = groupAccounts
			}
			s.populateGroupModelCapabilities(g, m, targets, upstreamCard, acctCaches)
		}
		out = append(out, *pg)
	}
	return out, nil
}

func appendUniqueGroupModelTarget(dst []groupModelTarget, item groupModelTarget) []groupModelTarget {
	for _, existing := range dst {
		if existing == item {
			return dst
		}
	}
	return append(dst, item)
}

func filterDirectAccounts(accounts []Account) []Account {
	if len(accounts) == 0 {
		return nil
	}
	out := make([]Account, 0, len(accounts))
	for i := range accounts {
		if accounts[i].IsOpenAIFollowClientProtocolEnabled() {
			continue
		}
		out = append(out, accounts[i])
	}
	return out
}

func resolveGroupChannelModelMapping(channels []*Channel, platform, modelName string) string {
	for _, ch := range channels {
		if mapped := channelModelMappingTarget(ch, platform, modelName); mapped != "" {
			return mapped
		}
	}
	return ""
}

func channelModelMappingTarget(ch *Channel, platform, displayName string) string {
	if ch == nil || len(ch.ModelMapping) == 0 {
		return ""
	}
	mapping := ch.ModelMapping[platform]
	if len(mapping) == 0 {
		return ""
	}
	resolve := func(target string) string {
		trimmed := strings.TrimSpace(target)
		if trimmed == "" {
			return ""
		}
		if _, wild := splitWildcardSuffix(trimmed); wild {
			return ""
		}
		return trimmed
	}
	if raw, ok := mapping[displayName]; ok {
		if target := resolve(raw); target != "" {
			return target
		}
	}
	var bestKey string
	var bestTarget string
	for src, raw := range mapping {
		if _, wild := splitWildcardSuffix(src); wild {
			continue
		}
		if !strings.EqualFold(src, displayName) {
			continue
		}
		target := resolve(raw)
		if target == "" {
			continue
		}
		if bestKey == "" || src < bestKey {
			bestKey = src
			bestTarget = target
		}
	}
	if bestTarget != "" {
		return bestTarget
	}

	// 精确未命中时回退通配符源键：最长前缀优先，同长度按字典序确定性选取（避免短前缀掩盖长前缀通配目标）。
	lowerName := strings.ToLower(displayName)
	bestPrefixLen := -1
	var bestWildKey, bestRaw string
	for src, raw := range mapping {
		prefix, wild := splitWildcardSuffix(src)
		if !wild {
			continue
		}
		lowerPrefix := strings.ToLower(prefix)
		if !strings.HasPrefix(lowerName, lowerPrefix) {
			continue
		}
		if len(lowerPrefix) > bestPrefixLen || (len(lowerPrefix) == bestPrefixLen && (bestWildKey == "" || src < bestWildKey)) {
			bestPrefixLen = len(lowerPrefix)
			bestWildKey = src
			bestRaw = raw
		}
	}
	if bestPrefixLen < 0 {
		return ""
	}
	return resolve(bestRaw)
}

func filterActiveSchedulableAccounts(accounts []Account) []Account {
	if len(accounts) == 0 {
		return nil
	}
	active := make([]Account, 0, len(accounts))
	for i := range accounts {
		if accounts[i].Status == StatusActive && accounts[i].Schedulable {
			active = append(active, accounts[i])
		}
	}
	return active
}

func buildAccountMetadataCaches(accounts []Account) []accountMetadataCache {
	if len(accounts) == 0 {
		return nil
	}
	caches := make([]accountMetadataCache, 0, len(accounts))
	for i := range accounts {
		acct := &accounts[i]
		caches = append(caches, accountMetadataCache{
			account:  acct,
			snapshot: acct.GetUpstreamModelMetadataSnapshot(),
		})
	}
	return caches
}

func accountMatchesTargetPlatform(acct *Account, targetPlatform, modelID string) bool {
	if targetPlatform == "" || targetPlatform == PlatformComposite {
		return true
	}
	return codexAccountServesPlatformModel(acct, targetPlatform, modelID)
}

func (s *ModelPlazaService) populateGroupModelCapabilities(
	group *Group,
	model *GroupModelCatalogModel,
	targets []groupModelTarget,
	upstreamCard *UpstreamDeliverableModel,
	groupAccounts []accountMetadataCache,
) {
	if model == nil || len(targets) == 0 {
		return
	}
	if len(targets) == 1 {
		s.populateSingleTargetCapabilities(group, model, targets[0], upstreamCard, groupAccounts)
		return
	}

	// 同一 (公开名, 目标平台) 下多端点指向多个不同上游模型时，逐目标解析后保守合并。
	resolved := make([]GroupModelCatalogModel, 0, len(targets))
	for _, target := range targets {
		item := GroupModelCatalogModel{Name: model.Name, Platform: model.Platform}
		s.populateSingleTargetCapabilities(group, &item, target, upstreamCard, groupAccounts)
		resolved = append(resolved, item)
	}
	mergeGroupModelTargets(model, resolved)
}

func mergeGroupModelTargets(dst *GroupModelCatalogModel, items []GroupModelCatalogModel) {
	if dst == nil || len(items) == 0 {
		return
	}
	ctxKnown, outKnown := true, true
	var minCtx, minOut int64
	hasVisionTrue, hasVisionFalse, hasVisionNil := false, false, false
	hasReasonTrue, hasReasonFalse, hasReasonNil := false, false, false
	levelsMissing, levelsConflict := false, false
	var sharedLevels []string
	hasLevels := false

	for _, item := range items {
		if item.RecommendedContextTokens == nil || *item.RecommendedContextTokens <= 0 {
			ctxKnown = false
		} else if minCtx == 0 || *item.RecommendedContextTokens < minCtx {
			minCtx = *item.RecommendedContextTokens
		}
		if item.MaxOutputTokens == nil || *item.MaxOutputTokens <= 0 {
			outKnown = false
		} else if minOut == 0 || *item.MaxOutputTokens < minOut {
			minOut = *item.MaxOutputTokens
		}
		switch {
		case item.SupportsVision == nil:
			hasVisionNil = true
		case *item.SupportsVision:
			hasVisionTrue = true
		default:
			hasVisionFalse = true
		}
		switch {
		case item.ReasoningSupported == nil:
			hasReasonNil = true
		case *item.ReasoningSupported:
			hasReasonTrue = true
		default:
			hasReasonFalse = true
		}
		if len(item.SupportedReasoningLevels) == 0 {
			if item.ReasoningSupported == nil || *item.ReasoningSupported {
				levelsMissing = true
			}
			continue
		}
		if levelsConflict {
			continue
		}
		if !hasLevels {
			sharedLevels = slices.Clone(item.SupportedReasoningLevels)
			hasLevels = true
		} else {
			inter := intersectOrderedStrings(sharedLevels, item.SupportedReasoningLevels)
			if len(inter) == 0 {
				levelsConflict = true
				sharedLevels = nil
			} else {
				sharedLevels = inter
			}
		}
	}

	if ctxKnown && minCtx > 0 {
		dst.RecommendedContextTokens = &minCtx
	}
	if outKnown && minOut > 0 {
		dst.MaxOutputTokens = &minOut
	}
	if (!hasVisionTrue || !hasVisionFalse) && !hasVisionNil {
		v := hasVisionTrue
		dst.SupportsVision = &v
	}
	if (!hasReasonTrue || !hasReasonFalse) && !hasReasonNil {
		v := hasReasonTrue
		dst.ReasoningSupported = &v
		if v && !levelsConflict && !levelsMissing && len(sharedLevels) > 0 {
			dst.SupportedReasoningLevels = sharedLevels
		}
	}
}

func (s *ModelPlazaService) populateSingleTargetCapabilities(
	group *Group,
	model *GroupModelCatalogModel,
	lookup groupModelTarget,
	upstreamCard *UpstreamDeliverableModel,
	groupAccounts []accountMetadataCache,
) {
	lookupModel := strings.TrimSpace(lookup.targetModel)
	if lookupModel == "" {
		lookupModel = model.Name
	}
	policyModel := strings.TrimSpace(lookup.policyModel)
	if policyModel == "" {
		policyModel = model.Name
	}
	targetPlatform := strings.TrimSpace(lookup.targetPlatform)
	if targetPlatform == "" {
		targetPlatform = model.Platform
	}

	var catalogMeta *LiteLLMModelMetadata
	if s.pricingService != nil {
		catalogMeta = s.pricingService.GetModelMetadata(lookupModel)
		if catalogMeta == nil && lookupModel != model.Name {
			catalogMeta = s.pricingService.GetModelMetadata(model.Name)
		}
	}

	// 图片、视频、向量、音频等非对话模型不填充无关的上下文或思考档位。
	if isNonDialogueCatalogModel(lookupModel, catalogMeta) || (lookupModel != model.Name && isNonDialogueCatalogModel(model.Name, catalogMeta)) {
		return
	}

	var locks capabilityLocks

	// 1. 优先采纳上游动态目录（follow-client 分组）。
	if upstreamCard != nil {
		applyUpstreamDeliverableCapabilities(model, upstreamCard, &locks)
	}

	// 2. 普通分组或混合分组直连模型：汇总分组内活跃可调度账号同步的上游元数据交集。
	if len(groupAccounts) > 0 {
		if acctMeta, ok := resolveGroupAccountsModelMetadata(groupAccounts, targetPlatform, model.Name, lookupModel); ok {
			applyAccountModelMetadata(model, acctMeta, &locks)
		}
	}

	// 2.5 保证已选上下文/输出上限不超过已观察到的已知最小值。
	if model.RecommendedContextTokens != nil && locks.minKnownContext > 0 && *model.RecommendedContextTokens > locks.minKnownContext {
		v := locks.minKnownContext
		model.RecommendedContextTokens = &v
	}
	if model.MaxOutputTokens != nil && locks.minKnownOutput > 0 && *model.MaxOutputTokens > locks.minKnownOutput {
		v := locks.minKnownOutput
		model.MaxOutputTokens = &v
	}

	// 3. 内置模型目录与模型族能力表兜底（仅补齐尚未确定且未冲突的字段）。
	applyCatalogFallbackCapabilities(model, catalogMeta, lookupModel, locks)

	// 4. 统一规范化思考档位，并叠加分组级推理策略裁剪。
	if model.ReasoningSupported != nil && !*model.ReasoningSupported {
		model.SupportedReasoningLevels = nil
		return
	}
	if len(model.SupportedReasoningLevels) > 0 {
		levels := orderReasoningLevels(normalizeReasoningLevels(model.SupportedReasoningLevels))
		levels = applyGroupReasoningPolicyToLevels(group, targetPlatform, policyModel, levels)
		if len(levels) == 0 {
			f := false
			model.ReasoningSupported = &f
			model.SupportedReasoningLevels = nil
		} else {
			t := true
			model.ReasoningSupported = &t
			model.SupportedReasoningLevels = levels
		}
	}
}

func isNonDialogueCatalogModel(modelName string, meta *LiteLLMModelMetadata) bool {
	if nonTextModel(modelName) {
		return true
	}
	if meta != nil {
		switch meta.Mode {
		case "image_generation", "image_edit", "embedding", "audio_transcription", "audio_speech", "rerank", "moderation", "video_generation":
			return true
		}
	}
	lower := strings.ToLower(strings.TrimSpace(modelName))
	if slash := strings.LastIndexByte(lower, '/'); slash >= 0 {
		lower = lower[slash+1:]
	}
	for _, prefix := range []string{
		"gpt-image", "dall-e", "text-embedding", "embedding-",
		"whisper", "tts-", "sora-", "veo-", "imagen-", "omni-moderation",
		"grok-imagine", "grok-video-",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func applyUpstreamDeliverableCapabilities(dst *GroupModelCatalogModel, card *UpstreamDeliverableModel, locks *capabilityLocks) {
	if dst == nil || card == nil {
		return
	}
	if card.ContextLength > 0 {
		recordMinKnownLimit(&locks.minKnownContext, card.ContextLength)
		if dst.RecommendedContextTokens == nil {
			v := card.ContextLength
			dst.RecommendedContextTokens = &v
		}
	}
	if card.MaxOutputTokens > 0 {
		recordMinKnownLimit(&locks.minKnownOutput, card.MaxOutputTokens)
		if dst.MaxOutputTokens == nil {
			v := card.MaxOutputTokens
			dst.MaxOutputTokens = &v
		}
	}
	if card.visionConflict {
		locks.visionConflict = true
	} else if dst.SupportsVision == nil {
		if card.visionResolved != nil {
			dst.SupportsVision = cloneBoolPtr(card.visionResolved)
		} else if v := effectiveDeliverableVision(*card); v != nil {
			dst.SupportsVision = v
		}
	}

	if card.reasoningConflict {
		locks.reasoningConflict = true
		locks.levelsConflict = true
		return
	}
	if dst.ReasoningSupported == nil {
		if card.reasoningResolved != nil {
			dst.ReasoningSupported = cloneBoolPtr(card.reasoningResolved)
		} else if r := effectiveDeliverableReasoning(*card); r != nil {
			dst.ReasoningSupported = r
		}
	}
	if card.reasoningLevelsConflict {
		locks.levelsConflict = true
		return
	}
	if len(dst.SupportedReasoningLevels) == 0 && (dst.ReasoningSupported == nil || *dst.ReasoningSupported) {
		levels := card.levelsResolved
		if len(levels) == 0 {
			levels = card.SupportedReasoningLevels
		}
		if len(levels) > 0 {
			dst.SupportedReasoningLevels = slices.Clone(levels)
		}
	}
}

func recordMinKnownLimit(dst *int64, val int64) {
	if val <= 0 {
		return
	}
	if *dst <= 0 || val < *dst {
		*dst = val
	}
}

func resolveGroupAccountsModelMetadata(
	accounts []accountMetadataCache,
	targetPlatform, publicModel, lookupModel string,
) (groupAccountModelMetadata, bool) {
	candidates := make([]UpstreamModelMetadata, 0, len(accounts))
	for i := range accounts {
		acct := accounts[i].account
		snap := accounts[i].snapshot
		if acct == nil || snap == nil || len(snap.Models) == 0 {
			continue
		}
		if !accountMatchesTargetPlatform(acct, targetPlatform, lookupModel) {
			continue
		}
		if !acct.IsModelSupported(publicModel) && (lookupModel == publicModel || !acct.IsModelSupported(lookupModel)) {
			continue
		}
		acctLookup := strings.TrimSpace(acct.GetMappedModel(lookupModel))
		if acctLookup == "" {
			acctLookup = lookupModel
		}
		meta, ok := snap.Models[acctLookup]
		if !ok && acctLookup != lookupModel {
			meta, ok = snap.Models[lookupModel]
		}
		if !ok && lookupModel != publicModel {
			pubLookup := strings.TrimSpace(acct.GetMappedModel(publicModel))
			if pubLookup != "" {
				meta, ok = snap.Models[pubLookup]
			}
			if !ok {
				meta, ok = snap.Models[publicModel]
			}
		}
		if !ok {
			continue
		}
		candidates = append(candidates, meta)
	}
	if len(candidates) == 0 {
		return groupAccountModelMetadata{}, false
	}

	// 独立全量扫描全部候选账号，避免缺失值提前中断掩盖已知账号之间的冲突。
	var out UpstreamModelMetadata
	out.ID = strings.TrimSpace(lookupModel)

	var minKnownContext, minKnownOutput int64
	contextPartialUnknown, maxOutPartialUnknown := false, false
	hasReasoningTrue, hasReasoningFalse, hasReasoningNil := false, false, false
	hasLevels, levelsMissing, levelsConflict := false, false, false
	var sharedLevels []string
	hasModalities, modalitiesMissing, inputModalitiesConflict := false, false, false
	hasVisionTrue, hasVisionFalse := false, false
	var sharedModalities []string

	for _, c := range candidates {
		if c.ContextWindow <= 0 {
			contextPartialUnknown = true
		} else {
			recordMinKnownLimit(&minKnownContext, c.ContextWindow)
		}
		if c.MaxOutputTokens <= 0 {
			maxOutPartialUnknown = true
		} else {
			recordMinKnownLimit(&minKnownOutput, c.MaxOutputTokens)
		}

		switch {
		case c.Reasoning == nil:
			hasReasoningNil = true
		case *c.Reasoning:
			hasReasoningTrue = true
			levels := normalizeReasoningLevels(c.SupportedReasoningLevels)
			if len(levels) == 0 {
				levelsMissing = true
			} else if !levelsConflict {
				if !hasLevels {
					sharedLevels = levels
					hasLevels = true
				} else {
					inter := intersectOrderedStrings(sharedLevels, levels)
					if len(inter) == 0 {
						levelsConflict = true
						sharedLevels = nil
					} else {
						sharedLevels = inter
					}
				}
			}
		default:
			hasReasoningFalse = true
		}

		modalities := normalizeCodexInputModalities(c.InputModalities)
		if len(modalities) == 0 {
			modalitiesMissing = true
		} else {
			if v := visionSupportFromModalities(modalities); v != nil {
				if *v {
					hasVisionTrue = true
				} else {
					hasVisionFalse = true
				}
			}
			if !inputModalitiesConflict {
				if !hasModalities {
					sharedModalities = modalities
					hasModalities = true
				} else {
					inter := intersectOrderedStrings(sharedModalities, modalities)
					if len(inter) == 0 {
						inputModalitiesConflict = true
						sharedModalities = nil
					} else {
						sharedModalities = inter
					}
				}
			}
		}
	}

	if !contextPartialUnknown && minKnownContext > 0 {
		out.ContextWindow = minKnownContext
	}
	if !maxOutPartialUnknown && minKnownOutput > 0 {
		out.MaxOutputTokens = minKnownOutput
	}

	reasoningConflict := hasReasoningTrue && hasReasoningFalse
	if reasoningConflict {
		levelsConflict = true
	} else if !hasReasoningNil {
		v := hasReasoningTrue
		out.Reasoning = &v
		if v && !levelsConflict && !levelsMissing && len(sharedLevels) > 0 {
			out.SupportedReasoningLevels = sharedLevels
		}
	}

	if hasVisionTrue && hasVisionFalse {
		inputModalitiesConflict = true
	}
	if !inputModalitiesConflict && !modalitiesMissing && len(sharedModalities) > 0 {
		out.InputModalities = sharedModalities
	}

	return groupAccountModelMetadata{
		meta:                    out,
		reasoningConflict:       reasoningConflict,
		levelsConflict:          levelsConflict,
		hasKnownLevels:          !levelsConflict && hasLevels && len(sharedLevels) > 0,
		inputModalitiesConflict: inputModalitiesConflict,
		hasVisionTrue:           hasVisionTrue,
		hasVisionFalse:          hasVisionFalse,
		hasReasoningTrue:        hasReasoningTrue,
		hasReasoningFalse:       hasReasoningFalse,
		minKnownContext:         minKnownContext,
		minKnownOutput:          minKnownOutput,
		contextPartialUnknown:   contextPartialUnknown,
		maxOutPartialUnknown:    maxOutPartialUnknown,
	}, true
}

func applyAccountModelMetadata(dst *GroupModelCatalogModel, resolved groupAccountModelMetadata, locks *capabilityLocks) {
	if dst == nil {
		return
	}
	recordMinKnownLimit(&locks.minKnownContext, resolved.minKnownContext)
	recordMinKnownLimit(&locks.minKnownOutput, resolved.minKnownOutput)

	meta := resolved.meta
	if resolved.contextPartialUnknown {
		dst.RecommendedContextTokens = nil
	} else if meta.ContextWindow > 0 && (dst.RecommendedContextTokens == nil || meta.ContextWindow < *dst.RecommendedContextTokens) {
		v := meta.ContextWindow
		dst.RecommendedContextTokens = &v
	}
	if resolved.maxOutPartialUnknown {
		dst.MaxOutputTokens = nil
	} else if meta.MaxOutputTokens > 0 && (dst.MaxOutputTokens == nil || meta.MaxOutputTokens < *dst.MaxOutputTokens) {
		v := meta.MaxOutputTokens
		dst.MaxOutputTokens = &v
	}
	if resolved.inputModalitiesConflict {
		locks.visionConflict = true
		dst.SupportsVision = nil
	} else if !locks.visionConflict {
		if dst.SupportsVision != nil && ((*dst.SupportsVision && resolved.hasVisionFalse) || (!*dst.SupportsVision && resolved.hasVisionTrue)) {
			dst.SupportsVision = nil
			locks.visionConflict = true
		} else if v := visionSupportFromModalities(meta.InputModalities); v != nil {
			if dst.SupportsVision == nil {
				dst.SupportsVision = v
			} else if *dst.SupportsVision != *v {
				dst.SupportsVision = nil
				locks.visionConflict = true
			}
		} else if resolved.hasVisionFalse {
			// 至少一个账号明确不支持读图且另有账号未声明模态：保留未知，禁止兜底回填肯定能力。
			locks.visionConflict = true
		}
	}

	if resolved.reasoningConflict {
		locks.reasoningConflict = true
		locks.levelsConflict = true
		dst.ReasoningSupported = nil
		dst.SupportedReasoningLevels = nil
		return
	}
	if dst.ReasoningSupported != nil && !locks.reasoningConflict &&
		((*dst.ReasoningSupported && resolved.hasReasoningFalse) || (!*dst.ReasoningSupported && resolved.hasReasoningTrue)) {
		dst.ReasoningSupported = nil
		dst.SupportedReasoningLevels = nil
		locks.reasoningConflict = true
		locks.levelsConflict = true
		return
	}
	if resolved.levelsConflict {
		locks.levelsConflict = true
		dst.SupportedReasoningLevels = nil
	}
	if meta.Reasoning != nil && !locks.reasoningConflict {
		if dst.ReasoningSupported == nil {
			dst.ReasoningSupported = cloneBoolPtr(meta.Reasoning)
		} else if *dst.ReasoningSupported != *meta.Reasoning {
			dst.ReasoningSupported = nil
			dst.SupportedReasoningLevels = nil
			locks.reasoningConflict = true
			locks.levelsConflict = true
			return
		}
	} else if resolved.hasReasoningFalse {
		// 至少一个账号明确不支持思考且另有账号未声明：保留未知，禁止模型族或目录兜底回填。
		locks.reasoningConflict = true
		locks.levelsConflict = true
		dst.SupportedReasoningLevels = nil
		return
	}
	if !locks.levelsConflict && len(meta.SupportedReasoningLevels) > 0 && (dst.ReasoningSupported == nil || *dst.ReasoningSupported) {
		if len(dst.SupportedReasoningLevels) == 0 {
			dst.SupportedReasoningLevels = slices.Clone(meta.SupportedReasoningLevels)
		} else {
			inter := intersectOrderedStrings(normalizeReasoningLevels(dst.SupportedReasoningLevels), normalizeReasoningLevels(meta.SupportedReasoningLevels))
			if len(inter) == 0 {
				dst.SupportedReasoningLevels = nil
				locks.levelsConflict = true
			} else {
				dst.SupportedReasoningLevels = inter
			}
		}
	} else if resolved.hasKnownLevels && len(meta.SupportedReasoningLevels) == 0 {
		// 部分账号已声明具体档位子集、其余账号未声明：禁止兜底回填更宽的模型族档位。
		locks.levelsConflict = true
		dst.SupportedReasoningLevels = nil
	}
}

func applyCatalogFallbackCapabilities(dst *GroupModelCatalogModel, meta *LiteLLMModelMetadata, lookupModel string, locks capabilityLocks) {
	if dst == nil {
		return
	}
	if meta != nil {
		if dst.RecommendedContextTokens == nil && meta.ContextWindow > 0 && (locks.minKnownContext == 0 || meta.ContextWindow <= locks.minKnownContext) {
			v := meta.ContextWindow
			dst.RecommendedContextTokens = &v
		}
		if dst.MaxOutputTokens == nil && meta.MaxOutputTokens > 0 && (locks.minKnownOutput == 0 || meta.MaxOutputTokens <= locks.minKnownOutput) {
			v := meta.MaxOutputTokens
			dst.MaxOutputTokens = &v
		}
		if dst.SupportsVision == nil && !locks.visionConflict {
			if meta.SupportsVision != nil {
				dst.SupportsVision = cloneBoolPtr(meta.SupportsVision)
			} else if v := visionSupportFromModalities(meta.SupportedModalities); v != nil {
				dst.SupportsVision = v
			}
		}
	}

	if locks.reasoningConflict || (dst.ReasoningSupported != nil && !*dst.ReasoningSupported) {
		return
	}
	if locks.levelsConflict || len(dst.SupportedReasoningLevels) > 0 {
		return
	}
	if familyLevels, known := fallbackFamilyReasoningLevels(lookupModel, meta); known {
		if len(familyLevels) > 0 {
			t := true
			dst.ReasoningSupported = &t
			dst.SupportedReasoningLevels = familyLevels
		} else if dst.ReasoningSupported == nil {
			f := false
			dst.ReasoningSupported = &f
		}
	} else if meta != nil && meta.SupportsReasoning != nil {
		if !*meta.SupportsReasoning {
			if dst.ReasoningSupported == nil {
				f := false
				dst.ReasoningSupported = &f
			}
		} else {
			t := true
			dst.ReasoningSupported = &t
			if derived := reasoningLevelsFromCatalogFlags(meta); len(derived) > 0 {
				dst.SupportedReasoningLevels = derived
			}
		}
	}
}

func visionSupportFromModalities(modalities []string) *bool {
	if len(modalities) == 0 {
		return nil
	}
	for _, m := range modalities {
		if strings.EqualFold(strings.TrimSpace(m), "image") {
			t := true
			return &t
		}
	}
	f := false
	return &f
}

// fallbackFamilyReasoningLevels 根据模型族既有能力表推导客户端可选思考档位。
// 返回 known=false 表示无法仅凭名称确定，交由目录字段或保留未知态。
func fallbackFamilyReasoningLevels(modelName string, meta *LiteLLMModelMetadata) ([]string, bool) {
	// 1. Claude 系列优先复用 claude.EffortLevelsForModel。
	if levels := claude.EffortLevelsForModel(modelName); len(levels) > 0 {
		return levels, true
	}

	lower := strings.ToLower(strings.TrimSpace(modelName))
	if slash := strings.LastIndexByte(lower, '/'); slash >= 0 {
		lower = lower[slash+1:]
	}

	// 2. DeepSeek 推理系列（v4 / flash / pro / reasoner）：low / high / max；deepseek-chat 不开启思考档位。
	if strings.HasPrefix(lower, "deepseek-") {
		if strings.HasPrefix(lower, "deepseek-chat") {
			return nil, true
		}
		if strings.HasPrefix(lower, "deepseek-v4") ||
			strings.HasPrefix(lower, "deepseek-flash") ||
			strings.HasPrefix(lower, "deepseek-pro") ||
			strings.HasPrefix(lower, "deepseek-reasoner") ||
			strings.HasPrefix(lower, "deepseek-r1") {
			return []string{"low", "high", "max"}, true
		}
	}

	// 3. Grok 系列复用 grokSupportsReasoningEffort 单一真源。
	if strings.HasPrefix(lower, "grok-") {
		if meta != nil && meta.SupportsReasoning != nil && !*meta.SupportsReasoning {
			return nil, true
		}
		if !grokSupportsReasoningEffort(modelName) {
			return nil, true
		}
		configured := configuredCodexGrokReasoningLevels(modelName)
		out := make([]string, 0, len(configured))
		for _, item := range configured {
			out = append(out, item.Effort)
		}
		return out, true
	}

	// 4. Gemini 3+ 档位型模型（排除已在模型名携带固定档位后缀的变体）。
	if geminiThinkingParamForModel(lower) == geminiThinkingParamLevel && !geminiModelNameCarriesThinkingTier(lower) {
		return geminiThinkingLevelsForModel(lower), true
	}

	// 5. GPT-5 / GPT-6 / o-series 推理模型。
	if strings.HasPrefix(lower, "gpt-5") || strings.HasPrefix(lower, "gpt-6") {
		if meta != nil && meta.SupportsReasoning != nil && !*meta.SupportsReasoning {
			return nil, true
		}
		configured := configuredCodexGPTReasoningLevels(modelName)
		out := make([]string, 0, len(configured)+2)
		if meta != nil && meta.SupportsNoneReasoning != nil && *meta.SupportsNoneReasoning {
			out = append(out, "none")
		}
		if meta != nil && meta.SupportsMinimalReasoning != nil && *meta.SupportsMinimalReasoning {
			out = append(out, "minimal")
		}
		for _, item := range configured {
			if meta != nil {
				switch item.Effort {
				case "low":
					if meta.SupportsLowReasoning != nil && !*meta.SupportsLowReasoning {
						continue
					}
				case "xhigh":
					if meta.SupportsXHighReasoning != nil && !*meta.SupportsXHighReasoning {
						continue
					}
				case "max":
					if meta.SupportsMaxReasoning != nil && !*meta.SupportsMaxReasoning {
						continue
					}
				}
			}
			out = append(out, item.Effort)
		}
		return orderReasoningLevels(normalizeReasoningLevels(out)), true
	}
	if isOSeriesReasoningModel(lower) {
		return []string{"low", "medium", "high"}, true
	}

	return nil, false
}

func geminiThinkingLevelsForModel(lower string) []string {
	name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(lower)), "models/")
	if strings.Contains(name, "flash") {
		return []string{"minimal", "low", "medium", "high"}
	}
	if strings.HasPrefix(name, "gemini-3.1-pro") || name == "gemini-4-carbon" {
		return []string{"low", "medium", "high"}
	}
	return []string{"low", "high"}
}

func isOSeriesReasoningModel(lower string) bool {
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if lower == prefix || strings.HasPrefix(lower, prefix+"-") {
			return true
		}
	}
	return false
}

func reasoningLevelsFromCatalogFlags(meta *LiteLLMModelMetadata) []string {
	if meta == nil {
		return nil
	}
	hasExplicitTrue := (meta.SupportsNoneReasoning != nil && *meta.SupportsNoneReasoning) ||
		(meta.SupportsMinimalReasoning != nil && *meta.SupportsMinimalReasoning) ||
		(meta.SupportsLowReasoning != nil && *meta.SupportsLowReasoning) ||
		(meta.SupportsXHighReasoning != nil && *meta.SupportsXHighReasoning) ||
		(meta.SupportsMaxReasoning != nil && *meta.SupportsMaxReasoning)
	if !hasExplicitTrue {
		return nil
	}
	levels := make([]string, 0, 6)
	if meta.SupportsNoneReasoning != nil && *meta.SupportsNoneReasoning {
		levels = append(levels, "none")
	}
	if meta.SupportsMinimalReasoning != nil && *meta.SupportsMinimalReasoning {
		levels = append(levels, "minimal")
	}
	if meta.SupportsLowReasoning == nil || *meta.SupportsLowReasoning {
		levels = append(levels, "low")
	}
	levels = append(levels, "medium", "high")
	if meta.SupportsXHighReasoning != nil && *meta.SupportsXHighReasoning {
		levels = append(levels, "xhigh")
	}
	if meta.SupportsMaxReasoning != nil && *meta.SupportsMaxReasoning {
		levels = append(levels, "max")
	}
	return orderReasoningLevels(normalizeReasoningLevels(levels))
}

func orderReasoningLevels(levels []string) []string {
	if len(levels) <= 1 {
		return levels
	}
	out := slices.Clone(levels)
	sort.SliceStable(out, func(i, j int) bool {
		ri, oki := canonicalReasoningLevelRank[out[i]]
		rj, okj := canonicalReasoningLevelRank[out[j]]
		if oki && okj {
			return ri < rj
		}
		if oki != okj {
			return oki
		}
		return out[i] < out[j]
	})
	return out
}

// applyGroupReasoningPolicyToLevels 依据分组级推理策略裁剪被明确拒绝（deny）的思考档位；
// 自动降档（downgrade）或映射改写仍允许客户端提交原档位名，因此予以保留。
// 复合分组按模型实际目标平台执行，Anthropic 兼容 minimal→low 语义，rank 判定与 ApplyReasoningEffortPolicy 一致。
func applyGroupReasoningPolicyToLevels(group *Group, targetPlatform, modelName string, levels []string) []string {
	if group == nil || len(levels) == 0 {
		return levels
	}
	if targetPlatform != PlatformOpenAI && targetPlatform != PlatformAnthropic {
		return levels
	}
	maxEffort := NormalizeMaxReasoningEffort(group.MaxReasoningEffort)
	mappings := group.ReasoningEffortMappings
	if targetPlatform == PlatformAnthropic {
		if maxEffort == "minimal" {
			maxEffort = "low"
		}
		if len(mappings) > 0 {
			normalized := make([]ReasoningEffortMapping, len(mappings))
			copy(normalized, mappings)
			for i := range normalized {
				if NormalizeMaxReasoningEffort(normalized[i].To) == "minimal" {
					normalized[i].To = "low"
				}
			}
			mappings = normalized
		}
	}
	maxRank, hasMax := reasoningEffortRank(maxEffort)
	denyOverLimit := hasMax && NormalizeMaxReasoningEffortOverLimit(group.MaxReasoningEffortOverLimit) == ReasoningEffortOverLimitDeny
	if !denyOverLimit && len(mappings) == 0 {
		return levels
	}

	filtered := make([]string, 0, len(levels))
	for _, level := range levels {
		effective, mapped := mapReasoningEffort(level, mappings, modelName)
		if mapped && isReasoningEffortMappingDeny(effective) {
			continue
		}
		if denyOverLimit {
			if rank, recognized := reasoningEffortRank(effective); recognized && rank > maxRank {
				continue
			}
		}
		filtered = append(filtered, level)
	}
	return filtered
}
