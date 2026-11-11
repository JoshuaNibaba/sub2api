package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnthropic429Classification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		body    string
		want    Anthropic429Class
	}{
		{"no evidence", nil, `{"error":{"type":"rate_limit_error","message":"slow down"}}`, Anthropic429Unknown},
		{"reset alone", map[string]string{"anthropic-ratelimit-unified-5h-reset": "1999999999"}, "", Anthropic429Unknown},
		{"rpm", nil, `{"error":{"message":"Too many requests per minute"}}`, Anthropic429Transient},
		{"one window allowed is inconclusive", map[string]string{"anthropic-ratelimit-unified-5h-status": "allowed"}, "", Anthropic429Unknown},
		{"all windows allowed still no cause", map[string]string{"anthropic-ratelimit-unified-5h-status": "allowed", "anthropic-ratelimit-unified-7d-status": "allowed"}, `{"error":{"message":"This request would exceed your account's rate limit. Please try again later."}}`, Anthropic429Unknown},
		{"concurrency", nil, `{"error":{"message":"Too many concurrent requests"}}`, Anthropic429Transient},
		{"tpm", nil, `{"error":{"message":"You exceeded the tokens per minute limit"}}`, Anthropic429Transient},
		{"unrelated minute mention", nil, `{"error":{"message":"Please try again once per minute"}}`, Anthropic429Unknown},
		{"quota wins over rpm", nil, `{"error":{"message":"Weekly usage limit reached; requests per minute also limited"}}`, Anthropic429Quota},
		{"quota alternate layout", nil, `{"error":{"code":"insufficient_quota","message":"rate limited"}}`, Anthropic429Quota},
		{"weekly rejected", map[string]string{"anthropic-ratelimit-unified-7d-status": "rejected"}, "", Anthropic429Quota},
		{"quota overrides allowed", map[string]string{"anthropic-ratelimit-unified-5h-status": "allowed", "anthropic-ratelimit-unified-7d-utilization": "1.0"}, "", Anthropic429Quota},
		{"model quota", map[string]string{"anthropic-ratelimit-unified-7d_oi-status": "rejected"}, "", Anthropic429Quota},
		{"long context", nil, `{"error":{"details":{"error_code":"credits_required"},"message":"Usage credits are required for long context requests"}}`, Anthropic429Quota},
		{"extra usage", nil, `{"error":{"message":"Extra usage required"}}`, Anthropic429Quota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(http.Header)
			for k, v := range tc.headers {
				headers.Set(k, v)
			}
			require.Equal(t, tc.want, ClassifyAnthropic429(headers, []byte(tc.body)))
		})
	}
}

type anthropic429Repo struct {
	AccountRepository
	resets  []time.Time
	windows int
}

func (r *anthropic429Repo) SetRateLimited(_ context.Context, _ int64, reset time.Time) error {
	r.resets = append(r.resets, reset)
	return nil
}
func (r *anthropic429Repo) UpdateSessionWindow(context.Context, int64, *time.Time, *time.Time, string) error {
	r.windows++
	return nil
}
func (r *anthropic429Repo) UpdateExtra(context.Context, int64, map[string]any) error {
	return nil
}

func TestAnthropicTransient429DoesNotUseQuotaReset(t *testing.T) {
	headers := make(http.Header)
	headers.Set("anthropic-ratelimit-unified-5h-reset", fmt.Sprint(time.Now().Add(4*time.Hour).Unix()))
	repo := &anthropic429Repo{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	svc.HandleUpstreamError(context.Background(), newAnthropicOAuthAccountForPartialUsageTest(), 429, headers, []byte(`{"error":{"type":"rate_limit_error"}}`))
	require.Len(t, repo.resets, 1)
	require.Less(t, time.Until(repo.resets[0]), 5*time.Minute)
	require.Zero(t, repo.windows, "reset alone must not mark the quota window rejected")
}

func TestAnthropicFingerprintIsAlwaysStable(t *testing.T) {
	var svc *TLSFingerprintProfileService
	for _, typ := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		for _, extra := range []map[string]any{nil, {"enable_tls_fingerprint": false}, {"enable_tls_fingerprint": true, "tls_fingerprint_profile_id": -1}, {"enable_tls_fingerprint": true, "tls_fingerprint_profile_id": 123}} {
			account := &Account{Platform: PlatformAnthropic, Type: typ, Extra: extra}
			require.True(t, account.IsTLSFingerprintEnabled())
			require.Equal(t, &tlsfingerprint.Profile{Name: "Built-in Default (Node.js 24.x)", ALPNProtocols: []string{"http/1.1"}}, svc.ResolveTLSProfile(account))
		}
	}
	for _, account := range []*Account{nil, {Platform: PlatformAnthropic, Type: AccountTypeAPIKey}, {Platform: PlatformOpenAI, Type: AccountTypeOAuth}} {
		require.Nil(t, svc.ResolveTLSProfile(account))
	}
}

func TestGatewayForwardAnthropic429HTTPAndSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{false, true} {
		for _, class := range []Anthropic429Class{Anthropic429Transient, Anthropic429Unknown, Anthropic429Quota} {
			t.Run(fmt.Sprintf("stream=%v/class=%s", stream, class), func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
				body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","stream":%v,"messages":[{"role":"user","content":"hello"}]}`, stream))
				parsed, err := ParseGatewayRequest(NewRequestBodyRef(body), PlatformAnthropic)
				require.NoError(t, err)
				headers := make(http.Header)
				if class == Anthropic429Quota {
					headers.Set("anthropic-ratelimit-unified-7d-status", "rejected")
					headers.Set("anthropic-ratelimit-unified-7d-reset", fmt.Sprint(time.Now().Add(24*time.Hour).Unix()))
				}
				errorJSON := `{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests per minute"}}`
				if class == Anthropic429Unknown {
					errorJSON = `{"type":"error","error":{"type":"rate_limit_error","message":"Please try again later"}}`
				}
				status, wire := 429, errorJSON
				if stream {
					status = 200
					headers.Set("Content-Type", "text/event-stream")
					wire = "event: error\ndata: " + errorJSON + "\n\n"
				}
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(wire))}}
				repo := &anthropic429Repo{}
				cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
				svc := &GatewayService{cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg), httpUpstream: upstream, rateLimitService: NewRateLimitService(repo, nil, cfg, nil, nil), deferredService: &DeferredService{}}
				account := newAnthropicOAuthAccountForPartialUsageTest()
				result, err := svc.Forward(context.Background(), c, account, parsed)
				require.Nil(t, result)
				var fe *UpstreamFailoverError
				require.ErrorAs(t, err, &fe)
				require.Equal(t, 429, fe.StatusCode)
				require.Equal(t, class, fe.Anthropic429Class)
				require.Equal(t, class != Anthropic429Quota, fe.IsBoundedAnthropic429())
				if class == Anthropic429Unknown {
					require.Equal(t, "insufficient_evidence", fe.Anthropic429Evidence)
				}
				require.False(t, fe.RetryableOnSameAccount)
				require.Empty(t, rec.Body.String())
				require.False(t, c.Writer.Written())
				require.Len(t, repo.resets, 1, "stream rate_limit_error must apply cooldown too")
				if class == Anthropic429Quota {
					require.Greater(t, time.Until(repo.resets[0]), 23*time.Hour)
				} else {
					require.Less(t, time.Until(repo.resets[0]), 5*time.Minute)
				}
			})
		}
	}
}
