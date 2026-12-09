package service

import (
	"encoding/json"
	"math"
	"net/mail"
	"strconv"
	"strings"
	"unicode/utf8"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

var siteSettingFlags = map[string]bool{
	SettingKeyCyberSessionBlockEnabled: true, SettingKeyRiskControlEnabled: true, SettingKeyAffiliateEnabled: true, SettingKeyAffiliateAdminRechargeEnabled: true,
	SettingKeyRegistrationEnabled: true, SettingKeyModelPlazaEnabled: true, SettingKeyModelPlazaRequireAuth: true,
	SettingKeyLoginAgreementEnabled: true, SettingKeyEmailVerifyEnabled: true, SettingKeyPasswordResetEnabled: true,
	SettingKeyInvitationCodeEnabled: true, SettingKeyPromoCodeEnabled: true, SettingKeyTotpEnabled: true, SettingKeyPasskeyEnabled: true,
	SettingKeyAllowUngroupedKeyScheduling: true, SettingKeyEnableModelFallback: true,
	SettingKeyAvailableChannelsEnabled: true, SettingKeyChannelMonitorEnabled: true, SettingKeyBalanceLowNotifyEnabled: true,
	SettingKeySubscriptionExpiryNotifyEnabled: true, SettingKeyHideCcsImportButton: true, SettingKeySMTPUseTLS: true,
}
var sectionTextLimits = map[string]int{
	SettingKeyHomeContent: 200 * 1024, SettingKeySMTPHost: 255, SettingKeySMTPUsername: 320,
	SettingKeySMTPPassword: 4096, "smtp_from_email": 320, SettingKeySMTPFromName: 255,
	SettingKeyLoginAgreementUpdatedAt: 80, SettingKeyLoginAgreementMode: 16,
	SettingKeyFallbackModelOpenAI: 255, SettingKeyFallbackModelAnthropic: 255,
	SettingKeyFallbackModelGemini: 255, SettingKeyFallbackModelAntigravity: 255,
}

func invalidSectionField(key string) error {
	return infraerrors.BadRequest("INVALID_SITE_SETTING", "Invalid setting: "+key)
}
func encodeSectionSetting(updates map[string]string, key string, field any) (bool, error) {
	if limit, ok := sectionTextLimits[key]; ok {
		value, ok := field.(string)
		if !ok || utf8.RuneCountInString(value) > limit {
			return true, invalidSectionField(key)
		}
		switch key {
		case SettingKeySMTPPassword:
			if value == "" {
				return true, nil
			}
		case "smtp_from_email":
			value = strings.TrimSpace(value)
			if value != "" {
				a, e := mail.ParseAddress(value)
				if e != nil || a.Address != value {
					return true, invalidSectionField(key)
				}
			}
			key = SettingKeySMTPFrom
		case SettingKeyLoginAgreementMode:
			if value != "checkbox" && value != "modal" {
				return true, invalidSectionField(key)
			}
		}
		updates[key] = value
		return true, nil
	}
	switch key {
	case SettingKeyCustomMenuItems:
		raw, err := json.Marshal(field)
		var items []CustomMenuItem
		if err != nil || json.Unmarshal(raw, &items) != nil || items == nil {
			return true, invalidSectionField(key)
		}
		value, err := EncodeCustomMenuItems(items)
		if err != nil {
			return true, err
		}
		updates[key] = value
	case SettingKeyCyberPolicyUserAllowlist:
		raw, ok := field.(string)
		if !ok {
			return true, invalidSectionField(key)
		}
		if _, err := ParseCyberPolicyUserAllowlist(raw); err != nil {
			return true, invalidSectionField(key)
		}
		updates[key] = strings.TrimSpace(raw)
	case SettingKeyCyberSessionBlockTTLSeconds:
		value, ok := field.(float64)
		if !ok || value < 1 || value > math.MaxInt32 || value != math.Trunc(value) {
			return true, invalidSectionField(key)
		}
		updates[key] = strconv.Itoa(int(value))
	case SettingKeyAffiliateRebateRate, SettingKeyAffiliateRebatePerInviteeCap:
		value, ok := field.(float64)
		if !ok || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) || key == SettingKeyAffiliateRebateRate && value > AffiliateRebateRateMax {
			return true, invalidSectionField(key)
		}
		updates[key] = strconv.FormatFloat(value, 'f', -1, 64)
	case SettingKeyAffiliateRebateFreezeHours, SettingKeyAffiliateRebateDurationDays:
		value, ok := field.(float64)
		maxValue := float64(AffiliateRebateDurationDaysMax)
		if key == SettingKeyAffiliateRebateFreezeHours {
			maxValue = AffiliateRebateFreezeHoursMax
		}
		if !ok || value < 0 || value > maxValue || math.Trunc(value) != value {
			return true, invalidSectionField(key)
		}
		updates[key] = strconv.Itoa(int(value))
	case SettingKeySMTPPort, SettingKeyTableDefaultPageSize, SettingKeyDefaultConcurrency, SettingKeyDefaultUserRPMLimit, SettingKeyDefaultBalance:
		value, ok := field.(float64)
		if !ok || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return true, invalidSectionField(key)
		}
		if key == SettingKeyDefaultBalance {
			updates[key] = strconv.FormatFloat(value, 'f', 8, 64)
			return true, nil
		}
		if math.Trunc(value) != value || value > math.MaxInt32 {
			return true, invalidSectionField(key)
		}
		if key == SettingKeySMTPPort && (value < 1 || value > 65535) || key == SettingKeyDefaultConcurrency && value < 1 || key == SettingKeyTableDefaultPageSize && (value < 5 || value > 1000) {
			return true, invalidSectionField(key)
		}
		updates[key] = strconv.Itoa(int(value))
	case SettingKeyRegistrationEmailSuffixWhitelist, SettingKeyTablePageSizeOptions, SettingKeyLoginAgreementDocuments:
		if _, ok := field.([]any); !ok {
			return true, invalidSectionField(key)
		}
		raw, err := json.Marshal(field)
		if err != nil {
			return true, invalidSectionField(key)
		}
		switch key {
		case SettingKeyRegistrationEmailSuffixWhitelist:
			var values []string
			if json.Unmarshal(raw, &values) != nil {
				return true, invalidSectionField(key)
			}
			normalized, err := NormalizeRegistrationEmailSuffixWhitelist(values)
			if err != nil {
				return true, invalidSectionField(key)
			}
			if normalized == nil {
				normalized = []string{}
			}
			raw, err = json.Marshal(normalized)
			if err != nil {
				return true, err
			}
		case SettingKeyTablePageSizeOptions:
			var options []int
			if json.Unmarshal(raw, &options) != nil {
				return true, invalidSectionField(key)
			}
			for _, size := range options {
				if size < 5 || size > 1000 {
					return true, invalidSectionField(key)
				}
			}
			_, normalized := normalizeTablePreferences(20, options)
			raw, err = json.Marshal(normalized)
			if err != nil {
				return true, err
			}
		case SettingKeyLoginAgreementDocuments:
			var docs []LoginAgreementDocument
			if json.Unmarshal(raw, &docs) != nil {
				return true, invalidSectionField(key)
			}
			for _, doc := range docs {
				if strings.TrimSpace(doc.Title) == "" || len(doc.Title) > 80 || len(doc.ContentMD) > 200*1024 {
					return true, invalidSectionField(key)
				}
			}
			encoded, err := marshalLoginAgreementDocuments(docs)
			if err != nil {
				return true, err
			}
			updates[key] = encoded
			return true, nil
		}
		updates[key] = string(raw)
	default:
		return false, nil
	}
	return true, nil
}
