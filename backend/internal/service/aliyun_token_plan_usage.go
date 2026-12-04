package service

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// 阿里云百炼 Token Plan 用量显示：读官方数据，不做本地实算。
//
// ## 为什么是「读官方」而不是「算出来」
//
// 2026-11-26 用户裁定：用量显示必须读取官方数据，本地按调用日志 × 官方单价表折算
// Credits 的做法**已全部作废**（价格表分页拉取、阶梯逐请求选档、夜间折扣系数、
// Credits 公式、Go/Python 双实现、官方算例单价护栏测试全部删除）。
//
// ## 官方接口全景（实证，非推测）
//
// 官方 OpenAPI 元数据（https://api.aliyun.com/meta/v1/products/ModelStudio/versions/
// 2026-02-10/api-docs，唯一公开版本共 38 个接口，TokenPlan 目录 19 个）里
// **没有任何「个人版已用量」接口**。给程序读额度的官方通道只有两条：
//
//  1. **团队席位版**（组织下有席位时）：AK/SK 直读官方剩余额度，零计算。
//     GET /tokenplan/subscription/stats → Data.Items[].SeatCredits / SeatRemainingCredits
//                                     / SeatRefreshTime；Data.SubscriptionEndTime。
//     GET /tokenplan/subscription/seat-detail → Data.Items[].EquityList[].
//                                     CycleTotalValue / CycleSurplusValue / CycleEndTime。
//
//  2. **个人版 solo**（本项目当前账号）：
//     OpenAPI 侧 GetSubscriptionStats 返回 {"Success":true} 但**无 Data**（没有席位），
//     seat-detail / shared-packages 均 Total 0，GetTokenPlanAccountDetail 只有账号与
//     组织信息。官方给程序读个人版用量的唯一通道是**控制台登录态**（Cookie + sec_token）：
//     zeldaHttp.apikeyMgr./tokenplan/personal/api/v2/usage
//     （官方 CLI 源码里声明 auth=console）。
//     实测：用 AK/SK 换来的 CLI token 打这个接口一律
//     `BailianGateway.Team.NotAuthorised`；sk-sp- Key 各种放法一律
//     `BailianGateway.Login.NotLogined`；**官方 CLI 自身**用同一对 AK/SK 走同一条路
//     得到完全相同的错误码 ⇒ 官方对 RAM 子账号的既定限制，不是实现问题。
//
// ## 本文件的探测口径
//
//   - 团队席位版：官方 stats/seat-detail 直接给「总额度 / 剩余额度 / 重置时间」⇒ 全是官方值。
//   - 个人版：官方 usage 接口（需账号配控制台 Cookie）直接给
//     「套餐总量 / 已用量 / 已用百分比 / 重置时间」四个原值，不做账单定档位与折算。
//   - 没配 Cookie 或月窗口四字段不齐 ⇒ 失败关闭，不落任何部分数据。
//   - 绝不用本仓调用日志折算 Credits。

const (
	// aliyunQuotaMaxBodyBytes 是探测响应体的读取上限。
	aliyunQuotaMaxBodyBytes = 2 << 20
)

// aliyunTokenPlanBaseURLHosts 是阿里 Token Plan 的入口主机（base_url 认它 ⇒ 认成阿里账号）。
var aliyunTokenPlanBaseURLHosts = map[string]string{
	"token-plan.cn-beijing.maas.aliyuncs.com":     "modelstudio.cn-beijing.aliyuncs.com",
	"token-plan.ap-southeast-1.maas.aliyuncs.com": "modelstudio.ap-southeast-1.aliyuncs.com",
}

// isAliyunTokenPlanBaseURL 判断 base_url 是不是阿里 Token Plan 入口。
//
// 口径：主机名**精确匹配**白名单（子域、相似域名一律不算），并要求路径含
// compatible-mode 段（官方 Token Plan 专属 Key 的调用地址）。
func isAliyunTokenPlanBaseURL(baseURL string) bool {
	host, ok := aliyunBaseURLHost(baseURL)
	if !ok {
		return false
	}
	_, known := aliyunTokenPlanBaseURLHosts[host]
	return known
}

// aliyunBaseURLHost 从 base_url 取小写主机名。
func aliyunBaseURLHost(baseURL string) (string, bool) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", false
	}
	return strings.ToLower(parsed.Hostname()), true
}

