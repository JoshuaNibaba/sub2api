package service

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBoundProxyGuardPreventsSendingAndAllowsFailover(t *testing.T) {
	proxyID := int64(17)
	account := newAnthropicAPIKeyAccountForTest()
	account.ProxyID = &proxyID
	svc := &GatewayService{}
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`)
	_, _, err := svc.buildUpstreamRequest(context.Background(), nil, account, body, "key", "apikey", "claude-sonnet-4-6", false, false)
	require.ErrorIs(t, err, errAccountProxyUnavailable)
	var failover *UpstreamFailoverError
	require.True(t, errors.As(err, &failover))
	require.True(t, failover.ShouldRetryNextAccount())
	_, _, err = svc.buildCountTokensRequest(context.Background(), nil, account, body, "key", "apikey", "claude-sonnet-4-6", false)
	require.ErrorIs(t, err, errAccountProxyUnavailable)
	recorder := &anthropicHTTPUpstreamRecorder{}
	svc.httpUpstream = recorder
	_, err = svc.forwardAnthropicAPIKeyPassthroughWithInput(context.Background(), nil, account, anthropicPassthroughForwardInput{Body: body})
	require.ErrorIs(t, err, errAccountProxyUnavailable)
	require.Nil(t, recorder.lastReq)
	_, _, err = doWebSearch(context.Background(), account, "query")
	require.ErrorIs(t, err, errAccountProxyUnavailable)
}

func TestBoundProxyGuardPreservesEgressAndSanitizesErrors(t *testing.T) {
	id := int64(17)
	account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeOAuth, ProxyID: &id, Proxy: &Proxy{Protocol: "http", Host: "127.0.0.1", Port: 12345, Username: "secret-user", Password: "secret-pass"}, Extra: map[string]any{"custom_base_url_enabled": true, "custom_base_url": "https://relay.example"}}
	got, err := guardedAnthropicProxyURL(account)
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = guardedAccountProxyURL(account)
	require.NoError(t, err)
	require.Equal(t, account.Proxy.URL(), got)
	account.Type = AccountTypeAPIKey
	got, err = guardedAnthropicProxyURL(account)
	require.NoError(t, err)
	require.Equal(t, account.Proxy.URL(), got)
	account.Proxy.Host = ""
	_, err = guardedAccountProxyURL(account)
	require.ErrorIs(t, err, errAccountProxyUnavailable)
	require.NotContains(t, err.Error(), account.Proxy.Username)
	require.NotContains(t, err.Error(), account.Proxy.Password)
	require.NotContains(t, err.Error(), got)
	var f *UpstreamFailoverError
	require.ErrorAs(t, err, &f)
	require.Equal(t, http.StatusBadGateway, f.StatusCode)
	account.ProxyID = nil
	got, err = guardedAccountProxyURL(account)
	require.NoError(t, err)
	require.Empty(t, got)
}
