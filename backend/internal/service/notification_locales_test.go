package service

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNotificationLocaleVariants(t *testing.T) {
	for header, want := range map[string]string{"zh-Hant-HK": "zh-TW", "zh-TW": "zh-TW", "zh-MO": "zh-TW", "zh-CN": "zh", "ja-JP": "ja", "de, ja;q=0.8": "ja", "en;q=0.5,zh-HK": "zh-TW", "ja;q=0": "en", "": "en"} {
		if got := normalizeNotificationLocale(header); got != want {
			t.Errorf("%s: got %s, want %s", header, got, want)
		}
	}
}

func TestLocalizedOfficialEmailVariables(t *testing.T) {
	variable := regexp.MustCompile(`\{\{[a-z_0-9]+\}\}`)
	for _, event := range notificationEmailEventOrder {
		variants := notificationEmailOfficialTemplates[event]
		for _, language := range []string{"ja", "zh-TW"} {
			base := variants["en"]
			text := variants[language]
			if text.Subject == "" || text.HTML == "" || strings.Contains(text.HTML, "Please do not reply directly") || text.Subject == base.Subject {
				t.Errorf("%s/%s: missing translation", event, language)
			}
			want := variable.FindAllString(base.Subject+base.HTML, -1)
			got := variable.FindAllString(text.Subject+text.HTML, -1)
			sort.Strings(want)
			sort.Strings(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s/%s: placeholders %v, want %v", event, language, got, want)
			}
		}
	}
}

func TestNotificationLocaleDelivery(t *testing.T) {
	ctx := context.Background()
	repo := newNotificationEmailMemorySettingRepo()
	smtp := startNotificationEmailTestSMTPServer(t)
	require.NoError(t, repo.SetMultiple(ctx, smtp.settings()))
	mailer := NewEmailService(repo, nil)
	notifications := NewNotificationEmailService(repo, mailer)
	auth := &AuthService{emailService: mailer}
	user := &User{ID: 42, Email: "sample@example.org"}
	auth.RememberLoginLocale(ctx, user, "zh-HK")
	for _, tc := range []struct{ event, locale, heading string }{
		{NotificationEmailEventAuthVerifyCode, "ja-JP", "メール認証コード"},
		{NotificationEmailEventAuthPasswordReset, "ja", "パスワードの再設定"},
		{NotificationEmailEventAuthPasswordReset, "zh-TW", "重設密碼"},
		{NotificationEmailEventAuthPasswordReset, "en-US", "Password reset"},
		{NotificationEmailEventBalanceLow, "", "餘額不足提醒"},
	} {
		t.Run(tc.heading, func(t *testing.T) {
			before := smtp.messageCount()
			err := notifications.Send(ctx, NotificationEmailSendInput{Event: tc.event, Locale: tc.locale, UserID: user.ID, RecipientEmail: user.Email, Variables: map[string]string{"reset_url": "https://example.org/reset", "verification_code": "sample"}})
			require.NoError(t, err)
			require.Equal(t, before+1, smtp.messageCount())
			body := smtp.lastMessageBody(t)
			if !strings.Contains(body, "<h1>"+tc.heading+"</h1>") {
				t.Error("wrong heading in delivered email")
			}
			if tc.event == NotificationEmailEventAuthPasswordReset && !strings.Contains(body, "https://example.org/reset") {
				t.Error("missing reset link")
			}
		})
	}
	// 同一会话切换语言后，后台通知不再沿用登录时的偏好。
	require.NoError(t, mailer.UpdateNotificationLocale(ctx, user, "ja"))
	require.Equal(t, "ja", notifications.ResolveRecipientLocale(ctx, 0, user.Email))
	require.NoError(t, notifications.Send(ctx, NotificationEmailSendInput{Event: NotificationEmailEventBalanceLow, UserID: user.ID, RecipientEmail: user.Email}))
	require.Contains(t, smtp.lastMessageBody(t), "<h1>残高低下のお知らせ</h1>")
}

func TestNotificationLocaleReportPreview(t *testing.T) {
	ctx := context.Background()
	repo := newNotificationEmailMemorySettingRepo()
	svc := NewNotificationEmailService(repo, NewEmailService(repo, nil))
	for _, tc := range []struct{ locale, title, dimension string }{
		{"ja", "日次レポート", "1 日の上限"},
		{"zh-TW", "日報", "每日限額"},
	} {
		report, err := svc.PreviewTemplate(ctx, NotificationEmailPreviewInput{Event: NotificationEmailEventOpsScheduledReport, Locale: tc.locale})
		require.NoError(t, err)
		require.Contains(t, report.Subject, tc.title)
		quota, err := svc.PreviewTemplate(ctx, NotificationEmailPreviewInput{Event: NotificationEmailEventAccountQuotaAlert, Locale: tc.locale})
		require.NoError(t, err)
		require.Contains(t, quota.HTML, tc.dimension)
	}
}

func TestNotificationLocaleQuotaDimensions(t *testing.T) {
	ctx := context.Background()
	repo := newNotificationEmailMemorySettingRepo()
	smtp := startNotificationEmailTestSMTPServer(t)
	require.NoError(t, repo.SetMultiple(ctx, smtp.settings()))
	mailer := NewEmailService(repo, nil)
	notifications := NewNotificationEmailService(repo, mailer)
	svc := &BalanceNotifyService{notificationEmailService: notifications}
	for i, tc := range []struct{ dim, ja, tw string }{
		{quotaDimDaily, "1 日の上限", "每日限額"},
		{quotaDimWeekly, "1 週間の上限", "每週限額"},
		{quotaDimTotal, "合計上限", "總限額"},
	} {
		for locale, want := range map[string]string{"ja": tc.ja, "zh-TW": tc.tw} {
			to := locale + "@example.org"
			notifications.RememberRecipientLocale(ctx, 0, to, locale)
			before := smtp.messageCount()
			svc.sendQuotaAlertEmails(ctx, []string{to}, int64(i+1), "Example", "Demo", quotaDim{name: tc.dim, limit: 100, threshold: 10}, 95, "Example")
			require.Equal(t, before+1, smtp.messageCount())
			body := smtp.lastMessageBody(t)
			require.Contains(t, body, want)
			require.NotContains(t, body, quotaDimLabels[tc.dim])
		}
	}
}
