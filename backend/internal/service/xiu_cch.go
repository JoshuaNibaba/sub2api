package service

// 为什么：billing 块里的 cch 是真 CC 判定「第一方直连」的那组字段的钥匙 —— 算不出它，
// 整组首方字段（cc_prev_req / cc_prompt_id / cc_turn_origin / cc_prompt_index / cc_turn_index）
// 就只能一个都不发（全有或全无）。现在算法已破解并对 2.1.301 做过字节级验证。
//
//	cch = ZigXXHash64( preimage(含 "cch=00000" 的最终 body), seed(版本) ) & 0xFFFFF → 5 位小写 hex
//
// 三个要素缺一必错（调研目录 fixtures/cch-algorithm.md）：
//  1. **Zig/Bun 变体** xxHash64：PRIME64_4 = 0x85ebca77c2b2ae63。标准 xxHash64 是
//     0x85ebca6b3b7b36ef —— 拿现成库算永远不中，别"顺手改回标准值"。
//  2. **preimage 变换**（≥2.1.172）：哈希前把 "model":"…" 清空、删掉 "max_tokens":N,。
//     直接哈希原始 body 全灭。
//  3. **seed 按版本取**：源码里是 comptime 常量，二进制里没有字节痕迹，每个版本都可能变。
//
// 版本挂钩：seed 与 preimage 是否生效都按 CLI 版本查表（xiuCCHRuleFor），表随 profile 的
// Version 走。升 CC 版本时先用 fixtures/scripts/cch_seed_check.py 复核 seed 有没有变，
// 没变就把新版本并进现有区间，变了就加一条区间 —— 不要只改默认值。

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"github.com/tidwall/gjson"
	"math/bits"
	"regexp"
	"strconv"
	"strings"
)

// Zig/Bun 变体 xxHash64 的素数。P4 刻意与标准不同，见文件头。
const (
	xiuXXP1 uint64 = 0x9E3779B185EBCA87
	xiuXXP2 uint64 = 0xC2B2AE3D27D4EB4F
	xiuXXP3 uint64 = 0x165667B19E3779F9
	xiuXXP4 uint64 = 0x85EBCA77C2B2AE63
	xiuXXP5 uint64 = 0x27D4EB2F165667C5
)

// xiuCCHPlaceholder 是 body 里待替换的占位串。哈希的输入必须是**带占位**的最终字节。
const (
	xiuCCHPlaceholder      = "cch=00000"
	xiuCCHPlaceholderValue = "00000"
)

// xiuCCHRule 是某个版本区间的 cch 规则。
type xiuCCHRule struct {
	Seed            uint64 // comptime 常量，按版本取
	ApplyPreimage   bool   // ≥2.1.172 起哈希前要做 preimage 变换
	MinVersionTuple [3]int // 该规则生效的起始版本（含）
}

// xiuCCHRules 按版本倒序排列：取第一个 ≤ 当前版本的规则。
// 来源：rea-claude-code-xiu 会话 18b32b79 跨 55 个版本（1.0.100–2.1.302，npm + 官方发布桶）的实测。
// 三处边界都钉在相邻版本（npm 与发布桶都无 2.1.35 / 2.1.171）：
//   - 2.1.34→36：cch 引入（billing 模板 ${""} → ${" cch=00000;"}），≤2.1.34 不发 cch，故无规则；
//   - 2.1.109→110：换 seed（native 层，JS 无差异）；
//   - 2.1.170→172：启用 preimage。
var xiuCCHRules = []xiuCCHRule{
	// 2.1.172+：S138 + preimage。2.1.301 已字节级验证 4/4（含 Mac），2.1.185–2.1.302 逐版实测一致。
	{Seed: 0x4d659218e32a3268, ApplyPreimage: true, MinVersionTuple: [3]int{2, 1, 172}},
	// 2.1.110–2.1.171：S138，无 preimage（2.1.110/124/140/170 实测）。
	{Seed: 0x4d659218e32a3268, ApplyPreimage: false, MinVersionTuple: [3]int{2, 1, 110}},
	// 2.1.36–2.1.109：旧 seed，无 preimage（2.1.36/37/40/50/61/70/80/90/100/109 实测）。
	{Seed: 0x6e52736ac806831e, ApplyPreimage: false, MinVersionTuple: [3]int{2, 1, 36}},
}

// xiuCCHRuleFor 取该 CLI 版本的 cch 规则。比最早一条还老（≤2.1.35，真 CC 本就不发 cch）返回 (零值, false)。
func xiuCCHRuleFor(version string) (xiuCCHRule, bool) {
	v, ok := xiuParseVersionTuple(version)
	if !ok {
		return xiuCCHRule{}, false
	}
	for _, rule := range xiuCCHRules {
		if xiuVersionAtLeast(v, rule.MinVersionTuple) {
			return rule, true
		}
	}
	return xiuCCHRule{}, false
}

