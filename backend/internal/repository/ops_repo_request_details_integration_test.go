//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpsRequestLookupByCustomerOrBillingID(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "request-lookup", Platform: service.PlatformOpenAI})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id = $1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM accounts WHERE id = $1", account.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id = $1", user.ID)
	})
	customerID := fmt.Sprintf("lookup-%d", user.ID)
	billingID := "client:" + customerID
	var recordID int64
	err := integrationDB.QueryRowContext(ctx, `INSERT INTO usage_logs
		(user_id, api_key_id, account_id, request_id, client_request_id, model)
		VALUES ($1, $2, $3, $4, $5, 'test-model') RETURNING id`,
		user.ID, key.ID, account.ID, billingID, customerID).Scan(&recordID)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM usage_logs WHERE id = $1", recordID)
	})

	repo := NewOpsRepository(integrationDB)
	start, end := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for _, tc := range []struct {
		query, want string
		customer    bool
	}{
		{customerID, billingID, false},
		{billingID, billingID, false},
		{customerID, customerID, true},
		{billingID, "", true},
	} {
		filter := &service.OpsRequestDetailFilter{
			StartTime: &start, EndTime: &end, UserID: &user.ID, RequestID: tc.query, CustomerView: tc.customer,
		}
		rows, total, err := repo.ListRequestDetails(ctx, filter)
		require.NoError(t, err)
		if tc.want == "" {
			require.Empty(t, rows)
			require.Zero(t, total)
			continue
		}
		require.EqualValues(t, 1, total)
		require.Len(t, rows, 1)
		require.Equal(t, recordID, rows[0].RecordID)
		require.Equal(t, tc.want, rows[0].RequestID)
		require.Equal(t, account.ID, *rows[0].AccountID)
	}
}
