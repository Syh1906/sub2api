package middleware

import (
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 只在融合凭证通过验证后读取请求体。返回来源 Key 后继续走原协议的鉴权、限额和用量结算。
func resolveFusionKey(c *gin.Context, svc *service.APIKeyService, cfg *config.Config, parent *service.APIKey) *service.APIKey {
	reject := func(status int, msg string) *service.APIKey {
		c.Abort()
		groupModelAllowlistErrorWriter(c)(c, status, msg)
		return nil
	}
	if !parent.IsActive() || parent.IsExpired() || parent.User == nil || !parent.User.IsActive() {
		return reject(401, "Fusion key is not active")
	}
	if parent.GroupID != nil || parent.Quota > 0 || parent.HasRateLimits() || !fusionIPAllowed(c, cfg, parent) {
		return reject(403, "Fusion key is restricted")
	}
	path := c.Request.URL.Path
	codex := path == "/backend-api/codex/models" && c.Request.Method == http.MethodGet
	if !temporaryKeyRoute(c.Request) && !codex {
		return reject(403, "Fusion keys support model discovery and text requests only")
	}
	google := strings.HasPrefix(path, "/v1beta/")
	list := path == "/v1/models" || path == "/v1beta/models" || codex
	model := ""
	if !list {
		if google {
			model = strings.TrimPrefix(path, "/v1beta/models/")
			if c.Request.Method == http.MethodPost {
				if i := strings.LastIndexByte(model, ':'); i >= 0 {
					model = model[:i]
				}
			}
		} else if c.Request.Method == http.MethodGet {
			model = strings.TrimPrefix(path, "/v1/models/")
		} else {
			models, ok := groupModelAllowlistModelsFromBody(c)
			if !ok {
				return nil
			}
			for _, candidate := range models {
				if model != "" && model != candidate {
					return reject(400, "Ambiguous model")
				}
				model = candidate
			}
		}
		if model == "" {
			return reject(400, "Model is required")
		}
	}
	targets, err := svc.FusionTargets(c.Request.Context(), parent, model)
	if err != nil {
		return reject(503, "Model routing is temporarily unavailable")
	}
	manifest := codex || !google && c.Query("client_version") != ""
	models := make([]string, 0, len(targets))
	items := make([]gin.H, 0, len(targets))
	for _, target := range targets {
		protocols := target.Protocols
		if google && !slices.Contains(protocols, "gemini") && (list || target.Key.Group.Platform != service.PlatformComposite) {
			continue
		}
		if !list {
			if c.Request.Method == http.MethodPost && target.Key.Group.Platform == service.PlatformOpenAI {
				var required string
				switch path {
				case "/v1/responses", "/responses":
					required = "responses"
				case "/v1/chat/completions", "/chat/completions":
					required = "chat_completions"
				case "/v1/messages", "/v1/messages/count_tokens":
					if target.Key.Group.AllowMessagesDispatch {
						required = "messages"
					}
				}
				if required != "" && !slices.Contains(protocols, required) {
					continue
				}
			}
			return target.Key
		}
		if len(protocols) == 0 || !fusionIPAllowed(c, cfg, target.Key) {
			continue
		}
		id := target.Model
		switch {
		case manifest:
			if slices.Contains(protocols, "responses") {
				models = append(models, id)
			}
		case google:
			items = append(items, gin.H{"name": "models/" + id, "displayName": id, "supportedGenerationMethods": []string{"generateContent", "streamGenerateContent", "countTokens"}})
		default:
			item := gin.H{"id": id, "object": "model", "created": 0, "owned_by": "system", "supported_protocols": protocols}
			// 登录用户用临时凭证核对检测请求的账单，长期客户端目录不返回来源编号。
			if service.IsTemporaryKey(parent.Key) && c.Query("include_protocols") == "1" {
				item["source_key_id"] = target.Key.ID
			}
			items = append(items, item)
		}
	}
	if !list {
		return reject(404, "Model is unavailable for this key")
	}
	c.Abort()
	c.Header("Cache-Control", "no-store")
	if manifest {
		body, err := service.BuildCodexModelsManifest(models)
		if err != nil {
			return reject(500, "Failed to build model catalog")
		}
		c.Data(200, "application/json", body)
		return nil
	}
	if google {
		c.JSON(200, gin.H{"models": items})
	} else {
		c.JSON(200, gin.H{"object": "list", "data": items})
	}
	return nil
}

func fusionIPAllowed(c *gin.Context, cfg *config.Config, key *service.APIKey) bool {
	if len(key.IPWhitelist) == 0 && len(key.IPBlacklist) == 0 {
		return true
	}
	clientIP := ip.GetSecurityClientIP(c, cfg.TrustForwardedIPForAPIKeyACL())
	allowed, _ := ip.CheckIPRestrictionWithCompiledRules(clientIP, key.CompiledIPWhitelist, key.CompiledIPBlacklist)
	return allowed && net.ParseIP(clientIP) != nil
}
