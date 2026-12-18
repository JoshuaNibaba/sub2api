package service

import "net/http"

// 原签名包装：**仅上游 unit 测试在用**（生产路径一律走 ForAccount 版）。保留旧名免得每次 rebase
// 都去改上游测试文件 —— 那会多出一个触点。无账号 = 不选 profile，走默认基集。
func (s *GatewayService) computeFinalAnthropicBeta(tokenType string, mimicClaudeCode bool, modelID string, clientHeaders http.Header, body []byte, effectiveDropSet map[string]struct{}) (string, bool) {
	return s.computeFinalAnthropicBetaForAccount(nil, nil, tokenType, mimicClaudeCode, modelID, clientHeaders, body, effectiveDropSet)
}

func (s *GatewayService) computeFinalCountTokensAnthropicBeta(tokenType string, mimicClaudeCode bool, modelID string, clientHeaders http.Header, body []byte, effectiveDropSet map[string]struct{}) (string, bool) {
	return s.computeFinalCountTokensAnthropicBetaForAccount(nil, tokenType, mimicClaudeCode, modelID, clientHeaders, body, effectiveDropSet)
}
