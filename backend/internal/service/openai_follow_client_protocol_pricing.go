package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

var ErrFollowClientProtocolPricingUnavailable = errors.New("deterministic positive model pricing is required")

type DeterministicPricingSource string

const (
	DeterministicPricingSourceGroup     DeterministicPricingSource = PricingSourceGroup
	DeterministicPricingSourceChannel   DeterministicPricingSource = PricingSourceChannel
	DeterministicPricingSourceReference DeterministicPricingSource = "reference"
	DeterministicPricingSourceCatalog   DeterministicPricingSource = "catalog"
)

type DeterministicPricingVerdict struct {
	Allowed  bool
	Reason   string
	Snapshot FollowClientProtocolPricingSnapshot
}

// 保存请求时生效的价卡和倍率。ResolvedPricing 含未导出字段，只在计算时从价卡构造。
type FollowClientProtocolPricingSnapshot struct {
	PricingAt                 time.Time                  `json:"pricing_at"`
	RequestedModel            string                     `json:"requested_model"`
	GroupID                   int64                      `json:"group_id"`
	Source                    DeterministicPricingSource `json:"source"`
	BaseMultiplier            float64                    `json:"base_multiplier"`
	EffectiveMultiplier       float64                    `json:"effective_multiplier"`
	ImageMultiplier           float64                    `json:"image_multiplier"`
	PeakFactor                float64                    `json:"peak_factor"`
	LongContextPricingEnabled bool                       `json:"long_context_pricing_enabled"`
	ConfiguredPricing         *ChannelModelPricing       `json:"configured_pricing,omitempty"`
	TokenRates                *ModelPricing              `json:"token_rates,omitempty"`
}

func hasPositiveLiteLLMPricing(p *LiteLLMModelPricing, isImageRoute bool) bool {
	return (isImageRoute && p.OutputCostPerImage > 0) ||
		(!p.TokenPricingAbsent && p.InputCostPerToken > 0 && p.OutputCostPerToken > 0)
}

// 只有部分区间有价时，必须有可覆盖剩余请求的基础价。
func hasPositiveConfiguredPricing(cfg *ChannelModelPricing, isImageRoute bool) bool {
	switch cfg.BillingMode {
	case BillingModeVideo:
		return false
	case BillingModeImage, BillingModePerRequest:
		if cfg.BillingMode == BillingModeImage && !isImageRoute {
			return false
		}
		if cfg.GroupRule != nil && cfg.GroupRule.Kind == "resolution" {
			for _, iv := range groupResolutionTiers(cfg.Intervals) {
				if iv.PerRequestPrice == nil || *iv.PerRequestPrice <= 0 {
					return false
				}
			}
			return true
		}
		return cfg.PerRequestPrice != nil && *cfg.PerRequestPrice > 0
	case BillingModeToken, "":
		base := &ModelPricing{}
		applyChannelTokenPriceOverrides(base, cfg)
		hasBase := base.InputPricePerToken > 0 && base.OutputPricePerToken > 0
		nextMin := 0
		openEnded := false
		for _, iv := range cfg.Intervals {
			tier := intervalToModelPricing(&iv, base, cfg)
			if tier.InputPricePerToken <= 0 || tier.OutputPricePerToken <= 0 {
				return false
			}
			if !hasBase && (openEnded || iv.MinTokens != nextMin) {
				return false
			}
			if iv.MaxTokens == nil {
				openEnded = true
			} else {
				nextMin = *iv.MaxTokens
			}
		}
		return hasBase || openEnded
	default:
		return false
	}
}

// ChannelModelPricing.Clone 已复制切片、映射和时段，单价和区间边界仍引用原始数值。
func freezeFollowClientRates(card *ChannelModelPricing) {
	clone := cloneGroupValuePointer[float64]
	card.InputPrice = clone(card.InputPrice)
	card.OutputPrice = clone(card.OutputPrice)
	card.CacheWritePrice = clone(card.CacheWritePrice)
	card.CacheWrite1hPrice = clone(card.CacheWrite1hPrice)
	card.CacheWrite12hPrice = clone(card.CacheWrite12hPrice)
	card.CacheReadPrice = clone(card.CacheReadPrice)
	card.FastMultiplier = clone(card.FastMultiplier)
	card.FlexMultiplier = clone(card.FlexMultiplier)
	card.ImageInputPrice = clone(card.ImageInputPrice)
	card.ImageOutputPrice = clone(card.ImageOutputPrice)
	card.PerRequestPrice = clone(card.PerRequestPrice)
	for i := range card.Intervals {
		tier := &card.Intervals[i]
		tier.MaxTokens = cloneGroupValuePointer(tier.MaxTokens)
		tier.InputPrice = clone(tier.InputPrice)
		tier.OutputPrice = clone(tier.OutputPrice)
		tier.CacheWritePrice = clone(tier.CacheWritePrice)
		tier.CacheWrite1hPrice = clone(tier.CacheWrite1hPrice)
		tier.CacheWrite12hPrice = clone(tier.CacheWrite12hPrice)
		tier.CacheReadPrice = clone(tier.CacheReadPrice)
		tier.InputMultiplier = clone(tier.InputMultiplier)
		tier.OutputMultiplier = clone(tier.OutputMultiplier)
		tier.CacheWriteMultiplier = clone(tier.CacheWriteMultiplier)
		tier.CacheReadMultiplier = clone(tier.CacheReadMultiplier)
		tier.PerRequestPrice = clone(tier.PerRequestPrice)
	}
}

