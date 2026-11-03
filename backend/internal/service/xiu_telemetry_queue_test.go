package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestXiuQueueConcurrentClaimAndProducerACK(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"id":"A"}`), []byte(`{"id":"B"}`)))
	var wg sync.WaitGroup
	claimed := make(chan xiuTelBatch, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := xiuTelClaim(ctx, rdb, 42, "s")
			if err == nil && len(b.Items) > 0 {
				claimed <- b
			}
		}()
	}
	wg.Wait()
	close(claimed)
	var winners []xiuTelBatch
	for b := range claimed {
		winners = append(winners, b)
	}
	require.Len(t, winners, 1)
	require.Len(t, winners[0].Items, 2)
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"id":"C"}`), []byte(`{"id":"D"}`)))
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", winners[0], true))
	require.ErrorIs(t, xiuTelFinish(ctx, rdb, 42, "s", winners[0], true), errXiuTelLeaseLost)
	next, err := xiuTelClaim(ctx, rdb, 42, "s")
	require.NoError(t, err)
	require.Equal(t, []string{`{"id":"C"}`, `{"id":"D"}`}, next.Items)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", next, true))
	members, err := xiuTelActiveMembers(ctx, rdb)
	require.NoError(t, err)
	require.Empty(t, members)
}
func TestXiuQueueCrashRecoveryRejectsStaleACK(t *testing.T) {
	mr, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"id":"A"}`)))
	old, err := xiuTelClaim(ctx, rdb, 42, "s")
	require.NoError(t, err)
	mr.FastForward(xiuTelLeaseTTL + time.Second)
	fresh, err := xiuTelClaim(ctx, rdb, 42, "s")
	require.NoError(t, err)
	require.Equal(t, old.Items, fresh.Items)
	require.ErrorIs(t, xiuTelFinish(ctx, rdb, 42, "s", old, true), errXiuTelLeaseLost)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", fresh, false))
	retry, err := xiuTelClaim(ctx, rdb, 42, "s")
	require.NoError(t, err)
	require.Equal(t, fresh.Items, retry.Items)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", retry, true))
}
func TestXiuQueueCapacityDoesNotTrimPending(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	events := make([][]byte, xiuTelQueueCap)
	for i := range events {
		events[i] = []byte(fmt.Sprintf(`{"id":%d}`, i))
	}
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", events...))
	b, err := xiuTelClaim(ctx, rdb, 42, "s")
	require.NoError(t, err)
	require.ErrorIs(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"id":"new"}`)), errXiuTelCapacity)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", b, true))
	next, err := xiuTelClaim(ctx, rdb, 42, "s")
	require.NoError(t, err)
	require.Equal(t, string(events[xiuTelBatchMax]), next.Items[0])
}
func TestXiuQueueEmptyCleanupConcurrentEnqueue(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	for i := 0; i < 50; i++ {
		require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"old":true}`)))
		b, err := xiuTelClaim(ctx, rdb, 42, "s")
		require.NoError(t, err)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = xiuTelFinish(ctx, rdb, 42, "s", b, true) }()
		go func() { defer wg.Done(); _ = xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{"new":true}`)) }()
		wg.Wait()
		next, err := xiuTelClaim(ctx, rdb, 42, "s")
		require.NoError(t, err)
		require.Equal(t, []string{`{"new":true}`}, next.Items)
		require.NoError(t, xiuTelFinish(ctx, rdb, 42, "s", next, true))
	}
}
func TestXiuQueueBoundsBytesAndActiveSessions(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	huge := make([]byte, xiuTelEventMaxBytes+1)
	require.ErrorIs(t, xiuTelEnqueue(ctx, rdb, 42, "s", huge), errXiuTelCapacity)
	members := make([]any, 0, xiuTelSessionCap)
	for i := 0; i < xiuTelSessionCap; i++ {
		members = append(members, fmt.Sprint(i))
	}
	// Seed the index directly to exercise admission without producing 1,024 queues.
	for _, m := range members {
		rdb.ZAdd(ctx, xiuTelActiveSet, xiuTestZMember(m.(string)))
	}
	require.ErrorIs(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{}`)), errXiuTelCapacity)
	rdb.ZAdd(ctx, xiuTelActiveSet, xiuTestZMember(xiuTelActiveMember(42, "s")))
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "s", []byte(`{}`)))
}

func TestXiuRuntimeStopCancelsAndRejectsNewTasks(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	started := make(chan struct{})
	done := make(chan struct{})
	require.True(t, svc.xiuBackground(func(ctx context.Context) { close(started); <-ctx.Done(); close(done) }))
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, svc.StopXiuTelemetry(ctx))
	<-done
	require.False(t, svc.xiuBackground(func(context.Context) { panic("must not run") }))
	require.NoError(t, svc.StopXiuTelemetry(ctx))
	require.False(t, errors.Is(ctx.Err(), context.DeadlineExceeded))
}

func xiuTestZMember(member string) redis.Z {
	return redis.Z{Score: float64(time.Now().Add(time.Hour).UnixMilli()), Member: member}
}

func TestXiuTelemetryPartitionsKeepQueuedVersions(t *testing.T) {
	groups := xiuTelemetryPartitions([]string{
		`{"event_data":{"env":{"version":"2.1.301"},"device_id":"a"}}`,
		`{"event_data":{"env":{"version":"2.1.302"},"device_id":"a"}}`,
		`{"event_data":{"env":{"version":"2.1.301"},"device_id":"a"}}`,
	})
	require.Len(t, groups, 2)
	require.Len(t, groups[0], 2)
	require.Len(t, groups[1], 1)
	for i, v := range []string{"2.1.301", "2.1.302"} {
		raw, err := json.Marshal(map[string]any{"events": []json.RawMessage{json.RawMessage(groups[i][0])}})
		require.NoError(t, err)
		require.Equal(t, v, xiuTelemetryBatchVersion(raw, xiuDefaultCLIProfile()))
	}
}

func TestXiuWorkerBoundsNewAndLegacyBatches(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy_pending_%t", legacy), func(t *testing.T) {
			_, rdb := xiuTelTestRedis(t)
			ctx := context.Background()
			a := xiuTelTestAccount("synthetic")
			a.Extra = map[string]any{"xiu_datadog_enabled": false}
			up := &xiuFakeTelUpstream{}
			svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, accountRepo: &xiuFakeTelRepo{account: *a}, httpUpstream: up}
			events := make([][]byte, 400)
			for i := range events {
				events[i] = []byte(fmt.Sprintf(`{"event_data":{"event_id":"event-%d","device_id":"device","env":{"version":"2.1.302"}}}`, i))
			}
			require.NoError(t, xiuTelEnqueue(ctx, rdb, a.ID, "s", events...))
			if legacy {
				// Simulate an unleased 400-event pending batch left by the old worker.
				key := xiuTelQueueKey(a.ID, "s")
				require.NoError(t, rdb.Rename(ctx, key, key+":pending").Err())
			}
			sender := &xiuHTTPTelemetrySender{s: svc}
			svc.xiuTelemetryFlushOne(ctx, sender, rdb, a.ID, "s")
			svc.xiuTelemetryFlushOne(ctx, sender, rdb, a.ID, "s")
			reqs := up.seen()
			require.Len(t, reqs, 2)
			seenIDs := make(map[string]bool, len(events))
			for _, req := range reqs {
				var payload struct {
					Events []struct {
						Data struct {
							ID string `json:"event_id"`
						} `json:"event_data"`
					} `json:"events"`
				}
				require.NoError(t, json.Unmarshal(req.body, &payload))
				require.Len(t, payload.Events, 200, "each outgoing HTTP batch must respect Claude Code's limit")
				for _, event := range payload.Events {
					require.NotEmpty(t, event.Data.ID)
					require.False(t, seenIDs[event.Data.ID], "an event cannot be duplicated by batch splitting")
					seenIDs[event.Data.ID] = true
				}
			}
			require.Len(t, seenIDs, len(events))
			require.Zero(t, rdb.LLen(ctx, xiuTelQueueKey(a.ID, "s")).Val())
			require.Zero(t, rdb.LLen(ctx, xiuTelQueueKey(a.ID, "s")+":pending").Val())
		})
	}
}

func TestXiuWorkerRecoversPendingWithoutNewCapture(t *testing.T) {
	mr, rdb := xiuTelTestRedis(t)
	ctx := context.Background()
	a := xiuTelTestAccount("synthetic")
	a.Extra = map[string]any{"xiu_datadog_enabled": false}
	require.NoError(t, xiuTelEnqueue(ctx, rdb, a.ID, "s", []byte(`{"event_type":"ClaudeCodeInternalEvent","event_data":{"event_name":"tengu_api_query"}}`)))
	old, err := xiuTelClaim(ctx, rdb, a.ID, "s")
	require.NoError(t, err)
	require.Len(t, old.Items, 1)
	mr.FastForward(xiuTelLeaseTTL + time.Second)
	up := &xiuFakeTelUpstream{}
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}, accountRepo: &xiuFakeTelRepo{account: *a}, httpUpstream: up}
	svc.xiuEnsureTelemetryWorker()
	t.Cleanup(func() { _ = svc.StopXiuTelemetry(ctx) })
	require.Eventually(t, func() bool { return len(up.seen()) == 1 }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { keys, _ := xiuTelActiveMembers(ctx, rdb); return len(keys) == 0 }, time.Second, time.Millisecond)
}

// Inspection only. Consumers must claim; this function conveys no ownership.
func xiuTelDrain(ctx context.Context, rdb *redis.Client, accountID int64, session string, max int64) ([]string, error) {
	return rdb.LRange(ctx, xiuTelQueueKey(accountID, session), 0, max-1).Result()
}
