//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
)

// devinUpstreamStatsStub 实现窄接口 upstreamModelStatsProvider。
// 嵌入 UsageLogRepository 仅用于满足 s.usageLogRepo 的完整接口约束，
// 其余方法在测试中不会被调用。
type devinUpstreamStatsStub struct {
	UsageLogRepository
	stats     []usagestats.ModelStat
	err       error
	gotSource string
	gotStart  time.Time
	gotEnd    time.Time
	gotAcctID int64
}

func (s *devinUpstreamStatsStub) GetModelStatsWithFiltersBySource(
	ctx context.Context, startTime, endTime time.Time,
	userID, apiKeyID, accountID, groupID int64,
	requestType *int16, stream *bool, billingType *int8, source string,
) ([]usagestats.ModelStat, error) {
	s.gotStart = startTime
	s.gotEnd = endTime
	s.gotAcctID = accountID
	s.gotSource = source
	return s.stats, s.err
}

// TestDevinLocalCostPriceLookup 验证官方单价查表：
//  1. gemini-4-hydrogen-xhigh 命中官方单价 input1.5 / cached0.08 / output7.5；
//     （内嵌快照必须与该官方单价一致，防止 embed/解析出错）
//  2. 免费模型（价格为 0）仍视为可计价，费用为 0；
//  3. 不存在的模型返回 ok=false。
func TestDevinLocalCostPriceLookup(t *testing.T) {
	// 用注入的价格表覆盖免费模型场景：快照当前未收录零价模型，
	// 但查表逻辑对“价目存在且为 0”的免费模型必须返回 ok=true 且全 0。
	table := devinPriceTable{
		"gemini-4-hydrogen-xhigh": {Input: 1.5, CachedInput: 0.08, Output: 7.5},
		"swe-2-max":               {Input: 0, CachedInput: 0, Output: 0},
	}

	// 1) 官方单价查表
	p, ok := table.lookup("gemini-4-hydrogen-xhigh")
	require.True(t, ok)
	require.InDelta(t, 1.5, p.Input, 1e-9)
	require.InDelta(t, 0.08, p.CachedInput, 1e-9)
	require.InDelta(t, 7.5, p.Output, 1e-9)

	// 内嵌快照必须给出同样的官方单价
	real, ok := devinLocalPrices.lookup("gemini-4-hydrogen-xhigh")
	require.True(t, ok)
	require.InDelta(t, 1.5, real.Input, 1e-9)
	require.InDelta(t, 0.08, real.CachedInput, 1e-9)
	require.InDelta(t, 7.5, real.Output, 1e-9)

	// 2) 免费模型：价格为 0 但可计价
	free, ok := table.lookup("swe-2-max")
	require.True(t, ok)
	require.Zero(t, free.Input)
	require.Zero(t, free.CachedInput)
	require.Zero(t, free.Output)

	// 3) 不存在的模型
	_, ok = table.lookup("definitely-not-a-real-model")
	require.False(t, ok)
}

// TestDevinLocalPricesSWE21 锁住 swe-2-1 官方单价已补进内嵌快照。
// 这两个模型对外伪装成 deepseek，补价前因不在快照里被显示成"免费"，
// 实际 Devin 官方促销价（2026-12-09 ~ 2027-01-30 PT）为
// input $0.50 / cache read $0.05 / output $2.50 每 1M token，High 与 Medium 同价。
func TestDevinLocalPricesSWE21(t *testing.T) {
	for _, model := range []string{"swe-2-1-medium", "swe-2-1-high"} {
		p, ok := devinLocalPrices.lookup(model)
		require.True(t, ok, "%s must be present in the embedded pricing snapshot", model)
		require.InDelta(t, 0.5, p.Input, 1e-9)
		require.InDelta(t, 0.05, p.CachedInput, 1e-9)
		require.InDelta(t, 2.5, p.Output, 1e-9)
	}
}

