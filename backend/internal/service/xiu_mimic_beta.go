package service

// Profile beta sets retain supported client capabilities and existing drop policy.

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
)

const (
	// 公共核心（所有 class）
	xiuBetaThinkingTokenCount = "thinking-token-count-2026-05-13"

	// main / title 公共的若干功能 beta
	xiuBetaPerTurnControl       = "per-turn-control-2026-07-01"
	xiuBetaAdvisorTool          = "advisor-tool-2026-03-01"
	xiuBetaAdvancedToolUse      = "advanced-tool-use-2025-11-20"
	xiuBetaMidConvSystemClearAt = "mid-conversation-system-clear-at-2026-08-21"
	xiuBetaDangerousToolUse     = "dangerous-tool-use-2026-09-03"
	xiuBetaAfkMode              = "afk-mode-2026-01-31"
	xiuBetaCacheDiagnosis       = "cache-diagnosis-2026-04-07"
	xiuBetaMessageThreads       = "message-threads-2026-08-12"
	// 2.1.301 抓包里的日期。上游常量 claude.BetaStructuredOutputs 是更早版本的 11-13，
	// 两者并存会让客户端送来的真 token 被当成未知 beta 丢掉 —— 所以放行表也走 profile 的值。
	xiuBetaStructuredOutputs = "structured-outputs-2025-12-15"
)

// xiuMimicBetaBaseOrDefault 是 messages mimic 路径的 beta 基集。
// 关闭 xiu_beta_enabled 时返回原有基集；启用时按账号 profile 和请求类别选择。
func (s *GatewayService) xiuMimicBetaBaseOrDefault(c *gin.Context, account *Account, modelID string, body []byte, def []string) []string {
	base := s.xiuMimicBetaSetFor(account, xiuRequestClassFor(c, body, modelID), def)
	if account == nil || !xiuFeatureEnabled(account, "xiu_beta_enabled") {
		return base
	}
	return xiuSelectedCapabilityBetas(base, body)
}

// xiuMimicBetaSetFor 是「本请求 mimic 路径会发哪些 beta」的唯一真相源。
// messages 与 count_tokens 使用同一账号 profile 来源。
func (s *GatewayService) xiuMimicBetaSetFor(account *Account, class xiuRequestClass, def []string) []string {
	if account == nil || !xiuFeatureEnabled(account, "xiu_beta_enabled") {
		return def
	}
	return s.xiuMimicBetaBase(account, class)
}

// xiuMimicBetaBaseForCountTokens 是 count_tokens mimic 路径的 beta 基集（不含 token-counting，由调用方补）。
// off 返回上游默认；否则用 main 基集（count_tokens 真 CC 走主模型），去掉伪造项。
func (s *GatewayService) xiuMimicBetaBaseForCountTokens(account *Account, def []string) []string {
	return s.xiuMimicBetaSetFor(account, xiuClassMain, def)
}

// xiuMimicBetaBase 按 class 从 CLI profile 拼基集。
// 刻意不再提供「剥掉 risky beta」的档位：beta 与 body 字段一一绑定（xiuCoupledBetas），
// 单独剥 beta 会让字段落单，那是真 CC 从不产生的组合。
func (s *GatewayService) xiuMimicBetaBase(account *Account, class xiuRequestClass) []string {
	return s.xiuCLIProfileFor(account).betaForClass(class)
}

// xiuPassthroughBetaTokens 是 mimic 路径上「客户端显式要了就保留」的 token 表 —— 这是**偏好层**：
// 客户端明确要了某个能力就保住功能，代价是最终 beta 里出现真 CC 不发的 token（只在它要时出现）。
// 地板层是 xiuStripStructuredOutputsUnlessBeta：token 最终没活下来就剥掉对应 body 字段，永不 400。
//
// structured-outputs 的两个日期都放行，不是二选一：profile 的值是我方自己发的那个，
// 上游常量那个旧日期是客户端会送来的 —— 只认一个，另一个就被当未知 beta 丢掉。
// 形状照 fallback_credit_token 的新旧日期并存。
func (s *GatewayService) xiuPassthroughBetaTokens(account *Account) []string {
	tokens := make([]string, 0, 4)
	tokens = append(tokens, claude.BetaMidConversationToolChanges, claude.BetaInlineTools, claude.BetaStructuredOutputs)
	if so := s.xiuCLIProfileFor(account).StructuredOutputsBeta; so != "" {
		tokens = append(tokens, so) // 与上游常量同值时重复无妨：mergeAnthropicBeta 自带去重
	}
	return tokens
}
