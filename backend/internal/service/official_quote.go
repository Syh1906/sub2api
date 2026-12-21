package service

import (
	"strings"
	"time"
)

// OfficialQuote 仅接受明确归属于厂商的报价。目录加载时间与人工核对日期分别记录。
type OfficialQuote struct {
	Base       VendorPriceReference  `json:"base"`
	Peak       *VendorPriceReference `json:"peak,omitempty"`
	PeakActive bool                  `json:"peak_active"`
	CheckedAt  string                `json:"checked_at,omitempty"`
	CatalogAt  *time.Time            `json:"catalog_at,omitempty"`
}

func isScheduledDeepSeek(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "deepseek-v4.1-flash", "deepseek-v4.1-flash-1214", "deepseek-flash", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp", "deepseek-v4-pro", "deepseek-v4-pro-0813":
		return true
	}
	return false
}

func (s *PricingService) OfficialQuote(model string) *OfficialQuote {
	return s.officialQuoteAt(model, time.Now())
}

func (s *PricingService) officialQuoteAt(model string, now time.Time) *OfficialQuote {
	if isScheduledDeepSeek(model) {
		input, output, read := deepseekFlashOffPeakInputPrice, deepseekFlashOffPeakOutputPrice, deepseekFlashOffPeakCacheRead
		if isDeepSeekProModel(model) {
			input, output, read = deepseekProOffPeakInputPrice, deepseekProOffPeakOutputPrice, deepseekProOffPeakCacheRead
		}
		base := VendorPriceReference{Model: model, SourceURL: "https://api-docs.deepseek.com/quick_start/pricing/", Input: &input, Output: &output, CacheRead: &read}
		peak := base
		peak.Input, peak.Output, peak.CacheRead = scaledUnit(base.Input, deepSeekPeakFactor), scaledUnit(base.Output, deepSeekPeakFactor), scaledUnit(base.CacheRead, deepSeekPeakFactor)
		return &OfficialQuote{Base: base, Peak: &peak, PeakActive: deepseekPeakMultiplierAt(now) > 1, CheckedAt: "2026-12-21"}
	}
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	data := s.pricingData[model]
	if data == nil || data.vendorReference == nil {
		return nil
	}
	row := data.vendorReference
	if row.Input == nil || row.Output == nil {
		return nil
	}
	q := &OfficialQuote{Base: *row}
	if !s.lastUpdated.IsZero() {
		t := s.lastUpdated
		q.CatalogAt = &t
	}
	return q
}

func (q *OfficialQuote) current() *VendorPriceReference {
	if q.PeakActive {
		return q.Peak
	}
	return &q.Base
}

func (b *VendorPriceReference) card(platform, model string) ChannelModelPricing {
	return ChannelModelPricing{Platform: platform, Models: []string{model}, GroupRule: &GroupPriceRule{Kind: "official"}, BillingMode: BillingModeToken,
		InputPrice: b.Input, OutputPrice: b.Output, CacheReadPrice: b.CacheRead, CacheWritePrice: b.CacheWrite, CacheWrite1hPrice: b.CacheWrite1h, ImageInputPrice: b.ImageInput, ImageOutputPrice: b.ImageOutput}
}

// 按国务院办公厅公布的放假日期，周末调休上班仍按厂商周末价。
// https://www.beijing.gov.cn/cs/gncs/zcwj/202603/t20260327_4568275.html
// https://chinajob.mohrss.gov.cn/h5/c/2026-11-09/635850.shtml
func deepSeekHoliday(local time.Time) bool {
	year, month, day := local.Date()
	date := int(month)*100 + day
	switch year {
	case 2026:
		return date <= 103 || date >= 215 && date <= 223 || date >= 404 && date <= 406 || date >= 501 && date <= 505 || date >= 619 && date <= 621 || date >= 925 && date <= 927 || date >= 1001 && date <= 1007
	case 2027:
		return date <= 103 || date >= 205 && date <= 213 || date >= 403 && date <= 405 || date >= 501 && date <= 505 || date == 609 || date == 915 || date >= 1001 && date <= 1007
	}
	return false
}
