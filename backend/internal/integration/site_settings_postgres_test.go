//go:build integration

package integration

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// SITE_SETTINGS_TEST_DSN 应指向独立测试库；已存在 settings 表时不写入。
func TestPatchSiteSettingsConcurrentAdminPostgres(t *testing.T) {
	dsn := os.Getenv("SITE_SETTINGS_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a dedicated PostgreSQL test database")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE settings (id bigserial PRIMARY KEY, key text UNIQUE NOT NULL, value text NOT NULL, updated_at timestamptz NOT NULL)`)
	require.NoError(t, err)
	defer func() { _, err := db.Exec("DROP TABLE settings"); require.NoError(t, err) }()
	_, err = db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES
		('registration_enabled','false','2000-01-01'), ('session_binding_enabled','false','2000-01-01'), ('site_name','original','2000-01-01'),
		('model_plaza_enabled','false','2000-01-01'), ('model_plaza_require_auth','false','2000-01-01')`)
	require.NoError(t, err)

	// 会话和广场启停尚未提交时，另一位管理员仍可独立修改注册和广场登录要求。
	securitySave, err := db.Begin()
	require.NoError(t, err)
	defer securitySave.Rollback()
	_, err = securitySave.Exec(`UPDATE settings SET value='true', updated_at='2001-01-01' WHERE key IN ('session_binding_enabled','model_plaza_enabled')`)
	require.NoError(t, err)

	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	svc := service.NewSettingService(repository.NewSettingRepository(client), &config.Config{})
	h := admin.NewSettingHandler(svc, nil, nil, nil, nil, nil, nil)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPatch, "/api/v1/admin/settings/site", strings.NewReader(`{"registration_enabled":true,"model_plaza_require_auth":true}`))
	h.PatchSiteSettings(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, securitySave.Commit())
	require.True(t, svc.IsRegistrationEnabled(ctx))

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM settings`).Scan(&count))
	require.Equal(t, 5, count)
	var preserved int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM settings WHERE
		(key='session_binding_enabled' AND value='true' AND updated_at='2001-01-01') OR
		(key='site_name' AND value='original' AND updated_at='2000-01-01') OR
		(key='model_plaza_enabled' AND value='true' AND updated_at='2001-01-01') OR
		(key='model_plaza_require_auth' AND value='true')`).Scan(&preserved))
	require.Equal(t, 4, preserved)
}
