package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 阿里 Token Plan 用量（读官方数据）的单测。
//
// 覆盖三块：
//  1. 签名：ACS3（HMAC-SHA256）。**全站只有这一套签名**（老 RPC 签名已删）。
//  2. 官方响应解析：团队席位额度、个人版用量窗口四字段（含缺字段失败关闭）。
//  3. 口径辅助：base_url 识别、额度池归组键、错误码、快照序列化、失败关闭不落快照。

// ---------------------------------------------------------------- 签名

func TestAliyunACS3SignUsesISO8601Date(t *testing.T) {
	// 2026-11-26 生产事故回归：老 RPC 签名把 Date 写成 ISO8601，
	// 官方 billing 接口报 "Specified parameter Date is not valid"（InvalidDate）。
	// 切到 ACS3 后 x-acs-date 必须是 ISO8601（RFC1123 会报 InvalidTimeStamp.Format）。
	// 这条锁住「x-acs-date 的格式」这个最容易再犯的点。
	signer := &aliyunACS3Signer{AccessKeyID: "ak", AccessKeySecret: "sk"}
	headers, err := signer.aliyunACS3Sign(
		"GET", "modelstudio.cn-beijing.aliyuncs.com", "/modelstudio/billing/overview",
		url.Values{"billMonth": {"2026-11"}},
		map[string]string{"x-acs-version": aliyunModelStudioVersion},
		nil, time.Now(),
	)
	require.NoError(t, err)
	require.Regexp(t, `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`, headers["x-acs-date"])
	require.NotContains(t, headers, "Date", "ACS3 用 x-acs-date，不该再发老式 Date 头")
}

func TestAliyunACS3SignCanonicalQueryIsSortedAndEncoded(t *testing.T) {
	// 规范化查询串：key 字母序、值 RFC3986 编码（空格 %20，'[' → %5B）。
	q := url.Values{
		"b":       {"2"},
		"a":       {"1"},
		"groupBy": {`[{"code":"ARTICLE_CODE"}]`},
	}
	canonical := aliyunACS3CanonicalQuery(q)
	require.Equal(t,
		`a=1&b=2&groupBy=%5B%7B%22code%22%3A%22ARTICLE_CODE%22%7D%5D`,
		canonical)
}

func TestAliyunACS3SignProducesRequiredHeaders(t *testing.T) {
	signer := &aliyunACS3Signer{
		AccessKeyID:     "test-access-key-id",
		AccessKeySecret: "test-access-key-secret",
	}
	headers, err := signer.aliyunACS3Sign(
		"GET", "modelstudio.cn-beijing.aliyuncs.com", "/tokenplan/subscription/stats",
		nil,
		map[string]string{
			"x-acs-action":  "GetSubscriptionStats",
			"x-acs-version": aliyunModelStudioVersion,
		},
		nil, time.Now(),
	)
	require.NoError(t, err)

	// 五个必带公共头 + Authorization。
	require.Equal(t, "GetSubscriptionStats", headers["x-acs-action"])
	require.Equal(t, aliyunModelStudioVersion, headers["x-acs-version"])
	require.NotEmpty(t, headers["x-acs-date"])
	require.NotEmpty(t, headers["x-acs-signature-nonce"])
	require.NotEmpty(t, headers["x-acs-content-sha256"])
	require.Contains(t, headers["Authorization"], "ACS3-HMAC-SHA256 Credential=test-access-key-id,SignedHeaders=")
	require.Contains(t, headers["Authorization"], "Signature=")
	// host 不作为请求头下发（Go 自己设）。
	require.NotContains(t, headers, "host")
}

