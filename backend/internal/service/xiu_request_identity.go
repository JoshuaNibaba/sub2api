package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type xiuIdentitySnapshot struct {
	Agent                xiuAgentContext
	Simulation           xiuSimulationFacts
	MessageCount         int
	ExpectedDeviceID     string
	DeviceID             string
	SessionID            string
	MappedMetadataUserID string
	Identity             XiuIdentityProfile
	CLI                  XiuCLIProfile
	Lifecycle            string
	EpochMs              int64
}
type xiuIdentityContextKey struct{}

func xiuSnapshot(req *http.Request) (xiuIdentitySnapshot, bool) {
	if req == nil {
		return xiuIdentitySnapshot{}, false
	}
	v, ok := req.Context().Value(xiuIdentityContextKey{}).(xiuIdentitySnapshot)
	return v, ok
}

// Identity alignment applies equally to native and mimic OAuth requests. It does
// not add environment instructions, change tools, or restore any transcript.
func (s *GatewayService) xiuAlignNativeRequest(c *gin.Context, req *http.Request, account *Account, body []byte, modelID string) {
	if req == nil || !xiuFeatureEnabled(account, "xiu_identity_enabled") {
		return
	}
	cli := s.xiuCLIProfileFor(account)
	xiuSetHeaderWire(req.Header, "user-agent", xiuInferenceUserAgent(cli))
	xiuSetHeaderWire(req.Header, "x-stainless-lang", "js")
	xiuSetHeaderWire(req.Header, "x-stainless-runtime", "node")
	promptID := xiuExplicitPromptID(c, body)
	xiuWriteIdentityHeaders(req.Header, account.XiuIdentityProfile(), cli, xiuRequestClassFor(c, body, modelID), xiuBodySessionID(body), promptID)
	if getHeaderRaw(req.Header, "x-client-request-id") == "" {
		xiuSetHeaderWire(req.Header, "x-client-request-id", generateRandomUUID())
	}
}
func xiuBillingField(body []byte, name string) string {
	value := ""
	parse := func(text string) bool {
		fields, ok := strings.CutPrefix(text, claudeCodeBillingHeaderPrefix+":")
		if !ok {
			return true
		}
		for _, field := range strings.Split(fields, ";") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(field), name+"="); ok {
				value = v
				break
			}
		}
		return false
	}
	system := gjson.GetBytes(body, "system")
	if system.Type == gjson.String {
		parse(system.String())
	} else {
		system.ForEach(func(_, block gjson.Result) bool { return parse(block.Get("text").String()) })
	}
	return value
}

func (s *GatewayService) xiuRewriteIdentityBody(c *gin.Context, account *Account, body []byte, fp *Fingerprint) ([]byte, error) {
	cli := s.xiuCLIProfileFor(account)
	var headers http.Header
	if c != nil && c.Request != nil {
		headers = c.Request.Header
	}
	sid := xiuRequestSessionID(body, headers)
	accountUUID := account.GetExtraString("account_uuid")
	if sid == "" || len(sid) > 256 || accountUUID == "" {
		return body, nil
	}
	if metadata := gjson.GetBytes(body, "metadata"); metadata.Exists() && metadata.Type != gjson.Null && !metadata.IsObject() {
		return body, nil
	}
	mapped := xiuMapSessionID(c, fp.ClientID, sid)
	uid := FormatMetadataUserID(fp.ClientID, accountUUID, mapped, xiuMimicCLIVersion(cli))
	if IsNewMetadataFormatVersion(xiuMimicCLIVersion(cli)) {
		var err error
		uid, err = xiuMapMetadataExtensions(c, account, fp.ClientID, gjson.GetBytes(body, "metadata.user_id").String(), uid)
		if err != nil {
			return nil, err
		}
	}
	return sjson.SetBytes(body, "metadata.user_id", uid)
}

