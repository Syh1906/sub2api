package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPatchSiteSettingsWritesOnlySubmittedKeys(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{
		service.SettingKeyRegistrationEnabled:   "true",
		service.SettingKeySessionBindingEnabled: "true",
	})
	refreshed := 0
	h.settingService.SetOnUpdateCallback(func() { refreshed++ })
	patch := func(body string) int {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPatch, "/api/v1/admin/settings/site", strings.NewReader(body))
		h.PatchSiteSettings(c)
		return rec.Code
	}
	require.Equal(t, http.StatusOK, patch(`{"registration_enabled":false,"site_name":"","frontend_url":" https://example.test "}`))
	require.Equal(t, map[string]string{
		service.SettingKeyRegistrationEnabled: "false", service.SettingKeySiteName: "", service.SettingKeyFrontendURL: "https://example.test",
	}, repo.lastUpdates)
	require.Equal(t, "true", repo.values[service.SettingKeySessionBindingEnabled])
	require.Equal(t, 1, refreshed)

	require.Equal(t, http.StatusOK, patch(`{"model_plaza_enabled":true}`))
	require.Equal(t, http.StatusOK, patch(`{"model_plaza_require_auth":false}`))
	require.Equal(t, map[string]string{service.SettingKeyModelPlazaRequireAuth: "false"}, repo.lastUpdates)
	require.Equal(t, "true", repo.values[service.SettingKeyModelPlazaEnabled])

	for _, body := range []string{
		`{"model_plaza_enabled":true,"model_plaza_require_auth":null}`,
		`{"registration_enabled":true,"step_up_enabled":false}`,
		`{"registration_enabled":"true"}`, `{"registration_enabled":null}`, `{"site_name":123}`,
		`{"frontend_url":"https://example.test/#fragment"}`, `{"api_base_url":"file:///wrong"}`, `{"doc_url":"https://user@example.test"}`,
		`null`, `{}{}`,
	} {
		repo.lastUpdates = nil
		require.Equal(t, http.StatusBadRequest, patch(body), body)
		require.Nil(t, repo.lastUpdates, body)
	}
	require.Equal(t, "false", repo.values[service.SettingKeyRegistrationEnabled])
	require.Equal(t, 3, refreshed)
}
