package service

import (
	"math"
	"testing"
)

func xiuNear(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// fixture 对拍：tengu_api_success 样本 haiku-5-5 in=1171 out=14 → costUSD 0.0001241。
func TestXiuCostMatchesFixture(t *testing.T) {
	got, ok := xiuCostUSD("claude-haiku-5-5", ClaudeUsage{InputTokens: 1171, OutputTokens: 14})
	if !ok || !xiuNear(got, 0.0001241) {
		t.Errorf("应 0.0001241，实际 %v ok=%v", got, ok)
	}
}

func TestXiuCostModelLookup(t *testing.T) {
	read := ClaudeUsage{CacheReadInputTokens: 1_000_000}
	cases := []struct {
		model string
		want  float64 // 每百万 cache_read 的价，<0 = 不认识
	}{
		{"claude-sonnet-5-5", .1},
		{"claude-sonnet-5", .2},            // 最长匹配：不能被 sonnet-5-5 吞，也不能吞 sonnet-5-5
		{"claude-sonnet-4-5-20250929", .3}, // 日期尾巴
		{"claude-opus-5-5[1m]", .2},        // [1m] 后缀
		{"  Claude-Opus-4-1  ", 1.5},       // 大小写与空白
		{"claude-opus-4-20250514", -1},     // 旧式无版本号名：catalog 里没有
		{"claude-sonnet-5-5-x", -1},        // 非日期尾巴
		{"claude-sonnet-5-5-2025", -1},     // 日期位数不对
		{"gpt-4o", -1},
		{"", -1},
	}
	for _, tc := range cases {
		got, ok := xiuCostUSD(tc.model, read)
		if tc.want < 0 {
			if ok {
				t.Errorf("%q 不该认识，实际 %v", tc.model, got)
			}
			continue
		}
		if !ok || !xiuNear(got, tc.want) {
			t.Errorf("%q cache_read 1M 应 %v，实际 %v ok=%v", tc.model, tc.want, got, ok)
		}
	}
}

// RI()：1h 部分按 1h 价，其余按 5m 价；1h 明细超过总量时封顶。
func TestXiuCostCacheWriteSplit(t *testing.T) {
	u := ClaudeUsage{CacheCreationInputTokens: 1000, CacheCreation1hTokens: 400}
	got, _ := xiuCostUSD("claude-sonnet-4-6", u)
	if want := 400*6/1e6 + 600*3.75/1e6; !xiuNear(got, want) {
		t.Errorf("1h 拆分应 %v，实际 %v", want, got)
	}
	u.CacheCreation1hTokens = 5000
	got, _ = xiuCostUSD("claude-sonnet-4-6", u)
	if want := 1000 * 6 / 1e6; !xiuNear(got, want) {
		t.Errorf("1h 应封顶到总量 %v，实际 %v", want, got)
	}
	u.CacheCreation1hTokens = 0
	got, _ = xiuCostUSD("claude-sonnet-4-6", u)
	if want := 1000 * 3.75 / 1e6; !xiuNear(got, want) {
		t.Errorf("无 1h 全按 5m %v，实际 %v", want, got)
	}
}

// PI()：总 prompt 超过 long_prompt 阈值时整单换长上下文价（目前只有 haiku_55 有）。
func TestXiuCostLongPrompt(t *testing.T) {
	short, _ := xiuCostUSD("claude-haiku-5-5", ClaudeUsage{InputTokens: 100000, OutputTokens: 1000})
	if want := 100000*.1/1e6 + 1000*.5/1e6; !xiuNear(short, want) {
		t.Errorf("恰好等于阈值不换价：%v vs %v", short, want)
	}
	long, _ := xiuCostUSD("claude-haiku-5-5", ClaudeUsage{InputTokens: 50000, CacheReadInputTokens: 50001, OutputTokens: 1000})
	if want := 50000*.5/1e6 + 50001*.05/1e6 + 1000*2.5/1e6; !xiuNear(long, want) {
		t.Errorf("超过阈值整单长价：%v vs %v", long, want)
	}
}

// usage 被 TTL override 归回 5m 后，算成本要换回线上原始拆分。
func TestXiuCostWireCacheSplit(t *testing.T) {
	billed := ClaudeUsage{CacheCreationInputTokens: 1000, CacheCreation5mTokens: 1000}
	if got := xiuUsageWithWireCacheSplit(billed, nil); got != billed {
		t.Error("没有原始拆分应原样返回")
	}
	wire := xiuUsageWithWireCacheSplit(billed, &xiuCacheSplit{Write5m: 200, Write1h: 800})
	if wire.CacheCreation5mTokens != 200 || wire.CacheCreation1hTokens != 800 || wire.CacheCreationInputTokens != 1000 {
		t.Errorf("应换回原始拆分：%+v", wire)
	}
	if billed.CacheCreation1hTokens != 0 {
		t.Error("不得改动入参")
	}
	got, _ := xiuCostUSD("claude-sonnet-4-6", wire)
	if want := 800*6/1e6 + 200*3.75/1e6; !xiuNear(got, want) {
		t.Errorf("按原始拆分计价 %v，实际 %v", want, got)
	}
}

// costUSD 为 0（模型不认识）时整个字段省略，绝不发 0。
func TestXiuTelemetryAPISuccessCostOmitted(t *testing.T) {
	id := XiuIdentityProfile{Platform: "linux"}
	in := xiuTestInput()
	meta, _ := xiuDecodeAdditionalMetadata(xiuBuildAPISuccessEvent(in, id, xiuDefaultCLIProfile())["event_data"].(map[string]any))
	if meta["costUSD"] != 0.01 {
		t.Errorf("有成本应带上：%v", meta["costUSD"])
	}
	in.CostUSD = 0
	meta, _ = xiuDecodeAdditionalMetadata(xiuBuildAPISuccessEvent(in, id, xiuDefaultCLIProfile())["event_data"].(map[string]any))
	if _, ok := meta["costUSD"]; ok {
		t.Error("成本为 0 应省略字段")
	}
}
