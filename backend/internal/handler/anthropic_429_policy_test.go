package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func bounded429(class service.Anthropic429Class) *service.UpstreamFailoverError {
	return &service.UpstreamFailoverError{StatusCode: 429, ResponseBody: []byte(`{"error":{"message":"slow down"}}`), Anthropic429Class: class, RetryableOnSameAccount: true}
}
func TestAnthropic429SwitchesOnceThenReturnsReal400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, class := range []service.Anthropic429Class{service.Anthropic429Transient, service.Anthropic429Unknown} {
		t.Run(string(class), func(t *testing.T) {
			fs := NewFailoverState(10, true)
			first := bounded429(class)
			require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), nil, 1, service.PlatformAnthropic, 10, first))
			require.Contains(t, fs.FailedAccountIDs, int64(1))
			require.Empty(t, fs.SameAccountRetryCount)
			require.Equal(t, 1, fs.SwitchCount)
			second := bounded429(class)
			require.Equal(t, FailoverExhausted, fs.HandleFailoverError(context.Background(), nil, 2, service.PlatformAnthropic, 10, second))
			require.Equal(t, 1, fs.SwitchCount)
			require.True(t, second.Anthropic429Terminal)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
			c.Writer = &anthropicPreludeWriter{ResponseWriter: c.Writer}
			// Both server and upstream waiting pings must leave HTTP uncommitted.
			for _, ping := range []string{string(SSEPingFormatClaude), ":\n\n", "event: ping\ndata: {\"type\": \"ping\"}\n\n"} {
				_, err := fmt.Fprint(c.Writer, ping)
				require.NoError(t, err)
				c.Writer.Flush()
			}
			require.False(t, c.Writer.Written())
			require.Empty(t, rec.Body.String())
			c.Header("Content-Type", "text/event-stream")
			(&GatewayHandler{}).handleFailoverExhausted(c, second, service.PlatformAnthropic, true)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
			require.Contains(t, rec.Body.String(), `"code":"upstream_non_quota_429"`)
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			require.Equal(t, "false", rec.Header().Get("x-should-retry"))
			require.Equal(t, 429, second.StatusCode)
		})
	}
}
func TestAnthropic429QuotaAndMixedSequences(t *testing.T) {
	fs := NewFailoverState(10, false)
	require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), nil, 1, service.PlatformAnthropic, 0, bounded429(service.Anthropic429Transient)))
	quota := bounded429(service.Anthropic429Quota)
	quota.RetryableOnSameAccount = false
	require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), nil, 2, service.PlatformAnthropic, 0, quota))
	require.False(t, quota.Anthropic429Terminal)
	last := bounded429(service.Anthropic429Transient)
	require.Equal(t, FailoverExhausted, fs.HandleFailoverError(context.Background(), nil, 3, service.PlatformAnthropic, 0, last))
	require.True(t, last.Anthropic429Terminal)
	// The same metadata must not opt a different provider into the policy.
	fs = NewFailoverState(10, false)
	for i := int64(1); i <= 3; i++ {
		fe := bounded429(service.Anthropic429Transient)
		fe.RetryableOnSameAccount = false
		require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), nil, i, service.PlatformOpenAI, 0, fe))
		require.False(t, fe.Anthropic429Terminal)
	}
}
func TestAnthropic429NoReplacementDoesNotRetryFailedAccount(t *testing.T) {
	for _, class := range []service.Anthropic429Class{service.Anthropic429Transient, service.Anthropic429Unknown} {
		t.Run(string(class), func(t *testing.T) {
			fs := NewFailoverState(10, false)
			fe := bounded429(class)
			require.Equal(t, FailoverContinue, fs.HandleFailoverError(context.Background(), nil, 1, service.PlatformAnthropic, 0, fe))
			require.Equal(t, FailoverExhausted, fs.HandleSelectionExhausted(context.Background()))
			require.True(t, fe.Anthropic429Terminal)
			require.Contains(t, fs.FailedAccountIDs, int64(1))
			// Ungrouped selection has no group platform string, but the original
			// failover metadata already proves this was an eligible Anthropic account.
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			(&GatewayHandler{}).handleFailoverExhausted(c, fe, "", false)
			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestUnclassified429DoesNotBecomeBounded400(t *testing.T) {
	// Even a terminal flag cannot opt a bare 429 into the upstream-only policy.
	fe := &service.UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, Anthropic429Terminal: true}
	require.False(t, fe.IsBoundedAnthropic429())
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	(&GatewayHandler{}).handleFailoverExhausted(c, fe, service.PlatformAnthropic, false)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Empty(t, rec.Header().Get("x-should-retry"))
}

func TestLocalConcurrency429DoesNotUseUpstreamPolicy(t *testing.T) {
	for _, localErr := range []error{&WaitQueueFullError{SlotType: "account"}, &ConcurrencyError{SlotType: "user", IsTimeout: true}} {
		t.Run(localErr.Error(), func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			status, errType, code, message := concurrencyErrorResponse(localErr, "user")
			(&GatewayHandler{}).handleStreamingAwareErrorWithCode(c, status, errType, code, message, false)
			require.Equal(t, http.StatusTooManyRequests, rec.Code)
			require.Contains(t, rec.Body.String(), code)
			require.NotContains(t, rec.Body.String(), "upstream_non_quota_429")
			require.Empty(t, rec.Header().Get("x-should-retry"))
			_, hasUpstreamEvents := c.Get(service.OpsUpstreamErrorsKey)
			require.False(t, hasUpstreamEvents)
		})
	}
}
func TestAnthropicPreludePreservesMessageAndSubsequentPings(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	w := &anthropicPreludeWriter{ResponseWriter: c.Writer}
	_, err := w.WriteString(partialMessageStartSSE)
	require.NoError(t, err)
	w.Flush()
	_, err = w.WriteString(string(SSEPingFormatClaude))
	require.NoError(t, err)
	w.Flush()
	require.Equal(t, partialMessageStartSSE+string(SSEPingFormatClaude), rec.Body.String())
	require.True(t, w.Written())
}

func TestAnthropicQuota429Remains429(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	fe := bounded429(service.Anthropic429Quota)
	(&GatewayHandler{}).handleFailoverExhausted(c, fe, service.PlatformAnthropic, false)
	require.Equal(t, 429, rec.Code)
	require.Contains(t, rec.Body.String(), "rate_limit_error")
}
