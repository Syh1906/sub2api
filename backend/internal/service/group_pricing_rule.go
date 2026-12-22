package service

import (
	"fmt"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

// GroupPriceRule 只用于新版分组价。旧记录沿用原有分组、渠道与目录的优先级。
type GroupPriceRule struct {
	Kind     string             `json:"kind"`
	Timezone string             `json:"timezone,omitempty"`
	Periods  []GroupPricePeriod `json:"periods,omitempty"`
}

type GroupPricePeriod struct {
	Start        string            `json:"start"`
	End          string            `json:"end"`
	WeekdaysOnly bool              `json:"weekdays_only,omitempty"`
	Prices       PricingInterval   `json:"prices"`
	Resolutions  []PricingInterval `json:"resolutions,omitempty"`
}

// 默认渠道映射只改变转发目标。对外型号有精确分组规则时，报价和结算都用该型号。
func (fields ChannelUsageFields) hasRequestedGroupRule(key *APIKey) bool {
	if key == nil || key.Group == nil || fields.OriginalModel == "" ||
		(fields.BillingModelSource != "" && fields.BillingModelSource != BillingModelSourceChannelMapped) {
		return false
	}
	name := normalizeChannelPricingModelName(fields.OriginalModel)
	for i := range key.Group.ModelPricing {
		p := &key.Group.ModelPricing[i]
		if p.GroupRule != nil && len(p.Models) == 1 && normalizeChannelPricingModelName(p.Models[0]) == name {
			return true
		}
	}
	return false
}

func (r *GroupPriceRule) at(now time.Time) *GroupPricePeriod {
	if len(r.Periods) == 0 {
		return nil
	}
	// 使用所选时区的当地时间，截止时刻不计入该时段。
	loc, err := loadChannelTimePricingLocation(r.Timezone)
	if err != nil {
		return nil
	}
	local := now.In(loc)
	date := local.Weekday()
	clock := local.Hour()*3600 + local.Minute()*60 + local.Second()
	for i := range r.Periods {
		p := &r.Periods[i]
		if p.WeekdaysOnly && (date == time.Saturday || date == time.Sunday) {
			continue
		}
		start, _ := parseChannelTime(p.Start, false)
		end, _ := parseChannelTime(p.End, true)
		if start <= clock && clock < end {
			return p
		}
	}
	return nil
}

func validateGroupTiers(rows []PricingInterval, resolution bool) error {
	if resolution {
		seen := map[string]bool{}
		for _, row := range rows {
			tier, ok := ClassifyImageBillingTier(row.TierLabel)
			if !ok || tier != row.TierLabel || seen[tier] || row.PerRequestPrice == nil || *row.PerRequestPrice < 0 {
				return fmt.Errorf("each resolution requires a unique tier and a nonnegative price")
			}
			seen[tier] = true
		}
		if !seen[ImageBillingSize2K] {
			return fmt.Errorf("the 2K base price is required")
		}
		return nil
	}
	if len(rows) < 2 {
		return fmt.Errorf("at least two context tiers required")
	}
	lower := 0
	for i, t := range rows {
		if t.MinTokens != lower || (t.MaxTokens == nil) != (i == len(rows)-1) || t.InputPrice == nil || t.OutputPrice == nil || t.CacheReadPrice == nil {
			return fmt.Errorf("context tiers must cover all lengths with input, cache and output rates")
		}
		if t.MaxTokens != nil {
			lower = *t.MaxTokens
		}
	}
	return nil
}

// 查询和结算共用同一份完整档位表。没有单列的尺寸使用 2K 价，显式零价保留。
func groupResolutionTiers(rows []PricingInterval) []PricingInterval {
	if len(rows) == 3 {
		return rows
	}
	prices := make(map[string]*float64, len(rows))
	for _, row := range rows {
		prices[row.TierLabel] = row.PerRequestPrice
	}
	out := make([]PricingInterval, 0, 3)
	for _, size := range []string{ImageBillingSize1K, ImageBillingSize2K, ImageBillingSize4K} {
		price := prices[size]
		if price == nil {
			price = prices[ImageBillingSize2K]
		}
		out = append(out, PricingInterval{TierLabel: size, PerRequestPrice: price})
	}
	return out
}

func validateGroupRule(p *ChannelModelPricing) error {
	r := p.GroupRule
	if len(p.Models) != 1 || strings.TrimSpace(p.Models[0]) == "" || strings.Contains(p.Models[0], "*") {
		return fmt.Errorf("a single exact model name is required")
	}
	switch r.Kind {
	case "official":
		if p.BillingMode != BillingModeToken || len(r.Periods) > 0 || len(p.Intervals) > 0 {
			return fmt.Errorf("official rates cannot be combined with custom rules")
		}
		return nil
	case "context", "usage":
		if p.BillingMode != BillingModeToken || p.InputPrice == nil || p.OutputPrice == nil || p.CacheReadPrice == nil {
			return fmt.Errorf("input, cache and output prices are required")
		}
		if r.Kind == "context" {
			if err := validateGroupTiers(p.Intervals, false); err != nil {
				return err
			}
		} else if len(p.Intervals) > 0 {
			return fmt.Errorf("unexpected token tiers")
		}
	case "resolution", "fixed":
		if p.BillingMode != BillingModePerRequest && p.BillingMode != BillingModeImage {
			return fmt.Errorf("request or image unit required")
		}
		if r.Kind == "resolution" {
			if err := validateGroupTiers(p.Intervals, true); err != nil {
				return err
			}
		} else if p.PerRequestPrice == nil || len(p.Intervals) > 0 {
			return fmt.Errorf("a fixed price is required")
		}
	default:
		return fmt.Errorf("unknown group pricing rule")
	}
	if len(r.Periods) == 0 {
		return nil
	}
	if _, err := loadChannelTimePricingLocation(r.Timezone); err != nil {
		return err
	}
	periods := make([]ChannelTimePricingPeriod, 0, len(r.Periods))
	for i := range r.Periods {
		x := &r.Periods[i]
		if (x.Start == "00:00" || x.Start == "00:00:00") && (x.End == "00:00" || x.End == "00:00:00") {
			return fmt.Errorf("period %d: start and end must differ", i+1)
		}
		if r.Kind != "resolution" && len(x.Resolutions) != 0 {
			return fmt.Errorf("period %d: resolution tiers require resolution pricing", i+1)
		}
		periods = append(periods, ChannelTimePricingPeriod{StartTime: x.Start, EndTime: x.End, Multiplier: 1})
		if err := validateIntervalPrices(&x.Prices, i); err != nil {
			return err
		}
		switch r.Kind {
		case "resolution":
			if err := validateGroupTiers(x.Resolutions, true); err != nil {
				return err
			}
		case "fixed":
			if x.Prices.PerRequestPrice == nil {
				return fmt.Errorf("missing period price")
			}
		default:
			if x.Prices.InputPrice == nil || x.Prices.OutputPrice == nil || x.Prices.CacheReadPrice == nil {
				return fmt.Errorf("missing period token rates")
			}
		}
	}
	_, err := parseChannelTimePeriods(periods)
	return err
}

// 报价不可用时禁止新建跟随规则。已生效的规则保留最近保存的厂商价格。
func (s *adminServiceImpl) prepareGroupPrices(platform string, prices, previous []ChannelModelPricing) ([]ChannelModelPricing, error) {
	rows, err := normalizeGroupModelPricing(platform, prices)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		p := &rows[i]
		if p.GroupRule == nil || p.GroupRule.Kind != "official" {
			continue
		}
		name := p.Models[0]
		prior := matchGroupModelPricing(&Group{ModelPricing: previous}, name)
		saved := prior != nil && prior.GroupRule != nil && prior.GroupRule.Kind == "official"
		// 编辑同组其他型号时，已回传快照的跟随项维持原值，不接受客户端改写的官方单价。
		if saved && p.InputPrice != nil {
			*p = *prior
			continue
		}
		quote := s.pricingService.OfficialQuote(name)
		if quote == nil {
			if !saved {
				return nil, infraerrors.BadRequest("MISSING_OFFICIAL_PRICE", "No verified token rates for this model")
			}
			*p = *prior
			continue
		}
		*p = quote.Base.card(p.Platform, name)
	}
	return rows, nil
}