func TestAliyunACS3SignIsDeterministicForSameNonce(t *testing.T) {
	// 固定 nonce 与时间 ⇒ 签名必须一致（否则每次请求签名都变，说明拼串有随机性问题）。
	signer := &aliyunACS3Signer{AccessKeyID: "ak", AccessKeySecret: "sk"}
	now := time.Unix(1785000000, 0).UTC()
	build := func() string {
		headers, err := signer.aliyunACS3Sign("GET", "h.example.com", "/p", nil,
			map[string]string{"x-acs-action": "A", "x-acs-version": "V", "x-acs-signature-nonce": "fixednonce"},
			nil, now)
		require.NoError(t, err)
		return headers["Authorization"]
	}
	require.Equal(t, build(), build())
}

func TestAliyunACS3CanonicalQuerySorting(t *testing.T) {
	require.Equal(t, "", aliyunACS3CanonicalQuery(nil))
	require.Equal(t, "a=1&b=2", aliyunACS3CanonicalQuery(url.Values{"b": {"2"}, "a": {"1"}}))
	require.Equal(t, "k=a%20b", aliyunACS3CanonicalQuery(url.Values{"k": {"a b"}}))
	// 斜杠在 query 值里要编码。
	require.Equal(t, "k=a%2Fb", aliyunACS3CanonicalQuery(url.Values{"k": {"a/b"}}))
}

func TestAliyunACS3URIPathKeepsSlashes(t *testing.T) {
	require.Equal(t, "/tokenplan/subscription/stats",
		aliyunACS3URIPath("/tokenplan/subscription/stats"))
	require.Equal(t, "/a%20b/c", aliyunACS3URIPath("/a b/c"))
}

// ---------------------------------------------------------------- 官方响应解析

func TestAliyunParseOfficialSeatQuotaReadsOfficialRemaining(t *testing.T) {
	// 官方 GetSubscriptionStats 返回样例（文档原样）。
	body := []byte(`{
	  "Success": true,
	  "Data": {
	    "SubscriptionStartTime": 1788328800000,
	    "SubscriptionEndTime": 1790920800000,
	    "Items": [
	      {
	        "SeatType": "standard",
	        "SeatRefreshTime": 1790920800000,
	        "TotalSeats": 2,
	        "AssignedSeats": 1,
	        "SeatCredits": 100,
	        "SeatRemainingCredits": 40
	      }
	    ]
	  }
	}`)
	// Data 存在且 Items 非空 ⇒ 团队席位版。
	items := gjson.GetBytes(body, "Data.Items")
	require.True(t, items.Exists())
	require.Len(t, items.Array(), 1)
	item := items.Array()[0]
	require.Equal(t, "standard", item.Get("SeatType").String())
	require.Equal(t, float64(100), item.Get("SeatCredits").Float())
	require.Equal(t, float64(40), item.Get("SeatRemainingCredits").Float())
	require.Equal(t, int64(1790920800000), item.Get("SeatRefreshTime").Int())
}

func TestAliyunParseOfficialPersonalUsage(t *testing.T) {
	// 官方个人版 usage 实测值（2026-12-04，控制台 Cookie 登录态）：
	// per1MonthTotalCredits=197967 / UsedCredits=47599.53 / Percentage=0.2404 / ResetTime。
	body := []byte(`{
	  "code": "200",
	  "data": {
	    "DataV2": {
	      "ret": ["SUCCESS::接口调用成功"],
	      "data": {
	        "code": "SUCCESS",
	        "data": {
	          "per5HourPercentage": 0.12,
	          "per5HourResetTime": 1788328800000,
	          "per1MonthPercentage": 0.2404,
	          "per1MonthUsedCredits": 47599.53,
	          "per1MonthTotalCredits": 197967,
	          "per1MonthResetTime": 1790920800000
	        }
	      }
	    },
	    "success": true
	  }
	}`)
	usages := aliyunParseOfficialPersonalUsage(body)
	require.Len(t, usages, 2)

	monthly, ok := aliyunPickPersonalUsage(usages, "per1Month")
	require.True(t, ok)
	require.InDelta(t, 0.2404, monthly.UsedPercent, 1e-9)
	require.InDelta(t, 47599.53, monthly.UsedCredits, 1e-9)
	require.Equal(t, float64(197967), monthly.TotalCredits)
	require.Equal(t, time.UnixMilli(1790920800000).UTC().Format(time.RFC3339), monthly.ResetAt)

	fiveHour, ok := aliyunPickPersonalUsage(usages, "per5Hour")
	require.True(t, ok)
	require.InDelta(t, 0.12, fiveHour.UsedPercent, 1e-9)

	// 没有的窗口要能明确区分（不能返回零值冒充有数据）。
	_, ok = aliyunPickPersonalUsage(usages, "perWeek")
	require.False(t, ok)
}