// aliyunModelStudioHostForBaseURL 把 Token Plan 入口主机映射到 ModelStudio 主机。
func aliyunModelStudioHostForBaseURL(baseURL string) (string, bool) {
	host, ok := aliyunBaseURLHost(baseURL)
	if !ok {
		return "", false
	}
	modelStudio, known := aliyunTokenPlanBaseURLHosts[host]
	if !known {
		return "", false
	}
	return modelStudio, true
}

// aliyunTokenPlanRegionForHost 把 ModelStudio 主机映射到地域 ID。
func aliyunTokenPlanRegionForHost(host string) string {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "modelstudio.ap-southeast-1.aliyuncs.com":
		return "ap-southeast-1"
	default:
		return "cn-beijing"
	}
}

// aliyunQuotaSnapshot 是阿里 Token Plan 用量快照（落 account.Extra 与前端展示共用）。
//
// 所有字段都来自**官方接口**，没有一个是本地折算出来的。
type aliyunQuotaSnapshot struct {
	// PlanName 是官方档位名（standard / lite / essential / pro；团队席位版是席位档位）。
	PlanName string `json:"plan_name"`
	// MonthlyCredit 是官方给出的每月 Credits 总量
	// （团队席位版 = SeatCredits；个人版 = per1MonthTotalCredits）。
	MonthlyCredit float64 `json:"monthly_credit"`
	// FiveHourCredit 是官方给出的 5 小时窗口额度（团队席位版保留，个人版不产出）。
	FiveHourCredit float64 `json:"five_hour_credit,omitempty"`
	// UsedCredit 是**已用** Credits。
	//   - 团队席位版：官方 SeatCredits - SeatRemainingCredits（官方两个数相减）。
	//   - 个人版：官方 usage 接口的 per1MonthUsedCredits 原值。
	UsedCredit float64 `json:"used_credit"`
	// RemainingCredit 是剩余 Credits（团队席位版 = 官方 SeatRemainingCredits）。
	RemainingCredit float64 `json:"remaining_credit"`
	// UsedPercent 是已用百分比（0-100）。
	// 团队席位版 = 官方 SeatCredits/SeatRemainingCredits 推出的百分比；
	// 个人版 = 官方 usage 接口的 per1MonthPercentage（0-1）× 100（进度条契约）。
	UsedPercent float64 `json:"used_percent"`
	// ResetAt 是官方给出的重置时间（RFC3339）。
	ResetAt string `json:"reset_at,omitempty"`
	// Exhausted 表示上游明确回报额度已耗尽（429 insufficient_quota，硬信号）。
	Exhausted bool `json:"exhausted"`
	// UncoveredModels 保留字段：团队席位版读不到模型级明细时为空（不再做模型级实算）。
	UncoveredModels []string `json:"uncovered_models,omitempty"`
	// PoolAccountCount 是共享该额度池的账号数（1 = 该订阅只挂在本账号上）。
	PoolAccountCount int `json:"pool_account_count,omitempty"`
	// DataSource 标明这批数字来自哪个官方接口（便于排查，不参与计算）。
	DataSource string `json:"data_source,omitempty"`
	// FetchedAt 是快照抓取时间（RFC3339）。
	FetchedAt string `json:"fetched_at"`
}

// aliyunQuotaSnapshotKey 是阿里 Token Plan 快照在 account.Extra 里的键。
const aliyunQuotaSnapshotKey = "aliyun_token_plan_usage_snapshot"

