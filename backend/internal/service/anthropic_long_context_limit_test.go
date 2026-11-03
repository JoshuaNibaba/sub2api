//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const preciseLongContextBody = `{"type":"error","error":{"type":"rate_limit_error","message":"Usage credits are required for long context requests.","details":{"error_code":"credits_required"}}}`

func TestLongContextCreditsScopeDoesNotExcludeShortOrOtherModels(t *testing.T) {
	repo := &anthropicWindowLimitRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	ctx := WithAnthropicLongContextRequest(context.Background())
	otherRequest := WithAnthropicLongContextRequest(context.Background())
	require.Same(t, ctx, WithAnthropicLongContextRequest(ctx))
	require.Empty(t, anthropicLongContextRateLimitKey(ctx, "claude-sonnet-4-6"))
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(time.Now().Add(30*24*time.Hour).Unix(), 10))
	require.False(t, svc.HandleUpstreamError(ctx, account, 429, headers, []byte(preciseLongContextBody), "claude-sonnet-4-6[1m]"))
	require.Zero(t, repo.rateLimitCalls)
	require.Zero(t, repo.tempUnschedCalls)
	require.Equal(t, "claude-sonnet-4-6#long_context", repo.lastModelRateLimitScope)
	require.InDelta(t, 5*time.Hour, time.Until(repo.lastModelRateLimitReset), float64(5*time.Second))
	setAccountModelRateLimitSnapshot(account, repo.lastModelRateLimitScope, repo.lastModelRateLimitReset, "long-context", time.Now())
	require.True(t, account.isModelRateLimitedWithContext(ctx, "claude-sonnet-4-6[1m]"))
	require.False(t, account.isModelRateLimitedWithContext(otherRequest, "claude-sonnet-4-6[1m]"))
	require.False(t, account.isModelRateLimitedWithContext(ctx, "claude-opus-4-6"))
}

func TestLongContextClassifierRejectsGenericQuotaAndHonorsSharedWindow(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"Long context rate limit exceeded"}}`,
		`{"error":{"message":"Usage credits are required for this model."}}`,
		`{"error":{"message":"Usage credits are required for long context requests.","details":{"error_code":"quota_exceeded"}}}`,
		`{"error":{"message":"Please quote: Usage credits are required for long context requests."}}`,
	} {
		require.False(t, isAnthropicLongContextCreditsRequired([]byte(body)))
	}
	for _, window := range []string{"5h", "7d"} {
		repo := &anthropicWindowLimitRepo{}
		svc := NewRateLimitService(repo, nil, nil, nil, nil)
		account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
		headers := http.Header{}
		headers.Set("anthropic-ratelimit-unified-"+window+"-utilization", "1.01")
		headers.Set("anthropic-ratelimit-unified-"+window+"-reset", strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10))
		svc.HandleUpstreamError(WithAnthropicLongContextRequest(context.Background()), account, 429, headers, []byte(preciseLongContextBody), "claude-sonnet-4-6")
		require.Equal(t, 1, repo.rateLimitCalls)
		require.Zero(t, repo.modelRateLimitCalls)
	}
}

type longContextFailingRepo struct{ anthropicWindowLimitRepo }

func (*longContextFailingRepo) SetModelRateLimit(context.Context, int64, string, time.Time, ...string) error {
	return errors.New("db unavailable")
}
func TestLongContextPersistenceFailureNeverBroadensLimit(t *testing.T) {
	repo := &longContextFailingRepo{}
	svc := NewRateLimitService(repo, nil, nil, nil, nil)
	account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
	require.True(t, svc.persistAnthropicLongContextCreditsRequired(nil, account, nil, []byte(preciseLongContextBody), "claude-fable-5[1m]"))
	require.Zero(t, repo.rateLimitCalls)
}
