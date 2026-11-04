package service

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// Unknown is deliberately distinct from confirmed transient throttling. A reset
// timestamp by itself says nothing about whether a quota has been exhausted.
type Anthropic429Class string

const (
	Anthropic429Quota     Anthropic429Class = "quota"
	Anthropic429Transient Anthropic429Class = "transient"
	Anthropic429Unknown   Anthropic429Class = "unknown"
)

func ClassifyAnthropic429(headers http.Header, body []byte) Anthropic429Class {
	class, _ := classifyAnthropic429WithEvidence(headers, body)
	return class
}

// Classification records evidence independently of retry policy. Unknown causes
// also use bounded failover, but missing/reassuring quota headers do not prove
// that this request failed because of a short-term rate limit.
func classifyAnthropic429WithEvidence(headers http.Header, body []byte) (Anthropic429Class, string) {
	for _, window := range []string{"5h", "7d", "7d_oi"} {
		if isAnthropicWindowRejected(headers, window) {
			return Anthropic429Quota, "window:" + window + ":rejected"
		}
		if isAnthropicWindowExceeded(headers, window) {
			return Anthropic429Quota, "window:" + window + ":exhausted"
		}
	}
	for _, path := range []string{"error.details.error_code", "error.error_code", "error.code", "error.type", "error_code"} {
		code := strings.ToLower(gjson.GetBytes(body, path).String())
		if code == "credits_required" || code == "usage_limit_reached" || code == "insufficient_quota" {
			return Anthropic429Quota, "error_code:" + code
		}
	}
	message := strings.ToLower(extractUpstreamErrorMessage(body))
	for _, signal := range []string{"usage credits", "credit balance", "extra usage", "usage limit", "weekly limit", "weekly usage", "quota", "5-hour limit", "5 hour limit", "five hour limit", "7-day limit", "spending limit"} {
		if strings.Contains(message, signal) {
			return Anthropic429Quota, "message:" + signal
		}
	}
	for _, signal := range []string{"requests per minute", "tokens per minute", "requests per second", "too many concurrent requests", "concurrent request limit", "concurrency limit", "acceleration limit"} {
		if strings.Contains(message, signal) {
			return Anthropic429Transient, "message:" + signal
		}
	}
	return Anthropic429Unknown, "insufficient_evidence"
}

// Only classified upstream errors enter this policy. An unclassified/local 429
// has an empty class, which is distinct from the explicit unknown classification.
func (e *UpstreamFailoverError) IsBoundedAnthropic429() bool {
	return e != nil && e.StatusCode == http.StatusTooManyRequests &&
		(e.Anthropic429Class == Anthropic429Transient || e.Anthropic429Class == Anthropic429Unknown)
}

func newGatewayFailoverError(account *Account, status int, headers http.Header, body []byte) *UpstreamFailoverError {
	e := &UpstreamFailoverError{StatusCode: status, ResponseBody: body, ResponseHeaders: headers.Clone(),
		RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(status)}
	if status == http.StatusTooManyRequests && account.IsAnthropicOAuthOrSetupToken() {
		e.Anthropic429Class, e.Anthropic429Evidence = classifyAnthropic429WithEvidence(headers, body)
		if e.Anthropic429Class != Anthropic429Quota {
			e.RetryableOnSameAccount = false
		}
		slog.Info("anthropic_429_classified", "account_id", account.ID, "upstream_status", status, "classification", e.Anthropic429Class, "evidence", e.Anthropic429Evidence)
	}
	return e
}
