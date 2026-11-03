package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// Only request state is added here. Source identifiers such as x-client-app and
// an original request ID whose account ownership is unknown stay outside this
// allowlist. Device, version, session and agent identity keep their existing path.
var xiuRequestStatusHeaders = []string{
	"anthropic-usage-limit",
	"x-cc-context-compacted", "x-claude-code-context-compacted",
	"x-cc-compaction-request", "x-claude-code-compaction",
	"x-cc-fallback-from-model", "x-cc-fallback-category", "x-cc-fallback-trigger",
	"x-anthropic-additional-protection",
	"x-claude-code-prev-tool-durations",
}

// A duplicated context header is ambiguous even when its values happen to agree.
func xiuSingleClientHeader(h http.Header, name string) string {
	var value string
	count := 0
	for key, values := range h {
		if strings.EqualFold(key, name) {
			count += len(values)
			if len(values) == 1 {
				value = values[0]
			}
		}
	}
	if count != 1 {
		return ""
	}
	return value
}

func xiuCopyRequestStatusHeaders(c *gin.Context, req *http.Request) {
	for _, name := range xiuRequestStatusHeaders {
		value := xiuSingleClientHeader(c.Request.Header, name)
		deleteHeaderAllForms(req.Header, name)
		valid := xiuContextValue(value) != ""
		switch name {
		case "anthropic-usage-limit":
			valid = value == "slow" || value == "extended"
		case "x-anthropic-additional-protection":
			valid = value == "true"
		case "x-claude-code-prev-tool-durations":
			_, valid = xiuParseClientToolDurations(value)
		}
		if valid {
			xiuSetHeaderWire(req.Header, name, value)
		}
	}
}
