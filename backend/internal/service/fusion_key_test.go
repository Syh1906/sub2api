//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFusionCatalog(t *testing.T) {
	ch := Channel{ID: 1, Status: StatusActive, GroupIDs: []int64{2}, ModelPricing: []ChannelModelPricing{
		{Platform: PlatformOpenAI, Models: []string{"text-a", "text-b"}},
		{Platform: PlatformOpenAI, Models: []string{"image"}, BillingMode: BillingModeImage},
		{Platform: PlatformGemini, Models: []string{"gem"}},
	}}
	cache := populateChannelCache([]Channel{ch}, map[int64]string{2: PlatformOpenAI})
	s := &ChannelService{}
	s.cache.Store(cache)
	models, err := s.FusionModels(context.Background(), &Group{ID: 2, Platform: PlatformOpenAI})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"text-a": PlatformOpenAI, "text-b": PlatformOpenAI}, models)
}

func TestFusionCatalogReadError(t *testing.T) {
	failure := errors.New("channel read failed")
	reads := 0
	s := &ChannelService{repo: &mockChannelRepository{listAllFn: func(context.Context) ([]Channel, error) {
		reads++
		return nil, failure
	}}}
	for range 2 {
		_, err := s.FusionModels(context.Background(), &Group{ID: 2, Platform: PlatformOpenAI})
		require.ErrorIs(t, err, failure)
	}
	require.Equal(t, 1, reads)
}

func TestFusionModelProtocols(t *testing.T) {
	g := &Group{Platform: PlatformOpenAI}
	require.Equal(t, []string{"chat_completions", "responses"}, TextModelProtocols(g, g.Platform, "text"))
	g.AllowMessagesDispatch = true
	require.Contains(t, TextModelProtocols(g, g.Platform, "text"), "messages")
	g.ClaudeCodeOnly = true
	require.Equal(t, []string{"messages"}, TextModelProtocols(g, g.Platform, "text"))
	g = &Group{Platform: PlatformAntigravity}
	require.NotContains(t, TextModelProtocols(g, g.Platform, "gemini-pro"), "gemini")
	g.Platform = PlatformComposite
	require.Contains(t, TextModelProtocols(g, PlatformAntigravity, "gemini-pro"), "gemini")
	require.NotContains(t, TextModelProtocols(g, PlatformAntigravity, "claude-test"), "gemini")
	require.NotContains(t, TextModelProtocols(g, PlatformGemini, "gemini-pro"), "responses")
	ch := &Channel{ModelPricing: []ChannelModelPricing{{Platform: PlatformGemini, Models: []string{"models/gemini-pro", "gemini-pro-image"}}}}
	require.Equal(t, map[string]string{"gemini-pro": PlatformGemini}, fusionModelIndex(ch, PlatformGemini))
}
