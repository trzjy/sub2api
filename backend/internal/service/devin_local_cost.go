package service

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
)

// devinPricingSnapshot 是父会话从 `devin models list --format json` 抓取的官方单价快照。
// 快照只读；解析在 init 中一次性完成，失败立即 panic（fail closed，绝不猜价格）。
//
//go:embed devin_pricing_snapshot.json
var devinPricingSnapshot []byte

// devinPrice 是某模型每 1M token 的官方美元单价。
type devinPrice struct {
	Input       float64 `json:"input"`
	CachedInput float64 `json:"cached_input"`
	Output      float64 `json:"output"`
}

// devinPriceTable 是模型名 → 官方单价的查表。
type devinPriceTable map[string]devinPrice

// devinLocalPrices 是从内嵌快照解析出的官方单价表。
var devinLocalPrices devinPriceTable

func init() {
	var snap struct {
		Prices devinPriceTable `json:"prices"`
	}
	if err := json.Unmarshal(devinPricingSnapshot, &snap); err != nil {
		panic("devin pricing snapshot: parse failed: " + err.Error())
	}
	if len(snap.Prices) == 0 {
		panic("devin pricing snapshot: empty prices")
	}
	devinLocalPrices = snap.Prices
}

// lookup 在价格表中按模型名查找官方单价。
func (t devinPriceTable) lookup(model string) (devinPrice, bool) {
	p, ok := t[model]
	return p, ok
}

// devinQuotaExemptModels 是官方 GetUserStatus 不计入额度（显示 0）的上游模型。
// 这批模型的消耗不会体现在官方进度条里，本站才按公开价折算，补上这段"看不见的用量"。
// 其他模型的消耗官方进度条已经呈现，本站不重复折算，避免两笔账混在一起。
// 官方新增免费模型时只改这一处。
var devinQuotaExemptModels = map[string]struct{}{
	"swe-2-1-medium": {},
	"swe-2-1-high":   {},
}

// DevinLocalCostModel 是单个窗口内某个上游模型的用量明细。
// 用于回答"这个模型分流了多少"——比如伪装成 deepseek 的 swe-2-1 系列。
// Tokens 是四类 token 之和（input + output + cache creation + cache read）；
// Priced=false 表示该模型不在官方单价快照里，USD 恒为 0（不猜价格）。
// LocalCostApplicable=false 表示该模型官方进度条已经覆盖，本站不折算金额；
// 它的 Tokens/Requests 仍然保留，用量照常可见。
type DevinLocalCostModel struct {
	Model               string  `json:"model"`
	Requests            int64   `json:"requests"`
	Tokens              int64   `json:"tokens"`
	USD                 float64 `json:"usd"`
	Priced              bool    `json:"priced"`
	LocalCostApplicable bool    `json:"local_cost_applicable"`
}

// DevinLocalCost 是单个窗口内我们网关按官方单价 × 本网关 token 折算出的用量费用。
type DevinLocalCost struct {
	WindowStart    time.Time             `json:"window_start"`
	WindowEnd      time.Time             `json:"window_end"`
	USD            float64               `json:"usd"`
	PricedModels   []string              `json:"priced_models"`
	UnpricedModels []string              `json:"unpriced_models"`
	Models         []DevinLocalCostModel `json:"models"`
}

// DevinLocalCostWindows 按上游用量窗口分别给出折算，口径与 Daily/Weekly 一致：
// Daily 用 DailyResetAt 往前 24h，Weekly 用 WeeklyResetAt 往前 7d，均截至当前。
type DevinLocalCostWindows struct {
	Daily  *DevinLocalCost `json:"daily,omitempty"`
	Weekly *DevinLocalCost `json:"weekly,omitempty"`
}

// devinLocalCostForStats 是纯计算函数：按 priceLookup 给出的官方单价把各模型 token 折算成费用。
// priceLookup 返回 ok=false 的模型记入 UnpricedModels 并跳过（不猜价格）；
// 快照中价格为 0 的免费模型仍视为已计价（计入 PricedModels），费用为 0。
func devinLocalCostForStats(stats []usagestats.ModelStat, priceLookup func(string) (devinPrice, bool)) *DevinLocalCost {
	result := &DevinLocalCost{}
	for _, st := range stats {
		// 明细对所有模型都记，包括未定价模型——它们正是"免费分流"的部分（如 swe-2-1）。
		// Tokens 口径与本站用量展示保持一致：四类 token 全算。
		detail := DevinLocalCostModel{
			Model:    st.Model,
			Requests: st.Requests,
			Tokens:   st.TotalTokens,
		}
		price, ok := priceLookup(st.Model)
		if !ok {
			result.UnpricedModels = append(result.UnpricedModels, st.Model)
			detail.Priced = false
			result.Models = append(result.Models, detail)
			continue
		}
		// 缓存写入（cache_creation）按输入价计：Devin 官方价目只给 input / cached_input / output
		// 三档，缓存写入无独立单价，按惯例归入输入价。
		cost := float64(st.InputTokens)*price.Input/1e6 +
			float64(st.OutputTokens)*price.Output/1e6 +
			float64(st.CacheReadTokens)*price.CachedInput/1e6 +
			float64(st.CacheCreationTokens)*price.Input/1e6
		result.USD += cost
		result.PricedModels = append(result.PricedModels, st.Model)
		detail.Priced = true
		detail.USD = cost
		result.Models = append(result.Models, detail)
	}
	return result
}

