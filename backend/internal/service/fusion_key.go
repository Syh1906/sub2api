package service

import (
	"context"
	"errors"
	"html"
	"slices"
	"sort"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const FusionKeyPrefix = "sk-fusion."

var (
	ErrFusionSources  = infraerrors.BadRequest("FUSION_SOURCES_INVALID", "Select at least two distinct active keys with published models")
	ErrFusionConflict = infraerrors.Conflict("FUSION_MODEL_CONFLICT", "The same model is available from multiple selected keys")
)

func (key *APIKey) IsFusion() bool {
	return key.fusion || strings.HasPrefix(key.Key, FusionKeyPrefix)
}

type FusionRoute struct {
	Model             string
	SourceID, GroupID int64
}

type FusionSource struct {
	Key    *APIKey  `json:"-"`
	Models []string `json:"models"`
}

type FusionTarget struct {
	Key       *APIKey
	Model     string
	Protocols []string
}

type ClientModel struct {
	ID        string   `json:"id"`
	Protocols []string `json:"supported_protocols"`
}

func nonTextModel(model string) bool {
	id := strings.ToLower(codexProviderQualifiedModelID(model))
	return isCodexDedicatedMediaModel(id) || isGeminiImageOutputModel(id) ||
		strings.HasPrefix(id, "text-embedding-") || strings.HasPrefix(id, "gemini-embedding-") ||
		strings.HasPrefix(id, "imagen-") || strings.HasPrefix(id, "veo-") || strings.Contains(id, "*")
}

// TextModelProtocols 用于生成客户端能调用的模型目录。复合分组按模型的目标平台判断。
func TextModelProtocols(group *Group, platform, model string) []string {
	if group == nil || model == "" || nonTextModel(model) || !isConcreteRequestPlatform(platform) || platform == PlatformTypeSafe {
		return nil
	}
	var protocols []string
	if !group.ClaudeCodeOnly {
		protocols = append(protocols, "chat_completions")
		if platform != PlatformGemini {
			protocols = append(protocols, "responses")
		}
		if platform == PlatformGemini || (platform == PlatformAntigravity && group.Platform == PlatformComposite && isAntigravityGeminiModel(model)) {
			protocols = append(protocols, "gemini")
		}
	}
	if platform != PlatformOpenAI || group.AllowMessagesDispatch {
		protocols = append(protocols, "messages")
	}
	return protocols
}

// 同一份路由快照覆盖整个目录，按实际端点匹配显式别名，不逐个模型查询数据库。
func (s *GatewayService) CompositeClientModels(ctx context.Context, group *Group, names []string, platforms map[string]string) ([]ClientModel, error) {
	var routes []CompositeModelRoute
	if r := s.compositeResolver; r != nil && r.repo != nil {
		var err error
		routes, err = r.repo.ListByGroup(ctx, group.ID, false)
		if err != nil {
			return nil, err
		}
	}
	for _, r := range routes {
		if !r.Enabled || r.MatchType != CompositeRouteMatchExact {
			continue
		}
		id := strings.TrimSpace(r.PublicModel)
		if _, exists := platforms[id]; !exists && id != "" {
			names = append(names, id)
			platforms[id] = ""
		}
	}
	items := make([]ClientModel, 0, len(names))
	for _, id := range names {
		if !group.ModelAllowlist.Allows(id) || nonTextModel(id) {
			continue
		}
		var supported []string
		for _, endpoint := range []string{CompositeRouteEndpointChatCompletions, CompositeRouteEndpointResponses, CompositeRouteEndpointMessages, CompositeRouteEndpointGemini} {
			platform := platforms[id]
			if route, ok := matchCompositeRoute(routes, id, endpoint); ok {
				if nonTextModel(route.UpstreamModel) {
					continue
				}
				platform = route.TargetPlatform
			}
			if slices.Contains(TextModelProtocols(group, platform, id), endpoint) {
				supported = append(supported, endpoint)
			}
		}
		if len(supported) > 0 {
			items = append(items, ClientModel{ID: id, Protocols: supported})
		}
	}
	return items, nil
}

type fusionKeyWriter interface {
	CreateFusion(context.Context, *APIKey, []FusionRoute) error
}

type fusionRepository interface {
	FusionKeys(context.Context, int64, []int64, bool) ([]*APIKey, error)
	FusionRoutes(context.Context, *APIKey) ([]FusionRoute, error)
	FusionKeyForModel(context.Context, *APIKey, string) (*APIKey, error)
}

type FusionCatalog interface {
	FusionModels(context.Context, *Group) (map[string]string, error)
	CompositeClientModels(context.Context, *Group) ([]ClientModel, error)
}

func (s *APIKeyService) SetFusionCatalog(c FusionCatalog) { s.fusionCatalog = c }

// 索引随原有渠道快照一起失效，只在首次访问该分组的融合目录时构建。
func fusionModelIndex(ch *Channel, platform string) map[string]string {
	models := make(map[string]string)
	for _, m := range ch.SupportedModels() {
		if m.Pricing != nil && (m.Pricing.BillingMode == BillingModeImage || m.Pricing.BillingMode == BillingModeVideo) {
			continue
		}
		if m.Platform != platform && (platform != PlatformComposite || !isConcreteRequestPlatform(m.Platform)) {
			continue
		}
		if m.Name == "" || strings.Contains(m.Name, "*") {
			continue
		}
		name := m.Name
		if m.Platform == PlatformGemini {
			name = strings.TrimPrefix(name, "models/")
		}
		if name != "" && !nonTextModel(name) {
			models[name] = m.Platform
		}
	}
	return models
}

func (s *ChannelService) FusionModelProtocols(ctx context.Context, group *Group) (map[string][]string, bool) {
	if s.followClientCatalog == nil {
		return nil, false
	}
	models, ok := s.followClientCatalog.FollowClientCatalogSellableModels(ctx, group)
	if !ok {
		return nil, false
	}
	out := make(map[string][]string, len(models))
	for _, m := range models {
		if m.ID != "" && !nonTextModel(m.ID) && len(m.SupportedProtocols) > 0 {
			out[m.ID] = m.SupportedProtocols
		}
	}
	return out, true
}

func (s *APIKeyService) fusionModelProtocols(ctx context.Context, group *Group) (map[string][]string, bool) {
	if provider, ok := s.fusionCatalog.(interface {
		FusionModelProtocols(context.Context, *Group) (map[string][]string, bool)
	}); ok {
		return provider.FusionModelProtocols(ctx, group)
	}
	return nil, false
}

func (s *ChannelService) FusionModels(ctx context.Context, group *Group) (map[string]string, error) {
	if protocols, ok := s.FusionModelProtocols(ctx, group); ok {
		models := make(map[string]string, len(protocols))
		for id := range protocols {
			models[id] = group.Platform
		}
		return models, nil
	}
	cache, err := s.loadCache(ctx)
	if err != nil {
		return nil, err
	}
	if cache.loadErr != nil {
		return nil, cache.loadErr
	}
	index := cache.fusionModels[group.ID]
	if index == nil || cache.groupPlatform[group.ID] != group.Platform {
		return nil, nil
	}
	return index(), nil
}

func (s *APIKeyService) eligibleFusionKeys(ctx context.Context, owner int64, ids []int64, candidates bool) ([]*APIKey, error) {
	repo, ok := s.apiKeyRepo.(fusionRepository)
	if !ok || s.fusionCatalog == nil {
		return nil, ErrAPIKeyAuthOverloaded
	}
	keys, err := repo.FusionKeys(ctx, owner, ids, candidates)
	if err != nil {
		return nil, err
	}
	var subscribed map[int64]bool
	eligible := keys[:0]
	for _, key := range keys {
		g := key.Group
		if !key.IsActive() || key.IsExpired() || key.IsQuotaExhausted() || key.IsFusion() || key.UserID != owner ||
			key.User == nil || !key.User.IsActive() || g == nil || !g.IsActive() {
			continue
		}
		if g.IsSubscriptionType() && subscribed == nil {
			subs, err := s.userSubRepo.ListActiveByUserID(ctx, owner)
			if err != nil {
				return nil, err
			}
			subscribed = make(map[int64]bool, len(subs))
			for _, sub := range subs {
				subscribed[sub.GroupID] = true
			}
		}
		if s.canUserBindGroupInternal(key.User, g, subscribed) {
			eligible = append(eligible, key)
		}
	}
	return eligible, nil
}

// 仅在选择来源和列目录时计算每组的有效协议。实际调用仍按单个型号查询来源。
func (s *APIKeyService) fusionDirectories(ctx context.Context, keys []*APIKey) (map[int64]map[string][]string, error) {
	directories := make(map[int64]map[string][]string)
	for _, key := range keys {
		g := key.Group
		if _, ok := directories[g.ID]; ok {
			continue
		}
		if protocols, ok := s.fusionModelProtocols(ctx, g); ok {
			directories[g.ID] = protocols
			continue
		}
		published, err := s.fusionCatalog.FusionModels(ctx, g)
		if err != nil {
			return nil, err
		}
		protocols := make(map[string][]string, len(published))
		directories[g.ID] = protocols
		if len(published) == 0 {
			continue
		}
		if g.Platform == PlatformComposite {
			items, err := s.fusionCatalog.CompositeClientModels(ctx, g)
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				if _, ok := published[item.ID]; ok {
					protocols[item.ID] = item.Protocols
				}
			}
			continue
		}
		for name, platform := range published {
			if allowed := TextModelProtocols(g, platform, name); len(allowed) > 0 && g.ModelAllowlist.Allows(name) {
				protocols[name] = allowed
			}
		}
	}
	return directories, nil
}

