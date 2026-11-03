package service

// 为什么：mimic 路径下 applyClaudeCodeMimicHeaders 用 DefaultHeaders 把 x-stainless-* 全量强制写死
// （js/0.94.0/Linux/arm64/node/v24.3.0），把按号指纹全覆盖，只剩 ClientID——这是最大裸奔点：
// 72 个号共用一套头，按号聚合即可整批识别。且真 CC 2.1.301 的 Package-Version 是 0.128.0、
// Runtime-Version v26.3.0，旧值直接错。
//
// 挂载点：gateway_upstream_request.go buildUpstreamRequest 里 applyClaudeCodeMimicHeaders 之后一行。
// 放在它之后，天然覆盖 DefaultHeaders 的强制写入。只在 OAuth mimic + 开关命中该号时动手；
// 开关 off 时一行不改，等价现状（可回退）。
//
// 字段来源分两处（唯一真相源）：OS/Arch 来自按号机器身份 XiuIdentityProfile；
// SDK 版本 / dispatch-id 来自可迭代的 CLI profile（xiu_cli_profile.go）。
//
// 动作：
//   1. x-stainless-os / x-stainless-arch ← 按号机器身份
//   2. x-stainless-package-version / runtime-version ← CLI profile
//   3. X-Claude-Code-Session-Id ← body 的 metadata.user_id 的 session（由调用方取）
//   4. x-claude-code-request-class ← 按 class；非探针再发 anthropic-dispatch-id
//   5. 删 x-stainless-helper-method（真 CC 2.1.301 的 stream 请求没有）

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
)

// xiuApplyIdentityHeaders 见文件头。req 必须已经过 applyClaudeCodeMimicHeaders（调用方只在 mimic 分支调）。
func (s *GatewayService) xiuApplyIdentityHeaders(c *gin.Context, req *http.Request, account *Account, body []byte, modelID string) {
	if req == nil || !xiuMimicIdentityActive(account, true) {
		return
	}
	cli := s.xiuCLIProfileFor(account)
	// 只告警「有新版可升」：UA 已由 xiuMimicUserAgent 钉在 cli 基线版本，与这里的 stainless 版本同源配套，
	// 运行期版本漂移不再造成头内矛盾，所以照发。
	xiuCLIVersionDrift(cli, claude.EffectiveCLIVersion())
	promptID := xiuExplicitPromptID(c, body)
	xiuWriteIdentityHeaders(req.Header, account.XiuIdentityProfile(), cli,
		xiuRequestClassFor(c, body, modelID), xiuBodySessionID(body), promptID)
}

// xiuWriteIdentityHeaders 把身份改写到 header（纯逻辑，便于单测）。调用方负责门控与取值。
// promptID 为空时不生成 prompt 头；客户端显式头不依赖 billing 字段生成。
func xiuWriteIdentityHeaders(h http.Header, id XiuIdentityProfile, cli XiuCLIProfile, class xiuRequestClass, sessionID, promptID string) {
	// 键名大小写本身就是指纹：真 CC 发 X-Stainless-OS / X-Stainless-Arch（抓包 flow_0019），
	// 而 setHeaderRaw 按给定字符串逐字上线。所以一律过 resolveWireCasing，别手写小写键。
	xiuSetHeaderWire(h, "x-stainless-os", id.StainlessOS())
	xiuSetHeaderWire(h, "x-stainless-arch", id.Arch)
	xiuSetHeaderWire(h, "x-stainless-package-version", cli.StainlessPackageVersion)
	xiuSetHeaderWire(h, "x-stainless-runtime-version", cli.StainlessRuntimeVersion)
	if cli.XApp != "" {
		xiuSetHeaderWire(h, "x-app", cli.XApp)
	}

	if sessionID != "" {
		xiuSetHeaderWire(h, "x-claude-code-session-id", sessionID)
	}
	if promptID != "" {
		xiuSetHeaderWire(h, "x-claude-code-prompt-id", promptID)
	}

	xiuSetHeaderWire(h, "x-claude-code-request-class", xiuRequestClassWire(class))
	if class != xiuClassAuxProbe && cli.DispatchID != "" {
		xiuSetHeaderWire(h, "anthropic-dispatch-id", cli.DispatchID)
	}

	deleteHeaderAllForms(h, "x-stainless-helper-method")
}

// xiuSetHeaderWire 按真 CC 的线上大小写写入 header。
// 为什么必须经这一道：setHeaderRaw 把 key 逐字写到线上（这是上游刻意绕开 Go canonical 化的设计），
// 所以传 "x-stainless-os" 发出去就是小写，而真 CC 是 "X-Stainless-OS" —— 键名大小写也是指纹的一部分。
// headerWireCasing 已经按抓包维护了这张表（含「本就全小写」的 x-app / anthropic-* 等）。
func xiuSetHeaderWire(h http.Header, key, value string) {
	// 先清掉所有大小写形式：setHeaderRaw 只删规范形式与 wire 形式两种，别的变体会留下来，
	// 于是线上出现两个同名不同值的头（例如上游写了 X-Stainless-OS、指纹层又写了小写那个）。
	deleteHeaderAllForms(h, key)
	setHeaderRaw(h, resolveWireCasing(key), value)
}
