package repository

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type testFusionModels map[int64]map[string]string

func (f testFusionModels) CompositeClientModels(context.Context, *service.Group) ([]service.ClientModel, error) {
	return []service.ClientModel{{ID: "chat-a", Protocols: []string{"responses"}}, {ID: "unpublished", Protocols: []string{"messages"}}}, nil
}

func (f testFusionModels) FusionModels(_ context.Context, group *service.Group) (map[string]string, error) {
	return f[group.ID], nil
}

func TestFusionKeyRouting(t *testing.T) {
	ctx := context.Background()
	repo, db := newAPIKeyRepoSQLite(t)
	migration, err := os.ReadFile("../../migrations/260_api_key_fusion_routes.sql")
	require.NoError(t, err)
	_, err = repo.sql.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	testFusionRouting(t, repo, db)
}

func testFusionRouting(t *testing.T, repo *apiKeyRepository, db *dbent.Client) {
	ctx := context.Background()
	owner := mustCreateAPIKeyRepoUser(t, ctx, db, "fusion-owner@example.org")
	other := mustCreateAPIKeyRepoUser(t, ctx, db, "fusion-other@example.org")
	var groups []int64
	t.Cleanup(func() {
		_, err := repo.sql.ExecContext(ctx, "DELETE FROM api_keys WHERE user_id IN ($1,$2)", owner.ID, other.ID)
		require.NoError(t, err)
		for _, id := range groups {
			_, err = repo.sql.ExecContext(ctx, "DELETE FROM groups WHERE id=$1", id)
			require.NoError(t, err)
		}
		_, err = repo.sql.ExecContext(ctx, "DELETE FROM users WHERE id IN ($1,$2)", owner.ID, other.ID)
		require.NoError(t, err)
	})
	require.NoError(t, db.User.UpdateOneID(owner.ID).SetBalance(10).Exec(ctx))
	add := func(name, platform string, uid int64) *service.APIKey {
		g, err := db.Group.Create().SetName("fusion-" + name).SetStatus(service.StatusActive).SetPlatform(platform).Save(ctx)
		require.NoError(t, err)
		groups = append(groups, g.ID)
		key := &service.APIKey{UserID: uid, Name: name, Key: "example-source-" + name, Status: service.StatusActive, GroupID: &g.ID, Quota: 5}
		require.NoError(t, repo.Create(ctx, key))
		return key
	}
	a := add("alpha", service.PlatformOpenAI, owner.ID)
	b := add("beta", service.PlatformGemini, owner.ID)
	require.NoError(t, db.Group.UpdateOneID(*a.GroupID).SetAllowMessagesDispatch(false).SetAllowImageGeneration(true).SetFallbackGroupID(*b.GroupID).SetFallbackGroupIDOnInvalidRequest(*b.GroupID).Exec(ctx))
	c := add("gamma", service.PlatformOpenAI, other.ID)
	catalog := testFusionModels{*a.GroupID: {"chat-a": service.PlatformOpenAI}, *b.GroupID: {"gem-b": service.PlatformGemini}, *c.GroupID: {"chat-c": service.PlatformOpenAI}}
	cfg := &config.Config{}
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	svc := service.NewAPIKeyService(repo, nil, nil, nil, nil, NewAPIKeyCache(client), cfg)
	svc.SetFusionCatalog(catalog)
	sources, err := svc.FusionSources(ctx, owner.ID, nil)
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, ids := range [][]int64{{a.ID}, {a.ID, a.ID}, {a.ID, c.ID}} {
		_, err = svc.CreateFusion(ctx, owner.ID, "joined", ids)
		require.ErrorIs(t, err, service.ErrFusionSources)
	}
	ids := []int64{a.ID, b.ID}
	catalog[*b.GroupID] = map[string]string{"jev-latest": service.PlatformTypeSafe}
	_, err = svc.CreateFusion(ctx, owner.ID, "unsupported", ids)
	require.ErrorIs(t, err, service.ErrFusionSources)
	catalog[*b.GroupID] = map[string]string{"gem-b": service.PlatformGemini}
	broken := &service.APIKey{UserID: owner.ID, Key: "example-rollback", Name: "rollback", Status: service.StatusActive}
	duplicate := service.FusionRoute{Model: "duplicate", SourceID: a.ID, GroupID: *a.GroupID}
	require.Error(t, repo.CreateFusion(ctx, broken, []service.FusionRoute{duplicate, duplicate}))
	exists, err := repo.ExistsByKey(ctx, broken.Key)
	require.NoError(t, err)
	require.False(t, exists)
	catalog[*b.GroupID]["chat-a"] = service.PlatformGemini
	_, err = svc.CreateFusion(ctx, owner.ID, "joined", ids)
	require.ErrorIs(t, err, service.ErrFusionConflict)
	delete(catalog[*b.GroupID], "chat-a")
	portal := gin.New()
	keys := handler.NewAPIKeyHandler(svc)
	login := func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: owner.ID})
	}
	portal.GET("/keys/fusion", login, keys.FusionSources)
	portal.POST("/keys/fusion", login, keys.CreateFusion)
	list := httptest.NewRecorder()
	portal.ServeHTTP(list, httptest.NewRequest("GET", "/keys/fusion", nil))
	require.Equal(t, 200, list.Code)
	require.Contains(t, list.Body.String(), "chat-a")
	require.NotContains(t, list.Body.String(), a.Key)
	require.NotContains(t, list.Body.String(), "chat-c")
	payload, err := json.Marshal(gin.H{"name": "joined", "source_key_ids": ids})
	require.NoError(t, err)
	created := httptest.NewRecorder()
	portal.ServeHTTP(created, httptest.NewRequest("POST", "/keys/fusion", strings.NewReader(string(payload))))
	require.Equal(t, 200, created.Code)
	require.Equal(t, "no-store", created.Header().Get("Cache-Control"))
	require.Contains(t, created.Body.String(), `"fusion":true`)
	var reply struct{ Data struct{ Key string } }
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &reply))
	key, err := svc.GetByKey(ctx, reply.Data.Key)
	require.NoError(t, err)
	require.Equal(t, owner.ID, key.UserID)
	require.True(t, key.IsFusion())
	_, err = svc.CreateFusion(ctx, owner.ID, "nested", []int64{a.ID, key.ID})
	require.ErrorIs(t, err, service.ErrFusionSources)
	_, err = svc.Update(ctx, key.ID, owner.ID, service.UpdateAPIKeyRequest{GroupID: a.GroupID})
	require.ErrorIs(t, err, service.ErrFusionSources)
	router := gin.New()
	auth := gin.HandlerFunc(middleware.NewAPIKeyAuthMiddleware(svc, nil, cfg, nil))
	google := middleware.APIKeyAuthWithSubscriptionGoogle(svc, nil, cfg)
	hit := func(c *gin.Context) {
		source, ok := middleware.GetAPIKeyFromContext(c)
		require.True(t, ok)
		require.True(t, source.IsFusion())
		require.Nil(t, source.Group.FallbackGroupID)
		require.Nil(t, source.Group.FallbackGroupIDOnInvalidRequest)
		require.False(t, source.Group.AllowImageGeneration)
		body, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)
		if c.Request.URL.Path == "/v1/chat/completions" {
			_, err = repo.IncrementQuotaUsed(ctx, source.ID, 1.25)
			require.NoError(t, err)
		}
		c.JSON(200, gin.H{"id": source.ID, "group": source.GroupID, "body": string(body)})
	}
	router.GET("/v1/models", auth, hit)
	router.GET("/v1beta/models", google, hit)
	router.POST("/v1/chat/completions", auth, hit)
	router.POST("/v1/messages", auth, (&handler.OpenAIGatewayHandler{}).Messages)
	router.POST("/v1/responses", auth, hit)
	router.POST("/v1beta/models/*modelAction", google, hit)
	router.POST("/v1/images/generations", auth, hit)
	call := func(path, body string, status int) string {
		t.Helper()
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key.Key)
		req.RemoteAddr = "192.0.2.1:1000"
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		require.Equal(t, status, resp.Code, resp.Body.String())
		require.NotContains(t, resp.Body.String(), "example-source")
		return resp.Body.String()
	}
	listed := call("/v1/models", "", 200)
	require.Contains(t, listed, "chat-a")
	require.Contains(t, listed, "gem-b")
	require.Contains(t, listed, `"supported_protocols":["chat_completions","responses"]`)
	require.NotContains(t, call("/v1/models?include_protocols=1", "", 200), "source_key_id")
	require.NoError(t, db.Group.UpdateOneID(*a.GroupID).SetPlatform(service.PlatformComposite).Exec(ctx))
	catalog[*a.GroupID]["published-without-route"] = service.PlatformOpenAI
	candidates, err := svc.FusionSources(ctx, owner.ID, []int64{a.ID})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, []string{"chat-a"}, candidates[0].Models)
	delete(catalog[*a.GroupID], "published-without-route")
	composite := call("/v1/models", "", 200)
	require.Contains(t, composite, `"supported_protocols":["responses"]`)
	require.NotContains(t, composite, "unpublished")
	require.NotContains(t, composite, `"supported_protocols":["chat_completions","responses"]`)
	require.NoError(t, db.Group.UpdateOneID(*a.GroupID).SetPlatform(service.PlatformOpenAI).Exec(ctx))
	call("/v1/messages", `{"model":"chat-a"}`, 403)
	gem := call("/v1beta/models", "", 200)
	require.Contains(t, gem, "models/gem-b")
	require.NotContains(t, gem, "chat-a")
	sessions := NewRefreshTokenCache(client)
	require.NoError(t, sessions.StartSession(ctx, "fusion-test", time.Hour))
	users := service.NewUserService(temporaryKeyUsers{newUserRepositoryWithSQL(db, repo.sql)}, nil, nil, nil)
	user, err := users.GetByID(ctx, owner.ID)
	require.NoError(t, err)
	tmp, err := svc.IssueTemporaryKey(ctx, service.TemporaryKeyBinding{UserID: owner.ID, KeyID: key.ID, SessionID: "fusion-test", SessionVersion: user.TokenVersion})
	require.NoError(t, err)
	full := key.Key
	key.Key = tmp.Credential
	require.NotContains(t, call("/v1/models", "", 200), "source_key_id")
	var temporaryCatalog struct {
		Data []struct {
			ID       string `json:"id"`
			SourceID int64  `json:"source_key_id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(call("/v1/models?include_protocols=1", "", 200)), &temporaryCatalog))
	require.Len(t, temporaryCatalog.Data, 2)
	require.Equal(t, "chat-a", temporaryCatalog.Data[0].ID)
	require.Equal(t, a.ID, temporaryCatalog.Data[0].SourceID)
	require.Equal(t, b.ID, temporaryCatalog.Data[1].SourceID)
	call("/v1/messages", `{"model":"chat-a"}`, 403)
	call("/v1/responses", `{"model":"chat-a"}`, 200)
	require.NoError(t, db.Group.UpdateOneID(*b.GroupID).SetPlatform(service.PlatformAntigravity).Exec(ctx))
	catalog[*b.GroupID]["gem-b"] = service.PlatformAntigravity
	require.NotContains(t, call("/v1beta/models", "", 200), "gem-b")
	call("/v1beta/models/gem-b:generateContent", "{}", 404)
	require.NoError(t, db.Group.UpdateOneID(*b.GroupID).SetPlatform(service.PlatformGemini).Exec(ctx))
	catalog[*b.GroupID]["gem-b"] = service.PlatformGemini
	key.Key = full
	for path, expected := range map[string]*service.APIKey{"/v1/chat/completions": a, "/v1/responses": a, "/v1beta/models/gem-b:streamGenerateContent": b} {
		body := `{"model":"chat-a","stream":true}`
		if expected == b {
			body = `{"contents":[]}`
		}
		var got struct {
			ID, Group int64
			Body      string
		}
		require.NoError(t, json.Unmarshal([]byte(call(path, body, 200)), &got))
		require.Equal(t, expected.ID, got.ID)
		require.Equal(t, *expected.GroupID, got.Group)
		require.Equal(t, body, got.Body)
	}
	for id, want := range map[int64]float64{key.ID: 0, a.ID: 1.25, b.ID: 0} {
		got, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, got.QuotaUsed)
	}
	const text = "/v1/chat/completions"
	const valid = `{"model":"chat-a"}`
	call(text, `{"model":"unknown"}`, 404)
	call(text, `{"model":"chat-a","model":"gem-b"}`, 400)
	call(text, `{}`, 400)
	call("/v1/images/generations", valid, 403)
	require.NoError(t, db.Group.UpdateOneID(*a.GroupID).SetIsExclusive(true).Exec(ctx))
	call(text, valid, 403)
	require.NotContains(t, call("/v1/models", "", 200), "chat-a")
	require.NoError(t, db.Group.UpdateOneID(*a.GroupID).SetIsExclusive(false).Exec(ctx))
	require.NoError(t, db.APIKey.UpdateOneID(a.ID).SetIPWhitelist([]string{"198.51.100.1"}).Exec(ctx))
	call(text, valid, 403)
	require.NotContains(t, call("/v1/models", "", 200), "chat-a")
	require.NoError(t, db.APIKey.UpdateOneID(a.ID).ClearIPWhitelist().SetQuotaUsed(5).Exec(ctx))
	call(text, valid, 429)
	require.NoError(t, db.APIKey.UpdateOneID(a.ID).SetQuotaUsed(0).SetExpiresAt(time.Now().Add(-time.Minute)).Exec(ctx))
	call(text, valid, 403)
	require.NoError(t, db.APIKey.UpdateOneID(a.ID).ClearExpiresAt().SetStatus("inactive").Exec(ctx))
	call(text, valid, 401)
	require.Contains(t, call("/v1/models", "", 200), "gem-b")
	require.NoError(t, db.APIKey.UpdateOneID(a.ID).SetStatus("active").SetGroupID(*b.GroupID).Exec(ctx))
	call(text, valid, 404)
	require.NoError(t, db.APIKey.UpdateOneID(a.ID).SetGroupID(*a.GroupID).Exec(ctx))
	require.NoError(t, svc.Delete(ctx, a.ID, owner.ID))
	call(text, valid, 404)
	routes, err := repo.FusionRoutes(ctx, key)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	require.Equal(t, b.ID, routes[0].SourceID)
	delete(catalog[*b.GroupID], "gem-b")
	call("/v1beta/models/gem-b:generateContent", "{}", 404)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetStatus("inactive").Exec(ctx))
	call("/v1/models", "", 401)
	require.NoError(t, svc.Delete(ctx, key.ID, owner.ID))
	call("/v1/models", "", 401)
	_, err = svc.GetByID(ctx, b.ID)
	require.NoError(t, err)
}
