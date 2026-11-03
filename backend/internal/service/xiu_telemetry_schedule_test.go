package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestXiuScheduleIndependentSessionsAndResidualBatch(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "new", []byte(`{"id":"new"}`)))
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "due", []byte(`{"id":"due"}`)))
	require.NoError(t, rdb.HSet(ctx, xiuTelQueueKey(42, "due")+":schedule", "first", time.Now().Add(-11*time.Second).UnixMilli()).Err())
	fresh, err := xiuTelClaimAfter(ctx, rdb, 42, "new", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Empty(t, fresh.Items)
	due, err := xiuTelClaimAfter(ctx, rdb, 42, "due", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Len(t, due.Items, 1)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "due", due, true))
	events := make([][]byte, 405)
	for i := range events {
		events[i] = []byte(fmt.Sprintf(`{"id":%d}`, i))
	}
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 43, "large", events...))
	require.NoError(t, rdb.HSet(ctx, xiuTelQueueKey(43, "large")+":schedule", "first", time.Now().Add(-11*time.Second).UnixMilli()).Err())
	for _, size := range []int{200, 200, 5} {
		batch, err := xiuTelClaimAfter(ctx, rdb, 43, "large", xiuTelBatchDelay)
		require.NoError(t, err)
		require.Len(t, batch.Items, size)
		require.NoError(t, xiuTelFinish(ctx, rdb, 43, "large", batch, true))
	}
	require.Zero(t, rdb.Exists(ctx, xiuTelQueueKey(43, "large")+":schedule").Val())
}

func TestXiuScheduleFullBatchImmediateRecoveryAndProducerDuringACK(t *testing.T) {
	mr, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	events := make([][]byte, 200)
	for i := range events {
		events[i] = []byte(`{}`)
	}
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", events...))
	old, err := xiuTelClaimAfter(ctx, rdb, 42, "s", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Len(t, old.Items, 200)
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"new":true}`)))
	first := rdb.HGet(ctx, xiuTelQueueKey(42, "s")+":schedule", "first").Val()
	require.NotEmpty(t, first)
	mr.FastForward(xiuTelLeaseTTL + time.Second)
	recovered, err := xiuTelClaimAfter(ctx, rdb, 42, "s", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Equal(t, old.Items, recovered.Items)
	require.ErrorIs(t, xiuTelFinish(ctx, rdb, 42, "s", old, true), errXiuTelLeaseLost)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", recovered, false))
	retry, err := xiuTelClaimAfter(ctx, rdb, 42, "s", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Len(t, retry.Items, 200)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", retry, true))
	require.Equal(t, first, rdb.HGet(ctx, xiuTelQueueKey(42, "s")+":schedule", "first").Val())
	tail, err := xiuTelClaimAfter(ctx, rdb, 42, "s", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Empty(t, tail.Items)
	require.NoError(t, rdb.HSet(ctx, xiuTelQueueKey(42, "s")+":schedule", "first", time.Now().Add(-11*time.Second).UnixMilli()).Err())
	tail, err = xiuTelClaimAfter(ctx, rdb, 42, "s", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Equal(t, []string{`{"new":true}`}, tail.Items)
}

func TestXiuScheduleLegacyQueueAndAtomicToolEnqueue(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	q := xiuTelQueueKey(42, "legacy")
	require.NoError(t, rdb.RPush(ctx, q, `{"legacy":true}`).Err())
	legacy, err := xiuTelClaimAfter(ctx, rdb, 42, "legacy", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Len(t, legacy.Items, 1)
	in := xiuTelemetryInput{AccountID: 42, SessionID: "tool"}
	require.NoError(t, xiuTelEnqueueTool(ctx, rdb, in, "claim", []byte(`{"tool":true}`)))
	require.NoError(t, xiuTelEnqueueTool(ctx, rdb, in, "claim", []byte(`{"tool":true}`)))
	waiting, err := xiuTelClaimAfter(ctx, rdb, 42, "tool", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Empty(t, waiting.Items)
	require.EqualValues(t, 1, rdb.LLen(ctx, xiuTelQueueKey(42, "tool")).Val())
	require.NoError(t, rdb.HSet(ctx, xiuTelQueueKey(42, "tool")+":schedule", "first", time.Now().Add(-11*time.Second).UnixMilli()).Err())
	ready, err := xiuTelClaimAfter(ctx, rdb, 42, "tool", xiuTelBatchDelay)
	require.NoError(t, err)
	require.Len(t, ready.Items, 1)
}

func TestXiuScheduleWorkerUsesDueCheckAndWireOrder(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	a := xiuTelTestAccount("token")
	a.Extra = map[string]any{"xiu_datadog_enabled": false}
	up := &xiuFakeTelUpstream{}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, accountRepo: &xiuFakeTelRepo{account: *a}, httpUpstream: up}
	raw := []byte(`{"event_data":{"device_id":"device","env":{"version":"2.1.302","arch":"arm64","platform":"darwin"},"event_name":"tengu_api_query"},"event_type":"ClaudeCodeInternalEvent"}`)
	require.NoError(t, xiuTelEnqueue(ctx, rdb, a.ID, "s", raw))
	sender := &xiuHTTPTelemetrySender{s: svc}
	svc.xiuTelemetryFlushAll(ctx, sender)
	require.Empty(t, up.seen())
	require.NoError(t, rdb.HSet(ctx, xiuTelQueueKey(a.ID, "s")+":schedule", "first", time.Now().Add(-11*time.Second).UnixMilli()).Err())
	svc.xiuTelemetryFlushAll(ctx, sender)
	require.Len(t, up.seen(), 1)
	require.Contains(t, string(up.seen()[0].body), `{"event_type":"ClaudeCodeInternalEvent","event_data":{"event_name":`)
	require.Zero(t, rdb.LLen(ctx, xiuTelQueueKey(a.ID, "s")).Val())
}
