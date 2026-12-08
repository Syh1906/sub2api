package service

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

var siteSettingTextLimits = map[string]int{
	SettingKeySiteName: 100, SettingKeySiteSubtitle: 300, SettingKeyContactInfo: 4000,
	SettingKeyFrontendURL: 2048, SettingKeyAPIBaseURL: 2048, SettingKeyDocURL: 2048,
}

// PatchSiteSettings writes only the supplied site settings in one database statement.
func (s *SettingService) PatchSiteSettings(ctx context.Context, fields map[string]any) error {
	updates := make(map[string]string, len(fields))
	for key, field := range fields {
		if siteSettingFlags[key] {
			enabled, ok := field.(bool)
			if !ok {
				return infraerrors.BadRequest("INVALID_SITE_SETTING", key+" must be a boolean")
			}
			if enabled && key == SettingKeyTotpEnabled && (s.cfg == nil || !s.IsTotpEncryptionKeyConfigured()) {
				return invalidSectionField(key)
			}
			if enabled && key == SettingKeyPasskeyEnabled {
				if configured, _, _ := s.PasskeyConfiguration(); !configured {
					return invalidSectionField(key)
				}
			}
			updates[key] = strconv.FormatBool(enabled)
			continue
		}
		if handled, err := encodeSectionSetting(updates, key, field); handled {
			if err != nil {
				return err
			}
			continue
		}
		limit, supported := siteSettingTextLimits[key]
		value, ok := field.(string)
		if !supported || !ok || utf8.RuneCountInString(value) > limit {
			return infraerrors.BadRequest("INVALID_SITE_SETTING", "Unsupported site setting or invalid text value")
		}
		if key == SettingKeyFrontendURL {
			value = strings.TrimSpace(value)
		}
		if value != "" && (key == SettingKeyFrontendURL || key == SettingKeyAPIBaseURL || key == SettingKeyDocURL) {
			u, err := url.Parse(value)
			if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || (key == SettingKeyFrontendURL && u.Fragment != "") {
				return infraerrors.BadRequest("INVALID_SITE_SETTING", "Invalid site URL")
			}
		}
		updates[key] = value
	}
	if len(updates) == 0 {
		return nil
	}
	if err := s.settingRepo.SetMultiple(ctx, updates); err != nil {
		return err
	}
	if s.onUpdate != nil {
		s.onUpdate()
	}
	return nil
}