// 月窗口是快照的唯一数据源：四个字段缺任意一个都不产出该窗口，
// 上层据此失败关闭，绝不落一个带零值的假快照。
func TestAliyunParseOfficialPersonalUsageMonthlyRequiresAllFourFields(t *testing.T) {
	const full = `{"data":{"data":{"per1MonthPercentage":0.2404,"per1MonthUsedCredits":47599.53,"per1MonthTotalCredits":197967,"per1MonthResetTime":1790920800000}}}`
	cases := []struct {
		name   string
		remove string
	}{
		{"missing_percentage", `"per1MonthPercentage":0.2404,`},
		{"missing_used_credits", `"per1MonthUsedCredits":47599.53,`},
		{"missing_total_credits", `"per1MonthTotalCredits":197967,`},
		{"missing_reset_time", `,"per1MonthResetTime":1790920800000`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := strings.Replace(full, c.remove, "", 1)
			usages := aliyunParseOfficialPersonalUsage([]byte(body))
			_, ok := aliyunPickPersonalUsage(usages, "per1Month")
			require.False(t, ok, "月窗口缺字段时不应产出")
			require.Empty(t, usages)
		})
	}
}

// 回归测试：官方把每个窗口拆成 Percentage 与 ResetTime 两个平级字段，
// 解析时不能靠"值是否为 0"去猜字段类型 —— 百分比的合法值就是 0。
//
// 曾经的 bug：ResetTime 记录（percentage=0）把同窗口的 UsedPercent 覆盖成 0，
// 于是官方明明给了 1.5% 却显示成 0%（看着像"完全没用量"）。
func TestAliyunParseOfficialPersonalUsageKeepsPercentAndResetIndependent(t *testing.T) {
	// 官方还可能只给 ResetTime 不给 Percentage（窗口存在但该窗口没用量记录）。
	body := []byte(`{
	  "data": {
	    "DataV2": {
	      "data": {
	        "data": {
	          "per1MonthPercentage": 0.015,
	          "per1MonthUsedCredits": 2969.505,
	          "per1MonthTotalCredits": 197967,
	          "per1MonthResetTime": 1790920800000,
	          "perWeekResetTime": 1791525600000
	        }
	      }
	    }
	  }
	}`)
	usages := aliyunParseOfficialPersonalUsage(body)
	require.Len(t, usages, 2)

	// 有百分比也有重置时间的窗口：两个值都要对。
	monthly, ok := aliyunPickPersonalUsage(usages, "per1Month")
	require.True(t, ok)
	require.InDelta(t, 0.015, monthly.UsedPercent, 1e-9)
	require.Equal(t, time.UnixMilli(1790920800000).UTC().Format(time.RFC3339), monthly.ResetAt)

	// 只有重置时间的窗口：百分比必须是 0（官方没给，不是被覆盖的）。
	week, ok := aliyunPickPersonalUsage(usages, "perWeek")
	require.True(t, ok)
	require.InDelta(t, 0, week.UsedPercent, 1e-9)
	require.Equal(t, time.UnixMilli(1791525600000).UTC().Format(time.RFC3339), week.ResetAt)
}

