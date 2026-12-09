package admin

import (
	"encoding/json"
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

func TestPatchNavigationKeepsOtherSettings(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{service.SettingKeySiteName: "Original"})
	patch := func(body string) int {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPatch, "/api/v1/admin/settings/site", strings.NewReader(body))
		h.PatchSiteSettings(c)
		return rec.Code
	}
	require.Equal(t, 200, patch(`{"custom_menu_items":[{"label":"Help","url":"md:help","visibility":"user"}]}`))
	var items []service.CustomMenuItem
	require.NoError(t, json.Unmarshal([]byte(repo.values[service.SettingKeyCustomMenuItems]), &items))
	require.Len(t, items, 1)
	require.Regexp(t, "^[a-f0-9]{16}$", items[0].ID)
	for _, body := range []string{`{"custom_menu_items":1}`, `{"custom_menu_items":null}`, `{"site_name":"Changed","custom_menu_items":[{"label":"Help","id":"a","url":"md:help","visibility":"user"},{"label":"Other","id":"a","url":"md:other","visibility":"admin"}]}`} {
		require.Equal(t, 400, patch(body))
	}
	require.Equal(t, "Original", repo.values[service.SettingKeySiteName])
	require.Equal(t, 200, patch(`{"custom_menu_items":[]}`))
	require.Equal(t, "[]", repo.values[service.SettingKeyCustomMenuItems])
}

func TestPatchSettingsKeepsUnsubmittedValues(t *testing.T) {
	h, repo := newStepUpSwitchTestHandler(t, map[string]string{service.SettingKeySMTPPassword: "existing"})
	patch := func(body string) int {
		res := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(res)
		c.Request = httptest.NewRequest(http.MethodPatch, "/api/v1/admin/settings/site", strings.NewReader(body))
		h.PatchSiteSettings(c)
		return res.Code
	}
	require.Equal(t, http.StatusOK, patch(`{"smtp_from_email":"sender@example.test","smtp_port":2525,"smtp_password":""}`))
	require.Equal(t, map[string]string{service.SettingKeySMTPFrom: "sender@example.test", service.SettingKeySMTPPort: "2525"}, repo.lastUpdates)
	require.Equal(t, http.StatusOK, patch(`{"login_agreement_mode":"checkbox","default_balance":0.125,"hide_ccs_import_button":true}`))
	require.Equal(t, "0.12500000", repo.lastUpdates[service.SettingKeyDefaultBalance])
	require.Equal(t, http.StatusBadRequest, patch(`{"smtp_port":99999,"home_content":""}`))

	require.Equal(t, http.StatusOK, patch(`{"affiliate_enabled":true,"affiliate_rebate_rate":12.5,"affiliate_rebate_freeze_hours":1,"affiliate_rebate_duration_days":30,"affiliate_rebate_per_invitee_cap":5.75,"risk_control_enabled":true,"cyber_session_block_enabled":true,"cyber_session_block_ttl_seconds":3600,"cyber_policy_user_allowlist":"12,34"}`))
	require.Equal(t, "12.5", repo.lastUpdates[service.SettingKeyAffiliateRebateRate])
	for _, invalid := range []string{`{"affiliate_enabled":false,"affiliate_rebate_rate":100.01}`, `{"affiliate_rebate_freeze_hours":1.5}`, `{"cyber_policy_user_allowlist":"12,invalid"}`, `{"cyber_session_block_ttl_seconds":0}`} {
		repo.lastUpdates = nil
		require.Equal(t, http.StatusBadRequest, patch(invalid))
		require.Nil(t, repo.lastUpdates)
	}
	require.Equal(t, "true", repo.values[service.SettingKeyAffiliateEnabled])
	require.Equal(t, "existing", repo.values[service.SettingKeySMTPPassword])
	require.NotContains(t, repo.values, service.SettingKeyHomeContent)
}
