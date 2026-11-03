package service

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
)

const anthropicLongContextScopeSuffix = "#long_context"

type anthropicLongContextRequestKey struct{}

// Each incoming request gets its own mutable classification, shared by its
// failover attempts. Only an explicit upstream entitlement error marks it long.
// Text-length guesses cannot silently exclude an otherwise eligible account.
func WithAnthropicLongContextRequest(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(anthropicLongContextRequestKey{}).(*atomic.Bool); ok {
		return ctx
	}
	return context.WithValue(ctx, anthropicLongContextRequestKey{}, new(atomic.Bool))
}

func anthropicLongContextScope(model string) string {
	model = strings.ToLower(normalizeClaudeCodeLongContextModel(strings.TrimSpace(model)))
	if model == "" {
		return ""
	}
	return model + anthropicLongContextScopeSuffix
}

func anthropicLongContextRateLimitKey(ctx context.Context, model string) string {
	if ctx != nil {
		if long, _ := ctx.Value(anthropicLongContextRequestKey{}).(*atomic.Bool); long != nil && long.Load() {
			return anthropicLongContextScope(model)
		}
	}
	return ""
}

func isAnthropicLongContextCreditsRequired(body []byte) bool {
	code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.details.error_code").String()))
	if code != "" && code != "credits_required" {
		return false
	}
	message := strings.Join(strings.Fields(strings.ToLower(extractUpstreamErrorMessage(body))), " ")
	message = strings.TrimSuffix(message, ".")
	switch message {
	case "usage credits are required for long context requests", "usage credits required for long context requests":
		return true
	default:
		return false
	}
}

func (s *RateLimitService) persistAnthropicLongContextCreditsRequired(ctx context.Context, account *Account, headers http.Header, body []byte, model string) bool {
	if account == nil || account.Platform != PlatformAnthropic || !isAnthropicLongContextCreditsRequired(body) {
		return false
	}
	// Real shared-window exhaustion remains an account-wide limit, even when
	// this response also mentions a long-context entitlement failure.
	for _, window := range []string{"5h", "7d"} {
		if isAnthropicWindowRejected(headers, window) || isAnthropicWindowExceeded(headers, window) {
			return false
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if flag, _ := ctx.Value(anthropicLongContextRequestKey{}).(*atomic.Bool); flag != nil {
		flag.Store(true)
	}
	scope := anthropicLongContextScope(model)
	if scope == "" || s.accountRepo == nil {
		slog.Warn("anthropic_long_context_credits_unscoped", "account_id", account.ID)
		return true
	}
	now := time.Now()
	resetAt := now.Add(5 * time.Hour)
	if reset, ok := parseAnthropicResetTimestamp(headers.Get("anthropic-ratelimit-unified-reset"), now, 366*24*time.Hour); ok && reset.Before(resetAt) {
		resetAt = reset
	}
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, scope, resetAt, "anthropic_long_context_credits_required"); err != nil {
		slog.Warn("anthropic_long_context_credits_set_failed", "account_id", account.ID, "scope", scope, "error", err)
		// A persistence failure must never broaden this into an account limit.
		return true
	}
	slog.Info("anthropic_long_context_credits_scoped", "account_id", account.ID, "scope", scope, "reset_at", resetAt)
	return true
}