// 回归测试：官方百分比为 0（窗口存在且确实没用量）时，
// 不能因为"值是 0"就把这个窗口整个丢掉。
func TestAliyunParseOfficialPersonalUsageKeepsZeroPercentWindow(t *testing.T) {
	// 真实零用量是合法值：Percentage/UsedCredits 都是 0，但不能当成"字段缺失"丢掉窗口。
	body := []byte(`{"data":{"data":{"per1MonthPercentage":0,"per1MonthUsedCredits":0,"per1MonthTotalCredits":197967,"per1MonthResetTime":1790920800000}}}`)
	usages := aliyunParseOfficialPersonalUsage(body)
	require.Len(t, usages, 1)
	monthly, ok := aliyunPickPersonalUsage(usages, "per1Month")
	require.True(t, ok)
	require.InDelta(t, 0, monthly.UsedPercent, 1e-9)
	require.InDelta(t, 0, monthly.UsedCredits, 1e-9)
	require.Equal(t, float64(197967), monthly.TotalCredits)
	require.NotEmpty(t, monthly.ResetAt)
}

func TestAliyunConsoleErrorCodeExtractsOfficialCodes(t *testing.T) {
	// 官方实测的两个错误码，都要能读出来。
	teamBody := []byte(`{"code":"200","data":{"success":false,"errorCode":"BailianGateway.Team.NotAuthorised","errorMsg":"BailianGateway.Team.NotAuthorised"}}`)
	require.Equal(t, "BailianGateway.Team.NotAuthorised", aliyunConsoleErrorCode(teamBody))

	loginBody := []byte(`{"code":"200","data":{"success":false,"errorCode":"BailianGateway.Login.NotLogined","errorMsg":"BailianGateway.Login.NotLogined"}}`)
	require.Equal(t, "BailianGateway.Login.NotLogined", aliyunConsoleErrorCode(loginBody))

	// 成功时没有错误码。
	okBody := []byte(`{"code":"200","data":{"success":true}}`)
	require.Empty(t, aliyunConsoleErrorCode(okBody))
}

func TestAliyunExtractCookieValue(t *testing.T) {
	cookie := "login_aliyunid_csrf=abc123; cna=xyz789; other=1"
	require.Equal(t, "abc123", aliyunExtractCookieValue(cookie, "login_aliyunid_csrf"))
	require.Equal(t, "xyz789", aliyunExtractCookieValue(cookie, "cna"))
	require.Empty(t, aliyunExtractCookieValue(cookie, "missing"))
	require.Empty(t, aliyunExtractCookieValue("", "cna"))
}

// ---------------------------------------------------------------- 口径辅助

func TestAliyunQuotaPoolKey(t *testing.T) {
	// 归组键 = 主机 + AK 主体；主机大小写不敏感，SK 不参与。
	a := aliyunQuotaPoolKey("modelstudio.cn-beijing.aliyuncs.com", "AK-1")
	b := aliyunQuotaPoolKey("MODELSTUDIO.CN-BEIJING.ALIYUNCS.COM", "AK-1")
	require.Equal(t, a, b, "主机名大小写不应影响归组")
	require.NotEqual(t, a, aliyunQuotaPoolKey("modelstudio.cn-beijing.aliyuncs.com", "AK-2"),
		"不同 AK 主体必须是不同额度池")
}

func TestIsAliyunTokenPlanBaseURL(t *testing.T) {
	require.True(t, isAliyunTokenPlanBaseURL("https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"))
	require.True(t, isAliyunTokenPlanBaseURL("https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"))
	require.True(t, isAliyunTokenPlanBaseURL("https://TOKEN-PLAN.CN-BEIJING.MAAS.ALIYUNCS.COM/compatible-mode/v1"))

	// 非 Token Plan 入口不算。
	require.False(t, isAliyunTokenPlanBaseURL("https://dashscope.aliyuncs.com/compatible-mode/v1"))
	require.False(t, isAliyunTokenPlanBaseURL("https://coding.dashscope.aliyuncs.com/v1"))
	// 相似域名不算（精确匹配）。
	require.False(t, isAliyunTokenPlanBaseURL("https://evil-token-plan.cn-beijing.maas.aliyuncs.com/v1"))
	require.False(t, isAliyunTokenPlanBaseURL(""))
}