// TestDevinLocalCostForStats 验证费用纯计算：
// USD 精确值、免费模型计入 PricedModels 且费用 0、缺失价格计入 UnpricedModels 并跳过。
func TestDevinLocalCostForStats(t *testing.T) {
	lookup := func(model string) (devinPrice, bool) {
		switch model {
		case "gemini-4-hydrogen-xhigh":
			return devinPrice{Input: 1.5, CachedInput: 0.08, Output: 7.5}, true
		case "swe-2-max":
			return devinPrice{}, true // 免费模型
		default:
			return devinPrice{}, false
		}
	}

	stats := []usagestats.ModelStat{
		{
			Model:               "gemini-4-hydrogen-xhigh",
			InputTokens:         1_000_000,
			OutputTokens:        1_000_000,
			CacheReadTokens:     1_000_000,
			CacheCreationTokens: 1_000_000,
		},
		{Model: "swe-2-max", InputTokens: 999, OutputTokens: 999}, // 免费 → 费用 0
		{Model: "unknown-model", InputTokens: 1_000_000},          // 无价格 → 跳过
	}

	got := devinLocalCostForStats(stats, lookup)

	// 1*1.5(input) + 1*7.5(output) + 1*0.08(cache_read) + 1*1.5(cache_creation at input price) = 10.58
	require.InDelta(t, 10.58, got.USD, 1e-9)
	require.Equal(t, []string{"gemini-4-hydrogen-xhigh", "swe-2-max"}, got.PricedModels)
	require.Equal(t, []string{"unknown-model"}, got.UnpricedModels)
}

// TestDevinLocalCostModelsDetail 验证 per-model 明细：未定价模型（如 swe-2-1 伪装 deepseek）
// 也必须进 Models，带 requests/tokens，USD=0、Priced=false；定价模型则带真实 USD。
// 这是"想知道 swe-2-1 分流了多少"的数据基础。
func TestDevinLocalCostModelsDetail(t *testing.T) {
	lookup := func(model string) (devinPrice, bool) {
		switch model {
		case "gemini-4-hydrogen-xhigh":
			return devinPrice{Input: 1.5, CachedInput: 0.08, Output: 7.5}, true
		default:
			return devinPrice{}, false // swe-2-1 等不在快照里
		}
	}
	stats := []usagestats.ModelStat{
		{Model: "swe-2-1-medium", Requests: 1377, InputTokens: 10_000_000, CacheReadTokens: 114_000_000, TotalTokens: 125_430_000},
		{Model: "swe-2-1-high", Requests: 41, InputTokens: 610_000, CacheReadTokens: 3_480_000, TotalTokens: 4_130_000},
		{Model: "gemini-4-hydrogen-xhigh", Requests: 108, InputTokens: 1_000_000, TotalTokens: 1_000_000},
	}

	got := devinLocalCostForStats(stats, lookup)
	require.Len(t, got.Models, 3, "each model must have a detail row, priced or not")

	byModel := make(map[string]DevinLocalCostModel, len(got.Models))
	for _, m := range got.Models {
		byModel[m.Model] = m
	}

	medium := byModel["swe-2-1-medium"]
	require.Equal(t, int64(1377), medium.Requests)
	require.Equal(t, int64(125_430_000), medium.Tokens)
	require.False(t, medium.Priced)
	require.Zero(t, medium.USD, "unpriced model must not invent a cost")

	high := byModel["swe-2-1-high"]
	require.Equal(t, int64(41), high.Requests)
	require.Equal(t, int64(4_130_000), high.Tokens)
	require.False(t, high.Priced)

	priced := byModel["gemini-4-hydrogen-xhigh"]
	require.True(t, priced.Priced)
	require.InDelta(t, 1.5, priced.USD, 1e-9)
	require.Equal(t, int64(108), priced.Requests)

	// 明细 USD 之和必须等于总 USD（不重算、不漏算）。
	var sum float64
	for _, m := range got.Models {
		sum += m.USD
	}
	require.InDelta(t, got.USD, sum, 1e-9)
}

