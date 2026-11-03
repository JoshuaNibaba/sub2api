package service

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// cch 的 golden：期望值由已对真 CC 做过字节级验证（4/4，含 Mac）的参考实现
// fixtures/scripts/cch.py 生成。样本是合成的 —— 真样本含池号真实 device_id/account_uuid
// 且禁止脱敏（哈希是字节级的），不能入库；对真样本的校验走 `-tags cchoracle`。
//
// 覆盖面刻意包含：短 body（<32 字节走不到主循环）、三种尾部对齐（8/4/1 字节收尾分支）、
// 非 ASCII（preimage 按字节走，不能被 UTF-8 解码破坏）、无 max_tokens、两个旧版本区间。
func TestXiuComputeCCHGolden(t *testing.T) {
	dir := filepath.Join("testdata", "xiu_cch")
	raw, err := os.ReadFile(filepath.Join(dir, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var expected map[string]struct {
		CCH     string `json:"cch"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &expected); err != nil {
		t.Fatal(err)
	}
	if len(expected) < 8 {
		t.Fatalf("golden 样本太少（%d），覆盖不住各分支", len(expected))
	}
	for name, want := range expected {
		body, err := os.ReadFile(filepath.Join(dir, name+".body"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, ok := xiuComputeCCHForVersion(body, want.Version)
		if !ok {
			t.Errorf("%s: 版本 %s 查不到规则", name, want.Version)
			continue
		}
		if got != want.CCH {
			t.Errorf("%s (ver=%s): 应 %s，实际 %s", name, want.Version, want.CCH, got)
		}
	}
}

// preimage 的两条规则：model 值清空、max_tokens 整项删掉。
// 带与不带 max_tokens 的同一个 body 必须同哈希 —— 这是 preimage 真的生效的证据。
func TestXiuCCHPreimageRules(t *testing.T) {
	withMax := []byte(`{"model":"claude-sonnet-5-5","max_tokens":128000,"a":1}`)
	noMax := []byte(`{"model":"claude-sonnet-5-5","a":1}`)
	a, _ := xiuComputeCCHForVersion(withMax, "2.1.301")
	b, _ := xiuComputeCCHForVersion(noMax, "2.1.301")
	if a != b {
		t.Errorf("max_tokens 应被 preimage 删掉：%s vs %s", a, b)
	}

	// 换模型名不该改变哈希（model 值被清空）。
	other := []byte(`{"model":"claude-haiku-5-5","max_tokens":1,"a":1}`)
	c, _ := xiuComputeCCHForVersion(other, "2.1.301")
	if c != a {
		t.Errorf("model 值应被 preimage 清空：%s vs %s", c, a)
	}

	// 2.1.172 之前没有 preimage：同样两个 body 必须不同哈希。
	oldA, _ := xiuComputeCCHForVersion(withMax, "2.1.150")
	oldB, _ := xiuComputeCCHForVersion(noMax, "2.1.150")
	if oldA == oldB {
		t.Error("2.1.150 不该做 preimage 变换")
	}
}

// 规则按版本查表：seed 与 preimage 都随版本变，别写死成默认值。
func TestXiuCCHRuleForVersion(t *testing.T) {
	cases := []struct {
		version       string
		seed          uint64
		applyPreimage bool
	}{
		{"2.1.302", 0x4d659218e32a3268, true},
		{"2.1.301", 0x4d659218e32a3268, true},
		{"2.1.172", 0x4d659218e32a3268, true},
		{"2.1.171", 0x4d659218e32a3268, false},
		// 实测修正（会话 18b32b79）：新 seed 从 2.1.110 起，不是 2.1.138。
		{"2.1.110", 0x4d659218e32a3268, false},
		{"2.1.109", 0x6e52736ac806831e, false},
		{"2.1.37", 0x6e52736ac806831e, false},
		// 实测（同会话续）：cch 自 2.1.36 引入即旧 seed；npm 与发布桶都无 2.1.35。
		{"2.1.36", 0x6e52736ac806831e, false},
	}
	for _, tc := range cases {
		rule, ok := xiuCCHRuleFor(tc.version)
		if !ok {
			t.Errorf("%s: 应查到规则", tc.version)
			continue
		}
		if rule.Seed != tc.seed || rule.ApplyPreimage != tc.applyPreimage {
			t.Errorf("%s: 应 seed=%#x preimage=%v，实际 seed=%#x preimage=%v",
				tc.version, tc.seed, tc.applyPreimage, rule.Seed, rule.ApplyPreimage)
		}
	}
	// ≤2.1.34 真 CC 根本不发 cch（billing 模板里是 ${""}）：无规则 = 不发，正是真形状。
	if _, ok := xiuCCHRuleFor("2.1.34"); ok {
		t.Error("cch 引入前的版本不该有规则")
	}
	if _, ok := xiuCCHRuleFor("乱码"); ok {
		t.Error("版本号解析不出来时不该有规则")
	}
}

// P4 是 Zig/Bun 变体的非标准值：拿标准 xxHash64 的 P4 会全盘算错，所以锁死它。
func TestXiuZigXXHashUsesVariantPrime(t *testing.T) {
	if xiuXXP4 != 0x85EBCA77C2B2AE63 {
		t.Fatalf("P4 必须是 Zig/Bun 变体值，不是标准 xxHash64 的 0x85ebca6b3b7b36ef：%#x", xiuXXP4)
	}
}

// 端到端：签名必须发生在 body 定型之后 —— 签完再改一个字节，上游算出来的 cch 就与头里的不一致。
func TestXiuSignCCHUsesFinalBytes(t *testing.T) {
	body := []byte(`{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.301.e77; cc_entrypoint=cli; cch=00000;"}],"a":1}`)

	signed := xiuSignCCH(body, "2.1.301")
	if bytes.Contains(signed, []byte("cch=00000")) {
		t.Fatalf("占位未被替换：%s", signed)
	}
	// 自洽：把签完的 body 还原成占位再算一遍，必须得到同一个值。
	want, _ := xiuComputeCCHForVersion(body, "2.1.301")
	if !bytes.Contains(signed, []byte("cch="+want)) {
		t.Errorf("签名值与对占位 body 算出来的不一致：want %s，got %s", want, signed)
	}

	// 没有占位（未启用首方字段）→ 原样返回。
	plain := []byte(`{"model":"m"}`)
	if got := xiuSignCCH(plain, "2.1.301"); string(got) != string(plain) {
		t.Errorf("无占位时不该改动 body：%s", got)
	}
	// 版本没有 seed 规则 → 占位保持原样（上层已经拦住不写占位，这里是双保险）。
	if got := xiuSignCCH(body, "2.1.34"); !bytes.Contains(got, []byte("cch=00000")) {
		t.Error("无规则版本不该瞎签")
	}
}