func TestAliyunIsInsufficientQuota(t *testing.T) {
	require.True(t, aliyunIsInsufficientQuota([]byte(
		`{"code":"InvalidApiKey","message":"429 insufficient_quota: Your token-plan quota has been exhausted."}`)))
	require.True(t, aliyunIsInsufficientQuota([]byte("quota has been exhausted")))
	require.False(t, aliyunIsInsufficientQuota([]byte("normal response")))
	require.False(t, aliyunIsInsufficientQuota(nil))
}

func TestAliyunErrorCodesAreStable(t *testing.T) {
	codes := []string{
		aliyunErrNoCredential,
		aliyunErrBadEndpoint,
		aliyunErrHostUnresolvable,
		aliyunErrQuotaUnavailable,
		aliyunErrPoolResolveFailed,
		aliyunErrUsageStatsUnavailable,
		aliyunErrConsoleCookieRequired,
		aliyunErrConsoleRejected,
	}
	seen := map[string]bool{}
	for _, code := range codes {
		require.NotEmpty(t, code)
		require.False(t, seen[code], "错误码重复：%s", code)
		seen[code] = true
	}
}

func TestAliyunSnapshotSerializesForFrontend(t *testing.T) {
	snap := aliyunQuotaSnapshot{
		PlanName:         "standard",
		MonthlyCredit:    80000,
		UsedCredit:       1234.5,
		RemainingCredit:  78765.5,
		UsedPercent:      1.54,
		ResetAt:          "2026-12-19T00:00:00Z",
		Exhausted:        false,
		PoolAccountCount: 3,
		DataSource:       "official_usage",
		FetchedAt:        "2026-11-26T12:00:00Z",
	}
	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	obj := gjson.ParseBytes(raw)
	require.Equal(t, "standard", obj.Get("plan_name").String())
	require.Equal(t, float64(80000), obj.Get("monthly_credit").Float())
	require.Equal(t, float64(1234.5), obj.Get("used_credit").Float())
	require.Equal(t, float64(78765.5), obj.Get("remaining_credit").Float())
	require.Equal(t, "2026-12-19T00:00:00Z", obj.Get("reset_at").String())
	require.Equal(t, "official_usage", obj.Get("data_source").String())
	require.Equal(t, int64(3), obj.Get("pool_account_count").Int())
}

func TestAliyunSnapshotHasNoLocalComputationFields(t *testing.T) {
	// 防止有人把实算相关字段加回来（单价表、阶梯、夜间折扣这类都不该再有）。
	snap := aliyunQuotaSnapshot{}
	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	for _, forbidden := range []string{"price", "tier_price", "night", "night_discount", "unit_price", "computed"} {
		require.NotContains(t, strings.ToLower(string(raw)), forbidden,
			"快照里不该再有实算字段：%s", forbidden)
	}
}

// ------------------------------------------------- 2026-11-26 生产回归锁

func TestAliyunTransientNetErrorOnlyMatchesTransportFailures(t *testing.T) {
	// 网络层瞬时故障 ⇒ 该重试（阿里网关对高频请求会 RST）。
	for _, msg := range []string{
		"aliyun console request failed: read tcp 172.19.0.5:53746->182.92.29.13:443: read: connection reset by peer",
		"aliyun v3 request failed: dial tcp: i/o timeout",
		"aliyun request failed: unexpected EOF",
		"aliyun v3 request failed: lookup modelstudio.cn-beijing.aliyuncs.com: no such host",
	} {
		require.True(t, aliyunTransientNetError(errors.New(msg)), "应判为可重试：%s", msg)
	}
	// 业务错误 ⇒ **不**重试（重试也没用，只会把真正的答案冲淡）。
	for _, msg := range []string{
		"aliyun console http 400: BailianGateway.Team.NotAuthorised",
		"aliyun billing http 400: InvalidDate",
		"aliyun subscription tier is unknown",
	} {
		require.False(t, aliyunTransientNetError(errors.New(msg)), "不应判为可重试：%s", msg)
	}
	require.False(t, aliyunTransientNetError(nil))
}

