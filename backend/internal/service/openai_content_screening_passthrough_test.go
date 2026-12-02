//go:build unit

package service

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 2026-12-02 客户 157 实测：78 次 502 里有 12 次上游原话是
//   HTTP 200 {"error":{"code":"permission_denied","message":"Your request was blocked by our content policy..."}}
// 客户拿到的却是「上游请求失败，请稍后重试」，误以为网关坏了。
//
// 根因不是「没识别」，而是识别结果只接到了一条出口：
// 判定函数 IsContentScreeningRejectionForClientMessage 昨天只被
// handleErrorResponse（原生 /v1/responses）调用；真正决定下游文案的唯一函数
// openAIUpstreamClientMessage 不认识这个事实，所以 chat/completions 与
// messages 两条兼容路径（handleCompatErrorResponse）仍然把英文原文甚至 HTTP 200 写给客户。
//
// 这一组用例锁四件事：
//  1. 原生 responses 路径：中文文案 + 502；
//  2. chat/messages 兼容路径：中文文案 + 非 2xx（不再出现「HTTP 200 + 英文 error」）；
//  3. 400 形态的审核拒绝（商汤/DeepSeek 口径）在兼容路径上同样中文化；
//  4. 非审核错误不得被误判（Devin 另外 64 次的 "an internal error occurred"）。

const devinContentPolicyBody = `{"error":{"code":"permission_denied","message":"Your request was blocked by our content policy. Please remove sensitive or unsafe content from your prompt, memories, and other settings and try again."}}`

// screeningTestAccount 是 Devin APIKey 账号（未配置 custom_error_codes，200 可穿过筛选）。
func screeningTestAccount() *Account {
	return &Account{
		ID:          992,
		Platform:    PlatformDevin,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
		Credentials: map[string]any{},
	}
}

// runCompatErrorResponse 走兼容路径（chat/completions、messages 共用），返回写出的响应。
func runCompatErrorResponse(t *testing.T, svc *OpenAIGatewayService, account *Account, statusCode int, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	resp := &http.Response{
		StatusCode: statusCode,
		Body:       io.NopCloser(bytes.NewReader([]byte(body))),
		Header:     http.Header{},
	}
	_, _ = svc.handleCompatErrorResponse(resp, c, account, writeChatCompletionsError)
	return rec
}

// TestContentScreeningChineseOnResponsesPath 锁原生 /v1/responses 出口。
func TestContentScreeningChineseOnResponsesPath(t *testing.T) {
	repo := &c2QuotaCodesRepo{}
	svc := &OpenAIGatewayService{accountRepo: repo}

	rec, err := c2RunHandleErrorResponse(t, svc, screeningTestAccount(), http.StatusOK, devinContentPolicyBody)

	require.Error(t, err)
	require.Equal(t, http.StatusBadGateway, rec.Code, "状态码保持既有约定（只改文案不改状态码）")
	require.Contains(t, rec.Body.String(), OpenAIContentScreeningClientMessage())
	require.NotContains(t, rec.Body.String(), "content policy", "英文原文不得漏给客户")
	require.NotContains(t, rec.Body.String(), "上游请求失败", "不得再回通用故障话术")
	require.Empty(t, repo.unschedCalls, "请求内容问题不得惩罚账号")
}

// TestContentScreeningChineseOnCompatPath 锁 chat/completions 与 messages 出口。
// 修复前实测：HTTP 200 + 英文原文（比 502 更糟，客户端会当成调用成功）。
func TestContentScreeningChineseOnCompatPath(t *testing.T) {
	svc := &OpenAIGatewayService{accountRepo: &c2QuotaCodesRepo{}}

	rec := runCompatErrorResponse(t, svc, screeningTestAccount(), http.StatusOK, devinContentPolicyBody)

	require.Equal(t, http.StatusBadGateway, rec.Code, "错误处理分支不得把 2xx 写给客户端")
	require.Contains(t, rec.Body.String(), OpenAIContentScreeningClientMessage())
	require.NotContains(t, rec.Body.String(), "content policy")
}

