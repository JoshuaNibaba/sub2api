package service

// 为什么：tengu_api_success 的 costUSD 真 CC 每条都有、按 usage 现算；我方以前恒为 0，
// 全池「每请求 0 成本」是一眼可见的指纹。这里照搬 CC 2.1.302 的计价：
//   单价表 = 内置 model catalog 的 pricing_tiers（chunk-0ceaps25.js，$/百万 token）
//   公式   = rht()/RI()/PI()（chunk-2jyw98bz.js:11640-11665）
//     input×in + output×out + cache_read×read + 写缓存（1h 部分按 1h 价，其余按 5m 价）
//     总 prompt（input+read+create）超过 long_prompt 阈值时整单换长上下文价
// 抓包对拍：haiku-5-5 in=1171 out=14 → 0.0001241，与 fixture 一致。
//
// 不认识的模型返回 ok=false，调用方省略 costUSD —— CC 遇到未知模型会退回默认价并另发
// tengu_unknown_model_cost，那条我们发不出来，报一个编的价不如不报。
// 没覆盖的两项：inference_geo=us 的 ×1.1、web_search 次数计费（usage 里拿不到）。

import "strings"

type xiuModelPrice struct {
	Input, Output, Write5m, Write1h, Read float64
	LongAbove                             int            // >0 时启用长上下文价
	Long                                  *xiuModelPrice // 超过 LongAbove 时整单用它
}

// xiuPriceTiers 即 catalog 的 pricing_tiers，名字照抄便于对照源码升版。
var xiuPriceTiers = map[string]xiuModelPrice{
	"tier_2_10":                  {Input: 2, Output: 10, Write5m: 2.5, Write1h: 4, Read: .2},
	"tier_2_10_cache_read_0_10":  {Input: 2, Output: 10, Write5m: 2.5, Write1h: 4, Read: .1},
	"tier_3_15":                  {Input: 3, Output: 15, Write5m: 3.75, Write1h: 6, Read: .3},
	"tier_5_25":                  {Input: 5, Output: 25, Write5m: 6.25, Write1h: 10, Read: .5},
	"tier_15_75":                 {Input: 15, Output: 75, Write5m: 18.75, Write1h: 30, Read: 1.5},
	"tier_10_50":                 {Input: 10, Output: 50, Write5m: 12.5, Write1h: 20, Read: 1},
	"tier_10_50_cache_read_0_25": {Input: 10, Output: 50, Write5m: 12.5, Write1h: 20, Read: .25},
	"tier_4_20_cache_read_0_20":  {Input: 4, Output: 20, Write5m: 5, Write1h: 8, Read: .2},
	"haiku_35":                   {Input: .8, Output: 4, Write5m: 1, Write1h: 1.6, Read: .08},
	"haiku_45":                   {Input: 1, Output: 5, Write5m: 1.25, Write1h: 2, Read: .1},
	"haiku_55": {Input: .1, Output: .5, Write5m: .125, Write1h: .2, Read: .01, LongAbove: 100000,
		Long: &xiuModelPrice{Input: .5, Output: 2.5, Write5m: .625, Write1h: 1, Read: .05}},
}

// xiuModelPriceTier 即 catalog models[].id → pricing。
var xiuModelPriceTier = map[string]string{
	"claude-3-5-haiku":  "haiku_35",
	"claude-haiku-4-5":  "haiku_45",
	"claude-haiku-5-5":  "haiku_55",
	"claude-3-5-sonnet": "tier_3_15",
	"claude-3-7-sonnet": "tier_3_15",
	"claude-sonnet-4-0": "tier_3_15",
	"claude-sonnet-4-5": "tier_3_15",
	"claude-sonnet-4-6": "tier_3_15",
	"claude-sonnet-5":   "tier_2_10",
	"claude-sonnet-5-5": "tier_2_10_cache_read_0_10",
	"claude-opus-4-0":   "tier_15_75",
	"claude-opus-4-1":   "tier_15_75",
	"claude-opus-4-5":   "tier_5_25",
	"claude-opus-4-6":   "tier_5_25",
	"claude-opus-4-7":   "tier_5_25",
	"claude-opus-4-8":   "tier_5_25",
	"claude-opus-5":     "tier_5_25",
	"claude-opus-5-5":   "tier_4_20_cache_read_0_20",
	"claude-fable-5":    "tier_10_50",
	"claude-fable-5-1":  "tier_10_50_cache_read_0_25",
	"claude-mythos-5":   "tier_10_50",
	"claude-mythos-5-1": "tier_10_50_cache_read_0_25",
}

// xiuLookupModelPrice 把线上模型名归到 catalog id：去掉 [1m] 后缀，允许 -YYYYMMDD 日期尾巴。
// 取最长匹配，否则 claude-sonnet-5 会吞掉 claude-sonnet-5-5。
func xiuLookupModelPrice(model string) (xiuModelPrice, bool) {
	m := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(model)), "[1m]")
	best := ""
	for id := range xiuModelPriceTier {
		if len(id) <= len(best) || !strings.HasPrefix(m, id) {
			continue
		}
		if rest := m[len(id):]; rest == "" || xiuIsDateSuffix(rest) {
			best = id
		}
	}
	if best == "" {
		return xiuModelPrice{}, false
	}
	price, ok := xiuPriceTiers[xiuModelPriceTier[best]]
	return price, ok
}

func xiuIsDateSuffix(s string) bool {
	if len(s) != 9 || s[0] != '-' {
		return false
	}
	for _, r := range s[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// xiuCostUSD 按 CC 的 rht() 算一次请求的美元成本。
func xiuCostUSD(model string, usage ClaudeUsage) (float64, bool) {
	price, ok := xiuLookupModelPrice(model)
	if !ok {
		return 0, false
	}
	create := usage.CacheCreationInputTokens
	if price.Long != nil && usage.InputTokens+usage.CacheReadInputTokens+create > price.LongAbove {
		price = *price.Long
	}
	const perM = 1e6
	cost := float64(usage.InputTokens)/perM*price.Input +
		float64(usage.OutputTokens)/perM*price.Output +
		float64(usage.CacheReadInputTokens)/perM*price.Read
	// RI()：1h 部分封顶到总创建量，其余按 5m。
	h := usage.CacheCreation1hTokens
	if h > create {
		h = create
	}
	if h <= 0 {
		cost += float64(create) / perM * price.Write5m
	} else {
		cost += float64(h)/perM*price.Write1h + float64(create-h)/perM*price.Write5m
	}
	return cost, true
}

// xiuUsageWithWireCacheSplit 把 usage 的 5m/1h 明细换回上游原始值。
// 为什么：1h 注入开启时 usage 会被 cache TTL override 归回 5m（那是给用户计费的口径），
// 而真 CC 的 costUSD 按线上 usage 算 —— 用改写后的值，1h 写缓存部分会按 5m 价少算。
// split 由响应观察者在改写之前记下（xiu_conversation_state.go），拿不到就原样用。
func xiuUsageWithWireCacheSplit(usage ClaudeUsage, split *xiuCacheSplit) ClaudeUsage {
	if split == nil {
		return usage
	}
	usage.CacheCreation5mTokens = split.Write5m
	usage.CacheCreation1hTokens = split.Write1h
	return usage
}
