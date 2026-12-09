package service

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type CustomMenuItem struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	IconSVG        string `json:"icon_svg"`
	URL            string `json:"url"`
	PageSlug       string `json:"page_slug,omitempty"`
	Visibility     string `json:"visibility"` // "user" or "admin"
	SortOrder      int    `json:"sort_order"`
	HideOpenButton bool   `json:"hide_open_button,omitempty"`
}

var menuItemIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func generateMenuItemID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate menu item ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// EncodeCustomMenuItems 校验菜单、补齐新 ID，供完整设置和局部更新共用。
func EncodeCustomMenuItems(items []CustomMenuItem) (string, error) {
	const (
		maxCustomMenuItems    = 20
		maxMenuItemLabelLen   = 50
		maxMenuItemURLLen     = 2048
		maxMenuItemIconSVGLen = 10 * 1024 // 10KB
		maxMenuItemIDLen      = 32
	)
	if len(items) > maxCustomMenuItems {
		return "", infraerrors.BadRequest("BAD_REQUEST", "Too many custom menu items (max 20)")
	}
	for i, item := range items {
		if strings.TrimSpace(item.Label) == "" {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item label is required")
		}
		if len(item.Label) > maxMenuItemLabelLen {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item label is too long (max 50 characters)")
		}
		urlTrimmed := strings.TrimSpace(item.URL)
		if strings.HasPrefix(urlTrimmed, "md:") {
			// Markdown page mode: URL = "md:<slug>"
			slug := strings.TrimPrefix(urlTrimmed, "md:")
			if slug == "" {
				return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item markdown slug cannot be empty (use md:slug format)")
			}
		} else {
			if urlTrimmed == "" {
				return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item URL is required (use md:slug for markdown pages)")
			}
			if len(item.URL) > maxMenuItemURLLen {
				return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item URL is too long (max 2048 characters)")
			}
			if err := config.ValidateAbsoluteHTTPURL(urlTrimmed); err != nil {
				return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item URL must be an absolute http(s) URL or md:<slug>")
			}
		}
		if item.Visibility != "user" && item.Visibility != "admin" {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item visibility must be 'user' or 'admin'")
		}
		if len(item.IconSVG) > maxMenuItemIconSVGLen {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item icon SVG is too large (max 10KB)")
		}
		// Auto-generate ID if missing
		if strings.TrimSpace(item.ID) == "" {
			id, err := generateMenuItemID()
			if err != nil {
				return "", err
			}
			items[i].ID = id
		} else if len(item.ID) > maxMenuItemIDLen {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item ID is too long (max 32 characters)")
		} else if !menuItemIDPattern.MatchString(item.ID) {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Custom menu item ID contains invalid characters (only a-z, A-Z, 0-9, - and _ are allowed)")
		}
	}
	// ID uniqueness check
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, exists := seen[item.ID]; exists {
			return "", infraerrors.BadRequest("BAD_REQUEST", "Duplicate custom menu item ID: "+item.ID)
		}
		seen[item.ID] = struct{}{}
	}
	menuBytes, err := json.Marshal(items)
	if err != nil {
		return "", infraerrors.BadRequest("BAD_REQUEST", "Failed to serialize custom menu items")
	}

	return string(menuBytes), nil
}
