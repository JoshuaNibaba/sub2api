package service

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func accountProxyUnavailable(format string, args ...any) error {
	reason := fmt.Sprintf(format, args...)
	return fmt.Errorf("%s: %w: %w", reason, errAccountProxyUnavailable, &UpstreamFailoverError{
		StatusCode: http.StatusBadGateway, Reason: GatewayFailureReason("account_proxy_unavailable"),
	})
}

var errAccountProxyUnavailable = errors.New("bound account proxy is unavailable")

// Resolve the configured egress without silently falling back to a direct
// connection when an account snapshot is missing its bound proxy relation.
// Error messages contain identifiers only, never proxy URLs or credentials.
func guardedAccountProxyURL(account *Account) (string, error) {
	if account == nil {
		return "", accountProxyUnavailable("missing account")
	}
	if account.ProxyID == nil {
		return "", nil
	}
	if account.Proxy == nil {
		return "", accountProxyUnavailable("account %d proxy %d not loaded", account.ID, *account.ProxyID)
	}
	proxyURL := account.Proxy.URL()
	if proxyURL == "" || strings.TrimSpace(account.Proxy.Host) == "" || account.Proxy.Protocol == "" || account.Proxy.Port <= 0 || account.Proxy.Port > 65535 {
		return "", accountProxyUnavailable("account %d proxy %d has invalid configuration", account.ID, *account.ProxyID)
	}
	return proxyURL, nil
}

func guardedAnthropicProxyURL(account *Account) (string, error) {
	proxyURL, err := guardedAccountProxyURL(account)
	if err != nil {
		return "", err
	}
	// OAuth custom relays receive the validated proxy in their query string.
	// API Key accounts use their own upstream base URL and a transport proxy.
	if account.Type != AccountTypeAPIKey && account.IsCustomBaseURLEnabled() && account.GetCustomBaseURL() != "" {
		return "", nil
	}
	return proxyURL, nil
}
