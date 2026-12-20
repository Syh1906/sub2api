package repository

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestSessionExpiryAndLogoutAreFinal(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	sessions := NewRefreshTokenCache(client)
	require.NoError(t, sessions.StartSession(ctx, "device", time.Minute))
	require.NoError(t, sessions.RenewSession(ctx, "device", 2*time.Minute))
	server.FastForward(time.Minute)
	active, err := sessions.SessionActive(ctx, "device")
	require.NoError(t, err)
	require.True(t, active)
	require.NoError(t, sessions.DeleteTokenFamily(ctx, "device"))
	require.ErrorIs(t, sessions.RenewSession(ctx, "device", time.Hour), service.ErrTokenRevoked)
	active, err = sessions.SessionActive(ctx, "device")
	require.NoError(t, err)
	require.False(t, active)
}

func TestEmailConcurrentDeliveryAndConsumption(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	cache := NewEmailCache(client)
	const email = "user@example.com"
	reserve := func() (bool, error) { return cache.ReserveDelivery(ctx, "signup", email, 5*time.Minute) }
	once := func(fn func() (bool, error)) {
		var wg sync.WaitGroup
		var n atomic.Int32
		for range 8 {
			wg.Go(func() {
				ok, err := fn()
				if err != nil {
					t.Error(err)
				}
				if ok {
					n.Add(1)
				}
			})
		}
		wg.Wait()
		require.Equal(t, int32(1), n.Load())
	}
	once(reserve)
	server.FastForward(4 * time.Minute)
	ok, err := reserve()
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = cache.ReserveDelivery(ctx, "reset", email, 5*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	server.FastForward(time.Minute)
	once(reserve)
	const key = "bind:1:" + email
	const code = "123456"
	require.NoError(t, cache.SetVerificationCode(ctx, key, &service.VerificationCodeData{Code: code}, 15*time.Minute))
	for _, scope := range []string{"bind:2:" + email, "signup:" + email} {
		ok, err = cache.ConsumeVerificationCode(ctx, scope, code)
		require.NoError(t, err)
		require.False(t, ok)
	}
	once(func() (bool, error) { return cache.ConsumeVerificationCode(ctx, key, code) })
	require.NoError(t, cache.SetVerificationCode(ctx, key, &service.VerificationCodeData{Code: code}, 15*time.Minute))
	server.FastForward(15 * time.Minute)
	ok, err = cache.ConsumeVerificationCode(ctx, key, code)
	require.NoError(t, err)
	require.False(t, ok)
}
