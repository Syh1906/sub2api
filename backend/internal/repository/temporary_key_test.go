package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type temporaryKeyUsers struct{ service.UserRepository }

func (temporaryKeyUsers) GetUserAvatar(context.Context, int64) (*service.UserAvatar, error) {
	return nil, nil
}

func TestTemporaryKeyHTTPAccess(t *testing.T) {
	ctx := context.Background()
	repo, db := newAPIKeyRepoSQLite(t)
	owner := mustCreateAPIKeyRepoUser(t, ctx, db, "access@example.org")
	require.NoError(t, db.User.UpdateOneID(owner.ID).SetBalance(1).Exec(ctx))
	key := &service.APIKey{UserID: owner.ID, Key: "original-test-key", Name: "Example", Status: service.StatusActive, Quota: 0.1, IPWhitelist: []string{"192.0.2.0/24"}}
	require.NoError(t, repo.Create(ctx, key))
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	sessions := NewRefreshTokenCache(client)
	cfg := &config.Config{}
	cfg.JWT.Secret = strings.Repeat("test", 10)
	cfg.JWT.AccessTokenExpireMinutes = 30
	cfg.JWT.RefreshTokenExpireDays = 1
	users := temporaryKeyUsers{newUserRepositoryWithSQL(db, repo.sql)}
	auth := service.NewAuthService(db, users, nil, sessions, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	pair, err := auth.GenerateTokenPair(ctx, owner, "")
	require.NoError(t, err)
	jwt := middleware.NewJWTAuthMiddleware(auth, service.NewUserService(users, nil, nil, nil), nil, nil)
	svc := service.NewAPIKeyService(repo, nil, nil, nil, nil, NewAPIKeyCache(client), cfg)
	router := gin.New()
	router.POST("/keys/:id/temporary", gin.HandlerFunc(jwt), handler.NewAPIKeyHandler(svc).IssueTemporaryKey)
	issue := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/keys/"+strconv.FormatInt(key.ID, 10)+"/temporary", nil)
	req.Header.Set("Authorization", "Bearer "+pair.AccessToken)
	router.ServeHTTP(issue, req)
	require.Equal(t, http.StatusOK, issue.Code)
	require.Equal(t, "no-store", issue.Header().Get("Cache-Control"))
	require.NotContains(t, issue.Body.String(), key.Key)
	var grant struct{ Data service.TemporaryKey }
	require.NoError(t, json.Unmarshal(issue.Body.Bytes(), &grant))
	require.True(t, service.IsTemporaryKey(grant.Data.Credential))
	matchKey := func(c *gin.Context) {
		active, ok := middleware.GetAPIKeyFromContext(c)
		require.True(t, ok)
		require.Equal(t, key.ID, active.ID)
		require.Equal(t, owner.ID, active.UserID)
		c.Status(http.StatusNoContent)
	}
	router.GET("/v1/models", gin.HandlerFunc(middleware.NewAPIKeyAuthMiddleware(svc, nil, cfg, nil)), matchKey)
	router.GET("/v1beta/models", middleware.APIKeyAuthWithSubscriptionGoogle(svc, nil, cfg), matchKey)
	check := func(ip string, want int) {
		t.Helper()
		for _, path := range []string{"/v1/models", "/v1beta/models"} {
			request := httptest.NewRequest("GET", path, nil)
			request.Header.Set("Authorization", "Bearer "+grant.Data.Credential)
			request.RemoteAddr = ip
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, request)
			require.Equal(t, want, resp.Code, path)
		}
	}
	check("192.0.2.3:80", 204)
	check("198.51.100.3:80", 403)
	check("", 403)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetQuotaUsed(key.Quota).Exec(ctx))
	check("192.0.2.3:80", 429)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetQuotaUsed(0).SetStatus("inactive").Exec(ctx))
	check("192.0.2.3:80", 401)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetStatus(service.StatusActive).Exec(ctx))
	check("192.0.2.3:80", 204)
	require.NoError(t, auth.RevokeRefreshToken(ctx, pair.RefreshToken))
	check("192.0.2.3:80", 401)
}

