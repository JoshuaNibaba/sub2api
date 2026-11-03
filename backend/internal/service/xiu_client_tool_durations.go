package service

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const xiuClientToolDurationsHeader = "x-claude-code-prev-tool-durations"

type xiuClientToolDuration struct {
	Name string
	Ms   int64
}

// CC's encoder emits at most 32 name=integer pairs and 4096 ASCII characters.
// Names use percent escaping, not form encoding: '+' is a literal plus sign.
func xiuParseClientToolDurations(value string) ([]xiuClientToolDuration, bool) {
	if value == "" || len(value) > 4096 {
		return nil, false
	}
	for _, ch := range value {
		if ch <= ' ' || ch >= 127 {
			return nil, false
		}
	}
	parts := strings.Split(value, ";")
	if len(parts) > 32 {
		return nil, false
	}
	entries := make([]xiuClientToolDuration, 0, len(parts))
	for _, part := range parts {
		encoded, number, ok := strings.Cut(part, "=")
		if !ok || encoded == "" || number == "" {
			return nil, false
		}
		for _, ch := range number {
			if ch < '0' || ch > '9' {
				return nil, false
			}
		}
		ms, err := strconv.ParseInt(number, 10, 64)
		if err != nil {
			return nil, false
		}
		name, err := url.PathUnescape(encoded)
		if err != nil || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
			return nil, false
		}
		entries = append(entries, xiuClientToolDuration{Name: name, Ms: ms})
	}
	return entries, true
}

// The header has no tool-use IDs. Associate only names occurring exactly once in
// both the complete observed parent and the header. Never assign two same-name
// measurements by arrival order, including when CC truncated its header.
func xiuApplyClientToolDurations(batch *xiuToolUseBatch, anchor xiuConvAnchor, entries []xiuClientToolDuration) {
	parentCounts, headerCounts := map[string]int{}, map[string]int{}
	durations := map[string]int64{}
	for _, name := range anchor.ToolNames {
		parentCounts[name]++
	}
	for _, entry := range entries {
		headerCounts[entry.Name]++
		durations[entry.Name] = entry.Ms
	}
	for i := range batch.Facts {
		fact := &batch.Facts[i]
		if (fact.Outcome == xiuToolSucceeded || fact.Outcome == xiuToolShellError) &&
			parentCounts[fact.ToolName] == 1 && headerCounts[fact.ToolName] == 1 {
			ms := durations[fact.ToolName]
			fact.ClientDurationMs = &ms
		}
	}
}
