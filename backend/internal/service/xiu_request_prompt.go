package service

import (
	"strings"

	"github.com/gin-gonic/gin"
)

// Existing billing IDs take precedence to retain the client's established turn
// association. Otherwise preserve an explicit header, even without billing
// augmentation. Only the main-turn preparation may derive a missing ID.
// Both Messages and count_tokens use this before writing identity headers.
func xiuExplicitPromptID(c *gin.Context, body []byte) string {
	if value := xiuBillingField(body, "cc_prompt_id"); value != "" {
		return value
	}
	if c == nil || c.Request == nil {
		return ""
	}
	value := getHeaderRaw(c.Request.Header, "x-claude-code-prompt-id")
	// A header value may be copied into the semicolon-delimited billing text.
	// Reject delimiters and whitespace rather than adding client-supplied fields.
	if len(value) > 256 || strings.ContainsAny(value, "; \t\r\n") {
		return ""
	}
	return value
}
