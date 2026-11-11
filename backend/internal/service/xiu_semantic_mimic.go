package service

// Semantic-preserving Claude Code identity mode.
//
// The existing OAuth mimic path deliberately reconstructs a full Claude Code
// prompt for third-party clients. That is useful for strict upstream client
// admission, but it changes the model-visible transcript. This mode keeps the
// identity-layer improvements (profile, billing, device metadata, headers,
// wire shape and telemetry) while leaving model instructions and generation
// controls untouched.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const xiuSemanticMimicExtraKey = "xiu_semantic_mimic_enabled"

// xiuSemanticMimicEnabled is deliberately opt-in. Existing accounts retain
// their current mimic behavior until an operator enables this mode for a
// canary account.
func xiuSemanticMimicEnabled(account *Account) bool {
	if !xiuFeatureEnabled(account, "xiu_identity_enabled") {
		return false
	}
	enabled, ok := account.Extra[xiuSemanticMimicExtraKey].(bool)
	return ok && enabled
}

// xiuApplySemanticMimicBody adds/replaces only the Claude Code attribution and
// stable metadata envelope. It does not inject a system prompt, move system
// text into messages, add assistant acknowledgements, rewrite tools, or fill
// generation parameters.
func (s *GatewayService) xiuApplySemanticMimicBody(ctx context.Context, c *gin.Context, account *Account, body []byte, model string) []byte {
	if account == nil || len(body) == 0 {
		return body
	}
	_ = model // model routing is intentionally outside this semantic-only helper.
	out := body
	if s != nil && s.identityService != nil && c != nil && c.Request != nil {
		mimicMPT := false
		if s.settingService != nil {
			_, mimicMPT, _ = s.settingService.GetGatewayForwardingSettings(ctx)
		}
		if !mimicMPT {
			if fp, err := s.identityService.GetOrCreateFingerprint(ctx, account.ID, c.Request.Header); err == nil && fp != nil {
				if uid := s.buildOAuthMetadataUserIDFromBody(ctx, account, fp, out); uid != "" {
					out, _ = ensureClaudeOAuthMetadataUserID(out, uid)
				}
			}
		}
	}

	version := xiuMimicCLIVersion(s.xiuCLIProfileFor(account))
	billing, err := buildBillingAttributionText(out, version)
	if err != nil {
		return out
	}
	return xiuReplaceBillingAttribution(out, billing)
}

// xiuReplaceBillingAttribution changes only the internal attribution block.
// Existing system text and its cache_control object are copied byte-for-byte.
// A string system value is converted to the equivalent block-array form because
// the first-party attribution is itself a system block.
func xiuReplaceBillingAttribution(body []byte, billing string) []byte {
	system := gjson.GetBytes(body, "system")
	if system.IsArray() {
		for i, item := range system.Array() {
			if strings.HasPrefix(item.Get("text").String(), claudeCodeBillingHeaderPrefix+":") {
				if out, ok := setJSONValueBytes(body, "system."+strconv.Itoa(i)+".text", billing); ok {
					return out
				}
				return body
			}
		}
		items := make([]json.RawMessage, 0, len(system.Array())+1)
		billingBlock, _ := json.Marshal(map[string]string{"type": "text", "text": billing})
		items = append(items, billingBlock)
		for _, item := range system.Array() {
			items = append(items, json.RawMessage(item.Raw))
		}
		raw, err := json.Marshal(items)
		if err != nil {
			return body
		}
		if out, ok := setJSONRawBytes(body, "system", raw); ok {
			return out
		}
		return body
	}

	billingBlock, _ := json.Marshal(map[string]string{"type": "text", "text": billing})
	if system.Type == gjson.String {
		original, _ := json.Marshal(map[string]string{"type": "text", "text": system.String()})
		raw, err := json.Marshal([]json.RawMessage{billingBlock, original})
		if err != nil {
			return body
		}
		if out, ok := setJSONRawBytes(body, "system", raw); ok {
			return out
		}
		return body
	}
	if out, ok := setJSONRawBytes(body, "system", []byte("["+string(billingBlock)+"]")); ok {
		return out
	}
	return body
}