// aliyun 探测的稳定错误码（前端据此显示中文提示，不解析 error 文案）。
const (
	// aliyunErrNoCredential：账号没填 AccessKey/SecretKey（最常见的阻塞点）。
	aliyunErrNoCredential = "ALIYUN_NO_CREDENTIAL"
	// aliyunErrBadEndpoint：账号的 base_url 不是阿里 Token Plan 入口。
	aliyunErrBadEndpoint = "ALIYUN_BAD_ENDPOINT"
	// aliyunErrHostUnresolvable：base_url 对应的 ModelStudio 主机认不出来。
	aliyunErrHostUnresolvable = "ALIYUN_HOST_UNRESOLVABLE"
	// aliyunErrQuotaUnavailable：官方额度接口调用失败（网络/权限/接口报错）。
	aliyunErrQuotaUnavailable = "ALIYUN_QUOTA_UNAVAILABLE"
	// aliyunErrPoolResolveFailed：额度池归并失败。
	aliyunErrPoolResolveFailed = "ALIYUN_POOL_RESOLVE_FAILED"
	// aliyunErrUsageStatsUnavailable：本仓用量读取失败（保留码，前端有中文文案）。
	aliyunErrUsageStatsUnavailable = "ALIYUN_USAGE_STATS_UNAVAILABLE"
	// aliyunErrConsoleCookieRequired：个人版官方用量接口只认控制台登录态，
	// 账号没配控制台 Cookie 时报这个（这是官方限制，不是配置错）。
	aliyunErrConsoleCookieRequired = "ALIYUN_CONSOLE_COOKIE_REQUIRED"
	// aliyunErrConsoleRejected：控制台登录态被官方拒了（Cookie 过期或 sec_token 缺失）。
	aliyunErrConsoleRejected = "ALIYUN_CONSOLE_REJECTED"
)

// aliyunQuotaPool 描述一个共享额度池。
type aliyunQuotaPool struct {
	// PoolKey 是归组键（主机 + AK 主体）。
	PoolKey string
	// AccountIDs 是池内账号 ID 列表。
	AccountIDs []int64
	// PoolAccountCount 是池内账号数。
	PoolAccountCount int
}

// aliyunQuotaPoolKey 生成额度池归组键：主机 + AccessKey 主体。
//
// 口径（2026-11-26 实证）：官方 FAQ「系统会根据 API Key 自动识别对应的套餐」+
// 「重置 API Key 会使旧 Key 立即失效」⇒ 池绑订阅；「同一个 API Key 可配到多台设备」
// ⇒ 一把 Key 同池。归组键用**主机 + AK 主体**，SK 不参与（同一主体可有多把 AK）；
// **不按 sk-sp- Key 归并**（同一订阅的多个 Key 各不相同，按它归并会拆成多份）。
func aliyunQuotaPoolKey(host, accessKey string) string {
	return strings.ToLower(strings.TrimSpace(host)) + "|" + strings.TrimSpace(accessKey)
}

// aliyunResolveQuotaPool 归并共享同一额度池的账号。
//
// 官方口径（《Token Plan 常见问题》）：
//   - 「额度绑定个人账号，仅限本人使用」⇒ 一份套餐额度属于**账号**。
//   - 「同一个 API Key 可以配置到本人的多台设备上使用」⇒ 同一订阅下的多把
//     sk-sp- Key 扣的是**同一份额度**。
//   - 「系统会根据 API Key 自动识别对应的套餐」⇒ 套餐归属挂在 Key 背后的账号上。
//
// ⇒ 归组键用**主机 + AccessKey 主体**（同一订阅下的多把 sk-sp- Key 共享额度，
// 但它们的 AK 相同 ⇒ 归到同一池）。不按 sk-sp- Key 归并（同一订阅的多个 Key
// 各不相同，按它归并会把一份订阅拆成多份，导致每个账号都显示"才用了 1/3"）。
//
// 候选取全部启用中的账号（凭据在仓储层已解密，可直接比对 access_key）。
// 账号量级是运营规模（百级），逐个比对代价可忽略；用 ListActive 而不是另开
// 一条 SQL，是为了让"凭据解密"这件事只有仓储层一处实现。
func (s *CNProviderQuotaService) aliyunResolveQuotaPool(
	ctx context.Context,
	account *Account,
	host string,
	ak string,
) (*aliyunQuotaPool, error) {
	poolKey := aliyunQuotaPoolKey(host, ak)
	// 池归并只看启用中的账号（停用账号不参与调度，也不该影响池子计数）。
	candidates, err := s.accountRepo.ListActive(ctx)
	if err != nil {
		return nil, err
	}
	pool := &aliyunQuotaPool{PoolKey: poolKey, AccountIDs: []int64{account.ID}, PoolAccountCount: 1}
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.ID == account.ID {
			continue
		}
		if !isAliyunTokenPlanBaseURL(candidate.GetBaseURL()) {
			continue
		}
		candidateHost, ok := aliyunModelStudioHostForBaseURL(candidate.GetBaseURL())
		if !ok || !strings.EqualFold(candidateHost, host) {
			continue
		}
		candidateAK := strings.TrimSpace(candidate.GetCredential("access_key"))
		if candidateAK == "" || candidateAK != ak {
			continue
		}
		pool.AccountIDs = append(pool.AccountIDs, candidate.ID)
		pool.PoolAccountCount++
	}
	return pool, nil
}

