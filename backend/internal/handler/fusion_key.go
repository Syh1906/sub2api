package handler

import (
	"context"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type fusionCatalog struct {
	*service.ChannelService
	*GatewayHandler
}

// 复用普通模型目录的路由判断，在依赖初始化完成后绑定只读目录。
func ProvideAPIKeyHandler(keys *service.APIKeyService, channels *service.ChannelService, gateway *GatewayHandler) *APIKeyHandler {
	keys.SetFusionCatalog(fusionCatalog{channels, gateway})
	return NewAPIKeyHandler(keys)
}

func (h *APIKeyHandler) FusionSources(c *gin.Context) {
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	sources, err := h.apiKeyService.FusionSources(c.Request.Context(), subject.UserID, nil)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	items := make([]gin.H, 0, len(sources))
	for _, s := range sources {
		k := dto.APIKeyFromService(s.Key).Localized(c.GetHeader("Accept-Language"))
		items = append(items, gin.H{"id": k.ID, "name": k.Name, "key": k.Key, "group_id": k.GroupID, "models": s.Models})
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, gin.H{"items": items})
}

func (h *APIKeyHandler) CreateFusion(c *gin.Context) {
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	var req struct {
		Name      string  `json:"name" binding:"required,max=100"`
		SourceIDs []int64 `json:"source_key_ids" binding:"required,min=2,max=64,dive,gt=0"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ErrorFrom(c, service.ErrFusionSources)
		return
	}
	respondCreatedKey(c, "user.api_keys.fusion.once", req, func(ctx context.Context) (*service.APIKey, error) {
		return h.apiKeyService.CreateFusion(ctx, subject.UserID, req.Name, req.SourceIDs)
	})
}
