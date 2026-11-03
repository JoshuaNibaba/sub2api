package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestXiuAgentContextSurvivesRequestBuilders(t *testing.T) {
	for _, endpoint := range []string{"messages", "count_tokens"} {
		for _, mimic := range []bool{false, true} {
			svc, account := xiuBehaviorTestService()
			c := xiuSelectedTestContext(7, 9)
			c.Request.Header.Set("X-Claude-Code-Request-Class", "subagent")
			headers := map[string]string{
				"x-claude-code-agent-id": "child-agent", "x-claude-code-parent-agent-id": "parent-agent", "x-claude-code-agent-type": "Explore",
				"x-claude-remote-container-id": "container-context", "x-claude-remote-session-id": "remote-context", "x-claude-remote-session-origin": "remote",
				"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "tracestate": "vendor=opaque, other=value",
			}
			for name, value := range headers {
				c.Request.Header.Set(name, value)
			}
			req, out := xiuBehaviorBuild(t, svc, account, c, xiuSelectedTestBody(t, false), endpoint, mimic)
			for name, value := range headers {
				require.Equal(t, value, getHeaderRaw(req.Header, name), name)
			}
			snap, ok := xiuSnapshot(req)
			require.True(t, ok)
			require.Equal(t, "child-agent", snap.Agent.ID)
			require.Equal(t, "parent-agent", snap.Agent.ParentID)
			require.Equal(t, "subagent", snap.Agent.Type)
			require.Equal(t, "agent:builtin:Explore", xiuQuerySourceFromContext(c))
			data := xiuBuildTelemetryEventData("tengu_api_success", 1000, xiuTelemetryInput{Agent: snap.Agent}, snap.Identity, snap.CLI)
			require.Equal(t, "child-agent", data["agent_id"])
			require.Equal(t, "subagent", data["agent_type"])
			require.Equal(t, string(out), string(xiuSignCCH(out, xiuDefaultCLIProfile().Version)))
		}
	}
	c := xiuSelectedTestContext(7, 9)
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid", nil)
	xiuCopyClientContextHeaders(c, req)
	for _, name := range xiuClientContextHeaders {
		require.Empty(t, getHeaderRaw(req.Header, name))
	}
	c.Request.Header.Set("X-Claude-Code-Agent-Id", "invalid whitespace")
	xiuCopyClientContextHeaders(c, req)
	require.Empty(t, getHeaderRaw(req.Header, "x-claude-code-agent-id"))
	c.Set(xiuRequestClassKey, xiuClassWorkflow)
	c.Request.Header.Set("X-Claude-Code-Agent-Type", "custom")
	require.Equal(t, "agent:custom", xiuQuerySourceFromContext(c))
	c.Request.Header.Set("X-Claude-Code-Agent-Type", "teammate")
	require.Equal(t, "unknown", xiuQuerySourceFromContext(c))
}

func TestXiuChildAgentToolAnchorsAreIndependent(t *testing.T) {
	_, rdb := xiuTelTestRedis(t)
	svc := &GatewayService{cache: &xiuFakeGatewayCache{rdb: rdb}}
	a := xiuSelectedTestAccount()
	a.Extra["xiu_telemetry_enabled"] = true
	initial := xiuSelectedTestBody(t, false)
	contextFor := func(agent, class string, keyID int64) *gin.Context {
		c := xiuSelectedTestContext(keyID, 9)
		c.Request.Header.Set("X-Claude-Code-Agent-Id", agent)
		c.Request.Header.Set("X-Claude-Code-Request-Class", class)
		c.Request.Header.Set("X-Claude-Code-Prompt-Id", "shared-prompt")
		return c
	}
	for _, tc := range []struct{ agent, class string }{{"child-a", "subagent"}, {"child-b", "workflow"}, {"", "main"}} {
		c := contextFor(tc.agent, tc.class, 7)
		svc.xiuPrepareSelectedTurn(context.Background(), c, a, initial, "shared-session", "claude-sonnet-4-5")
		c.Set(upstreamResponseModelObserverContextKey, &upstreamResponseModelObserver{xiuMessage: xiuObservedMessage{
			ID: "message-" + tc.agent, StopReason: "tool_use", ToolNames: []string{"Read"}, ToolUseIDs: []string{"tool-" + tc.agent},
		}})
		svc.xiuRecordFirstPartyTurn(c, &http.Response{Header: http.Header{"Request-Id": {"request-" + tc.agent}}}, ClaudeUsage{})
	}
	for _, tc := range []struct{ agent, class string }{{"child-a", "subagent"}, {"child-b", "workflow"}, {"", "main"}} {
		body, err := sjson.SetBytes(initial, "messages", []any{
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tool-" + tc.agent, "name": "Read", "input": map[string]any{"file_path": "/workspace/test.txt"}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tool-" + tc.agent, "content": "observed result"}}},
		})
		require.NoError(t, err)
		prepare := func(agent, class string, keyID int64) *xiuFirstPartyTurn {
			return svc.xiuPrepareSelectedTurn(context.Background(), contextFor(agent, class, keyID), a, body, "shared-session", "claude-sonnet-4-5")
		}
		turn := prepare(tc.agent, tc.class, 7)
		require.NotNil(t, turn.toolUses)
		require.Equal(t, "message-"+tc.agent, turn.toolUses.MessageID)
		require.Equal(t, "request-"+tc.agent, turn.toolUses.RequestID)
		require.Equal(t, "tool-"+tc.agent, turn.toolUses.Facts[0].ToolUseID)
		require.Nil(t, prepare("different-agent", tc.class, 7).toolUses)
		require.Nil(t, prepare(tc.agent, tc.class, 8).toolUses)
	}
}