// TestDevinLocalCostUsesUpstreamModel 验证 r22 must_fix #1：按 upstream_model 计价。
// 构造“requested 名与 upstream 名不同”的反例：账号 model_mapping 会把 upstream
// 真名 swe-2-1-medium($0.5/M，官方显示 0 的免费模型) 改写成 deepseek-flash。
// 正确实现必须忽略该映射、直接用 upstream 名识别免费模型并计价（$0.5），
// 若误按 requested 名则会被过滤掉（USD=0）；source 必须为 "upstream"。
func TestDevinLocalCostUsesUpstreamModel(t *testing.T) {
	stub := &devinUpstreamStatsStub{
		stats: []usagestats.ModelStat{
			{Model: "swe-2-1-medium", InputTokens: 1_000_000},
		},
	}
	account := &Account{
		ID: 123,
		Credentials: map[string]any{
			"model_mapping": map[string]any{
				"swe-2-1-medium": "deepseek-flash",
			},
		},
	}
	reset := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	svc := &AccountUsageService{usageLogRepo: stub}
	beforeCall := time.Now().UTC()

	lc, err := svc.computeDevinLocalCost(context.Background(), account, &DevinAccountStatus{DailyResetAt: &reset})
	require.NoError(t, err)
	require.NotNil(t, lc)

	// 聚合维度必须是 upstream，且按 accountID 过滤。
	require.Equal(t, "upstream", stub.gotSource)
	require.Equal(t, int64(123), stub.gotAcctID)

	// 用 upstream 名识别免费模型并计价，而非被映射后的 requested 名。
	require.NotNil(t, lc.Daily)
	require.NotNil(t, lc.Weekly)
	require.Equal(t, []string{"swe-2-1-medium"}, lc.Daily.PricedModels)
	require.InDelta(t, 0.5, lc.Daily.USD, 1e-9) // 若误按 requested 名会被过滤成 0

	// Daily 窗口：起点 = reset-24h，终点 = now（不是 reset）。
	require.Equal(t, reset.Add(-24*time.Hour), lc.Daily.WindowStart)
	require.False(t, lc.Daily.WindowEnd.Before(beforeCall.Add(-time.Minute)), "windowEnd must be ~now, not reset")
	require.False(t, lc.Daily.WindowEnd.After(time.Now().UTC().Add(time.Minute)))
	// Weekly 窗口独立按 7d 倒推（本用例未给 WeeklyResetAt，退化为 now-7d）。
	require.InDelta(t, float64(7*24*time.Hour), float64(lc.Weekly.WindowEnd.Sub(lc.Weekly.WindowStart)), float64(time.Minute))
}

// TestDevinLocalCostEstimatesAllModels 验证金额覆盖全部有价模型：
// 收费模型（官方进度条已计）也按公开价估出参考金额，免费模型标 QuotaExempt；
// 用量明细（token/次数）对所有模型都保留，不因是否收费而删除。
func TestDevinLocalCostEstimatesAllModels(t *testing.T) {
	stub := &devinUpstreamStatsStub{
		stats: []usagestats.ModelStat{
			{Model: "gemini-4-argon-high", Requests: 109, InputTokens: 50_000_000, TotalTokens: 50_000_000},   // 收费，官方进度条已计
			{Model: "swe-2-1-medium", Requests: 1377, InputTokens: 10_000_000, TotalTokens: 10_000_000},       // 免费，官方显示 0
			{Model: "swe-2-1-high", Requests: 41, InputTokens: 1_000_000, TotalTokens: 1_000_000},             // 免费，官方显示 0
			{Model: "claude-opus-5-5-high-fast", Requests: 8, InputTokens: 5_000_000, TotalTokens: 5_000_000}, // 收费，官方进度条已计
		},
	}
	svc := &AccountUsageService{usageLogRepo: stub}
	lc, err := svc.computeDevinLocalCost(context.Background(), &Account{ID: 1}, &DevinAccountStatus{})
	require.NoError(t, err)
	require.NotNil(t, lc)

	require.Len(t, lc.Daily.Models, 4, "收费模型的用量也要留在明细里，不能因为不算钱就删掉")
	require.Len(t, lc.Daily.PricedModels, 4, "四个模型在快照里都有单价，都应估出金额")

	byModel := make(map[string]DevinLocalCostModel, len(lc.Daily.Models))
	for _, m := range lc.Daily.Models {
		byModel[m.Model] = m
	}
	for paid, requests := range map[string]int64{
		"gemini-4-argon-high":       109,
		"claude-opus-5-5-high-fast": 8,
	} {
		m := byModel[paid]
		require.Equal(t, requests, m.Requests, "收费模型的请求次数必须可见")
		require.Positive(t, m.Tokens, "收费模型的 token 必须可见")
		require.True(t, m.LocalCostApplicable, "收费模型也要显示估算金额")
		require.False(t, m.QuotaExempt, "收费模型官方额度已计，不能标成免费")
		require.Positive(t, m.USD, "收费模型要按公开价估出金额")
	}
	for _, free := range []string{"swe-2-1-medium", "swe-2-1-high"} {
		m := byModel[free]
		require.True(t, m.LocalCostApplicable)
		require.True(t, m.QuotaExempt, "swe-2-1 官方显示 0，要标成免费模型")
		require.Positive(t, m.USD)
	}

	// 总额 = 所有明细金额之和（不重算、不漏算）。
	var sum float64
	for _, m := range lc.Daily.Models {
		sum += m.USD
	}
	require.InDelta(t, sum, lc.Daily.USD, 1e-9)
	require.Positive(t, lc.Daily.USD)
	require.Empty(t, lc.Daily.UnpricedModels)
}