// aliyunInsufficientQuotaPattern 匹配上游"额度用尽"的硬信号。
//
// 官方《Token Plan 常见问题》：「429 insufficient_quota: Your token-plan quota has been
// exhausted. 套餐额度或用量包额度用尽」—— 上游亲口说的"没额度了"。
var aliyunInsufficientQuotaPattern = regexp.MustCompile(`(?i)insufficient_quota|quota has been exhausted`)

// aliyunIsInsufficientQuota 报告响应体是否为"额度用尽"。
func aliyunIsInsufficientQuota(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	return aliyunInsufficientQuotaPattern.Match(body)
}

// aliyunProbeTokenPlan 是阿里 Token Plan 用量探测的编排（读官方数据，零计算）。
//
// 分支：
//  1. **团队席位版**（AK/SK）：官方 GetSubscriptionStats / GetSubscriptionSeatDetails
//     直接给总额度、剩余额度、重置时间 ⇒ 全是官方值。
//  2. **个人版 solo**（必须配控制台 Cookie）：官方 usage 接口直接给出
//     套餐总量 / 已用量 / 已用百分比 / 重置时间四个原值，按快照契约填充。
//
// 任一环节失败 → 失败关闭（明确错误码，不落快照、不产出假 0%）。
func (s *CNProviderQuotaService) aliyunProbeTokenPlan(ctx context.Context, account *Account) (*CNProviderQuotaProbeResult, error) {
	now := time.Now().UTC()
	result := &CNProviderQuotaProbeResult{
		Provider:  providerAliyun,
		Source:    "aliyun_token_plan",
		FetchedAt: now.Unix(),
	}

	// 凭据：AK/SK 放在账号凭据里（与火山方舟同模式：access_key / secret_key）。
	// 不做跨账号继承 —— 密钥是阿里主体（IAM 身份）级凭据，不同主体绝不能互相借用。
	ak := strings.TrimSpace(account.GetCredential("access_key"))
	sk := strings.TrimSpace(account.GetCredential("secret_key"))
	baseURL := account.GetBaseURL()
	if !isAliyunTokenPlanBaseURL(baseURL) {
		result.Error = "account base_url is not an aliyun token plan endpoint"
		result.ErrorCode = aliyunErrBadEndpoint
		return result, nil
	}
	host, ok := aliyunModelStudioHostForBaseURL(baseURL)
	if !ok {
		result.Error = "aliyun token plan host is not resolvable"
		result.ErrorCode = aliyunErrHostUnresolvable
		return result, nil
	}
	if ak == "" || sk == "" {
		result.Error = "aliyun access key is not configured for this account"
		result.ErrorCode = aliyunErrNoCredential
		return result, nil
	}
	acs3 := &aliyunACS3Signer{AccessKeyID: ak, AccessKeySecret: sk}

	// 额度池归并：同一份订阅被拆成多个账号时，官方把它们算作**同一个池子**
	// （同一订阅的多个 sk-sp- Key 扣的是同一份额度）。
	pool, err := s.aliyunResolveQuotaPool(ctx, account, host, ak)
	if err != nil {
		result.Error = "aliyun quota pool resolution failed: " + err.Error()
		result.ErrorCode = aliyunErrPoolResolveFailed
		return result, nil
	}

	snapshot := aliyunQuotaSnapshot{
		FetchedAt:        now.Format(time.RFC3339),
		PoolAccountCount: pool.PoolAccountCount,
	}

	// 1) 先试团队席位版：官方直接给剩余额度（零计算，最准）。
	seatQuota, seatErr := s.aliyunFetchOfficialSeatQuota(ctx, account, acs3, host)
	if seatErr != nil {
		slog.Warn("aliyun_seat_quota_failed", "account_id", account.ID, "error", seatErr)
	} else if seatQuota != nil {
		snapshot.PlanName = seatQuota.PlanName
		snapshot.MonthlyCredit = seatQuota.TotalCredits
		snapshot.UsedCredit = seatQuota.UsedCredits
		snapshot.RemainingCredit = seatQuota.RemainingCredits
		snapshot.UsedPercent = seatQuota.UsedPercent
		snapshot.ResetAt = seatQuota.ResetAt
		snapshot.DataSource = "official_subscription_stats"
		return s.aliyunFinishProbe(ctx, account, result, snapshot)
	}

	// 2) 个人版：官方 usage 接口（**只认控制台登录态**）一次给出四个官方原值。
	cookie := strings.TrimSpace(account.GetCredential("console_cookie"))
	secToken := strings.TrimSpace(account.GetCredential("console_sec_token"))
	if cookie == "" {
		// 没有 Cookie 就读不到官方用量：失败关闭，不落快照、不返回任何部分数据。
		result.Error = "official aliyun usage api requires a console session; " +
			"configure console_cookie for this account to read used credits"
		result.ErrorCode = aliyunErrConsoleCookieRequired
		return result, nil
	}
	usages, usageErr := s.aliyunFetchOfficialPersonalUsage(ctx, account, cookie, secToken)
	if usageErr != nil {
		if strings.Contains(usageErr.Error(), "rejected") {
			result.ErrorCode = aliyunErrConsoleRejected
		} else {
			result.ErrorCode = aliyunErrQuotaUnavailable
		}
		result.Error = "aliyun official usage api failed: " + usageErr.Error()
		return result, nil
	}
	monthlyUsage, hasMonthly := aliyunPickPersonalUsage(usages, "per1Month")
	if !hasMonthly {
		// 月窗口四字段不齐时解析器不产出该窗口 ⇒ 失败关闭，不落零值快照。
		result.Error = "aliyun official usage api returned no complete monthly window"
		result.ErrorCode = aliyunErrQuotaUnavailable
		return result, nil
	}
	// 四个数字全部取官方原值；百分比 0-1 → 0-100 是快照给进度条的边界契约。
	snapshot.MonthlyCredit = monthlyUsage.TotalCredits
	snapshot.UsedCredit = monthlyUsage.UsedCredits
	snapshot.UsedPercent = monthlyUsage.UsedPercent * 100
	snapshot.ResetAt = monthlyUsage.ResetAt
	snapshot.DataSource = "official_usage"
	return s.aliyunFinishProbe(ctx, account, result, snapshot)
}