// TestContentScreeningChineseOnCompatPath400 锁 400 形态的审核拒绝（商汤/DeepSeek 口径）。
func TestContentScreeningChineseOnCompatPath400(t *testing.T) {
	svc := &OpenAIGatewayService{accountRepo: &c2QuotaCodesRepo{}}

	body := `{"error":{"code":"9","message":"safety check failed","type":"failed_precondition_error"}}`
	rec := runCompatErrorResponse(t, svc, screeningTestAccount(), http.StatusBadRequest, body)

	require.Equal(t, http.StatusBadRequest, rec.Code, "400 是确定性请求错误，状态码保持原义")
	require.Contains(t, rec.Body.String(), OpenAIContentScreeningClientMessage())
	require.NotContains(t, rec.Body.String(), "safety check failed")
}

// TestNonScreeningErrorNotRewritten 防误判：Devin 那 64 次的通用内部错误必须保持原样，
// 不能被改写成「内容触发了安全审核」——否则客户会去改内容，而问题根本不在内容。
func TestNonScreeningErrorNotRewritten(t *testing.T) {
	svc := &OpenAIGatewayService{accountRepo: &c2QuotaCodesRepo{}}

	body := `{"error":{"code":"permission_denied","message":"an internal error occurred"}}`
	rec := runCompatErrorResponse(t, svc, screeningTestAccount(), http.StatusOK, body)

	require.NotContains(t, rec.Body.String(), OpenAIContentScreeningClientMessage(),
		"通用内部错误不得被说成内容审核拒绝")
	require.Equal(t, http.StatusBadGateway, rec.Code)
}

// TestScreeningFailoverErrorCarriesChineseMessage 锁「事实随错误对象走」：
// 审核拒绝升级成换号时，若不带中文文案，终态写出点只能按状态码猜，
// Devin 的 200 就会猜成 502「上游请求失败」。
func TestScreeningFailoverErrorCarriesChineseMessage(t *testing.T) {
	body := []byte(`{"error":{"code":"9","message":"safety check failed"}}`)
	failoverErr := newOpenAIUpstreamFailoverError(
		http.StatusBadRequest, http.Header{}, body, "safety check failed", false,
	)

	require.True(t, failoverErr.IsOpenAIUpstreamSafetyRejection(), "必须标记为审核拒绝")
	require.Equal(t, OpenAIContentScreeningClientMessage(), failoverErr.ClientMessage,
		"终态文案必须是中文审核说明，不能留「上游不可用」")
	require.Equal(t, http.StatusBadGateway, failoverErr.ClientStatusCode)
	require.False(t, failoverErr.RetryableOnSameAccount, "换号语义不变：不在同一账号原地重试")
}

// TestScreeningResponsesPath400KeepsStatusAndChinese 锁 400 形态审核拒绝在原生路径的口径：
// 400 属于确定性客户端错误，在更早的分支（isOpenAIDeterministicClientError）就以真实
// 状态码回写并直接返回，不进换号；文案仍必须中文化，且不得惩罚账号。
func TestScreeningResponsesPath400KeepsStatusAndChinese(t *testing.T) {
	repo := &c2QuotaCodesRepo{}
	svc := &OpenAIGatewayService{accountRepo: repo}

	body := `{"error":{"code":"9","message":"safety check failed","type":"failed_precondition_error"}}`
	rec, err := c2RunHandleErrorResponse(t, svc, screeningTestAccount(), http.StatusBadRequest, body)

	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "400 确定性错误不换号（既有语义，本次不动）")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), OpenAIContentScreeningClientMessage())
	require.NotContains(t, rec.Body.String(), "safety check failed")
	require.Empty(t, repo.unschedCalls, "不得把账号写入停调")
}