// 分时价格替换整套当前档位，最后由统一计费入口应用一次请求倍率。
func (r *ModelPricingResolver) groupPricingAt(resolved *ResolvedPricing, model string, at time.Time) *ResolvedPricing {
	p := resolved.channelPricing
	if resolved.Source != PricingSourceGroup || p == nil || p.GroupRule == nil {
		return resolved
	}
	current, selected := r.billingService.groupCardAt(p, at)
	if !selected {
		return resolved
	}
	result := r.resolveConfiguredPricing(current, model, PricingSourceGroup)
	result.longContextPricingEnabled = p.GroupRule.Kind == "official"
	return result
}

// 未命中可选时段时使用基础价。官方报价暂不可用时沿用分组保存的价卡。
func (s *BillingService) groupCardAt(p *ChannelModelPricing, at time.Time) (*ChannelModelPricing, bool) {
	if p.GroupRule.Kind == "official" {
		if q := s.pricingService.officialQuoteAt(p.Models[0], at); q != nil {
			card := q.current().card(p.Platform, p.Models[0])
			return &card, true
		}
		return p, true
	}
	if period := p.GroupRule.at(at); period != nil {
		copy := *p
		copy.InputPrice, copy.OutputPrice, copy.CacheReadPrice = period.Prices.InputPrice, period.Prices.OutputPrice, period.Prices.CacheReadPrice
		copy.PerRequestPrice = period.Prices.PerRequestPrice
		copy.Intervals = period.Resolutions
		return &copy, true
	}
	return p, false
}

func scaledUnit(price *float64, factor float64) *float64 {
	if price == nil {
		return nil
	}
	value := *price * factor
	return &value
}
