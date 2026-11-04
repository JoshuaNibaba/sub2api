package service

// 为什么：billing 指纹 computeClaudeCodeFingerprint 取首条 user 文本的第 4/7/20 个「字符」。
// 真 CC 是 JS，字符串按 UTF-16 码元索引（e[i]）；我方按 Go 字节索引。纯 ASCII 两者等价，
// 但首句在第 20 码元前含中文/emoji 时就偏，cc_version 后缀与真 CC 不一致（源码确认 #12）。
//
// 本函数按 UTF-16 码元取字符，复刻 JS 语义：
//   - e[i] 越界 → "0"（对应 JS `e[i] || "0"`）
//   - 取到的 BMP 码元 → 该字符本身
//   - 取到孤立代理项（emoji 的半个）→ U+FFFD（Node 把 JS 字符串按 utf8 编码入 sha256 时，孤立代理项落 U+FFFD）
// 盐/索引/sha256[:3] 全部沿用上游常量，保证纯 ASCII 情形与现状逐字节一致。
//
// 挂载点：gateway_billing_block.go computeClaudeCodeFingerprint 函数体整体委托给本函数，
// 所有调用点（billing block / syncBillingHeaderVersion / oauth body）一处生效。
// 无开关：这是纯粹的正确性修正，ASCII 不变。

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf16"
)

var xiuFingerprintIndices = [...]int{4, 7, 20}

// xiuFingerprintMaxIndex 是上面最大的下标。显式写出来，别靠「数组升序」这个没人声明的约定 ——
// 加一个乱序下标就会静默截断首句、指纹全错。
const xiuFingerprintMaxIndex = 20

func xiuComputeClaudeCodeFingerprint(body []byte, version string) string {
	units := xiuUTF16Prefix(extractFirstUserText(body), xiuFingerprintMaxIndex+1)

	chars := make([]uint16, 0, len(xiuFingerprintIndices))
	for _, i := range xiuFingerprintIndices {
		if i >= len(units) {
			chars = append(chars, '0')
		} else {
			chars = append(chars, units[i])
		}
	}
	// Join sampled code units before UTF-8 encoding, as JavaScript does.
	// Separated surrogate halves may form a valid pair after sampling.

	sum := sha256.Sum256([]byte(fingerprintSalt + string(utf16.Decode(chars)) + version))
	return hex.EncodeToString(sum[:])[:3]
}

// xiuUTF16Prefix 只编码前 n 个 UTF-16 码元：首句可能很长，整段转 []rune/[]uint16 是白分配。
func xiuUTF16Prefix(s string, n int) []uint16 {
	units := make([]uint16, 0, n)
	for _, r := range s {
		units = utf16.AppendRune(units, r)
		if len(units) >= n {
			break
		}
	}
	return units
}
