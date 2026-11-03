package service

// Read-only structured auth classification. No response body or credentials are logged.
import (
	"context"
	"log/slog"
	"strings"

	"github.com/tidwall/gjson"
)

// 健康态细分枚举。空串表示「无法确信地归类为鉴权失效」。
const (
	xiuHealthVerificationRequired = "identity_verification_required"
	xiuHealthOrgNotAllowed        = "oauth_org_not_allowed"
	xiuHealthAccountOnHold        = "account_on_hold"
	xiuHealthRevoked              = "revoked"
	xiuHealthTokenError           = "token_error"
)

// xiuClassifyAuthFailure 把上游鉴权失败响应（statusCode + body）归类为细分原因。纯函数。
//
// 只识别 401 / 403；其余状态码返回 ""（它们各有专门处置：429 限流、529 过载、403 内容过滤等）。
func xiuClassifyAuthFailure(statusCode int, body []byte) string {
	if statusCode != 401 && statusCode != 403 {
		return ""
	}

	errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.type").String()))
	errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "error.details.error_code").String()))
	msg := strings.ToLower(gjson.GetBytes(body, "error.message").String())

	// 二次验证：CC 只在 403 上解析此形态，这里跟随。
	if statusCode == 403 && errType == "permission_error" && errCode == "verification_required" {
		return xiuHealthVerificationRequired
	}
	if errType == "oauth_org_not_allowed" || strings.Contains(msg, "organization has been disabled") {
		return xiuHealthOrgNotAllowed
	}
	if errType == "account_on_hold" || strings.Contains(msg, "account is on hold") || strings.Contains(msg, "account on hold") {
		return xiuHealthAccountOnHold
	}
	if strings.Contains(errType, "revoked") || strings.Contains(msg, "revoked") {
		return xiuHealthRevoked
	}

	// 兜底：401 是明确的鉴权失败（token 过期 / 无效），归 token_error。
	// 泛化 403 落不到上面任一具体形态，不猜，返回 ""。
	if statusCode == 401 {
		return xiuHealthTokenError
	}
	return ""
}

// xiuRecordAccountHealth：在账号错误处置汇聚点旁，只分类 + 记日志，不改任何状态。
// 仅对 Anthropic OAuth 号生效（API Key 号没有「号失效」语义，细分无意义）。nil 安全。
//
// who = 账号；what = 细分原因 / 状态码；result 走日志字段，便于后续按 reason 聚合看封号画像。
func (s *RateLimitService) xiuRecordAccountHealth(_ context.Context, account *Account, statusCode int, body []byte) {
	if s == nil || account == nil || !xiuFeatureEnabled(account, "xiu_health_enabled") {
		return
	}
	reason := xiuClassifyAuthFailure(statusCode, body)
	if reason == "" {
		return
	}
	slog.Warn("xiu.account_health",
		"account_id", account.ID,
		"reason", reason,
		"status_code", statusCode,
	)
}