func (s *OpenAIGatewayService) followClientChannelPricing(ctx context.Context, groupID int64, model string) (*ChannelModelPricing, error) {
	if s.resolver == nil || s.resolver.channelService == nil {
		return nil, nil
	}
	lk, err := s.resolver.channelService.lookupGroupChannel(ctx, groupID)
	if err != nil || lk == nil {
		return nil, err
	}
	card := lookupPricingAcrossPlatforms(lk.cache, groupID, lk.platform, model)
	if card == nil {
		return nil, nil
	}
	cp := card.Clone()
	return &cp, nil
}

func (s *OpenAIGatewayService) resolveFollowClientEffectiveMultiplier(
	ctx context.Context, apiKey *APIKey, pricingAt time.Time,
) (baseMultiplier, effectiveMultiplier, imageMultiplier, peakFactor float64) {
	baseMultiplier = 1
	if s.cfg != nil && s.cfg.Default.RateMultiplier > 0 {
		baseMultiplier = s.cfg.Default.RateMultiplier
	}
	peakFactor = 1
	if group := apiKeyGroup(apiKey); group != nil {
		baseMultiplier = group.RateMultiplier
		if apiKey.User != nil {
			baseMultiplier = s.ResolveUserGroupRateMultiplier(ctx, apiKey.User.ID, group.ID, group.RateMultiplier)
		}
		peakFactor = group.PeakMultiplierAt(pricingAt)
	}
	return baseMultiplier, baseMultiplier * peakFactor, resolveImageRateMultiplier(apiKey, baseMultiplier), peakFactor
}

func (s *OpenAIGatewayService) CheckFollowClientProtocolDeterministicPricing(
	ctx context.Context, requestedModel string, apiKey *APIKey,
) DeterministicPricingVerdict {
	return s.CheckFollowClientProtocolDeterministicPricingAt(ctx, requestedModel, apiKey, time.Now(), false)
}

