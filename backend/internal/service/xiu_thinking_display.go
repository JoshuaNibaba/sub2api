package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	xiuThinkingDisplayContextKey = "xiu_thinking_display"
	xiuThinkingClientContextKey  = "xiu_thinking_client"
)

// Claude Code owns display negotiation and remembers successful downgrades in
// its conversation/process. Observe each final attempt, without a gateway latch
// that could affect another client sharing the same upstream account.
func xiuObserveThinkingDisplay(c *gin.Context, body []byte) {
	if c != nil {
		c.Set(xiuThinkingDisplayContextKey, gjson.GetBytes(body, "thinking.display").String())
	}
}

// Decide from the incoming identity, before a mimic request receives valid CC
// metadata. Reused contexts must not inherit another attempt's classification.
func xiuObserveThinkingClient(ctx context.Context, c *gin.Context, body []byte) {
	if c != nil && c.Request != nil {
		c.Set(xiuThinkingClientContextKey, IsClaudeCodeClient(ctx) || IsClaudeCodeClient(c.Request.Context()) ||
			isClaudeCodeClient(c.GetHeader("User-Agent"), gjson.GetBytes(body, "metadata.user_id").String()))
	}
}

// Profile defaults must not restore a capability after the client drops it.
// Explicit account header overrides remain authoritative in the builders.
func xiuThinkingDisplayMimicBase(base []string, body []byte) []string {
	if gjson.GetBytes(body, "thinking.display").String() == "updates" {
		return base
	}
	out := make([]string, 0, len(base))
	for _, token := range base {
		if token != xiuBetaThinkingDisplayUpdates {
			out = append(out, token)
		}
	}
	return out
}

func xiuClientOwnsThinkingRecovery(c *gin.Context, status int, body []byte) bool {
	if c == nil || c.Request == nil || (status != http.StatusBadRequest && status != http.StatusUnprocessableEntity) {
		return false
	}
	client, _ := c.Get(xiuThinkingClientContextKey)
	if !IsClaudeCodeClient(c.Request.Context()) && client != true {
		return false
	}
	message := extractUpstreamErrorMessage(body)
	if strings.Contains(message, "thinking.adaptive.display: Input should be ") ||
		strings.Contains(message, "thinking.enabled.display: Input should be ") ||
		strings.Contains(message, xiuBetaThinkingDisplayUpdates) {
		return true
	}
	// CC also has a guarded recovery for otherwise unrecognised 400/422s
	// carrying updates. Preserve that evidence for its own decision.
	display, _ := c.Get(xiuThinkingDisplayContextKey)
	return display == "updates"
}

func xiuWriteThinkingRecoveryError(c *gin.Context, resp *http.Response, body []byte) bool {
	if resp == nil || !xiuClientOwnsThinkingRecovery(c, resp.StatusCode, body) {
		return false
	}
	for _, name := range []string{"request-id", "x-request-id", "retry-after", "x-should-retry"} {
		if value := getHeaderRaw(resp.Header, name); value != "" {
			c.Header(name, value)
		}
	}
	MarkResponseCommitted(c)
	c.Data(resp.StatusCode, "application/json", body)
	return true
}
