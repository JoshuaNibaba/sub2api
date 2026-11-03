package repository

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

// Cache transports by handshake contents, not the operator-defined profile name.
// Use a digest to keep keys bounded and avoid logging raw profile contents.
func xiuTLSProfileKey(p *tlsfingerprint.Profile) string {
	if p == nil {
		return ""
	}
	c := *p
	c.Name = ""
	raw, _ := json.Marshal(c)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func xiuTLSCacheKey(base string, p *tlsfingerprint.Profile) string {
	return base + ":p=" + xiuTLSProfileKey(p)
}
func xiuCloneTLSProfile(p *tlsfingerprint.Profile) *tlsfingerprint.Profile {
	if p == nil {
		return nil
	}
	raw, _ := json.Marshal(p)
	var c tlsfingerprint.Profile
	_ = json.Unmarshal(raw, &c)
	return &c
}
