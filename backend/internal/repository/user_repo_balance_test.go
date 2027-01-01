package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUserRepositoryWalletBalance(t *testing.T) {
	repo, client := newUserEntRepo(t)
	ctx := t.Context()
	users := service.NewUserService(repo, nil, nil, nil)
	u := &service.User{Email: "wallet@example.com", PasswordHash: "fixture", Role: service.RoleUser, Status: service.StatusActive}
	require.NoError(t, repo.Create(ctx, u))
	balance, err := users.GetWalletBalance(ctx, u.ID)
	require.NoError(t, err)
	require.Zero(t, balance)
	require.NoError(t, client.User.UpdateOneID(u.ID).SetBalance(3.25).Exec(ctx))
	balance, err = users.GetWalletBalance(ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, 3.25, balance)
	require.NoError(t, client.User.UpdateOneID(u.ID).SetDeletedAt(u.CreatedAt).Exec(ctx))
	_, err = users.GetWalletBalance(ctx, u.ID)
	require.ErrorIs(t, err, service.ErrUserNotFound)
}
