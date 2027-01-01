package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUsageUnrestrictedIncludesWeeklyWindowStart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)

	weeklyWindowStart := time.Date(2026, time.July, 13, 0, 30, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	c.Set(string(middleware.ContextKeySubscription), &service.UserSubscription{
		WeeklyWindowStart: &weeklyWindowStart,
	})

	handler := &GatewayHandler{}
	handler.usageUnrestricted(
		c,
		context.Background(),
		&service.APIKey{Group: &service.Group{
			Name:             "Weekly plan",
			SubscriptionType: service.SubscriptionTypeSubscription,
		}},
		middleware.AuthSubject{},
		nil,
		nil,
		nil,
	)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Subscription struct {
			WeeklyWindowStart *time.Time `json:"weekly_window_start"`
		} `json:"subscription"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Subscription.WeeklyWindowStart)
	require.True(t, weeklyWindowStart.Equal(*response.Subscription.WeeklyWindowStart))
}

type gatewayUsageStats struct {
	dailyUsageRepoStub
	dashboard, models bool
}

func (s *gatewayUsageStats) GetAPIKeyDashboardStats(context.Context, int64) (*usagestats.UserDashboardStats, error) {
	s.dashboard = true
	return &usagestats.UserDashboardStats{}, nil
}

func (s *gatewayUsageStats) GetModelStatsWithFilters(context.Context, time.Time, time.Time, int64, int64, int64, int64, *int16, *bool, *int8) ([]usagestats.ModelStat, error) {
	s.models = true
	return []usagestats.ModelStat{{}}, nil
}

type gatewayWallet struct {
	service.UserRepository
	userID int64
	err    error
}

func (r *gatewayWallet) GetWalletBalance(_ context.Context, id int64) (float64, error) {
	r.userID = id
	return 12.5, r.err
}

type gatewayRateLimits struct{ service.APIKeyRepository }

func (gatewayRateLimits) GetRateLimitData(context.Context, int64) (*service.APIKeyRateLimitData, error) {
	return &service.APIKeyRateLimitData{}, nil
}

func TestGatewayUsageBalanceView(t *testing.T) {
	limit := 18.0
	expires := time.Now().Add(48 * time.Hour).UTC()
	quota := &service.APIKey{ID: 3, Status: service.StatusAPIKeyActive, Quota: 10, QuotaUsed: 3, ExpiresAt: &expires, RateLimit5h: 2}
	plan := &service.APIKey{ID: 4, Group: &service.Group{Name: "Weekly", SubscriptionType: service.SubscriptionTypeSubscription, WeeklyLimitUSD: &limit}}
	noSubscription := &service.APIKey{ID: 6, Group: plan.Group}
	rateOnly := &service.APIKey{ID: 7, Status: service.StatusAPIKeyActive, RateLimit5h: 2, ExpiresAt: &expires}
	for _, tc := range []struct {
		name, query string
		key         *service.APIKey
		status      int
		stats       bool
	}{
		{"default", "", quota, 200, true},
		{"unrecognized", "?view=other", quota, 200, true},
		{"quota", "?view=balance", quota, 200, false},
		{"default wallet", "", &service.APIKey{ID: 5}, 200, true},
		{"default wallet error", "", &service.APIKey{ID: 5}, 500, true},
		{"default rate only", "", rateOnly, 200, true},
		{"rate only", "?view=balance", rateOnly, 200, false},
		{"missing subscription", "?view=balance", noSubscription, 200, false},
		{"wallet", "?view=balance", &service.APIKey{ID: 5}, 200, false},
		{"wallet error", "?view=balance", &service.APIKey{ID: 5}, 500, false},
		{"subscription", "?view=balance", plan, 200, false},
		{"authentication", "?view=balance", nil, 401, false},
		{"invalid days", "?view=balance&days=91", quota, 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stats := &gatewayUsageStats{}
			wallet := &gatewayWallet{}
			if tc.status == 500 {
				wallet.err = service.ErrUserNotFound
			}
			h := &GatewayHandler{
				usageService:  service.NewUsageService(stats, nil, nil, nil),
				userService:   service.NewUserService(wallet, nil, nil, nil),
				apiKeyService: service.NewAPIKeyService(gatewayRateLimits{}, nil, nil, nil, nil, nil, nil),
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage"+tc.query, nil)
			if tc.key != nil {
				c.Set(string(middleware.ContextKeyAPIKey), tc.key)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 13})
			}
			if tc.key == plan {
				c.Set(string(middleware.ContextKeySubscription), &service.UserSubscription{WeeklyUsageUSD: 6, ExpiresAt: expires})
			}
			h.Usage(c)
			require.Equal(t, tc.status, recorder.Code)
			require.Equal(t, tc.stats, stats.dashboard)
			require.Equal(t, tc.stats, stats.called)
			require.Equal(t, tc.stats, stats.models)
			var body map[string]any
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			for _, field := range []string{"usage", "daily_usage", "model_stats"} {
				_, exists := body[field]
				require.Equal(t, tc.stats && tc.status == 200, exists, field)
			}
			if tc.status != 200 {
				require.NotContains(t, body, "balance")
				return
			}
			if tc.stats {
				require.NotContains(t, body, "balance_available")
			} else {
				require.Equal(t, tc.key != rateOnly && tc.key != noSubscription, body["balance_available"])
			}
			switch tc.key {
			case rateOnly:
				require.NotContains(t, body, "quota")
				require.NotContains(t, body, "remaining")
				require.Contains(t, body, "expires_at")
				require.Len(t, body["rate_limits"], 1)
			case noSubscription:
				require.NotContains(t, body, "subscription")
				require.NotContains(t, body, "remaining")
			case quota:
				require.Equal(t, 7.0, body["remaining"])
				require.Equal(t, map[string]any{
					"limit": 10.0, "used": 3.0, "remaining": 7.0, "unit": "USD",
				}, body["quota"])
				require.Len(t, body["rate_limits"], 1)
				require.Contains(t, body, "expires_at")
			case plan:
				require.Equal(t, 12.0, body["remaining"])
				require.Contains(t, body["subscription"], "expires_at")
			default:
				require.Equal(t, int64(13), wallet.userID)
				require.Equal(t, 12.5, body["balance"])
				require.Equal(t, body["balance"], body["remaining"])
			}
		})
	}
}