func TestTemporaryKeyUsesLiveOwnerKeyAndSession(t *testing.T) {
	ctx := context.Background()
	repo, db := newAPIKeyRepoSQLite(t)
	owner := mustCreateAPIKeyRepoUser(t, ctx, db, "temporary@example.org")
	key := &service.APIKey{UserID: owner.ID, Key: "fixture-original", Name: "Example", Status: service.StatusActive, Quota: 3, IPWhitelist: []string{"192.0.2.0/24"}}
	require.NoError(t, repo.Create(ctx, key))
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	sessions := NewRefreshTokenCache(client)
	require.NoError(t, sessions.StartSession(ctx, "test-session", time.Hour))
	svc := service.NewAPIKeyService(repo, nil, nil, nil, nil, NewAPIKeyCache(client), nil)
	users := service.NewUserService(temporaryKeyUsers{newUserRepositoryWithSQL(db, repo.sql)}, nil, nil, nil)
	binding := func() service.TemporaryKeyBinding {
		user, err := users.GetByID(ctx, owner.ID)
		require.NoError(t, err)
		return service.TemporaryKeyBinding{UserID: owner.ID, KeyID: key.ID, SessionID: "test-session", SessionVersion: user.TokenVersion}
	}
	other := binding()
	other.UserID++
	_, err := svc.IssueTemporaryKey(ctx, other)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	issue := func() string {
		grant, err := svc.IssueTemporaryKey(ctx, binding())
		require.NoError(t, err)
		require.NotEqual(t, key.Key, grant.Credential)
		require.WithinDuration(t, time.Now().Add(15*time.Minute), grant.ExpiresAt, time.Second)
		for _, name := range server.Keys() {
			require.NotContains(t, name, grant.Credential)
			if strings.HasPrefix(name, "apikey:temporary:") {
				raw, err := server.Get(name)
				require.NoError(t, err)
				require.NotContains(t, raw, grant.Credential)
				require.NotContains(t, raw, key.Key)
			}
		}
		return grant.Credential
	}
	_, err = svc.IssueTemporaryKey(ctx, service.TemporaryKeyBinding{})
	require.ErrorIs(t, err, service.ErrTokenRevoked)
	end := time.Now().Add(time.Minute)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetExpiresAt(end).Exec(ctx))
	short, err := svc.IssueTemporaryKey(ctx, binding())
	require.NoError(t, err)
	require.WithinDuration(t, end, short.ExpiresAt, time.Second)
	server.FastForward(61 * time.Second)
	_, err = svc.GetByKey(ctx, short.Credential)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetExpiresAt(time.Now().Add(-time.Minute)).Exec(ctx))
	_, err = svc.IssueTemporaryKey(ctx, binding())
	require.ErrorIs(t, err, service.ErrAPIKeyExpired)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).ClearExpiresAt().SetQuotaUsed(key.Quota).Exec(ctx))
	_, err = svc.IssueTemporaryKey(ctx, binding())
	require.ErrorIs(t, err, service.ErrAPIKeyQuotaExhausted)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetQuotaUsed(0).Exec(ctx))
	token := issue()
	current, err := svc.GetByKey(ctx, token)
	require.NoError(t, err)
	require.Equal(t, key.ID, current.ID)
	require.Equal(t, key.IPWhitelist, current.IPWhitelist)
	require.Equal(t, key.Quota, current.Quota)
	require.Equal(t, token, current.Key)
	require.Empty(t, current.User.PasswordHash)
	oldSession := binding()
	require.NoError(t, db.User.UpdateOneID(owner.ID).SetPasswordHash("changed-test-hash").Exec(ctx))
	_, err = svc.GetByKey(ctx, token)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	_, err = svc.GetByKey(ctx, key.Key)
	require.NoError(t, err)
	_, err = svc.IssueTemporaryKey(ctx, oldSession)
	require.ErrorIs(t, err, service.ErrTokenRevoked)
	token = issue()
	require.NoError(t, db.User.UpdateOneID(owner.ID).SetEmail("changed@example.org").Exec(ctx))
	_, err = svc.GetByKey(ctx, token)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	token = issue()
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetStatus("inactive").Exec(ctx))
	current, err = svc.GetByKey(ctx, token)
	require.NoError(t, err)
	require.False(t, current.IsActive())
	_, err = svc.IssueTemporaryKey(ctx, binding())
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	require.NoError(t, db.APIKey.UpdateOneID(key.ID).SetStatus(service.StatusActive).Exec(ctx))
	server.FastForward(16 * time.Minute)
	_, err = svc.GetByKey(ctx, token)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	token = issue()
	require.NoError(t, db.User.UpdateOneID(owner.ID).AddSessionVersion(1).Exec(ctx))
	_, err = svc.GetByKey(ctx, token)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	token = issue()
	require.NoError(t, sessions.DeleteTokenFamily(ctx, "test-session"))
	_, err = svc.GetByKey(ctx, token)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
	_, err = svc.GetByKey(ctx, key.Key)
	require.NoError(t, err)
	require.NoError(t, sessions.StartSession(ctx, "test-session", time.Hour))
	token = issue()
	require.NoError(t, repo.Delete(ctx, key.ID))
	_, err = svc.GetByKey(ctx, token)
	require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
}
