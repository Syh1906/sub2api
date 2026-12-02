package admin

import (
	"encoding/json"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

// PatchSiteSettings updates registration and public site information without loading the system settings.
func (h *SettingHandler) PatchSiteSettings(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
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
	response.Success(c, gin.H{"saved": true})
}
