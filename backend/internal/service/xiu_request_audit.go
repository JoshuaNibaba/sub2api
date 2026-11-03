package service

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Only enum-like issue codes and internal account IDs reach logs. No prompts,
// tool arguments, metadata strings, authorization, proxy URLs or raw IDs.
func xiuRequestAuditIssues(req *http.Request, body []byte, snap xiuIdentitySnapshot) []string {
	issues := []string{}
	if uid := ParseMetadataUserID(gjson.GetBytes(body, "metadata.user_id").String()); uid != nil {
		if uid.DeviceID != snap.DeviceID {
			issues = append(issues, "device_mismatch")
		}
		if sid := getHeaderRaw(req.Header, "x-claude-code-session-id"); sid != "" && uid.SessionID != sid {
			issues = append(issues, "session_mismatch")
		}
	} else if req.URL == nil || !isMessagesCountTokensPath(req.URL.Path) {
		// count_tokens rejects metadata; its mapped identity stays in headers
		// and the request-local snapshot instead of the outgoing JSON.
		issues = append(issues, "missing_metadata_identity")
	}
	if getHeaderRaw(req.Header, "x-client-request-id") == "" {
		issues = append(issues, "missing_client_request_id")
	}
	if version := ExtractCLIVersion(getHeaderRaw(req.Header, "user-agent")); version == "" || version != snap.CLI.Version {
		issues = append(issues, "version_mismatch")
	}
	if version := xiuClientCCVersionFromBody(body); version != "" && ExtractCLIVersion("claude-cli/"+version) != snap.CLI.Version {
		issues = append(issues, "billing_version_mismatch")
	}
	if getHeaderRaw(req.Header, "x-stainless-os") != snap.Identity.StainlessOS() {
		issues = append(issues, "os_mismatch")
	}
	if getHeaderRaw(req.Header, "x-stainless-arch") != snap.Identity.Arch {
		issues = append(issues, "arch_mismatch")
	}
	if getHeaderRaw(req.Header, "x-stainless-runtime-version") != snap.CLI.StainlessRuntimeVersion {
		issues = append(issues, "runtime_mismatch")
	}
	if getHeaderRaw(req.Header, "x-stainless-package-version") != snap.CLI.StainlessPackageVersion {
		issues = append(issues, "sdk_mismatch")
	}
	if p := xiuBillingField(body, "cc_prompt_id"); p != "" && p != getHeaderRaw(req.Header, "x-claude-code-prompt-id") {
		issues = append(issues, "prompt_id_mismatch")
	}
	beta := getHeaderRaw(req.Header, "anthropic-beta")
	for _, test := range []struct{ field, token string }{
		{"output_config.format", claude.BetaStructuredOutputs},
		{"context_management", claude.BetaContextManagement},
		{"safeguards", xiuBetaDangerousToolUse},
	} {
		if gjson.GetBytes(body, test.field).Exists() && !containsBetaToken(beta, test.token) {
			issues = append(issues, "capability_beta_missing")
		}
	}
	seen := map[string]bool{}
	for key, values := range req.Header {
		lower := strings.ToLower(key)
		if seen[lower] {
			issues = append(issues, "duplicate_header_casing")
			break
		}
		seen[lower] = true
		if len(values) > 1 {
			issues = append(issues, "repeated_header")
			break
		}
	}
	return issues
}
func (s *GatewayService) xiuAuditRequest(c *gin.Context, account *Account, req *http.Request, body []byte) {
	if !xiuFeatureEnabled(account, "xiu_audit_enabled") {
		return
	}
	snap, ok := xiuSnapshot(req)
	if !ok {
		return
	}
	xiuObserveRequestShape(account, req, body, snap.CLI)
	// Compare against the configured source when alignment is enabled, rather
	// than comparing an observation to itself.
	expected := snap
	if snap.ExpectedDeviceID != "" {
		expected.DeviceID = snap.ExpectedDeviceID
	}
	if xiuFeatureEnabled(account, "xiu_identity_enabled") {
		expected.Identity = account.XiuIdentityProfile()
		expected.CLI = s.xiuCLIProfileFor(account)
	}
	issues := xiuRequestAuditIssues(req, body, expected)
	if c != nil {
		c.Set("xiu_request_audit_issues", issues)
	}
	if len(issues) > 0 {
		slog.Warn("xiu.request_consistency", "account_id", account.ID, "issues", issues)
	}
}