// applyDevinQuotaExemptOnly 把"本站折算"限定在官方显示 0 的免费模型。
// 注意：明细对所有模型保留（Requests/Tokens 照常输出），只把金额和折算标记收口——
// 免费模型算钱，付费模型金额清零并标记不参与本站折算，避免两笔账混在一起。
// 是否折算的唯一判据是 devinQuotaExemptModels，官方新增免费模型只改那一处。
func applyDevinQuotaExemptOnly(result *DevinLocalCost) {
	if result == nil {
		return
	}
	result.USD = 0
	result.PricedModels = nil
	result.UnpricedModels = nil
	for i := range result.Models {
		m := &result.Models[i]
		_, exempt := devinQuotaExemptModels[m.Model]
		m.LocalCostApplicable = exempt && m.Priced
		if !exempt {
			m.USD = 0
			continue
		}
		result.USD += m.USD
		if m.Priced {
			result.PricedModels = append(result.PricedModels, m.Model)
		} else {
			result.UnpricedModels = append(result.UnpricedModels, m.Model)
		}
	}
}

// upstreamModelStatsProvider 是按 upstream_model 维度聚合用量的窄接口。
// UsageLogRepository 本身未暴露 GetModelStatsWithFiltersBySource，因此这里对
// 具体仓库实现做类型断言；断言失败即失败关闭，绝不回落到 requested 口径。
type upstreamModelStatsProvider interface {
	GetModelStatsWithFiltersBySource(ctx context.Context, startTime, endTime time.Time, userID, apiKeyID, accountID, groupID int64, requestType *int16, stream *bool, billingType *int8, source string) ([]usagestats.ModelStat, error)
}

// devinLocalCostForWindow 按给定窗口起点/终点查询本网关 upstream 维度用量并折算。
func (s *AccountUsageService) devinLocalCostForWindow(
	ctx context.Context,
	provider upstreamModelStatsProvider,
	accountID int64,
	windowStart, windowEnd time.Time,
) (*DevinLocalCost, error) {
	stats, err := provider.GetModelStatsWithFiltersBySource(ctx, windowStart, windowEnd, 0, 0, accountID, 0, nil, nil, nil, "upstream")
	if err != nil {
		return nil, fmt.Errorf("query upstream model stats: %w", err)
	}
	// stats 中的 Model 已是日志的 upstream_model，直接查表计价即可；
	// 不得再经 account.GetMappedModel 映射，否则会按 requested 名算错价。
	// 所有模型都参与明细统计（用量可见），但只有官方显示 0 的免费模型才折算金额。
	result := devinLocalCostForStats(stats, devinLocalPrices.lookup)
	applyDevinQuotaExemptOnly(result)
	result.WindowStart = windowStart
	result.WindowEnd = windowEnd
	return result, nil
}

// computeDevinLocalCost 按 Daily / Weekly 两个窗口分别折算本站用量费用，
// 口径与用量展示一致（DailyResetAt-24h、WeeklyResetAt-7d，截至当前）。
// 任一窗口查询失败即返回 error，由调用方经 UsageInfo.Error 通道暴露（失败关闭）。
func (s *AccountUsageService) computeDevinLocalCost(ctx context.Context, account *Account, status *DevinAccountStatus) (*DevinLocalCostWindows, error) {
	if s == nil || s.usageLogRepo == nil || account == nil {
		return nil, fmt.Errorf("usage repository or account unavailable")
	}
	provider, ok := s.usageLogRepo.(upstreamModelStatsProvider)
	if !ok {
		return nil, fmt.Errorf("usage repo does not implement upstream model stats")
	}

	now := time.Now().UTC()
	// 窗口起点优先用官方重置时间倒推；缺失时退化为 now 减窗口长度。
	// 只在缺失分支算一次，禁止对 now 双重减（否则窗口长度翻倍）。
	dailyStart := now.Add(-24 * time.Hour)
	if status != nil && status.DailyResetAt != nil {
		dailyStart = status.DailyResetAt.Add(-24 * time.Hour)
	}
	weeklyStart := now.Add(-7 * 24 * time.Hour)
	if status != nil && status.WeeklyResetAt != nil {
		weeklyStart = status.WeeklyResetAt.Add(-7 * 24 * time.Hour)
	}

	daily, err := s.devinLocalCostForWindow(ctx, provider, account.ID, dailyStart, now)
	if err != nil {
		return nil, err
	}
	weekly, err := s.devinLocalCostForWindow(ctx, provider, account.ID, weeklyStart, now)
	if err != nil {
		return nil, err
	}
	return &DevinLocalCostWindows{Daily: daily, Weekly: weekly}, nil
}