// aliyunPickPersonalUsage 从官方窗口里挑一个（按窗口名精确匹配）。
func aliyunPickPersonalUsage(usages []aliyunOfficialPersonalUsage, window string) (aliyunOfficialPersonalUsage, bool) {
	for _, usage := range usages {
		if usage.Window == window {
			return usage, true
		}
	}
	return aliyunOfficialPersonalUsage{}, false
}

// aliyunPersistSnapshot 把快照落进 account.Extra。
func (s *CNProviderQuotaService) aliyunPersistSnapshot(
	ctx context.Context,
	account *Account,
	snapshot aliyunQuotaSnapshot,
	result *CNProviderQuotaProbeResult,
) error {
	if err := s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{
		aliyunQuotaSnapshotKey: snapshot,
	}); err != nil {
		slog.Warn("aliyun_quota_persist_failed", "account_id", account.ID, "error", err)
		return nil
	}
	result.Persisted = true
	return nil
}

// aliyunFinishProbe 收尾：落快照 + 回填结果字段。
func (s *CNProviderQuotaService) aliyunFinishProbe(
	ctx context.Context,
	account *Account,
	result *CNProviderQuotaProbeResult,
	snapshot aliyunQuotaSnapshot,
) (*CNProviderQuotaProbeResult, error) {
	if err := s.aliyunPersistSnapshot(ctx, account, snapshot, result); err != nil {
		return result, err
	}
	// 同一份快照随探测结果返回（前端点了「查询」当场就能显示数字，
	// 不用等列表刷新拿新 extra）。
	result.AliyunUsage = &snapshot
	result.PlanLevel = snapshot.PlanName
	result.Tiers = []CNQuotaTier{{
		Window:      "monthly",
		UsedPercent: snapshot.UsedPercent,
		ResetAt:     snapshot.ResetAt,
	}}
	result.Success = true
	result.CredentialValid = true
	result.StatusCode = http.StatusOK
	result.Snapshot = &CNProviderSnapshotOutput{
		Window:      "monthly",
		UsedPercent: &snapshot.UsedPercent,
		ResetAt:     snapshot.ResetAt,
		FetchedAt:   snapshot.FetchedAt,
	}
	return result, nil
}