func xiuParseVersionTuple(version string) ([3]int, bool) {
	var out [3]int
	parts := strings.FieldsFunc(version, func(r rune) bool { return r < '0' || r > '9' })
	if len(parts) == 0 {
		return out, false
	}
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func xiuVersionAtLeast(v, min [3]int) bool {
	for i := 0; i < 3; i++ {
		if v[i] != min[i] {
			return v[i] > min[i]
		}
	}
	return true
}

// preimage 变换用的两条正则。只动纯 ASCII 字段，其余字节原样保留。
var (
	xiuCCHBillingValueRe = regexp.MustCompile(`cch=[0-9a-fA-F]{5};`)
	xiuCCHModelRe        = regexp.MustCompile(`("model":")[^"]*(")`)
	xiuCCHMaxTokenRe     = regexp.MustCompile(`"max_tokens":\d+,|,"max_tokens":\d+`)
)

// xiuCCHPreimage 做 ≥2.1.172 的 preimage 变换：model 值清空、max_tokens 整项删掉。
// 按字节操作：body 里有非 UTF-8 字节也不能破坏（哈希的是字节）。
func xiuCCHPreimage(body []byte) []byte {
	out := xiuCCHModelRe.ReplaceAll(body, []byte("$1$2"))
	return xiuCCHMaxTokenRe.ReplaceAll(out, nil)
}

// xiuZigXXHash64 是 Zig/Bun 变体的 xxHash64。与标准实现只差 P4，见文件头。
func xiuZigXXHash64(data []byte, seed uint64) uint64 {
	n := len(data)
	i := 0
	var h uint64

	round := func(acc, input uint64) uint64 {
		acc += input * xiuXXP2
		acc = bits.RotateLeft64(acc, 31)
		return acc * xiuXXP1
	}
	mergeRound := func(acc, val uint64) uint64 {
		val = round(0, val)
		acc ^= val
		return acc*xiuXXP1 + xiuXXP4
	}

	if n >= 32 {
		v1 := seed + xiuXXP1 + xiuXXP2
		v2 := seed + xiuXXP2
		v3 := seed
		v4 := seed - xiuXXP1
		for ; i+32 <= n; i += 32 {
			v1 = round(v1, binary.LittleEndian.Uint64(data[i:]))
			v2 = round(v2, binary.LittleEndian.Uint64(data[i+8:]))
			v3 = round(v3, binary.LittleEndian.Uint64(data[i+16:]))
			v4 = round(v4, binary.LittleEndian.Uint64(data[i+24:]))
		}
		h = bits.RotateLeft64(v1, 1) + bits.RotateLeft64(v2, 7) +
			bits.RotateLeft64(v3, 12) + bits.RotateLeft64(v4, 18)
		h = mergeRound(h, v1)
		h = mergeRound(h, v2)
		h = mergeRound(h, v3)
		h = mergeRound(h, v4)
	} else {
		h = seed + xiuXXP5
	}

	h += uint64(n)
	for ; i+8 <= n; i += 8 {
		h ^= round(0, binary.LittleEndian.Uint64(data[i:]))
		h = bits.RotateLeft64(h, 27)*xiuXXP1 + xiuXXP4
	}
	if i+4 <= n {
		h ^= uint64(binary.LittleEndian.Uint32(data[i:])) * xiuXXP1
		h = bits.RotateLeft64(h, 23)*xiuXXP2 + xiuXXP3
		i += 4
	}
	for ; i < n; i++ {
		h ^= uint64(data[i]) * xiuXXP5
		h = bits.RotateLeft64(h, 11) * xiuXXP1
	}

	h ^= h >> 33
	h *= xiuXXP2
	h ^= h >> 29
	h *= xiuXXP3
	h ^= h >> 32
	return h
}

// xiuComputeCCHForVersion 按给定 CLI 版本算 cch。
// body 必须是**带 cch=00000 占位的最终字节**：任何改写都要在此之前完成，否则哈希的不是实发内容。
func xiuComputeCCHForVersion(body []byte, version string) (string, bool) {
	rule, ok := xiuCCHRuleFor(version)
	if !ok {
		return "", false
	}
	pre := body
	if rule.ApplyPreimage {
		pre = xiuCCHPreimage(body)
	}
	return fmt.Sprintf("%05x", xiuZigXXHash64(pre, rule.Seed)&0xFFFFF), true
}

// xiuSignCCH 把 body 里的 cch=00000 占位替换成真值。
//
// 必须在 body 定型之后调用（能力净化、max_tokens clamp 都在它之前）：哈希的输入就是实发字节，
// 签完再改一个字节，上游算出来的 cch 就与头里的不一致 —— 那比不发 cch 更明确地说明「不是真 CC」。
// 没有占位串（未启用首方字段）时原样返回。
func xiuSignCCH(body []byte, version string) []byte {
	placeholder := []byte(xiuCCHPlaceholder)

	// Restrict replacement to the billing string. A prompt or tool argument may
	// legitimately contain cch=00000 and may precede system in the JSON object.
	for i, block := range gjson.GetBytes(body, "system").Array() {
		if !strings.HasPrefix(block.Get("text").String(), claudeCodeBillingHeaderPrefix+":") {
			continue
		}
		value := gjson.GetBytes(body, fmt.Sprintf("system.%d.text", i))
		start, end := value.Index, value.Index+len(value.Raw)
		if start < 0 || end > len(body) {
			return body
		}
		loc := xiuCCHBillingValueRe.FindIndex(body[start:end])
		if loc == nil {
			return body
		}
		body = bytes.Clone(body)
		copy(body[start+loc[0]:start+loc[0]+len(placeholder)], placeholder)
		rel := loc[0]
		if rel < 0 {
			return body
		}
		cch, ok := xiuComputeCCHForVersion(body, version)
		if !ok {
			return body
		}
		out := bytes.Clone(body)
		copy(out[start+rel:start+rel+len(placeholder)], "cch="+cch)
		return out
	}
	return body
}
