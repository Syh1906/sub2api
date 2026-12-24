package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"go.uber.org/zap"
)

// UpstreamDeliverablePricing 表示上游目录附带的官方基础报价（单向读取参考，不合并计价引擎）。
type UpstreamDeliverablePricing struct {
	Input      *float64 `json:"input,omitempty"`
	Output     float64  `json:"output,omitempty"`
	CacheRead  *float64 `json:"cache_read,omitempty"`
	CacheWrite float64  `json:"cache_write,omitempty"`
	Unit       string   `json:"unit,omitempty"`
	Currency   string   `json:"currency,omitempty"`
}

// UpstreamDeliverableCapabilities 表示上游目录返回的能力摘要（只读展示元数据）。
type UpstreamDeliverableCapabilities struct {
	Vision    *bool `json:"vision,omitempty"`
	Reasoning *bool `json:"reasoning,omitempty"`
}

// UpstreamDeliverableModalities 表示上游目录返回的输入模态（只读展示元数据）。
type UpstreamDeliverableModalities struct {
	Input []string `json:"input,omitempty"`
}

// UpstreamDeliverableModel 描述上游按内部 Key 输出的单条可交付模型卡片快照。
type UpstreamDeliverableModel struct {
	ID                       string                           `json:"id"`
	OwnedBy                  string                           `json:"owned_by,omitempty"`
	SupportedProtocols       []string                         `json:"supported_protocols,omitempty"`
	SupportedEndpoints       []string                         `json:"supported_endpoints,omitempty"`
	ConditionalProtocols     []string                         `json:"conditional_protocols,omitempty"`
	Pricing                  *UpstreamDeliverablePricing      `json:"pricing,omitempty"`
	ContextLength            int64                            `json:"context_length,omitempty"`
	MaxOutputTokens          int64                            `json:"max_output_tokens,omitempty"`
	InputModalities          []string                         `json:"input_modalities,omitempty"`
	Reasoning                *bool                            `json:"reasoning,omitempty"`
	SupportedReasoningLevels []string                         `json:"supported_reasoning_levels,omitempty"`
	Capabilities             *UpstreamDeliverableCapabilities `json:"capabilities,omitempty"`
	Modalities               *UpstreamDeliverableModalities   `json:"modalities,omitempty"`
	direct                   bool
	useReferencePrice        bool
	visionConflict           bool
	reasoningConflict        bool
	reasoningLevelsConflict  bool
	inputModalitiesConflict  bool
	modalitiesInputConflict  bool
	visionResolved           *bool
	reasoningResolved        *bool
	levelsResolved           []string
}

// GroupDeliverableCatalogSnapshot 保存单个商业分组最近一次有效的可交付目录快照。
type GroupDeliverableCatalogSnapshot struct {
	GroupID        int64                      `json:"group_id"`
	AccountID      int64                      `json:"account_id"`
	Models         []UpstreamDeliverableModel `json:"models"`
	SyncedAt       time.Time                  `json:"synced_at"`
	ConsecutiveErr int                        `json:"consecutive_err"`
	accounts       map[int64]*accountCatalog
	byModel        map[string]int
	directAccounts map[int64][]string
}

// FollowClientCatalogSync 管理聚合账号的定时目录同步、空列表防抖、可售交集筛选与基础报价单向读取。
type FollowClientCatalogSync struct {
	mu        sync.RWMutex
	snapshots map[int64]*GroupDeliverableCatalogSnapshot
	client    *http.Client
	nowFunc   func() time.Time
}

func NewFollowClientCatalogSync(client *http.Client) *FollowClientCatalogSync {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &FollowClientCatalogSync{
		snapshots: make(map[int64]*GroupDeliverableCatalogSnapshot),
		client:    client,
		nowFunc:   time.Now,
	}
}

func (c *FollowClientCatalogSync) now() time.Time {
	if c != nil && c.nowFunc != nil {
		return c.nowFunc()
	}
	return time.Now()
}

const upstreamDeliverableCatalogQuery = "/models?include_protocols=1&include=context_length,max_output_tokens,input_modalities,reasoning,supported_reasoning_levels,capabilities,modalities"

// FetchUpstreamDeliverableCatalog 请求上游目录接口并解析可交付模型列表与能力元数据。
func (c *FollowClientCatalogSync) FetchUpstreamDeliverableCatalog(
	ctx context.Context,
	baseURL, apiKey string,
) ([]UpstreamDeliverableModel, error) {
	return c.fetchUpstreamDeliverableCatalogWithClient(ctx, c.client, baseURL, apiKey)
}