type xiuParentRoutingCache struct {
	GatewayCache
	bindings map[string]int64
}

func (c *xiuParentRoutingCache) GetSessionAccountID(_ context.Context, group int64, key string) (int64, error) {
	if id := c.bindings[fmt.Sprintf("%d/%s", group, key)]; id > 0 {
		return id, nil
	}
	return 0, ErrStickySessionNotFound
}

func (c *xiuParentRoutingCache) SetSessionAccountID(_ context.Context, group int64, key string, account int64, _ time.Duration) error {
	c.bindings[fmt.Sprintf("%d/%s", group, key)] = account
	return nil
}

func (c *xiuParentRoutingCache) DeleteSessionAccountID(_ context.Context, group int64, key string) error {
	delete(c.bindings, fmt.Sprintf("%d/%s", group, key))
	return nil
}

func (c *xiuParentRoutingCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func TestXiuAgentRoutingParentPreferenceAndIsolation(t *testing.T) {
	cache := &xiuParentRoutingCache{bindings: map[string]int64{}}
	svc := &GatewayService{cache: cache}
	group := int64(17)
	build := func(keyID, userID int64, class, agent, parent string) *ParsedRequest {
		parsed, err := ParseGatewayRequest(NewRequestBodyRef(xiuSelectedTestBody(t, false)), PlatformAnthropic)
		require.NoError(t, err)
		parsed.SessionContext = &SessionContext{APIKeyID: keyID, UserID: userID, RequestClass: class, AgentID: agent, ParentAgentID: parent}
		return parsed
	}
	main := build(7, 9, "main", "", "")
	mainKey := svc.GenerateSessionHash(main)
	cache.bindings[fmt.Sprintf("%d/%s", group, mainKey)] = 42
	child := build(7, 9, "subagent", "child-a", "")
	childKey := svc.GenerateSessionHash(child)
	require.NotEqual(t, mainKey, childKey)
	require.NotEqual(t, childKey, svc.GenerateSessionHash(build(7, 9, "subagent", "child-b", "")))
	lookup := func(parsed *ParsedRequest, lookupGroup *int64) int64 {
		ctx := svc.WithClaudeCodeParentRouting(context.Background(), &group, parsed)
		id, _ := svc.xiuCachedRoutingAccountID(ctx, lookupGroup, svc.GenerateSessionHash(parsed))
		return id
	}
	require.Equal(t, int64(42), lookup(child, &group))
	require.Equal(t, int64(0), lookup(build(8, 9, "subagent", "child-a", ""), &group))
	require.Equal(t, int64(0), lookup(build(7, 10, "subagent", "child-a", ""), &group))
	otherGroup := int64(18)
	require.Equal(t, int64(0), lookup(child, &otherGroup))
	cache.bindings[fmt.Sprintf("%d/%s", group, childKey)] = 43
	require.Equal(t, int64(43), lookup(child, &group), "existing child binding wins")
	nested := build(7, 9, "workflow", "nested", "child-a")
	require.Equal(t, int64(43), lookup(nested, &group), "nested child prefers its exact parent")
	require.Len(t, cache.bindings, 2, "affinity lookup never overwrites the main binding")
	// Metadata with a different parent session resolves the parent's standalone key.
	parentUID := gjson.GetBytes(child.Body.Bytes(), "metadata.user_id").String()
	parentUID, err := sjson.Set(parentUID, "parent_session_id", "different-parent-session")
	require.NoError(t, err)
	body, err := sjson.SetBytes(child.Body.Bytes(), "metadata.user_id", parentUID)
	require.NoError(t, err)
	require.NoError(t, child.ReplaceBody(body))
	cache.bindings[fmt.Sprintf("%d/%s", group, xiuScopedRoutingKey(child.SessionContext, "different-parent-session", xiuClassMain, ""))] = 44
	delete(cache.bindings, fmt.Sprintf("%d/%s", group, childKey))
	require.Equal(t, int64(44), lookup(child, &group))
}