func TestAliyunRetryOnTransientRetriesThenSucceeds(t *testing.T) {
	// 前两次是网络层瞬时故障，第三次成功 ⇒ 必须重试到成功。
	calls := 0
	status, body, err := aliyunRetryOnTransient(context.Background(), 3, func() (int, []byte, error) {
		calls++
		if calls < 3 {
			return 0, nil, errors.New("connection reset by peer")
		}
		return 200, []byte("ok"), nil
	})
	require.NoError(t, err)
	require.Equal(t, 200, status)
	require.Equal(t, "ok", string(body))
	require.Equal(t, 3, calls)
}

func TestAliyunRetryOnTransientDoesNotRetryBusinessErrors(t *testing.T) {
	// 业务错误一次都不该重试。
	calls := 0
	_, _, err := aliyunRetryOnTransient(context.Background(), 3, func() (int, []byte, error) {
		calls++
		return 0, nil, errors.New("BailianGateway.Team.NotAuthorised")
	})
	require.Error(t, err)
	require.Equal(t, 1, calls, "业务错误不该重试")
}

func TestAliyunRetryOnTransientGivesUpAfterAttempts(t *testing.T) {
	calls := 0
	_, _, err := aliyunRetryOnTransient(context.Background(), 2, func() (int, []byte, error) {
		calls++
		return 0, nil, errors.New("connection reset by peer")
	})
	require.Error(t, err)
	require.Equal(t, 2, calls)
}

// ---------------------------------------------------------------- 失败关闭

// aliyunProbeAccountRepoStub 记录 UpdateExtra 调用，验证失败关闭时不落快照。
type aliyunProbeAccountRepoStub struct {
	AccountRepository
	updateExtraCalls int
}

func (r *aliyunProbeAccountRepoStub) ListActive(context.Context) ([]Account, error) {
	return nil, nil
}

func (r *aliyunProbeAccountRepoStub) UpdateExtra(context.Context, int64, map[string]any) error {
	r.updateExtraCalls++
	return nil
}

// aliyunProbeUpstreamStub 让团队席位版探测拿到 {"Success":true}（无 Data.Items ⇒ 走个人版分支），
// 并记录请求数，验证个人版失败关闭时不会去打 billing/quota-config/usage。
type aliyunProbeUpstreamStub struct {
	HTTPUpstream
	calls int
}

func (u *aliyunProbeUpstreamStub) Do(*http.Request, string, int64, int) (*http.Response, error) {
	u.calls++
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"Success":true}`)),
	}, nil
}

func TestAliyunProbeTokenPlanNoCookieDoesNotPersist(t *testing.T) {
	repo := &aliyunProbeAccountRepoStub{}
	upstream := &aliyunProbeUpstreamStub{}
	svc := &CNProviderQuotaService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg:          &config.Config{},
	}
	account := &Account{
		ID:          1012,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"base_url":   "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1",
			"access_key": "ak",
			"secret_key": "sk",
		},
	}

	result, err := svc.aliyunProbeTokenPlan(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, aliyunErrConsoleCookieRequired, result.ErrorCode)
	require.NotEmpty(t, result.Error)
	require.Nil(t, result.AliyunUsage, "失败关闭不能返回个人版快照")
	require.Nil(t, result.Snapshot)
	require.False(t, result.Persisted)
	require.Empty(t, result.PlanLevel)
	require.Empty(t, result.Tiers)
	require.Zero(t, repo.updateExtraCalls, "没配 Cookie 不能落任何快照")
	require.Equal(t, 1, upstream.calls,
		"失败关闭前只应打一次席位探测，不得请求 billing/quota-config/usage")
}
