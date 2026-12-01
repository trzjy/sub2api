package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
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
//  2. 官方响应解析：团队席位额度、个人版档位配额表、个人版用量窗口。
//  3. 口径辅助：base_url 识别、额度池归组键、订阅月区间、错误码、快照序列化。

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

func TestAliyunParseOfficialTierQuotaTable(t *testing.T) {
	// 官方 quota-config 实测响应（原样）。
	body := []byte(`{
	  "code": "200",
	  "data": {
	    "DataV2": {
	      "ret": ["SUCCESS::接口调用成功"],
	      "data": {
	        "msg": "Success.",
	        "code": "SUCCESS",
	        "data": {
	          "standard": { "five_hour": 3000.0, "monthly": 80000.0 },
	          "addon_quota": { "extrabundle": 20000.0 },
	          "lite": { "five_hour": 700.0, "monthly": 20000.0 },
	          "pro": { "five_hour": 12000.0, "monthly": 200000.0 },
	          "essential": { "five_hour": 1800.0, "monthly": 45000.0 }
	        }
	      }
	    },
	    "success": true
	  }
	}`)
	table := aliyunParseOfficialTierQuotaTable(body)
	require.Len(t, table, 5)

	standard, ok := aliyunTierQuotaByName(table, "standard")
	require.True(t, ok)
	require.Equal(t, float64(80000), standard.MonthlyCredits)
	require.Equal(t, float64(3000), standard.FiveHourCredits)

	// Standard 档官方 monthly=80000，与账单 139 元套餐完全对应（档位识别口径正确）。
	lite, ok := aliyunTierQuotaByName(table, "lite")
	require.True(t, ok)
	require.Equal(t, float64(20000), lite.MonthlyCredits)

	addon, ok := aliyunTierQuotaByName(table, "addon_quota")
	require.True(t, ok)
	require.Equal(t, float64(20000), addon.AddonCredits)
}