func (c *FollowClientCatalogSync) fetchUpstreamDeliverableCatalogWithClient(
	ctx context.Context,
	client *http.Client,
	baseURL, apiKey string,
) ([]UpstreamDeliverableModel, error) {
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedBase == "" {
		return nil, errors.New("upstream base URL is empty")
	}
	parsedBase, err := url.Parse(trimmedBase)
	if err != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") || parsedBase.Host == "" {
		return nil, fmt.Errorf("invalid upstream base URL: %q", baseURL)
	}
	if !strings.HasSuffix(trimmedBase, "/v1") {
		trimmedBase += "/v1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmedBase+upstreamDeliverableCatalogQuery, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	req.Header.Set("Accept", "application/json")

	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream catalog status %d", resp.StatusCode)
	}
	var payload struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode upstream catalog: %w", err)
	}
	models := make([]UpstreamDeliverableModel, 0, len(payload.Data))
	for _, rawItem := range payload.Data {
		item, err := decodeUpstreamDeliverableModel(rawItem)
		if err != nil {
			return nil, fmt.Errorf("decode upstream catalog: %w", err)
		}
		item.ID = strings.TrimSpace(item.ID)
		if item.ID == "" {
			continue
		}
		if len(item.SupportedProtocols) == 0 && len(item.SupportedEndpoints) > 0 {
			for _, ep := range item.SupportedEndpoints {
				if proto := modelEndpointProtocol(ep); proto != "" && !slices.Contains(item.SupportedProtocols, proto) {
					item.SupportedProtocols = append(item.SupportedProtocols, proto)
				}
			}
		}
		if len(item.SupportedProtocols) == 0 {
			continue
		}
		models = append(models, item)
	}
	if len(models) == 0 {
		return nil, errors.New("upstream catalog returned empty deliverable model list")
	}
	return models, nil
}

// Each account has its own supply and permissions. A failed refresh can reuse
// only the last successful response from the same account configuration.
type accountCatalog struct {
	cacheKey  string
	raw       []UpstreamDeliverableModel
	syncedAt  time.Time
	errors    int
	models    []UpstreamDeliverableModel
	protocols map[string][]string
}

func catalogAccountKey(account *Account) string {
	return buildOpenAIModelsCacheKey(openAIModelsRequest{
		accountID: account.ID, url: account.GetOpenAIBaseURL(),
		headers: http.Header{"Authorization": {account.GetOpenAIProtocolAPIKey()}},
	})
}

func (c *FollowClientCatalogSync) fetchAccount(ctx context.Context, account *Account, prev *accountCatalog) (*accountCatalog, error) {
	client := c.client
	var err error
	if account.ProxyID != nil && account.Proxy != nil {
		if proxyURL := strings.TrimSpace(account.Proxy.URL()); proxyURL != "" {
			client, err = newFollowClientHTTPClient(proxyURL, 15*time.Second)
		}
	}
	base, key := account.GetOpenAIBaseURL(), account.GetOpenAIProtocolAPIKey()
	// A usage update also changes updated_at. Only a different source or
	// credential invalidates a previous response on a refresh failure.
	cacheKey := catalogAccountKey(account)
	var models []UpstreamDeliverableModel
	if err == nil {
		models, err = c.fetchUpstreamDeliverableCatalogWithClient(ctx, client, base, key)
	}
	result := &accountCatalog{cacheKey: cacheKey, syncedAt: c.now(), raw: models, protocols: make(map[string][]string)}
	if err != nil {
		keep := prev != nil && prev.cacheKey == cacheKey
		logger.L().Warn("follow-client-protocol catalog sync failed", zap.Int64("account_id", account.ID), zap.Bool("retained", keep), zap.Error(err))
		if !keep {
			return nil, err
		}
		result.raw = prev.raw
		result.errors = prev.errors + 1
		result.syncedAt = prev.syncedAt
	}
	for _, m := range result.raw {
		if !account.IsModelSupported(m.ID) {
			continue
		}
		result.models = append(result.models, m)
		result.protocols[m.ID] = m.SupportedProtocols
	}
	return result, err
}

