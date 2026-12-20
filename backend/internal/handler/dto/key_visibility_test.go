package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestKeyProjectionOnlyExposesLastFourCharacters(t *testing.T) {
	key := &service.APIKey{ID: 12, Key: "example-api-value-1234"}
	view := APIKeyFromService(key)
	require.Equal(t, "****1234", view.Key)
	for _, value := range []any{view, UserFromService(&service.User{APIKeys: []service.APIKey{*key}}), UsageLogFromService(&service.UsageLog{APIKey: key})} {
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		require.NotContains(t, string(raw), key.Key)
	}
	require.Equal(t, "****", maskedKey("abcd"))
}
