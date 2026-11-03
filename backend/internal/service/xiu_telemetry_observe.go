package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Anthropic uses request-id; compatible upstreams may use x-request-id. The TLS
// transport may preserve wire casing, so use the case-insensitive header reader.
func xiuTelemetryResponseRequestID(h http.Header) string {
	for _, name := range []string{"request-id", "x-request-id"} {
		if value := strings.TrimSpace(getHeaderRaw(h, name)); value != "" {
			return value
		}
		for key, values := range h {
			if strings.EqualFold(key, name) && len(values) > 0 {
				if value := strings.TrimSpace(values[0]); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

// Observe the final request without modifying its body or headers. Stable device
// identity comes from the existing per-account fingerprint; each conversation
// retains its actual outbound session. There is no account-wide conversation ID.
// Client type and inference mimicry are deliberately irrelevant to eligibility.
func (s *GatewayService) xiuPrepareTelemetry(ctx context.Context, c *gin.Context, account *Account, req *http.Request, body []byte, sticky, modelID string) {
	if c == nil || req == nil || !xiuFeatureEnabled(account, "xiu_enabled") || account.IsCustomBaseURLEnabled() {
		return
	}
	session := xiuBodySessionID(body)
	if value := getHeaderRaw(req.Header, "X-Claude-Code-Session-Id"); value != "" {
		session = value
	}
	if session == "" {
		return
	}
	turn := xiuFirstPartyTurnFromContext(c)
	if turn == nil || turn.accountID != account.ID {
		turn = s.xiuPrepareSelectedTurn(ctx, c, account, body, sticky, modelID)
	}
	turn.sessionID = session
	// Associate with an actual prompt ID only; do not synthesize or inject one
	// for native clients that omit the billing fields when using a custom base URL.
	turn.billingPromptID = getHeaderRaw(req.Header, "X-Claude-Code-Prompt-Id")
	if turn.billingPromptID == "" {
		gjson.GetBytes(body, "system").ForEach(func(_, block gjson.Result) bool {
			text := block.Get("text").String()
			if !strings.HasPrefix(text, claudeCodeBillingHeaderPrefix+":") {
				return true
			}
			for _, field := range strings.Split(text, ";") {
				if value, ok := strings.CutPrefix(strings.TrimSpace(field), "cc_prompt_id="); ok {
					turn.billingPromptID = value
					break
				}
			}
			return false
		})
	}
	if snap, ok := xiuSnapshot(req); ok {
		s.xiuStartupReplay(account, session, modelID, snap)
		s.xiuCapturePreparedTools(c, account, req, turn, snap, modelID)
	}
}

func xiuTelemetrySessionID(c *gin.Context, req *http.Request) string {
	if req != nil {
		if session := getHeaderRaw(req.Header, "X-Claude-Code-Session-Id"); session != "" {
			return session
		}
	}
	if turn := xiuFirstPartyTurnFromContext(c); turn != nil {
		return turn.sessionID
	}
	return ""
}
