package admin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// PatchSiteSettings updates explicitly supplied settings without replacing other configuration.
func (h *SettingHandler) PatchSiteSettings(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512<<10)
	body, err := c.GetRawData()
	var fields map[string]any
	if err != nil || json.Unmarshal(body, &fields) != nil || fields == nil {
		response.BadRequest(c, "Expected a JSON object of site settings")
		return
	}
	if err := h.settingService.PatchSiteSettings(c.Request.Context(), fields); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	keys := make([]string, 0, len(fields))
	for key, value := range fields {
		if key == "smtp_password" && value == "" {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) > 0 {
		sort.Strings(keys)
		subject, _ := middleware.GetAuthSubjectFromContext(c)
		role, _ := middleware.GetUserRoleFromContext(c)
		slog.Info("site settings updated", "audit", true, "user_id", subject.UserID, "role", role, "submitted_fields", keys)
	}
	response.Success(c, gin.H{"saved": true})
}