// TestDevinLocalCostQueryErrorPropagates 验证 r22 must_fix #2：
// 用量库查询失败必须返回 error（且结果为空），由上层负责对外暴露。
func TestDevinLocalCostQueryErrorPropagates(t *testing.T) {
	stub := &devinUpstreamStatsStub{err: errors.New("usage db down")}
	svc := &AccountUsageService{usageLogRepo: stub}

	lc, err := svc.computeDevinLocalCost(context.Background(), &Account{ID: 1}, &DevinAccountStatus{})
	require.Error(t, err)
	require.Nil(t, lc)
	require.Contains(t, err.Error(), "usage db down")
}

// TestDevinLocalCostWindowWithoutDailyReset 验证 DailyResetAt=nil 时窗口恰好为 24h，
// 不得对 now 双重减 24h（旧缺陷会算成 48h）。
func TestDevinLocalCostWindowWithoutDailyReset(t *testing.T) {
	stub := &devinUpstreamStatsStub{
		stats: []usagestats.ModelStat{{Model: "claude-5-fable-high", InputTokens: 1_000}},
	}
	svc := &AccountUsageService{usageLogRepo: stub}
	before := time.Now().UTC().Add(-24 * time.Hour)

	lc, err := svc.computeDevinLocalCost(context.Background(), &Account{ID: 1}, &DevinAccountStatus{})
	require.NoError(t, err)
	require.NotNil(t, lc)

	// Daily 跨度 ≈ 24h（双重减 24h 会变成 48h）。
	require.InDelta(t, float64(24*time.Hour), float64(lc.Daily.WindowEnd.Sub(lc.Daily.WindowStart)), float64(time.Second))
	// 起点不得早于“调用前 now-24h”一分钟以上，进一步排除多减一日。
	require.False(t, lc.Daily.WindowStart.Before(before.Add(-time.Minute)),
		"window start %s is more than a day before now", lc.Daily.WindowStart)
	// Weekly 跨度 ≈ 7d，与用量窗口口径一致。
	require.InDelta(t, float64(7*24*time.Hour), float64(lc.Weekly.WindowEnd.Sub(lc.Weekly.WindowStart)), float64(time.Second))
}

// TestDevinLocalCostWeeklyWindowUsesWeeklyReset 验证 weekly 折算按 WeeklyResetAt-7d 倒推，
// 与用量展示的每周窗口口径一致，而不是套用 Daily 的 24h。
func TestDevinLocalCostWeeklyWindowUsesWeeklyReset(t *testing.T) {
	stub := &devinUpstreamStatsStub{
		stats: []usagestats.ModelStat{{Model: "claude-5-fable-high", InputTokens: 1_000}},
	}
	svc := &AccountUsageService{usageLogRepo: stub}
	dailyReset := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	weeklyReset := time.Date(2026, 11, 24, 16, 0, 0, 0, time.UTC)

	lc, err := svc.computeDevinLocalCost(context.Background(), &Account{ID: 1}, &DevinAccountStatus{
		DailyResetAt:  &dailyReset,
		WeeklyResetAt: &weeklyReset,
	})
	require.NoError(t, err)
	require.NotNil(t, lc)
	require.Equal(t, dailyReset.Add(-24*time.Hour), lc.Daily.WindowStart)
	require.Equal(t, weeklyReset.Add(-7*24*time.Hour), lc.Weekly.WindowStart)
	require.Equal(t, lc.Daily.WindowEnd, lc.Weekly.WindowEnd)
}
