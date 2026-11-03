package service

import (
	"encoding/json"

	"github.com/gin-gonic/gin"
)

// Parent references must use exactly the same mapping as a standalone parent
// request, including its authenticated API key/user scope.
func xiuMapSessionID(c *gin.Context, deviceID, sessionID string) string {
	scope := xiuSelectedStateHash(c, sessionID)
	if scope == "" {
		scope = sessionID
	}
	return generateUUIDFromSeed("xiu-session-v2|" + deviceID + "|" + scope)
}

// Keep reviewed extensions when changing upstream identities. Unknown fields
// are opt-in via an account's xiu_metadata_extension_allowlist; ti/tk and core
// identity fields can never be copied from the downstream account. RawMessage
// preserves extension values without coercing large JSON integers to float64.
func xiuMapMetadataExtensions(c *gin.Context, account *Account, deviceID, original, mapped string) (string, error) {
	var incoming map[string]json.RawMessage
	if err := json.Unmarshal([]byte(original), &incoming); err != nil || len(incoming) == 0 {
		return mapped, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(mapped), &fields); err != nil {
		return "", err
	}
	var parent string
	if err := json.Unmarshal(incoming["parent_session_id"], &parent); err == nil && parent != "" && len(parent) <= 256 {
		value, err := json.Marshal(xiuMapSessionID(c, deviceID, parent))
		if err != nil {
			return "", err
		}
		fields["parent_session_id"] = value
	}
	var allowlist []string
	switch value := account.Extra["xiu_metadata_extension_allowlist"].(type) {
	case []string:
		allowlist = value
	case []any:
		for _, entry := range value {
			if name, ok := entry.(string); ok {
				allowlist = append(allowlist, name)
			}
		}
	}
	for _, name := range allowlist {
		switch name {
		case "", "device_id", "account_uuid", "session_id", "parent_session_id", "ti", "tk":
			continue
		}
		if value, ok := incoming[name]; ok {
			fields[name] = value
		}
	}
	if len(fields) == 3 {
		return mapped, nil
	}
	value, err := json.Marshal(fields)
	return string(value), err
}