// 列表和调用共用定价顺序。显式配置无效时直接拒绝，避免把运营定价替换为目录价。
func (s *OpenAIGatewayService) CheckFollowClientProtocolDeterministicPricingAt(
	ctx context.Context, requestedModel string, apiKey *APIKey, pricingAt time.Time, isImageRoute bool,
) DeterministicPricingVerdict {
	model := strings.TrimSpace(requestedModel)
	if model == "" {
		return DeterministicPricingVerdict{Reason: "empty_model"}
	}
	if s == nil || s.billingService == nil {
		return DeterministicPricingVerdict{Reason: "pricing_service_unavailable"}
	}
	if pricingAt.IsZero() {
		pricingAt = time.Now()
	}
	group := apiKeyGroup(apiKey)
	if group != nil && !group.ModelAllowlist.Allows(model) {
		return DeterministicPricingVerdict{Reason: "model_not_allowed"}
	}
	snap := FollowClientProtocolPricingSnapshot{PricingAt: pricingAt, RequestedModel: model, LongContextPricingEnabled: true}
	snap.BaseMultiplier, snap.EffectiveMultiplier, snap.ImageMultiplier, snap.PeakFactor = s.resolveFollowClientEffectiveMultiplier(ctx, apiKey, pricingAt)
	if snap.EffectiveMultiplier <= 0 {
		return DeterministicPricingVerdict{Reason: "non_positive_group_multiplier"}
	}

	prices := s.billingService.pricingService
	var catalog *LiteLLMModelPricing
	if group != nil {
		snap.GroupID = group.ID
		snap.LongContextPricingEnabled = group.LongContextPricingEnabled
		cfg := matchGroupModelPricing(group, model)
		if cfg != nil {
			snap.Source = DeterministicPricingSourceGroup
			if rule := cfg.GroupRule; rule != nil {
				cfg, _ = s.billingService.groupCardAt(cfg, pricingAt)
				snap.LongContextPricingEnabled = rule.Kind == "context" || rule.Kind == "official"
				// 锁定已选定的时段和官方单价，补查时不再访问报价服务。
				if rule.Kind == "official" {
					cfg.GroupRule = nil
					if exact := prices.exactModelPricing(model); exact != nil {
						snap.TokenRates = exact.tokenRates(model)
					}
				} else {
					cfg.GroupRule = &GroupPriceRule{Kind: rule.Kind}
				}
			}
		} else {
			var err error
			cfg, err = s.followClientChannelPricing(ctx, group.ID, model)
			if err != nil {
				slog.Warn("failed to load channel pricing", "group_id", group.ID, "error", err)
				return DeterministicPricingVerdict{Reason: "channel_pricing_unavailable"}
			}
			snap.Source = DeterministicPricingSourceChannel
		}
		if cfg != nil {
			if !hasPositiveConfiguredPricing(cfg, isImageRoute) {
				return DeterministicPricingVerdict{Reason: "non_positive_configured_pricing"}
			}
			freezeFollowClientRates(cfg)
			snap.ConfiguredPricing = cfg
			return DeterministicPricingVerdict{Allowed: true, Snapshot: snap}
		}
		catalog = s.followClientCatalog.ReferenceBasePricing(group.ID, model)
		snap.Source = DeterministicPricingSourceReference
	}
	if catalog == nil {
		catalog = prices.exactModelPricing(model)
		snap.Source = DeterministicPricingSourceCatalog
	}
	if catalog == nil {
		return DeterministicPricingVerdict{Reason: "missing_deterministic_pricing"}
	}
	if !hasPositiveLiteLLMPricing(catalog, isImageRoute) {
		return DeterministicPricingVerdict{Reason: "non_positive_catalog_pricing"}
	}
	snap.TokenRates = catalog.tokenRates(model)
	// 本地目录仅对已公布分时价的确切型号应用官方峰谷规则，并保留管理员覆盖项。
	if snap.Source == DeterministicPricingSourceCatalog && isScheduledDeepSeek(model) {
		official := prices.officialQuoteAt(model, pricingAt).current()
		if !catalog.priceOverrides.input {
			snap.TokenRates.InputPricePerToken = *official.Input
		}
		if !catalog.priceOverrides.output {
			snap.TokenRates.OutputPricePerToken = *official.Output
		}
		if !catalog.priceOverrides.cacheRead {
			snap.TokenRates.CacheReadPricePerToken = *official.CacheRead
		}
	}
	return DeterministicPricingVerdict{Allowed: true, Snapshot: snap}
}

func (s *OpenAIGatewayService) CalculateFollowClientSnapshotCost(
	ctx context.Context,
	snapshot FollowClientProtocolPricingSnapshot,
	tokens UsageTokens,
	serviceTier string,
	reasoningEffort string,
	longContextBillingGate *bool,
	modelLongContextExempt bool,
) (*CostBreakdown, error) {
	if s == nil || s.billingService == nil {
		return nil, fmt.Errorf("%w: billing service unavailable", ErrFollowClientProtocolPricingUnavailable)
	}
	resolver := s.resolver
	if resolver == nil {
		resolver = NewModelPricingResolver(s.channelService, s.billingService)
	}
	resolved := &ResolvedPricing{
		Mode: BillingModeToken, Source: string(snapshot.Source),
		longContextPricingEnabled: snapshot.LongContextPricingEnabled,
	}
	if snapshot.TokenRates != nil {
		resolved.BasePricing = snapshot.TokenRates
		resolved.SupportsCacheBreakdown = snapshot.TokenRates.SupportsCacheBreakdown
	}
	if cfg := snapshot.ConfiguredPricing; cfg != nil {
		resolved.channelPricing = cfg
		if cfg.BillingMode != "" {
			resolved.Mode = cfg.BillingMode
		}
		if resolved.Mode == BillingModeToken {
			resolver.applyTokenOverrides(cfg, resolved)
		} else {
			resolver.applyRequestTierOverrides(cfg, resolved)
		}
	} else if snapshot.TokenRates == nil {
		return nil, fmt.Errorf("%w: empty pricing snapshot for %s", ErrFollowClientProtocolPricingUnavailable, snapshot.RequestedModel)
	}
	return s.billingService.CalculateCostUnified(CostInput{
		Ctx:                            ctx,
		Model:                          snapshot.RequestedModel,
		Tokens:                         tokens,
		RateMultiplier:                 snapshot.EffectiveMultiplier,
		PricingAt:                      snapshot.PricingAt,
		ServiceTier:                    serviceTier,
		ReasoningEffort:                reasoningEffort,
		Resolver:                       resolver,
		Resolved:                       resolved,
		LongContextBillingEnabled:      longContextBillingGate,
		DisableModelLongContextPricing: modelLongContextExempt,
	})
}
