package service

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// xiuByteFingerprint 是上游原版（按 Go 字节索引）的算法，留作对照基准：
// 上游函数体已委托给 xiu 版，不能再拿它当对照。
func xiuByteFingerprint(body []byte, version string) string {
	text := extractFirstUserText(body)
	chars := make([]byte, 0, 3)
	for _, i := range xiuFingerprintIndices {
		if i < len(text) {
			chars = append(chars, text[i])
		} else {
			chars = append(chars, '0')
		}
	}
	sum := sha256.Sum256([]byte(fingerprintSalt + string(chars) + version))
	return hex.EncodeToString(sum[:])[:3]
}

// 纯 ASCII 首句：UTF-16 版与上游字节版必须逐字节一致（否则现网全体指纹漂移）。
func TestXiuBillingFingerprintASCIIMatchesUpstream(t *testing.T) {
	const ver = "2.1.301"
	for _, text := range []string{
		"hello world this is a plain ascii message for fingerprint",
		"short",
		"",
		"0123456789012345678901234567890",
	} {
		body := []byte(`{"messages":[{"role":"user","content":` + xiuJSONString(text) + `}]}`)
		got := xiuComputeClaudeCodeFingerprint(body, ver)
		want := xiuByteFingerprint(body, ver)
		if got != want {
			t.Errorf("ASCII 应与上游一致：text=%q got=%s want=%s", text, got, want)
		}
	}
}

// 含中文/emoji 首句：UTF-16 版应与字节版不同（证明修正生效），且确定、长度为 3。
func TestXiuBillingFingerprintNonASCII(t *testing.T) {
	const ver = "2.1.301"
	// 前 21 个字符含中文，字节索引与码元索引必然错位。
	body := []byte(`{"messages":[{"role":"user","content":"哥我们需要对这个服务做一次全面的改造工作"}]}`)
	got := xiuComputeClaudeCodeFingerprint(body, ver)
	if len(got) != 3 {
		t.Fatalf("指纹长度应为 3，got %q", got)
	}
	if got == xiuByteFingerprint(body, ver) {
		t.Error("中文首句下 UTF-16 版应与字节版不同（修正未生效）")
	}
	// 上游入口必须委托到 xiu 版：syncBillingHeaderVersion 等调用点走的都是它。
	if got != computeClaudeCodeFingerprint(body, ver) {
		t.Error("computeClaudeCodeFingerprint 未委托到 UTF-16 版")
	}
	// 确定性
	if got != xiuComputeClaudeCodeFingerprint(body, ver) {
		t.Error("应确定")
	}
}

// emoji（astral）首句不应 panic，产出合法 3 位指纹。
func TestXiuBillingFingerprintEmoji(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"ab😀cd😀ef😀gh😀ij😀kl😀mn😀op"}]}`)
	got := xiuComputeClaudeCodeFingerprint(body, "2.1.301")
	if len(got) != 3 {
		t.Fatalf("emoji 首句指纹长度应为 3，got %q", got)
	}
}

// 下标上界必须覆盖全部取样位置，否则首句被提前截断、指纹静默算错。
func TestXiuFingerprintMaxIndexCoversAll(t *testing.T) {
	for _, i := range xiuFingerprintIndices {
		if i > xiuFingerprintMaxIndex {
			t.Fatalf("下标 %d 超过上界 %d", i, xiuFingerprintMaxIndex)
		}
	}
}
