package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGatewayHandlerModels_FollowClientCatalogIntersection(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/models", r.URL.Path)
		require.Equal(t, "1", r.URL.Query().Get("include_protocols"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"deepseek-v4","supported_protocols":["chat_completions","responses","messages"]},
			{"id":"deepseek-unpriced","supported_protocols":["chat_completions"]},
			{"id":"other-family","supported_protocols":["chat_completions"]}
		]}`))
	}))
	defer upstream.Close()

	inputPrice := 0.28 / 1e6
	outputPrice := 0.42 / 1e6
	group := &service.Group{
		ID:             88,
		Name:           "deepseek-series",
		Platform:       service.PlatformOpenAI,
		RateMultiplier: 0.3,
		ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"deepseek-*"}},
		ModelPricing: []service.ChannelModelPricing{
			{
				Models:      []string{"deepseek-v4"},
				BillingMode: service.BillingModeToken,
				InputPrice:  &inputPrice,
				OutputPrice: &outputPrice,
			},
		},
	}

	billingSvc := service.NewBillingService(&config.Config{}, nil)
	resolver := service.NewModelPricingResolver(nil, billingSvc)
	openAISvc := service.NewOpenAIGatewayService(
		nil, nil, nil, nil, nil, nil, nil,
		&config.Config{}, nil, nil, billingSvc, nil, nil, nil, nil, nil, nil, resolver, nil, nil, nil, nil,
	)

	syncer := service.NewFollowClientCatalogSync(upstream.Client())
	acct := &service.Account{
		ID:       901,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "internal-key",
			"base_url": upstream.URL,
		},
		Extra: map[string]any{
			service.OpenAIFollowClientProtocolExtraKey: true,
		},
	}
	group.CodexModelsManifestConfig = service.GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{acct.ID}}
	_, err := syncer.SyncGroupSnapshot(context.Background(), group.ID, acct)
	require.NoError(t, err)
	openAISvc.SetFollowClientCatalogSync(syncer)

	h := &GatewayHandler{
		gatewayService:       &service.GatewayService{},
		openAIGatewayService: openAISvc,
	}

	// 1. GET /v1/models?include_protocols=1 returns only formal supply ∩ allowlist ∩ site protocols (no messages) ∩ deterministic positive pricing.
	recProto := httptest.NewRecorder()
	cProto, _ := gin.CreateTestContext(recProto)
	cProto.Request = httptest.NewRequest(http.MethodGet, "/v1/models?include_protocols=1", nil)
	cProto.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group})
	h.Models(cProto)
	require.Equal(t, http.StatusOK, recProto.Code)
	require.JSONEq(t, `{"object":"list","data":[{"id":"deepseek-v4","supported_protocols":["chat_completions","responses"]}]}`, recProto.Body.String())

	// 2. Plain GET /v1/models serves the same filtered sellable model list.
	recPlain := httptest.NewRecorder()
	cPlain, _ := gin.CreateTestContext(recPlain)
	cPlain.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	cPlain.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group})
	h.Models(cPlain)
	require.Equal(t, http.StatusOK, recPlain.Code)
	var listResp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recPlain.Body.Bytes(), &listResp))
	require.Len(t, listResp.Data, 1)
	require.Equal(t, "deepseek-v4", listResp.Data[0].ID)

	// The OpenAI-specific Codex handler must honor the priced, pinned feed.
	group.ModelPricing[0].Models = append(group.ModelPricing[0].Models, "deepseek-unpriced")
	codex := &OpenAIGatewayHandler{gatewayService: openAISvc}
	request := func(etag string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/models?client_version=1.0", nil)
		c.Request.Header.Set("If-None-Match", etag)
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{ID: 1, GroupID: &group.ID, Group: group})
		codex.CodexModels(c)
		return rec
	}
	first := request("")
	require.Equal(t, http.StatusOK, first.Code)
	require.Equal(t, []string{"deepseek-v4"}, codexHandlerManifestSlugs(t, first))
	require.NotEmpty(t, first.Header().Get("ETag"))
	require.Equal(t, http.StatusNotModified, request(first.Header().Get("ETag")).Code)
	group.ModelPricing = nil
	empty := request(first.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, empty.Code)
	require.Empty(t, codexHandlerManifestSlugs(t, empty))
}