func newGroupCatalog(groupID int64) *GroupDeliverableCatalogSnapshot {
	return &GroupDeliverableCatalogSnapshot{GroupID: groupID, accounts: make(map[int64]*accountCatalog), byModel: make(map[string]int)}
}

func (snap *GroupDeliverableCatalogSnapshot) addAccount(id int64, source *accountCatalog) {
	if source == nil {
		return
	}
	snap.accounts[id] = source
	if snap.AccountID == 0 {
		snap.AccountID = id
		snap.SyncedAt = source.syncedAt
	}
	snap.ConsecutiveErr = max(snap.ConsecutiveErr, source.errors)
	for _, m := range source.models {
		if pos, ok := snap.byModel[m.ID]; ok {
			prev := &snap.Models[pos]
			for _, proto := range m.SupportedProtocols {
				if !slices.Contains(prev.SupportedProtocols, proto) {
					prev.SupportedProtocols = append(prev.SupportedProtocols, proto)
				}
			}
			// Two suppliers disagreeing on a public base rate must not make
			// customer pricing depend on account order.
			if !sameCatalogPricing(prev.Pricing, m.Pricing) {
				prev.Pricing = nil
			}
			mergeDeliverableCapabilities(prev, m)
			continue
		}
		first := cloneDeliverable(m)
		initDeliverableResolvedState(&first)
		snap.byModel[m.ID] = len(snap.Models)
		snap.Models = append(snap.Models, first)
	}
}

// decodeUpstreamDeliverableModel 解码单条上游模型卡片：核心协议/定价字段反序列化失败时
// 返回错误以保留上次有效快照；仅可选展示能力字段逐项宽容忽略异常值。
func decodeUpstreamDeliverableModel(raw json.RawMessage) (UpstreamDeliverableModel, error) {
	var core struct {
		ID                   string                      `json:"id"`
		OwnedBy              string                      `json:"owned_by,omitempty"`
		SupportedProtocols   []string                    `json:"supported_protocols,omitempty"`
		SupportedEndpoints   []string                    `json:"supported_endpoints,omitempty"`
		ConditionalProtocols []string                    `json:"conditional_protocols,omitempty"`
		Pricing              *UpstreamDeliverablePricing `json:"pricing,omitempty"`
	}
	if err := json.Unmarshal(raw, &core); err != nil {
		return UpstreamDeliverableModel{}, err
	}
	item := UpstreamDeliverableModel{
		ID:                   core.ID,
		OwnedBy:              core.OwnedBy,
		SupportedProtocols:   core.SupportedProtocols,
		SupportedEndpoints:   core.SupportedEndpoints,
		ConditionalProtocols: core.ConditionalProtocols,
		Pricing:              core.Pricing,
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return item, nil
	}
	item.ContextLength = decodeOptionalPositiveInt64(fields["context_length"])
	item.MaxOutputTokens = decodeOptionalPositiveInt64(fields["max_output_tokens"])
	item.InputModalities = decodeOptionalStringSlice(fields["input_modalities"])
	item.Reasoning = decodeOptionalBool(fields["reasoning"])
	item.SupportedReasoningLevels = decodeOptionalReasoningLevels(fields["supported_reasoning_levels"])

	if rawCap := fields["capabilities"]; len(rawCap) > 0 {
		var capFields map[string]json.RawMessage
		if err := json.Unmarshal(rawCap, &capFields); err == nil {
			vision := decodeOptionalBool(capFields["vision"])
			reasoning := decodeOptionalBool(capFields["reasoning"])
			if vision != nil || reasoning != nil {
				item.Capabilities = &UpstreamDeliverableCapabilities{
					Vision:    vision,
					Reasoning: reasoning,
				}
			}
		}
	}
	if rawMod := fields["modalities"]; len(rawMod) > 0 {
		var modFields map[string]json.RawMessage
		if err := json.Unmarshal(rawMod, &modFields); err == nil {
			if input := decodeOptionalStringSlice(modFields["input"]); len(input) > 0 {
				item.Modalities = &UpstreamDeliverableModalities{Input: input}
			}
		}
	}
	return item, nil
}

