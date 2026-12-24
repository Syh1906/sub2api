package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type groupModelsTestUserRepo struct {
	service.UserRepository
	user *service.User
}

func (r groupModelsTestUserRepo) GetByID(context.Context, int64) (*service.User, error) {
	return r.user, nil
}

type groupModelsTestGroupRepo struct {
	service.GroupRepository
	groups []service.Group
}

func (r groupModelsTestGroupRepo) ListActive(context.Context) ([]service.Group, error) {
	return r.groups, nil
}

type groupModelsTestSubRepo struct {
	service.UserSubscriptionRepository
	subs []service.UserSubscription
}

func (r groupModelsTestSubRepo) ListActiveByUserID(context.Context, int64) ([]service.UserSubscription, error) {
	return r.subs, nil
}

type groupModelsTestRateRepo struct {
	service.UserGroupRateRepository
	rates map[int64]float64
}

func (r groupModelsTestRateRepo) GetByUserID(context.Context, int64) (map[int64]float64, error) {
	return r.rates, nil
}

type groupModelsTestChannelRepo struct {
	service.ChannelRepository
	channels []service.Channel
}

func (r groupModelsTestChannelRepo) ListAll(context.Context) ([]service.Channel, error) {
	return r.channels, nil
}

func TestGetGroupModelsIndependentOfPlazaSwitchVisibilityRatesAndI18n(t *testing.T) {
	gin.SetMode(gin.TestMode)

	allGroups := []service.Group{
		{
			ID:               1,
			Name:             "Public Group",
			Description:      "General use",
			I18n:             service.GroupI18n{"zh-CN": {Name: "通用组", Description: "适合日常问答。"}},
			Platform:         service.PlatformOpenAI,
			SubscriptionType: service.SubscriptionTypeStandard,
			RateMultiplier:   1.0,
		},
		{
			ID:               2,
			Name:             "Exclusive Authorized",
			Description:      "For engineering",
			Platform:         service.PlatformOpenAI,
			SubscriptionType: service.SubscriptionTypeStandard,
			IsExclusive:      true,
			RateMultiplier:   0.8,
		},
		{
			ID:               3,
			Name:             "Exclusive Hidden",
			Platform:         service.PlatformOpenAI,
			SubscriptionType: service.SubscriptionTypeStandard,
			IsExclusive:      true,
			RateMultiplier:   0.2,
		},
		{
			ID:               4,
			Name:             "Subscribed Plan",
			Platform:         service.PlatformAnthropic,
			SubscriptionType: service.SubscriptionTypeSubscription,
			RateMultiplier:   1.0,
		},
		{
			ID:               5,
			Name:             "Unsubscribed Plan",
			Platform:         service.PlatformAnthropic,
			SubscriptionType: service.SubscriptionTypeSubscription,
			RateMultiplier:   1.0,
		},
	}

	apiKeySvc := service.NewAPIKeyService(
		nil,
		groupModelsTestUserRepo{user: &service.User{ID: 7, AllowedGroups: []int64{2}}},
		groupModelsTestGroupRepo{groups: allGroups},
		groupModelsTestSubRepo{subs: []service.UserSubscription{{UserID: 7, GroupID: 4}}},
		groupModelsTestRateRepo{rates: map[int64]float64{1: 0.3}},
		nil,
		nil,
	)

	plazaSvc := service.NewModelPlazaService(
		groupModelsTestChannelRepo{
			channels: []service.Channel{
				{
					ID:       10,
					Name:     "ch",
					Status:   service.StatusActive,
					GroupIDs: []int64{1, 2, 4},
					ModelPricing: []service.ChannelModelPricing{
						{Platform: service.PlatformOpenAI, Models: []string{"deepseek-v4-flash"}},
						{Platform: service.PlatformAnthropic, Models: []string{"claude-sonnet-4-6"}},
					},
				},
			},
		},
		groupModelsTestGroupRepo{groups: allGroups},
		nil,
		nil,
		nil,
		nil,
		nil,
	)

	// settingService 为 nil（等价于广场未开启），GetGroupModels 仍须正常返回。
	h := NewModelPlazaHandler(plazaSvc, apiKeySvc, nil)

	// 未登录返回 401
	wUnauth := httptest.NewRecorder()
	cUnauth, _ := gin.CreateTestContext(wUnauth)
	cUnauth.Request = httptest.NewRequest(http.MethodGet, "/api/v1/groups/models", nil)
	h.GetGroupModels(cUnauth)
	require.Equal(t, http.StatusUnauthorized, wUnauth.Code)

	// 登录态请求，带中文 Accept-Language
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/groups/models", nil)
	c.Request.Header.Set("Accept-Language", "zh-CN")
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7})
	h.GetGroupModels(c)

	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Header().Values("Vary"), "Accept-Language")

	var resp struct {
		Code int                 `json:"code"`
		Data groupModelsResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, 0, resp.Code)
	require.Len(t, resp.Data.Groups, 3)

	// 按有效倍率升序：Group 1 (user rate 0.3) -> Group 2 (0.8) -> Group 4 (1.0)
	require.Equal(t, int64(1), resp.Data.Groups[0].ID)
	require.Equal(t, "通用组", resp.Data.Groups[0].Name)
	require.Equal(t, "适合日常问答。", resp.Data.Groups[0].Description)
	require.NotNil(t, resp.Data.Groups[0].UserRateMultiplier)
	require.Equal(t, 0.3, *resp.Data.Groups[0].UserRateMultiplier)
	require.Len(t, resp.Data.Groups[0].Models, 1)
	require.Equal(t, []string{"low", "high", "max"}, resp.Data.Groups[0].Models[0].SupportedReasoningLevels)

	require.Equal(t, int64(2), resp.Data.Groups[1].ID)
	require.True(t, resp.Data.Groups[1].IsExclusive)

	require.Equal(t, int64(4), resp.Data.Groups[2].ID)
	require.Equal(t, service.SubscriptionTypeSubscription, resp.Data.Groups[2].SubscriptionType)
	require.Len(t, resp.Data.Groups[2].Models, 1)
	require.Equal(t, []string{"low", "medium", "high", "max"}, resp.Data.Groups[2].Models[0].SupportedReasoningLevels)
}
