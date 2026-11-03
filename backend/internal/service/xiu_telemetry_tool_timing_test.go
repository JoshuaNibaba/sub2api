package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestXiuToolTimingObservationBounds(t *testing.T) {
	for _, window := range []int64{0, 1, 2, 3, 7, 93, 999, 5000, 300001, int64((2 * time.Hour) / time.Millisecond)} {
		timing := xiuEstimateToolTiming(1000, 1000+window)
		require.NotNil(t, timing)
		require.GreaterOrEqual(t, timing.DurationMs, int64(0))
		require.GreaterOrEqual(t, timing.PreHookMs, int64(0))
		require.GreaterOrEqual(t, timing.PermissionMs, int64(0))
		require.Equal(t, window, timing.DurationMs+timing.PreHookMs+timing.PermissionMs)
		if window >= 3 {
			require.Positive(t, timing.DurationMs)
			require.Positive(t, timing.PreHookMs)
			require.Positive(t, timing.PermissionMs)
		}
	}
	// A legitimate long tool is no longer flattened to the old five-minute cap.
	require.Greater(t, xiuEstimateToolTiming(1000, 601000).DurationMs, int64(300000))
	for _, pair := range [][2]int64{{0, 1000}, {-1, 1000}, {1001, 1000}, {1000, 1001 + int64((2*time.Hour)/time.Millisecond)}} {
		require.Nil(t, xiuEstimateToolTiming(pair[0], pair[1]), pair)
	}
}

