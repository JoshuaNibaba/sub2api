package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/tidwall/gjson"
)

// This extraction contains identity, beta/billing/CCH and telemetry/startup only.
// Account Extra flags are optional opt-outs; omitted flags retain the source behavior.
func xiuFeatureEnabled(account *Account, key string) bool {
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() {
		return false
	}
	if enabled, ok := account.Extra["xiu_enabled"].(bool); ok && !enabled {
		return false
	}
	if enabled, ok := account.Extra[key].(bool); ok {
		return enabled
	}
	return true
}

type xiuRedisProvider interface{ XiuRedis() *redis.Client }

func (s *GatewayService) xiuRedis() *redis.Client {
	if s == nil {
		return nil
	}
	if provider, ok := s.cache.(xiuRedisProvider); ok {
		return provider.XiuRedis()
	}
	return nil
}

func xiuNowMs() int64 { return time.Now().UnixMilli() }

// Explicit sessions take precedence over a generic metadata user identifier.
// Keep metadata-session precedence consistent with routing and identity mapping.
func xiuRequestSessionID(body []byte, headers http.Header) string {
	if sid := xiuBodySessionID(body); sid != "" {
		return sid
	}
	return getHeaderRaw(headers, "x-claude-code-session-id")
}

func xiuSelectedSticky(body []byte, headers http.Header) string {
	if sid := xiuRequestSessionID(body, headers); sid != "" {
		return sid
	}
	return gjson.GetBytes(body, "metadata.user_id").String()
}

// Billing references are scoped by authenticated key AND user. With no authenticated
// principal there is no cross-request storage. Never use an upstream masked session
// ID as the sole storage key, and never persist prompts or transcript bodies.
func xiuSelectedStateHash(c *gin.Context, sticky string) string {
	if c == nil || sticky == "" {
		return ""
	}
	v, ok := c.Get("api_key")
	key, valid := v.(*APIKey)
	if !ok || !valid || key == nil || key.ID <= 0 || key.UserID <= 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", key.UserID, key.ID, sticky)))
	return hex.EncodeToString(sum[:])
}

// Excluded body capabilities must also be absent from profile overrides' beta lists.
// Keep client-provided beta handling in the existing gateway policy unchanged.
func xiuSelectedBetas(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, token := range tokens {
		switch token {
		case xiuBetaMessageThreads, xiuBetaDangerousToolUse, xiuBetaCacheDiagnosis,
			claude.BetaServerSideFallback, claude.BetaFallbackCreditLegacy:
			continue
		}
		out = append(out, token)
	}
	return out
}

const (
	xiuBetaThinkingDisplayUpdates = "thinking-display-updates-2026-08-18"
)

func xiuMimicThinkingDisplayBeta(incoming string, body []byte) string {
	if gjson.GetBytes(body, "thinking.display").String() != "updates" {
		return incoming
	}
	return mergeAnthropicBeta([]string{xiuBetaThinkingDisplayUpdates}, incoming)
}

func xiuTelemetryActive(c *gin.Context, account *Account) bool {
	turn := xiuFirstPartyTurnFromContext(c)
	return turn != nil && account != nil && turn.accountID == account.ID && xiuFeatureEnabled(account, "xiu_telemetry_enabled")
}

// Preserve existing supported client fields when selecting a smaller beta profile.
// Policy drops and account overrides remain authoritative in the caller.
func xiuSelectedCapabilityBetas(base []string, body []byte) []string {
	out := append([]string(nil), base...)
	if gjson.GetBytes(body, "output_format").Exists() || gjson.GetBytes(body, "output_config.format").Exists() {
		out = append(out, claude.BetaStructuredOutputs)
	}
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("output_config").Exists() {
			out = append(out, claude.BetaMidConversationOutputConfig)
			return false
		}
		return true
	})
	return out
}
