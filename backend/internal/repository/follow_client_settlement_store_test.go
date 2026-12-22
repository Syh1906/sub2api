package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRedisFollowClientInFlightKVStore_RoundTripTTLAndPrefixScan(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = rdb.Close() }()

	store := NewRedisFollowClientInFlightKVStore(rdb)
	ctx := context.Background()

	require.NoError(t, store.Set(ctx, "sub2api:billing:inflight:tx-1", []byte(`{"id":"tx-1"}`), 10*time.Minute))
	require.NoError(t, store.Set(ctx, "sub2api:billing:inflight:tx-2", []byte(`{"id":"tx-2"}`), 10*time.Minute))
	require.NoError(t, store.Set(ctx, "sub2api:billing:other:tx-3", []byte(`{"id":"tx-3"}`), 10*time.Minute))

	got, ok, err := store.Get(ctx, "sub2api:billing:inflight:tx-1")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, `{"id":"tx-1"}`, string(got))

	listed, err := store.ListPrefix(ctx, "sub2api:billing:inflight:")
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.Contains(t, listed, "sub2api:billing:inflight:tx-1")
	require.Contains(t, listed, "sub2api:billing:inflight:tx-2")

	require.NoError(t, store.Delete(ctx, "sub2api:billing:inflight:tx-1"))
	_, ok, err = store.Get(ctx, "sub2api:billing:inflight:tx-1")
	require.NoError(t, err)
	require.False(t, ok)

	// Short TTL expiry behaves cleanly as not found.
	mr.FastForward(11 * time.Minute)
	_, ok, err = store.Get(ctx, "sub2api:billing:inflight:tx-2")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestFollowClientPendingSurvivesRequestCancellation(t *testing.T) {
	mr := miniredis.RunT(t)
	db := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { require.NoError(t, db.Close()) }()
	store := NewRedisFollowClientInFlightKVStore(db)
	opts := service.FollowClientSettlementOptions{InFlightStore: store, PendingStore: store}
	tracker := service.NewFollowClientSettlementTracker(opts)
	ctx := context.Background()
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	rec := service.FollowClientInFlightRecord{TransactionID: "tx_disconnect", ObservedOutputBytes: 128}
	require.NoError(t, tracker.BeginInFlight(request, rec))
	cancel()
	require.NoError(t, tracker.MoveToPendingReconciliation(request, rec, "client_disconnect_without_usage"))
	mr.FastForward(11 * time.Minute)
	pending, ok, err := service.NewFollowClientSettlementTracker(opts).GetPending(ctx, rec.TransactionID)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 128, pending.InFlight.ObservedOutputBytes)
	require.NoError(t, tracker.Drain(ctx))
}