func (s *APIKeyService) FusionSources(ctx context.Context, owner int64, ids []int64) ([]FusionSource, error) {
	keys, err := s.eligibleFusionKeys(ctx, owner, ids, true)
	if err != nil {
		return nil, err
	}
	directories, err := s.fusionDirectories(ctx, keys)
	if err != nil {
		return nil, err
	}
	sources := make([]FusionSource, 0, len(keys))
	for _, key := range keys {
		catalog := directories[key.Group.ID]
		models := make([]string, 0, len(catalog))
		for name := range catalog {
			models = append(models, name)
		}
		if len(models) == 0 {
			continue
		}
		sort.Strings(models)
		sources = append(sources, FusionSource{Key: key, Models: models})
	}
	return sources, nil
}

func (s *APIKeyService) CreateFusion(ctx context.Context, owner int64, name string, ids []int64) (*APIKey, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(ids) < 2 || len(ids) > 64 {
		return nil, ErrFusionSources
	}
	writer, ok := s.apiKeyRepo.(fusionKeyWriter)
	if !ok {
		return nil, ErrAPIKeyAuthOverloaded
	}
	sources, err := s.FusionSources(ctx, owner, ids)
	if err != nil {
		return nil, err
	}
	if len(sources) != len(ids) {
		return nil, ErrFusionSources
	}
	seen := make(map[string]bool)
	var routes []FusionRoute
	for _, source := range sources {
		for _, model := range source.Models {
			if seen[model] {
				return nil, ErrFusionConflict
			}
			seen[model] = true
			routes = append(routes, FusionRoute{model, source.Key.ID, source.Key.Group.ID})
		}
	}
	if err := s.checkAPIKeyCreateLimits(ctx, owner); err != nil {
		return nil, err
	}
	token, err := generateAPIKey(FusionKeyPrefix)
	if err != nil {
		return nil, err
	}
	key := &APIKey{Key: token, Name: html.EscapeString(name), UserID: owner, Status: StatusActive}
	if err := writer.CreateFusion(ctx, key, routes); err != nil {
		return nil, err
	}
	return key, nil
}