func TestAliyunParseOfficialPersonalUsage(t *testing.T) {
	// 官方个人版 usage 返回的字段族：per{N}{Hour|Day|Week|Month}Percentage + ...ResetTime。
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
	          "per1MonthPercentage": 0.34,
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
	require.InDelta(t, 0.34, monthly.UsedPercent, 1e-9)
	require.Equal(t, time.UnixMilli(1790920800000).UTC().Format(time.RFC3339), monthly.ResetAt)

	fiveHour, ok := aliyunPickPersonalUsage(usages, "per5Hour")
	require.True(t, ok)
	require.InDelta(t, 0.12, fiveHour.UsedPercent, 1e-9)

	// 没有的窗口要能明确区分（不能返回零值冒充有数据）。
	_, ok = aliyunPickPersonalUsage(usages, "perWeek")
	require.False(t, ok)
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
	body := []byte(`{"data":{"data":{"per1MonthPercentage":0,"per1MonthResetTime":1790920800000}}}`)
	usages := aliyunParseOfficialPersonalUsage(body)
	require.Len(t, usages, 1)
	monthly, ok := aliyunPickPersonalUsage(usages, "per1Month")
	require.True(t, ok)
	require.InDelta(t, 0, monthly.UsedPercent, 1e-9)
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

func TestAliyunTierNameByOfficialFee(t *testing.T) {
	// 官方公布的档位与月费：Lite 39 / Essential 79 / Standard 139 / Pro 312。
	cases := []struct {
		fee   float64
		want  string
		found bool
	}{
		{39, "lite", true},
		{79, "essential", true},
		{139, "standard", true},
		{312, "pro", true},
		{139.00, "standard", true},
		{10, "", false},
	}
	for _, c := range cases {
		got, ok := aliyunTierNameByOfficialFee(c.fee)
		require.Equal(t, c.found, ok, "fee=%v", c.fee)
		require.Equal(t, c.want, got, "fee=%v", c.fee)
	}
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

func TestAliyunSubscriptionMonthRange(t *testing.T) {
	loc := aliyunTokenPlanLoc()
	// 锚点 19 日，now 在 26 日 ⇒ 本期从 19 日到下月 19 日。
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, loc)
	start, end := aliyunSubscriptionMonthRange(now, 19)
	require.Equal(t, 19, start.Day())
	require.Equal(t, time.November, start.Month())
	require.Equal(t, time.December, end.Month())
	require.Equal(t, 19, end.Day())

	// now 在锚点之前 ⇒ 本期是上个月开始的那一期。
	early := time.Date(2026, 11, 5, 12, 0, 0, 0, loc)
	start2, end2 := aliyunSubscriptionMonthRange(early, 19)
	require.Equal(t, time.October, start2.Month())
	require.Equal(t, 19, start2.Day())
	require.Equal(t, time.November, end2.Month())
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
		aliyunErrBillingUnavailable,
		aliyunErrTierUnknown,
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
		DataSource:       "official_quota_config",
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
	require.Equal(t, "official_quota_config", obj.Get("data_source").String())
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

func TestAliyunBillingResponseShapeIsOfficial(t *testing.T) {
	// 官方 billing/overview 的真实响应形状（2026-11-26 生产实测）：
	// {"data":{"pretaxAmount":"139.00","groups":[{"name":"sfm_tokenplansolo_public_cn",
	//   "amount":"139.00","articleCodes":["sfm_tokenplansolo_public_cn"]}],...}}
	// 这条锁住解析口径：金额取 groups[].amount，solo 商品码取 articleCodes[]。
	body := []byte(`{"data":{"pretaxAmount":"139.00","groups":[{"name":"sfm_tokenplansolo_public_cn",` +
		`"amount":"139.00","articleCodes":["sfm_tokenplansolo_public_cn"],"key":"sfm_tokenplansolo_public_cn",` +
		`"percentage":"1.000000"}],"totalAmount":"139.00","currency":"CNY","taxAmount":"0.00"}}`)
	require.Equal(t, "139.00", gjson.GetBytes(body, "data.pretaxAmount").String())

	fee := 0.0
	isSolo := false
	for _, group := range gjson.GetBytes(body, "data.groups").Array() {
		if amount := group.Get("amount"); amount.Exists() {
			parsed, perr := strconv.ParseFloat(amount.String(), 64)
			require.NoError(t, perr)
			fee += parsed
		}
		for _, code := range group.Get("articleCodes").Array() {
			if strings.EqualFold(code.String(), aliyunTokenPlanSoloProductCode) {
				isSolo = true
			}
		}
	}
	require.Equal(t, 139.00, fee)
	require.True(t, isSolo, "个人版商品码必须被认出来")
	// 139 元 ⇒ 官方公布的 Standard 档。
	name, found := aliyunTierNameByOfficialFee(fee)
	require.True(t, found)
	require.Equal(t, "standard", name)
}

// ---------------------------------------------------------------- 月初账单回退定档

// aliyunBillingMonthStub 按 billMonth 返回官方账单金额，并记录实际请求的月份序列。
// 嵌入 HTTPUpstream 只凑齐 DoWithTLS（探测链只走 Do）。
type aliyunBillingMonthStub struct {
	HTTPUpstream
	feeByMonth   map[string]float64
	calledMonths []string
}

func (u *aliyunBillingMonthStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	month := req.URL.Query().Get("billMonth")
	u.calledMonths = append(u.calledMonths, month)
	fee, ok := u.feeByMonth[month]
	if !ok {
		return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	}
	body := fmt.Sprintf(`{"data":{"groups":[{"amount":"%.2f","articleCodes":["sfm_tokenplansolo_public_cn"]}]}}`, fee)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// aliyunCurrentAndPreviousBillMonth 返回当前账单月与上一个账单月
// （用「当月 1 号减一天」取上月，与被测实现一致）。
func aliyunCurrentAndPreviousBillMonth() (string, string) {
	now := time.Now().In(aliyunTokenPlanLoc())
	current := now.Format("2006-01")
	previous := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).
		AddDate(0, 0, -1).Format("2006-01")
	return current, previous
}

// aliyunResolverTestFixture 构造只依赖 stub 上游的定档器与官方档位表。
func aliyunResolverTestFixture(stub *aliyunBillingMonthStub) (*CNProviderQuotaService, *Account, *aliyunACS3Signer, aliyunOfficialTierQuotaTable) {
	svc := &CNProviderQuotaService{httpUpstream: stub, cfg: &config.Config{}}
	account := &Account{ID: 1012, Concurrency: 1, Credentials: map[string]any{}}
	signer := &aliyunACS3Signer{AccessKeyID: "ak", AccessKeySecret: "sk"}
	table := aliyunOfficialTierQuotaTable{
		"standard": {PlanName: "standard", MonthlyCredits: 80000, FiveHourCredits: 3000},
		"pro":      {PlanName: "pro", MonthlyCredits: 200000, FiveHourCredits: 12000},
	}
	return svc, account, signer, table
}

func TestAliyunResolvePersonalTier_FallsBackToPreviousMonthOnMonthStart(t *testing.T) {
	// 月初当月账单金额只有 10 元（不足最低档 39），上月完整套餐费 139 元 ⇒ Standard。
	// 额度仍取官方 quota-config，与月份无关。
	current, previous := aliyunCurrentAndPreviousBillMonth()
	stub := &aliyunBillingMonthStub{feeByMonth: map[string]float64{
		current:  10,
		previous: 139,
	}}
	svc, account, signer, table := aliyunResolverTestFixture(stub)

	name, monthly, fiveHour := svc.aliyunResolvePersonalTier(
		context.Background(), account, signer, "modelstudio.cn-beijing.aliyuncs.com", table, nil)

	require.Equal(t, "standard", name)
	require.Equal(t, float64(80000), monthly)
	require.Equal(t, float64(3000), fiveHour)
	require.Equal(t, []string{current, previous}, stub.calledMonths,
		"当月匹配失败才回退读上月，顺序必须是当月→上月")
}

func TestAliyunResolvePersonalTier_CurrentMonthFeeSkipsPreviousMonth(t *testing.T) {
	// 当月 139 元足以定 Standard；上月故意给 312 元（Pro）做反证：
	// 一旦多读一次上月，结果会变成 Pro 且调用序列会多一项。
	current, previous := aliyunCurrentAndPreviousBillMonth()
	stub := &aliyunBillingMonthStub{feeByMonth: map[string]float64{
		current:  139,
		previous: 312,
	}}
	svc, account, signer, table := aliyunResolverTestFixture(stub)

	name, monthly, _ := svc.aliyunResolvePersonalTier(
		context.Background(), account, signer, "modelstudio.cn-beijing.aliyuncs.com", table, nil)

	require.Equal(t, "standard", name)
	require.Equal(t, float64(80000), monthly)
	require.Equal(t, []string{current}, stub.calledMonths, "当月已匹配，不应多调一次上月接口")
}

func TestAliyunResolvePersonalTier_UnknownWhenBothMonthsBelowLowestTier(t *testing.T) {
	// 当月和上月金额都匹配不到档位 ⇒ 维持 tier unknown（空档位名）。
	current, previous := aliyunCurrentAndPreviousBillMonth()
	stub := &aliyunBillingMonthStub{feeByMonth: map[string]float64{
		current:  10,
		previous: 20,
	}}
	svc, account, signer, table := aliyunResolverTestFixture(stub)

	name, monthly, fiveHour := svc.aliyunResolvePersonalTier(
		context.Background(), account, signer, "modelstudio.cn-beijing.aliyuncs.com", table, nil)

	require.Empty(t, name)
	require.Zero(t, monthly)
	require.Zero(t, fiveHour)
	require.Equal(t, []string{current, previous}, stub.calledMonths)
}

func TestAliyunResolvePersonalTier_PreviousMonthReadErrorKeepsTierUnknown(t *testing.T) {
	// 上月账单金额为 0 ⇒ aliyunFetchSubscriptionFee 返回 error，不能被当成档位未知前的静默。
	current, previous := aliyunCurrentAndPreviousBillMonth()
	stub := &aliyunBillingMonthStub{feeByMonth: map[string]float64{
		current:  10,
		previous: 0,
	}}
	svc, account, signer, table := aliyunResolverTestFixture(stub)

	name, monthly, _ := svc.aliyunResolvePersonalTier(
		context.Background(), account, signer, "modelstudio.cn-beijing.aliyuncs.com", table, nil)

	require.Empty(t, name)
	require.Zero(t, monthly)
	require.Equal(t, []string{current, previous}, stub.calledMonths)
}
