package service

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestXiuCompletedToolAtomicDedupAndIsolation(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := context.Background()
	in := xiuTestInput()
	in.AccountID, in.SessionID = 42, "session-a"
	batch := &xiuToolUseBatch{MessageID: "msg_parent", RequestID: "req_parent", Facts: []xiuToolUseFact{{ToolName: "Read", ToolUseID: "tool-a", Outcome: xiuToolSucceeded}}}
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			xiuEnqueueCompletedTools(ctx, rdb, batch, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, rdb.LLen(ctx, xiuTelQueueKey(42, "session-a")).Val())
	in.Agent.ID = "child"
	xiuEnqueueCompletedTools(ctx, rdb, batch, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.EqualValues(t, 2, rdb.LLen(ctx, xiuTelQueueKey(42, "session-a")).Val())
	in.SessionID = "session-b"
	xiuEnqueueCompletedTools(ctx, rdb, batch, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.EqualValues(t, 1, rdb.LLen(ctx, xiuTelQueueKey(42, "session-b")).Val())
	in.AccountID = 43
	xiuEnqueueCompletedTools(ctx, rdb, batch, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.EqualValues(t, 1, rdb.LLen(ctx, xiuTelQueueKey(43, "session-b")).Val())
}

func TestXiuCompletedToolCapacityDoesNotConsumeClaim(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	ctx := context.Background()
	in := xiuTelemetryInput{AccountID: 42, SessionID: "session"}
	full := make([][]byte, xiuTelQueueCap)
	for i := range full {
		full[i] = []byte(`{}`)
	}
	require.NoError(t, xiuTelEnqueue(ctx, rdb, 42, "session", full...))
	require.ErrorIs(t, xiuTelEnqueueTool(ctx, rdb, in, "synthetic-claim", []byte(`{"tool":true}`)), errXiuTelCapacity)
	seen := xiuTelQueueKey(42, "session") + ":tools"
	require.Zero(t, rdb.ZCard(ctx, seen).Val())
	claimed, err := xiuTelClaim(ctx, rdb, 42, "session")
	require.NoError(t, err)
	require.NoError(t, xiuTelFinish(ctx, rdb, 42, "session", claimed, true))
	require.NoError(t, xiuTelEnqueueTool(ctx, rdb, in, "synthetic-claim", []byte(`{"tool":true}`)))
	require.EqualValues(t, 1, rdb.ZCard(ctx, seen).Val())
	before := rdb.LLen(ctx, xiuTelQueueKey(42, "session")).Val()
	require.NoError(t, xiuTelEnqueueTool(ctx, rdb, in, "synthetic-claim", []byte(`{"tool":true}`)))
	require.Equal(t, before, rdb.LLen(ctx, xiuTelQueueKey(42, "session")).Val())
	// Expiration is per claim, even while other completions keep the key alive.
	require.NoError(t, rdb.ZAdd(ctx, seen, redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "synthetic-claim"}).Err())
	require.NoError(t, xiuTelEnqueueTool(ctx, rdb, in, "synthetic-claim", []byte(`{"tool":true}`)))
	require.Equal(t, before+1, rdb.LLen(ctx, xiuTelQueueKey(42, "session")).Val())
}

func TestXiuCompletedToolSurvivesFailedInferenceAndRetry(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	t.Cleanup(func() { _ = rdb.Close() })
	svc, a := xiuBehaviorTestService()
	svc.cache = &xiuFakeGatewayCache{rdb: rdb}
	a.Extra["xiu_telemetry_enabled"], a.Extra["xiu_simulation_enabled"] = true, true
	a.Extra["xiu_activity_enabled"], a.Extra["xiu_datadog_enabled"] = false, false
	xiuManualFlushFixture(t, svc)
	body := xiuSelectedTestBody(t, false)
	parent := xiuSelectedTestContext(7, 9)
	req, _ := xiuBehaviorBuild(t, svc, a, parent, body, "messages", false)
	parent.Set(upstreamResponseModelObserverContextKey, &upstreamResponseModelObserver{xiuMessage: xiuObservedMessage{ID: "msg_parent", StopReason: "tool_use", ToolNames: []string{"Read"}, ToolUseIDs: []string{"tool-a"}}})
	svc.xiuRecordFirstPartyTurn(parent, &http.Response{Request: req, Header: http.Header{"Request-Id": {"req_parent"}}}, ClaudeUsage{})
	var err error
	body, err = sjson.SetRawBytes(body, "messages", []byte(`[{"role":"assistant","content":[{"type":"tool_use","id":"tool-a","name":"Read","input":{"file_path":"a.md"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-a","content":"done"}]}]`))
	require.NoError(t, err)
	var session, device string
	for _, status := range []int{500, 200} {
		c := xiuSelectedTestContext(7, 9)
		c.Request.Header.Set(xiuClientToolDurationsHeader, "Read=12")
		request, _ := xiuBehaviorBuild(t, svc, a, c, body, "messages", false)
		turn := xiuFirstPartyTurnFromContext(c)
		require.NotNil(t, turn.toolUses, "real parent/result association")
		require.EqualValues(t, 12, *turn.toolUses.Facts[0].ClientDurationMs)
		snapshot, ok := xiuSnapshot(request)
		require.True(t, ok)
		session, device = snapshot.SessionID, snapshot.DeviceID
		// No response exists yet: a transport failure or cancellation cannot
		// erase the already observed tool completion.
		svc.xiuTelemetryRuntime.wg.Wait()
		prepared := rdb.LRange(context.Background(), xiuTelQueueKey(a.ID, session), 0, -1).Val()
		preparedTools := 0
		for _, raw := range prepared {
			if gjson.Get(raw, "event_data.event_name").String() == "tengu_tool_use_success" {
				preparedTools++
			}
		}
		require.Equal(t, 1, preparedTools, "completion is retained even without an inference response")
		resp := &http.Response{StatusCode: status, Request: request, Header: http.Header{"Request-Id": {"req_current"}}}
		if status == 500 {
			svc.xiuTelemetryCaptureError(c, a, resp, errors.New("synthetic failure"), time.Now().Add(-time.Second), "claude-sonnet-4-5")
		} else {
			svc.xiuTelemetryCapture(c, a, resp, ClaudeUsage{InputTokens: 123, OutputTokens: 45}, nil, time.Now().Add(-time.Second), "claude-sonnet-4-5")
		}
		svc.xiuTelemetryRuntime.wg.Wait()
		items := rdb.LRange(context.Background(), xiuTelQueueKey(a.ID, session), 0, -1).Val()
		tools, apiError, apiSuccess := 0, 0, 0
		for _, raw := range items {
			data := gjson.Get(raw, "event_data")
			require.Equal(t, device, data.Get("device_id").String())
			require.Equal(t, session, data.Get("session_id").String())
			if data.Get("event_name").String() == "tengu_tool_use_success" {
				tools++
				decoded, err := base64.StdEncoding.DecodeString(data.Get("additional_metadata").String())
				require.NoError(t, err)
				require.Equal(t, "tool-a", gjson.GetBytes(decoded, "toolUseID").String())
				require.Equal(t, "msg_parent", gjson.GetBytes(decoded, "messageID").String())
				require.Equal(t, "req_parent", gjson.GetBytes(decoded, "requestId").String())
				require.EqualValues(t, 12, gjson.GetBytes(decoded, "durationMs").Int())
			}
			if data.Get("event_name").String() == "tengu_api_error" {
				apiError++
			}
			if data.Get("event_name").String() == "tengu_api_success" {
				apiSuccess++
			}
		}
		require.Equal(t, 1, tools, "failed inference must report tool immediately; success retry must not repeat it")
		require.Equal(t, 1, apiError)
		if status == 200 {
			require.Equal(t, 1, apiSuccess)
		}
	}
}
