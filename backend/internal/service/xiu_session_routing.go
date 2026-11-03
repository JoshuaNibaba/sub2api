package service

import "github.com/tidwall/gjson"

// Explicit CC sessions are stable across turns and isolated by authenticated
// API key/user. Auxiliary traffic never overwrites the main routing binding.
// Content heuristics remain only a fallback for a missing class header; no
// content-derived opener is used as a shared conversation identifier.
func xiuExplicitRoutingKey(parsed *ParsedRequest) string {
	if parsed == nil || parsed.protocol != PlatformAnthropic {
		return ""
	}
	session := xiuRoutingSession(parsed)
	sc := parsed.SessionContext
	if session == "" && sc != nil {
		session = sc.SessionID
	}
	if session == "" {
		return ""
	}
	explicitClass := ""
	if sc != nil {
		explicitClass = sc.RequestClass
	}
	class := xiuResolveRequestClass(explicitClass, parsed.Body.Bytes(), parsed.Model)
	agentID := ""
	if sc != nil {
		agentID = sc.AgentID
	}
	return xiuScopedRoutingKey(sc, session, class, agentID)
}

// Only exact tool IDs from the last assistant can identify a parent response.
// A text-only edit/branch has no trustworthy proxy-visible response identity.
func xiuParentToolIDs(body []byte) []string {
	msgs := gjson.GetBytes(body, "messages").Array()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Get("role").String() == "assistant" {
			ids := []string{}
			msgs[i].Get("content").ForEach(func(_, b gjson.Result) bool {
				if b.Get("type").String() == "tool_use" && b.Get("id").String() != "" {
					ids = append(ids, b.Get("id").String())
				}
				return len(ids) < 128
			})
			return ids
		}
	}
	return nil
}
