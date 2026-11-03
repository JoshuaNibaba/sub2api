package service

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
)

var xiuShapeLastSample atomic.Int64

// Hash field names and JSON types only. Neither prompt text, model settings,
// metadata values nor arbitrary client field names are written to logs.
func xiuRequestShapeFingerprint(body []byte) string {
	fields := []string{}
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		kind := value.Type.String()
		if value.IsArray() {
			kind = "array"
		} else if value.IsObject() {
			kind = "object"
		}
		fields = append(fields, key.String()+":"+kind)
		return true
	})
	sort.Strings(fields)
	sum := sha256.Sum256([]byte(strings.Join(fields, "\n")))
	return hex.EncodeToString(sum[:])
}

// One process-wide sample per minute bounds logging under heavy traffic.
// Interpret optional fields against the actual outgoing beta/profile, never a
// guessed requirement that every request must contain thread or safeguards.
func xiuObserveRequestShape(account *Account, req *http.Request, body []byte, cli XiuCLIProfile) {
	if !xiuFeatureEnabled(account, "xiu_audit_enabled") {
		return
	}
	now := time.Now().UnixNano()
	last := xiuShapeLastSample.Load()
	if now-last < int64(time.Minute) || !xiuShapeLastSample.CompareAndSwap(last, now) {
		return
	}
	slog.Info("xiu.request_shape", "account_id", account.ID, "version", cli.Version,
		"shape", xiuRequestShapeFingerprint(body),
		"messages", gjson.GetBytes(body, "messages.#").Int(),
		"tools", gjson.GetBytes(body, "tools.#").Int(),
		"safeguards_present", gjson.GetBytes(body, "safeguards").Exists(),
		"safeguards_beta", containsBetaToken(getHeaderRaw(req.Header, "anthropic-beta"), xiuBetaDangerousToolUse),
		"thread_present", gjson.GetBytes(body, "thread").Exists())
}
