package handler

import (
	"log/slog"
	"sort"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

type groupModelCatalogModelDTO struct {
	Name                     string   `json:"name"`
	Platform                 string   `json:"platform"`
	SupportedProtocols       []string `json:"supported_protocols,omitempty"`
	RecommendedContextTokens *int64   `json:"recommended_context_tokens"`
	MaxOutputTokens          *int64   `json:"max_output_tokens"`
	ReasoningSupported       *bool    `json:"reasoning_supported"`
	SupportedReasoningLevels []string `json:"supported_reasoning_levels"`
	SupportsVision           *bool    `json:"supports_vision"`
}

type groupModelCatalogGroupDTO struct {
	ID                        int64                       `json:"id"`
	Name                      string                      `json:"name"`
	Description               string                      `json:"description"`
	Platform                  string                      `json:"platform"`
	SubscriptionType          string                      `json:"subscription_type"`
	IsExclusive               bool                        `json:"is_exclusive"`
	RateMultiplier            float64                     `json:"rate_multiplier"`
	UserRateMultiplier        *float64                    `json:"user_rate_multiplier,omitempty"`
	PeakRateEnabled           bool                        `json:"peak_rate_enabled"`
	PeakStart                 string                      `json:"peak_start"`
	PeakEnd                   string                      `json:"peak_end"`
	PeakRateMultiplier        float64                     `json:"peak_rate_multiplier"`
	PeakFactor                float64                     `json:"peak_factor"`
	AllowMessagesDispatch     bool                        `json:"allow_messages_dispatch"`
	ClaudeCodeOnly            bool                        `json:"claude_code_only"`
	AllowBatchImageGeneration bool                        `json:"allow_batch_image_generation"`
	Models                    []groupModelCatalogModelDTO `json:"models"`
}

type groupModelsResponse struct {
	Groups []groupModelCatalogGroupDTO `json:"groups"`
}

// GetGroupModels 返回当前登录用户可见分组的倍率、组内模型与客户端配置参数。
// GET /api/v1/groups/models
//
// 该接口独立于模型广场开关与官网定价页勾选名单，分组可见性与 GetAvailableGroups 保持一致。
func (h *ModelPlazaHandler) GetGroupModels(c *gin.Context) {
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}

	availableGroups, err := h.apiKeyService.GetAvailableGroups(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	userRates, err := h.apiKeyService.GetUserGroupRates(c.Request.Context(), subject.UserID)
	if err != nil {
		// 专属倍率仅是展示增强，读取失败降级为分组默认倍率。
		slog.Warn("group_models_user_rates_failed", "error", err, "user_id", subject.UserID)
		userRates = nil
	}

	catalog, err := h.plazaService.ListGroupModels(c.Request.Context(), availableGroups)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	acceptLanguage := c.GetHeader("Accept-Language")
	c.Writer.Header().Add("Vary", "Accept-Language")
	out := make([]groupModelCatalogGroupDTO, 0, len(catalog))
	for i := range catalog {
		g := &catalog[i]
		name, desc := g.I18n.Localize(acceptLanguage, g.Name, g.Description)
		models := make([]groupModelCatalogModelDTO, 0, len(g.Models))
		for j := range g.Models {
			m := &g.Models[j]
			models = append(models, groupModelCatalogModelDTO{
				Name:                     m.Name,
				Platform:                 m.Platform,
				SupportedProtocols:       m.SupportedProtocols,
				RecommendedContextTokens: m.RecommendedContextTokens,
				MaxOutputTokens:          m.MaxOutputTokens,
				ReasoningSupported:       m.ReasoningSupported,
				SupportedReasoningLevels: m.SupportedReasoningLevels,
				SupportsVision:           m.SupportsVision,
			})
		}
		dto := groupModelCatalogGroupDTO{
			ID:                        g.ID,
			Name:                      name,
			Description:               desc,
			Platform:                  g.Platform,
			SubscriptionType:          g.SubscriptionType,
			IsExclusive:               g.IsExclusive,
			RateMultiplier:            g.RateMultiplier,
			PeakRateEnabled:           g.PeakRateEnabled,
			PeakStart:                 g.PeakStart,
			PeakEnd:                   g.PeakEnd,
			PeakRateMultiplier:        g.PeakRateMultiplier,
			PeakFactor:                g.PeakFactor,
			AllowMessagesDispatch:     g.AllowMessagesDispatch,
			ClaudeCodeOnly:            g.ClaudeCodeOnly,
			AllowBatchImageGeneration: g.AllowBatchImageGeneration,
			Models:                    models,
		}
		if rate, exists := userRates[g.ID]; exists {
			r := rate
			dto.UserRateMultiplier = &r
		}
		out = append(out, dto)
	}

	sort.SliceStable(out, func(i, j int) bool {
		ri := effectiveGroupCatalogRate(out[i])
		rj := effectiveGroupCatalogRate(out[j])
		if ri != rj {
			return ri < rj
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})

	response.Success(c, groupModelsResponse{Groups: out})
}

func effectiveGroupCatalogRate(g groupModelCatalogGroupDTO) float64 {
	if g.UserRateMultiplier != nil {
		return *g.UserRateMultiplier
	}
	return g.RateMultiplier
}