func (s *GatewayService) xiuSnapshotRequest(ctx context.Context, account *Account, req *http.Request, body []byte, fingerprints ...*Fingerprint) {
	snap := xiuIdentitySnapshot{Simulation: xiuSimulationRequestFacts(body), MessageCount: int(gjson.GetBytes(body, "messages.#").Int()), Identity: account.XiuIdentityProfile(), CLI: s.xiuCLIProfileFor(account), SessionID: xiuBodySessionID(body), MappedMetadataUserID: gjson.GetBytes(body, "metadata.user_id").String()}
	snap.Agent = xiuAgentFromRequest(req, body, xiuResolveRequestClass(getHeaderRaw(req.Header, "x-claude-code-request-class"), body, gjson.GetBytes(body, "model").String()))
	snap.Simulation.ProxyInUse, snap.Simulation.ProxyLoopback = xiuSimulationProxyFacts(account)
	if len(fingerprints) > 0 && fingerprints[0] != nil {
		snap.ExpectedDeviceID = fingerprints[0].ClientID
	}
	if uid := ParseMetadataUserID(gjson.GetBytes(body, "metadata.user_id").String()); uid != nil {
		snap.DeviceID = uid.DeviceID
	}
	if sid := getHeaderRaw(req.Header, "x-claude-code-session-id"); sid != "" {
		snap.SessionID = sid
	}
	// In opt-out mode report only the actual forwarded version/runtime/platform.
	version := ExtractCLIVersion(getHeaderRaw(req.Header, "user-agent"))
	if version != snap.CLI.Version {
		snap.CLI.Version = version
		snap.CLI.BuildTime = ""
	}
	if v := getHeaderRaw(req.Header, "x-stainless-runtime-version"); v != "" {
		snap.CLI.StainlessRuntimeVersion = v
	}
	if v := getHeaderRaw(req.Header, "x-stainless-package-version"); v != "" {
		snap.CLI.StainlessPackageVersion = v
	}
	switch strings.ToLower(getHeaderRaw(req.Header, "x-stainless-os")) {
	case "macos", "darwin":
		snap.Identity.Platform = "darwin"
	case "windows":
		snap.Identity.Platform = "win32"
	case "linux":
		snap.Identity.Platform = "linux"
	}
	if arch := getHeaderRaw(req.Header, "x-stainless-arch"); arch != "" {
		snap.Identity.Arch = arch
	}
	// Do not attach a process lifecycle to a request whose device/version is unknown.
	if snap.DeviceID != "" && version != "" && !account.IsCustomBaseURLEnabled() {
		sum := sha256.Sum256([]byte(snap.DeviceID + "|" + version + "|" + snap.Identity.Platform + "|" + snap.Identity.Arch))
		snap.Lifecycle = hex.EncodeToString(sum[:16])
		if rdb := s.xiuRedis(); rdb != nil {
			observationCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			key := "xiu:runtime:" + xiuTelActiveMember(account.ID, snap.Lifecycle)
			// Shared simulated lifetime, beginning at first observation. No hourly reset.
			// The key contains no credentials and intentionally survives idle periods.
			_ = rdb.SetNX(observationCtx, key, time.Now().UnixMilli(), 0).Err()
			snap.EpochMs, _ = rdb.Get(observationCtx, key).Int64()
		}
	}
	*req = *req.WithContext(context.WithValue(req.Context(), xiuIdentityContextKey{}, snap))
}
func (snap xiuIdentitySnapshot) uptime(nowMs int64) float64 {
	if snap.EpochMs <= 0 || nowMs < snap.EpochMs {
		return 0
	}
	return float64(nowMs-snap.EpochMs) / 1000
}

func (s *GatewayService) xiuRewriteRequestUserID(ctx context.Context, c *gin.Context, body []byte, account *Account, accountUUID string, fp *Fingerprint) ([]byte, error) {
	if xiuFeatureEnabled(account, "xiu_identity_enabled") {
		return s.xiuRewriteIdentityBody(c, account, body, fp)
	}
	return s.identityService.RewriteUserIDWithMasking(ctx, body, account, accountUUID, fp.ClientID, fp.UserAgent)
}