// 映射不包含来源凭据。每次按用户和来源编号重读当前权限，分组改变时旧路由立即失效。
func (s *APIKeyService) FusionTargets(ctx context.Context, parent *APIKey, model string) ([]FusionTarget, error) {
	repo, ok := s.apiKeyRepo.(fusionRepository)
	if !ok || s.fusionCatalog == nil {
		return nil, ErrAPIKeyAuthOverloaded
	}
	if model != "" {
		key, err := repo.FusionKeyForModel(ctx, parent, model)
		if errors.Is(err, ErrAPIKeyNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if key.Group == nil || !key.Group.ModelAllowlist.Allows(model) {
			return nil, nil
		}
		var protocols []string
		if published, ok := s.fusionModelProtocols(ctx, key.Group); ok {
			protocols = published[model]
		} else {
			catalog, err := s.fusionCatalog.FusionModels(ctx, key.Group)
			if err != nil {
				return nil, err
			}
			protocols = TextModelProtocols(key.Group, catalog[model], model)
		}
		if len(protocols) == 0 {
			return nil, nil
		}
		s.compileAPIKeyIPRules(key)
		key.Key = parent.Key
		key.fusion = true
		// 仅收紧本次请求。调度和计费必须留在来源分组，文字接口也不能产生图片用量。
		group := *key.Group
		group.FallbackGroupID = nil
		group.FallbackGroupIDOnInvalidRequest = nil
		group.AllowImageGeneration = false
		key.Group = &group
		return []FusionTarget{{key, model, protocols}}, nil
	}
	routes, err := repo.FusionRoutes(ctx, parent)
	if err != nil || len(routes) == 0 {
		return nil, err
	}
	ids := make([]int64, 0)
	byID := make(map[int64]*APIKey)
	for _, r := range routes {
		if _, exists := byID[r.SourceID]; !exists {
			ids = append(ids, r.SourceID)
			byID[r.SourceID] = nil
		}
	}
	keys, err := s.eligibleFusionKeys(ctx, parent.UserID, ids, false)
	if err != nil {
		return nil, err
	}
	directories, err := s.fusionDirectories(ctx, keys)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		s.compileAPIKeyIPRules(key)
		byID[key.ID] = key
	}
	targets := make([]FusionTarget, 0, len(routes))
	for _, r := range routes {
		key := byID[r.SourceID]
		if key == nil || key.Group.ID != r.GroupID {
			continue
		}
		protocols, ok := directories[r.GroupID][r.Model]
		if ok {
			targets = append(targets, FusionTarget{key, r.Model, protocols})
		}
	}
	return targets, nil
}