func TestXiuToolTimingBranchFieldsAndParallelWindow(t *testing.T) {
	in := xiuTestInput()
	in.Simulate = true
	b := &xiuToolUseBatch{
		Timing: xiuEstimateToolTiming(1000, 6000), MessageID: "parent-message", RequestID: "parent-request",
		Facts: []xiuToolUseFact{
			{ToolName: "Read", ToolUseID: "read", Outcome: xiuToolSucceeded, ResultBytes: 123, InputBytes: 24},
			{ToolName: "Bash", ToolUseID: "shell", Outcome: xiuToolShellError, InputBytes: 32},
			{ToolName: "Read", Outcome: xiuToolInputInvalid},
			{ToolName: "Read", Outcome: xiuToolInputUnparsed},
		},
	}
	events := xiuBuildToolUseEvents(b, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.Len(t, events, 4)
	for i, event := range events {
		_, props := xiuToolEventMeta(t, event)
		require.Equal(t, "parent-message", props["messageID"])
		require.Equal(t, "parent-request", props["requestId"])
		for _, key := range []string{"rssDeltaBytes", "heapUsedDeltaBytes", "externalDeltaBytes"} {
			require.NotContains(t, props, key)
		}
		if i == 0 {
			require.Equal(t, 0.0, props["externalWallMs"], "official Read declares no outside work")
		} else {
			require.NotContains(t, props, "externalWallMs", "unobserved or not executed")
		}
		if i < 2 {
			require.Equal(t, b.Facts[i].ToolUseID, props["toolUseID"])
			require.Greater(t, props["durationMs"].(float64), 4500.0, "siblings share the window; do not divide it by tool count")
			require.Equal(t, 5000.0, props["durationMs"].(float64)+props["preToolHookDurationMs"].(float64)+props["permissionDurationMs"].(float64))
		} else {
			for _, key := range []string{"durationMs", "preToolHookDurationMs", "permissionDurationMs"} {
				require.NotContains(t, props, key, "validation never executed the tool")
			}
		}
	}
	_, success := xiuToolEventMeta(t, events[0])
	require.Equal(t, 123.0, success["toolResultSizeBytes"])
	// Tool IDs associate facts; they must not seed fabricated permission timings.
	b.Facts[0].ToolUseID = "different-read-id"
	_, renamed := xiuToolEventMeta(t, xiuBuildToolUseEvents(b, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())[0])
	require.Equal(t, success["permissionDurationMs"], renamed["permissionDurationMs"])
	b.Timing = nil
	events = xiuBuildToolUseEvents(b, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.Len(t, events, 2, "invalid windows must not fabricate normal execution timings")
	for _, event := range events {
		_, props := xiuToolEventMeta(t, event)
		require.Equal(t, "InputValidationError", props["error"])
	}
}

func TestXiuToolTimingObservedZeroWindow(t *testing.T) {
	in := xiuTestInput()
	in.Simulate = true
	b := &xiuToolUseBatch{Timing: xiuEstimateToolTiming(1000, 1000), Facts: []xiuToolUseFact{{ToolName: "Read", Outcome: xiuToolSucceeded}}}
	events := xiuBuildToolUseEvents(b, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())
	require.Len(t, events, 1)
	_, props := xiuToolEventMeta(t, events[0])
	for _, key := range []string{"durationMs", "preToolHookDurationMs", "permissionDurationMs"} {
		require.Equal(t, 0.0, props[key], "same observed millisecond permits zero; missing windows do not")
	}
}

func TestXiuToolTimingExternalWorkBranches(t *testing.T) {
	in := xiuTestInput()
	in.Simulate = true
	for _, name := range []string{"Read", "Edit", "Write", "NotebookEdit", "Bash", "mcp__server__tool", "unverified"} {
		fact := xiuToolUseFact{ToolName: name, Outcome: xiuToolSucceeded}
		b := &xiuToolUseBatch{Timing: xiuEstimateToolTiming(1000, 2000), Facts: []xiuToolUseFact{fact}}
		_, props := xiuToolEventMeta(t, xiuBuildToolUseEvents(b, in, XiuIdentityProfile{}, xiuDefaultCLIProfile())[0])
		if name == "Read" || name == "Edit" || name == "Write" || name == "NotebookEdit" {
			require.Equal(t, 0.0, props["externalWallMs"], name)
		} else {
			require.NotContains(t, props, "externalWallMs", name)
		}
	}
}

func TestXiuToolTimingSelectedContinuation(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	account := xiuSelectedTestAccount()
	account.Extra["xiu_telemetry_enabled"] = true
	account.Extra["xiu_simulation_enabled"] = true
	ctx := context.Background()
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Read","input":{}},{"type":"tool_use","id":"b","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"a"},{"type":"tool_result","tool_use_id":"b","content":"b"}]}]}`)
	for _, tc := range []struct {
		name string
		age  time.Duration
		want bool
	}{{"normal", 5 * time.Second, true}, {"long_tool", 10 * time.Minute, true}, {"reversed_clock", -time.Hour, false}, {"stale", 3 * time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := xiuSelectedTestContext(7, 9)
			anchor := xiuConvAnchor{RequestID: "request", MessageID: "message", ToolNames: []string{"Read", "Read"}, ToolUseIDs: []string{"a", "b"}, EndedAtMs: xiuNowMs() - tc.age.Milliseconds()}
			raw, err := json.Marshal(xiuConvState{LastMain: anchor})
			require.NoError(t, err)
			key := xiuSelectedBillingKey(account.ID, xiuToolStateHash(c, "session", xiuClassMain)) + ":parents"
			require.NoError(t, rdb.HSet(ctx, key, xiuToolParentHash([]string{"a", "b"}), raw).Err())
			turn := svc.xiuPrepareSelectedTurn(ctx, c, account, body, "session", "claude-sonnet-4-5")
			require.NotNil(t, turn.toolUses)
			require.Len(t, turn.toolUses.Facts, 2)
			require.Equal(t, "message", turn.toolUses.MessageID)
			require.Equal(t, tc.want, turn.toolUses.Timing != nil)
			if tc.want {
				require.Greater(t, turn.toolUses.Timing.DurationMs, tc.age.Milliseconds()*9/10, "two siblings must not halve the observation window")
			}
		})
	}
}