func decodeOptionalReasoningLevels(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, elem := range items {
		var s string
		if err := json.Unmarshal(elem, &s); err == nil {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
			continue
		}
		var obj struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(elem, &obj); err == nil {
			if trimmed := strings.TrimSpace(obj.Effort); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return normalizeReasoningLevels(out)
}

func normalizeCatalogModalities(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		val := strings.ToLower(strings.TrimSpace(entry))
		if val == "" {
			continue
		}
		if _, ok := seen[val]; ok {
			continue
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func effectiveDeliverableVision(m UpstreamDeliverableModel) *bool {
	if v := visionSupportFromModalities(m.InputModalities); v != nil {
		return v
	}
	if m.Modalities != nil {
		if v := visionSupportFromModalities(m.Modalities.Input); v != nil {
			return v
		}
	}
	if m.Capabilities != nil && m.Capabilities.Vision != nil {
		return cloneBoolPtr(m.Capabilities.Vision)
	}
	return nil
}

// effectiveDeliverableReasoning 解析单账号的有效推理支持状态。
// 旧版上游卡片在顶层 reasoning 缺失时固定输出 capabilities.reasoning=false 表示未知，
// 因此 capabilities.reasoning 仅在为 true 时采纳，false 保留未知三态。
func effectiveDeliverableReasoning(m UpstreamDeliverableModel) *bool {
	if m.Reasoning != nil {
		return cloneBoolPtr(m.Reasoning)
	}
	if len(m.SupportedReasoningLevels) > 0 {
		t := true
		return &t
	}
	if m.Capabilities != nil && m.Capabilities.Reasoning != nil && *m.Capabilities.Reasoning {
		t := true
		return &t
	}
	return nil
}

func initDeliverableResolvedState(m *UpstreamDeliverableModel) {
	if m == nil {
		return
	}
	m.visionResolved = effectiveDeliverableVision(*m)
	m.reasoningResolved = effectiveDeliverableReasoning(*m)
	if m.reasoningResolved != nil && !*m.reasoningResolved {
		m.levelsResolved = nil
		m.SupportedReasoningLevels = nil
		return
	}
	levels := normalizeReasoningLevels(m.SupportedReasoningLevels)
	if len(levels) > 0 {
		m.levelsResolved = levels
		m.SupportedReasoningLevels = slices.Clone(levels)
	} else {
		m.levelsResolved = nil
	}
}

// mergeDeliverableCapabilities 合并多账号动态目录能力；冲突与最终有效值以 *Resolved/*Conflict 字段为准。
func mergeDeliverableCapabilities(prev *UpstreamDeliverableModel, next UpstreamDeliverableModel) {
	if prev == nil {
		return
	}
	if next.ContextLength > 0 && (prev.ContextLength <= 0 || next.ContextLength < prev.ContextLength) {
		prev.ContextLength = next.ContextLength
	}
	if next.MaxOutputTokens > 0 && (prev.MaxOutputTokens <= 0 || next.MaxOutputTokens < prev.MaxOutputTokens) {
		prev.MaxOutputTokens = next.MaxOutputTokens
	}

	// 单账号先归约有效能力，再跨账号做顺序无关的冲突归约。
	if nextVision := effectiveDeliverableVision(next); nextVision != nil && !prev.visionConflict {
		if prev.visionResolved == nil {
			prev.visionResolved = cloneBoolPtr(nextVision)
		} else if *prev.visionResolved != *nextVision {
			prev.visionConflict = true
			prev.visionResolved = nil
		}
	}

	nextReasoning := effectiveDeliverableReasoning(next)
	if nextReasoning != nil && !prev.reasoningConflict {
		if prev.reasoningResolved == nil {
			prev.reasoningResolved = cloneBoolPtr(nextReasoning)
		} else if *prev.reasoningResolved != *nextReasoning {
			prev.reasoningConflict = true
			prev.reasoningResolved = nil
			prev.reasoningLevelsConflict = true
			prev.levelsResolved = nil
		}
	}

	nextLevels := normalizeReasoningLevels(next.SupportedReasoningLevels)
	if prev.reasoningConflict {
		prev.levelsResolved = nil
		prev.reasoningLevelsConflict = true
		prev.SupportedReasoningLevels = nil
	} else if prev.reasoningResolved != nil && !*prev.reasoningResolved {
		prev.levelsResolved = nil
		prev.SupportedReasoningLevels = nil
	} else if len(nextLevels) > 0 && !prev.reasoningLevelsConflict {
		if len(prev.levelsResolved) == 0 {
			prev.levelsResolved = slices.Clone(nextLevels)
		} else {
			inter := intersectOrderedStrings(prev.levelsResolved, nextLevels)
			if len(inter) == 0 {
				prev.levelsResolved = nil
				prev.reasoningLevelsConflict = true
			} else {
				prev.levelsResolved = inter
			}
		}
		prev.SupportedReasoningLevels = slices.Clone(prev.levelsResolved)
	}

	if len(next.InputModalities) > 0 && !prev.inputModalitiesConflict {
		if len(prev.InputModalities) == 0 {
			prev.InputModalities = slices.Clone(next.InputModalities)
		} else {
			inter := intersectOrderedStrings(prev.InputModalities, next.InputModalities)
			if len(inter) == 0 {
				prev.InputModalities = nil
				prev.inputModalitiesConflict = true
			} else {
				prev.InputModalities = inter
			}
		}
	}
	if next.Reasoning != nil {
		if prev.Reasoning == nil {
			prev.Reasoning = cloneBoolPtr(next.Reasoning)
		} else {
			v := *prev.Reasoning && *next.Reasoning
			prev.Reasoning = &v
		}
	}
	if next.Capabilities != nil {
		if prev.Capabilities == nil {
			prev.Capabilities = cloneDeliverableCapabilities(next.Capabilities)
		} else {
			prev.Capabilities.Vision = mergeBoolAnd(prev.Capabilities.Vision, next.Capabilities.Vision)
			prev.Capabilities.Reasoning = mergeBoolAnd(prev.Capabilities.Reasoning, next.Capabilities.Reasoning)
		}
	}
	if next.Modalities != nil && len(next.Modalities.Input) > 0 {
		if prev.Modalities == nil {
			prev.Modalities = cloneDeliverableModalities(next.Modalities)
		} else if !prev.modalitiesInputConflict {
			if len(prev.Modalities.Input) == 0 {
				prev.Modalities.Input = slices.Clone(next.Modalities.Input)
			} else {
				inter := intersectOrderedStrings(prev.Modalities.Input, next.Modalities.Input)
				if len(inter) == 0 {
					prev.Modalities.Input = nil
					prev.modalitiesInputConflict = true
				} else {
					prev.Modalities.Input = inter
				}
			}
		}
	}
}

func mergeBoolAnd(a, b *bool) *bool {
	if a == nil && b == nil {
		return nil
	}
	if a == nil {
		v := *b
		return &v
	}
	if b == nil {
		v := *a
		return &v
	}
	v := *a && *b
	return &v
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneDeliverableCapabilities(c *UpstreamDeliverableCapabilities) *UpstreamDeliverableCapabilities {
	if c == nil {
		return nil
	}
	return &UpstreamDeliverableCapabilities{
		Vision:    cloneBoolPtr(c.Vision),
		Reasoning: cloneBoolPtr(c.Reasoning),
	}
}

func cloneDeliverableModalities(m *UpstreamDeliverableModalities) *UpstreamDeliverableModalities {
	if m == nil {
		return nil
	}
	return &UpstreamDeliverableModalities{
		Input: slices.Clone(m.Input),
	}
}

func sameCatalogPricing(a, b *UpstreamDeliverablePricing) bool {
	left, lok := ExtractReferenceBasePricing(a)
	right, rok := ExtractReferenceBasePricing(b)
	return lok && rok && left.InputCostPerToken == right.InputCostPerToken && left.OutputCostPerToken == right.OutputCostPerToken &&
		left.CacheReadInputTokenCost == right.CacheReadInputTokenCost && left.CacheCreationInputTokenCost == right.CacheCreationInputTokenCost
}

// The group may also contain ordinary accounts. Keep their configured names
// and normal platform capabilities without using an aggregate supplier's rate.
func (snap *GroupDeliverableCatalogSnapshot) addDirect(accounts []Account) {
	snap.directAccounts = make(map[int64][]string, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		ids := openAIConfiguredCodexModelIDs([]Account{*account})
		if len(account.GetModelMapping()) == 0 || account.IsOpenAIPassthroughEnabled() && !account.IsOpenAIPassthroughModelFilterEnabled() {
			ids = openai.DefaultModelIDs()
		}
		ids = filterRetiredOpenAIModelIDs([]Account{*account}, ids)
		snap.directAccounts[account.ID] = ids
		snap.addDirectModels(ids)
	}
}

func (snap *GroupDeliverableCatalogSnapshot) addDirectModels(ids []string) {
	for _, id := range ids {
		if pos, ok := snap.byModel[id]; ok {
			snap.Models[pos].direct = true
			continue
		}
		snap.byModel[id] = len(snap.Models)
		snap.Models = append(snap.Models, UpstreamDeliverableModel{ID: id, direct: true})
	}
}

// Pinned discovery limits the directory to configured sources. It does not
// change business prices or the ordinary scheduler's pool of accounts.
func (snap *GroupDeliverableCatalogSnapshot) pinned(cfg GroupCodexModelsManifestConfig) *GroupDeliverableCatalogSnapshot {
	if !cfg.Enabled {
		return snap
	}
	selected := newGroupCatalog(snap.GroupID)
	var direct []string
	for _, id := range cfg.AccountIDs {
		selected.addAccount(id, snap.accounts[id])
		direct = append(direct, snap.directAccounts[id]...)
	}
	if len(selected.accounts) == 0 && len(direct) == 0 && cfg.FallbackToScheduler {
		return snap
	}
	selected.addDirectModels(direct)
	for i, item := range selected.Models {
		selected.Models[i].Pricing = snap.Models[snap.byModel[item.ID]].Pricing
	}
	return selected
}

// Register aggregate groups before the first HTTP fetch. An empty snapshot is
// authoritative while a new source is loading. Keep existing sources only
// while they are still bound to the group with the same credentials.
func (c *FollowClientCatalogSync) prepareGroups(accounts []Account) {
	c.publishGroups(accounts, nil)
}

func (c *FollowClientCatalogSync) publishGroups(accounts []Account, fetched map[int64]*accountCatalog) {
	next := make(map[int64]*GroupDeliverableCatalogSnapshot)
	direct := make(map[int64][]Account)
	for i := range accounts {
		account := &accounts[i]
		follow := account.IsOpenAIFollowClientProtocolEnabled()
		for _, gid := range account.GroupIDs {
			if gid <= 0 {
				continue
			}
			if !follow {
				direct[gid] = append(direct[gid], *account)
				continue
			}
			if next[gid] == nil {
				next[gid] = newGroupCatalog(gid)
			}
			source := fetched[account.ID]
			if fetched == nil {
				if old := c.snapshot(gid); old != nil {
					if prior := old.accounts[account.ID]; prior != nil && prior.cacheKey == catalogAccountKey(account) {
						source = prior
					}
				}
			}
			next[gid].addAccount(account.ID, source)
		}
	}
	for gid, snap := range next {
		snap.addDirect(direct[gid])
	}
	c.mu.Lock()
	c.snapshots = next
	c.mu.Unlock()
}

func (c *FollowClientCatalogSync) refresh(ctx context.Context, accounts []Account) {
	c.prepareGroups(accounts)
	fetched := make(map[int64]*accountCatalog)
	for i := range accounts {
		acct := &accounts[i]
		if !acct.IsOpenAIFollowClientProtocolEnabled() || len(acct.GroupIDs) == 0 {
			continue
		}
		var previous *accountCatalog
		for _, gid := range acct.GroupIDs {
			if old := c.snapshot(gid); old != nil && old.accounts[acct.ID] != nil {
				previous = old.accounts[acct.ID]
				break
			}
		}
		fetched[acct.ID], _ = c.fetchAccount(ctx, acct, previous)
		if ctx.Err() != nil {
			return
		}
	}
	c.publishGroups(accounts, fetched)
}

func (c *FollowClientCatalogSync) SyncGroupSnapshot(ctx context.Context, groupID int64, account *Account) (*GroupDeliverableCatalogSnapshot, error) {
	if c == nil || account == nil {
		return nil, errors.New("catalog sync or account is nil")
	}
	var previous *accountCatalog
	if old := c.snapshot(groupID); old != nil {
		previous = old.accounts[account.ID]
	}
	source, err := c.fetchAccount(ctx, account, previous)
	snap := newGroupCatalog(groupID)
	snap.addAccount(account.ID, source)
	c.mu.Lock()
	c.snapshots[groupID] = snap
	c.mu.Unlock()
	return c.GetGroupSnapshot(groupID), err
}

// Published snapshots are immutable. Never hold the lock while resolving prices.
func (c *FollowClientCatalogSync) snapshot(groupID int64) *GroupDeliverableCatalogSnapshot {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshots[groupID]
}

func cloneDeliverable(m UpstreamDeliverableModel) UpstreamDeliverableModel {
	m.SupportedProtocols = slices.Clone(m.SupportedProtocols)
	m.SupportedEndpoints = slices.Clone(m.SupportedEndpoints)
	m.ConditionalProtocols = slices.Clone(m.ConditionalProtocols)
	m.InputModalities = slices.Clone(m.InputModalities)
	m.Reasoning = cloneBoolPtr(m.Reasoning)
	m.SupportedReasoningLevels = slices.Clone(m.SupportedReasoningLevels)
	m.Capabilities = cloneDeliverableCapabilities(m.Capabilities)
	m.Modalities = cloneDeliverableModalities(m.Modalities)
	m.visionResolved = cloneBoolPtr(m.visionResolved)
	m.reasoningResolved = cloneBoolPtr(m.reasoningResolved)
	m.levelsResolved = slices.Clone(m.levelsResolved)
	if m.Pricing != nil {
		p := *m.Pricing
		if p.Input != nil {
			p.Input = new(*p.Input)
		}
		if p.CacheRead != nil {
			p.CacheRead = new(*p.CacheRead)
		}
		m.Pricing = &p
	}
	return m
}

func (c *FollowClientCatalogSync) GetGroupSnapshot(groupID int64) *GroupDeliverableCatalogSnapshot {
	snap := c.snapshot(groupID)
	if snap == nil {
		return nil
	}
	cp := *snap
	cp.directAccounts = nil
	cp.accounts = nil
	cp.byModel = nil
	cp.Models = make([]UpstreamDeliverableModel, len(snap.Models))
	for i, m := range snap.Models {
		cp.Models[i] = cloneDeliverable(m)
	}
	return &cp
}

func (c *FollowClientCatalogSync) ReferenceBasePricing(groupID int64, model string) *LiteLLMModelPricing {
	snap := c.snapshot(groupID)
	if snap == nil {
		return nil
	}
	i, ok := snap.byModel[strings.TrimSpace(model)]
	if !ok {
		return nil
	}
	p, _ := ExtractReferenceBasePricing(snap.Models[i].Pricing)
	return p
}

// FilterSellableModels 计算最终可售模型交集：
//
//	可售模型 = 正式供应（快照模型卡片）∩ 分组授权（GroupModelAllowlist）∩ 本站可用协议 ∩ 确定性正价
func (c *FollowClientCatalogSync) FilterSellableModels(
	ctx context.Context,
	group *Group,
	gatewaySvc *OpenAIGatewayService,
) []UpstreamDeliverableModel {
	if c == nil || group == nil {
		return nil
	}
	snap := c.snapshot(group.ID)
	if snap == nil || len(snap.Models) == 0 {
		return nil
	}
	snap = snap.pinned(group.CodexModelsManifestConfig)
	siteProtocols := groupSiteAvailableProtocols(group)
	if len(siteProtocols) == 0 {
		return nil
	}
	syntheticKey := &APIKey{GroupID: &group.ID, Group: group}
	out := make([]UpstreamDeliverableModel, 0, len(snap.Models))
	for _, m := range snap.Models {
		if !group.ModelAllowlist.Allows(m.ID) {
			continue
		}
		// 与本站当前分组开放协议求交集。
		var effectiveProtocols []string
		if len(m.SupportedProtocols) > 0 {
			verdict := gatewaySvc.CheckFollowClientProtocolDeterministicPricing(ctx, m.ID, syntheticKey)
			if verdict.Allowed {
				m.useReferencePrice = verdict.Snapshot.Source == DeterministicPricingSourceReference
				for _, proto := range m.SupportedProtocols {
					if slices.Contains(siteProtocols, proto) && !slices.Contains(effectiveProtocols, proto) {
						effectiveProtocols = append(effectiveProtocols, proto)
					}
				}
			}
		}
		if m.direct {
			// Direct routes keep their own pricing, even for names also sold
			// by an aggregate account. The shared directory has one price slot.
			m.Pricing = nil
			m.useReferencePrice = false
			for _, proto := range TextModelProtocols(group, group.Platform, m.ID) {
				if slices.Contains(siteProtocols, proto) && !slices.Contains(effectiveProtocols, proto) {
					effectiveProtocols = append(effectiveProtocols, proto)
				}
			}
		}
		if len(effectiveProtocols) == 0 {
			continue
		}
		item := cloneDeliverable(m)
		item.SupportedProtocols = effectiveProtocols
		out = append(out, item)
	}
	return out
}

func groupSiteAvailableProtocols(group *Group) []string {
	if group == nil {
		return nil
	}
	switch group.Platform {
	case PlatformOpenAI:
		var protos []string
		if !group.ClaudeCodeOnly {
			protos = []string{"chat_completions", "responses"}
		}
		if group.AllowMessagesDispatch {
			protos = append(protos, "messages")
		}
		return protos
	case PlatformAnthropic:
		return []string{"messages"}
	case PlatformGemini:
		return []string{"gemini"}
	case PlatformComposite:
		return []string{"chat_completions", "responses", "messages", "gemini"}
	default:
		return []string{"chat_completions", "responses"}
	}
}

// ExtractReferenceBasePricing 从上游目录快照的官方基础报价单向转换为按 Token 计量的基础参考价
// （仅单向导出基础单价，不替代分组授权、倍率、峰谷或例外价配置）。
func ExtractReferenceBasePricing(p *UpstreamDeliverablePricing) (*LiteLLMModelPricing, bool) {
	if p == nil || p.Input == nil || p.Unit != "per_1m_tokens" || p.Currency != "USD" || *p.Input <= 0 || p.Output <= 0 {
		return nil, false
	}
	for _, value := range []float64{*p.Input, p.Output, p.CacheWrite} {
		if value < 0 || math.IsInf(value, 0) || math.IsNaN(value) {
			return nil, false
		}
	}
	if p.CacheRead != nil && (*p.CacheRead < 0 || math.IsInf(*p.CacheRead, 0) || math.IsNaN(*p.CacheRead)) {
		return nil, false
	}
	const scale = 1e6
	out := &LiteLLMModelPricing{
		InputCostPerToken:           *p.Input / scale,
		OutputCostPerToken:          p.Output / scale,
		CacheCreationInputTokenCost: p.CacheWrite / scale,
	}
	if p.CacheRead != nil {
		out.CacheReadInputTokenCost = *p.CacheRead / scale
	}
	return out, true
}

type followClientRequestKey struct{}

type followClientRequest struct {
	apiKey   *APIKey
	model    string
	protocol string
	group    *GroupDeliverableCatalogSnapshot
}

// The transport capability may describe a conversion. Aggregate accounts
// instead need the original public model and incoming HTTP protocol.
func WithFollowClientRequest(ctx context.Context, model, protocol string, apiKey *APIKey) context.Context {
	return context.WithValue(ctx, followClientRequestKey{}, followClientRequest{model: strings.TrimSpace(model), protocol: protocol, apiKey: apiKey})
}

func (s *OpenAIGatewayService) withFollowClientSupply(ctx context.Context, groupID *int64) context.Context {
	req, ok := ctx.Value(followClientRequestKey{}).(followClientRequest)
	if !ok || groupID == nil || s.followClientCatalog == nil {
		return ctx
	}
	req.group = s.followClientCatalog.snapshot(*groupID)
	// A direct account may serve the same name even if an aggregate account
	// has no applicable rate. Exclude only the latter before reserving a slot.
	if req.group != nil {
		if i, exists := req.group.byModel[req.model]; exists && req.group.Models[i].direct && len(req.group.Models[i].SupportedProtocols) > 0 {
			at, _ := openAIPricingAtFromContext(ctx)
			verdict := s.CheckFollowClientProtocolDeterministicPricingAt(ctx, req.model, req.apiKey, at, OpenAIImageGenerationIntentFromContext(ctx))
			if !verdict.Allowed {
				req.group = nil
			}
		}
	}
	return context.WithValue(ctx, followClientRequestKey{}, req)
}

func supportsScheduledOpenAIModel(ctx context.Context, account *Account, model string, requireCompact bool) bool {
	req, ok := ctx.Value(followClientRequestKey{}).(followClientRequest)
	if ok && account.IsOpenAIFollowClientProtocolEnabled() {
		if req.group == nil {
			return false
		}
		source := req.group.accounts[account.ID]
		if source == nil || !slices.Contains(source.protocols[req.model], req.protocol) {
			return false
		}
		// Existing channel aliases apply only to accounts that actually rewrite the request.
		model = req.model
	}
	return model == "" || supportsOpenAIRequestModel(account, model, requireCompact)
}
