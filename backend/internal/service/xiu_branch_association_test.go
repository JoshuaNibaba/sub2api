package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
)

// Two responses in the same downstream session finish out of order. Each tool
// continuation must resolve its exact parent, and edited text gets no guessed link.
func TestXiuParallelBranchesResolveExactToolParent(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	a := xiuSelectedTestAccount()
	a.Extra["xiu_telemetry_enabled"] = true
	ctx := context.Background()
	initial := xiuSelectedTestBody(t, false)
	prepare := func() *gin.Context {
		c := xiuSelectedTestContext(7, 9)
		svc.xiuApplySelectedBilling(ctx, c, a, initial, "session", "claude-sonnet-4-5", true)
		return c
	}
	older, newer := prepare(), prepare()
	record := func(c *gin.Context, id, tool, request string) {
		c.Set(upstreamResponseModelObserverContextKey, &upstreamResponseModelObserver{xiuMessage: xiuObservedMessage{ID: id, StopReason: "tool_use", ToolNames: []string{"Read"}, ToolUseIDs: []string{tool}}})
		svc.xiuRecordFirstPartyTurn(c, &http.Response{Header: http.Header{"X-Request-Id": {request}}}, ClaudeUsage{})
	}
	record(newer, "msg-new", "tool-new", "request-new")
	record(older, "msg-old", "tool-old", "request-old")
	for _, tc := range []struct{ tool, request string }{{"tool-new", "request-new"}, {"tool-old", "request-old"}} {
		body, err := sjson.SetBytes(initial, "messages", []any{
			map[string]any{"role": "user", "content": "prompt"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": tc.tool, "name": "Read", "input": map[string]any{"file_path": "/real/workspace/a.txt"}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": tc.tool, "content": "result"}}},
		})
		require.NoError(t, err)
		c := xiuSelectedTestContext(7, 9)
		out := svc.xiuApplySelectedBilling(ctx, c, a, body, "session", "claude-sonnet-4-5", true)
		require.Contains(t, string(out), "cc_prev_req="+tc.request+";")
		require.NotNil(t, xiuFirstPartyTurnFromContext(c).toolUses)
		other := svc.xiuApplySelectedBilling(ctx, xiuSelectedTestContext(8, 9), a, body, "session", "claude-sonnet-4-5", true)
		require.NotContains(t, string(other), "cc_prev_req=")
	}
	textOnly := svc.xiuApplySelectedBilling(ctx, prepare(), a, initial, "session", "claude-sonnet-4-5", true)
	require.NotContains(t, string(textOnly), "cc_prev_req=")
}
