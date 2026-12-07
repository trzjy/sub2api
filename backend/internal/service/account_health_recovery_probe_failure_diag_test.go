//go:build unit

// PROBE-B：数据面探测失败诊断分类回归。
// 覆盖 B 行 Detailed 入口的各失败点 diag，以及原函数 (bool,error) 行为逐字不变、
// OAuth 候选循环带出最后一次分类、诊断只带枚举不带响应体/文案/key。
package service

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/stretchr/testify/require"
)

func diagProbeOpenAIAccount(id int64) *Account {
	acc := parkedBreakerAccount(id, 0)
	acc.Credentials = map[string]any{
		"api_key":       "sk-probe-diag-test-only",
		"base_url":      "https://probe-diag.example.com",
		"model_mapping": map[string]any{"probe-model": "probe-upstream-model"},
	}
	// 固定走 Chat Completions：成功体判定与 Responses 无关，分类口径稳定。
	acc.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}
	return acc
}

// TestProbeFailureDiagOpenAIStatusMapping 验证 openai 分支：非 2xx 按状态码分类，
// 2xx 但 body 校验失败归 http_2xx_but_invalid，真正成功不带诊断（零值）。
func TestProbeFailureDiagOpenAIStatusMapping(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantOK   bool
		wantDiag probeFailureClass
	}{
		{"502_transient", http.StatusBadGateway, `{"error":{"message":"upstream down"}}`, false, probeFailureHTTP5xx},
		{"401", http.StatusUnauthorized, `{"error":{"message":"invalid key"}}`, false, probeFailureHTTP401},
		{"403", http.StatusForbidden, `{"error":{"message":"forbidden"}}`, false, probeFailureHTTP403},
		{"429", http.StatusTooManyRequests, `{"error":{"message":"rate limit"}}`, false, probeFailureHTTP429},
		{"400_other", http.StatusBadRequest, `{"error":{"message":"bad request"}}`, false, probeFailureHTTPOther},
		{"200_error_envelope", http.StatusOK, `{"error":{"message":"first byte timeout"}}`, false, probeFailureHTTP2xxButInvalid},
		{"200_empty_body", http.StatusOK, ``, false, probeFailureHTTP2xxButInvalid},
		{"200_success", http.StatusOK,
			`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"content":"hi"}}]}`,
			true, ""},
	}
	ctx := context.Background()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newCodeBuddyProbeUpstreamStub(t, tc.status, tc.body)
			p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: upstream}
			ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, diagProbeOpenAIAccount(int64(1000+i)), "", false)
			require.NoError(t, err, "响应分类路径不得返回 error（保持停调语义）")
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantDiag, diag, "diag 必须按失败点分类")
		})
	}
}

func diagAnthropicAccount(id int64) *Account { return anthropicRecoveryProbeAccount(id, true) }

// TestProbeFailureDiagAnthropicGeminiMapping 验证 anthropic/gemini 分支：
// 非 2xx 按状态码分类；2xx 无文本增量归 http_2xx_but_invalid；有文本成功不带诊断。
func TestProbeFailureDiagAnthropicGeminiMapping(t *testing.T) {
	cases := []struct {
		name     string
		acc      func(int64) *Account
		status   int
		body     string
		wantOK   bool
		wantDiag probeFailureClass
	}{
		{"anthropic_502", diagAnthropicAccount, http.StatusBadGateway, `{"error":"down"}`, false, probeFailureHTTP5xx},
		{"anthropic_2xx_no_text", diagAnthropicAccount, http.StatusOK,
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\"}}\n\ndata: [DONE]\n\n", false, probeFailureHTTP2xxButInvalid},
		{"anthropic_2xx_text", diagAnthropicAccount, http.StatusOK, anthropicTextSSE, true, ""},
		{"gemini_502", geminiAPIKeyRecoveryProbeAccount, http.StatusBadGateway, `{"error":"down"}`, false, probeFailureHTTP5xx},
		{"gemini_2xx_no_text", geminiAPIKeyRecoveryProbeAccount, http.StatusOK,
			"data: {\"candidates\":[]}\n\n", false, probeFailureHTTP2xxButInvalid},
	}
	ctx := context.Background()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newCodeBuddyProbeUpstreamStub(t, tc.status, tc.body)
			p := anthropicProbeService(upstream)
			ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, tc.acc(int64(1100+i)), "", false)
			require.NoError(t, err)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantDiag, diag)
		})
	}
}

// TestProbeFailureDiagTransportAndConfigErrors 验证传输/读体失败归类 transport_error、
// 无模型归类 no_model；同时验证原函数薄包装的 (ok, err) 与 Detailed 逐字一致。
func TestProbeFailureDiagTransportAndConfigErrors(t *testing.T) {
	ctx := context.Background()

	p := &AccountHealthRecoveryProbeService{
		cfg:          &config.Config{},
		httpUpstream: &failingProbeUpstream{err: errors.New("dial tcp: connection refused")},
	}
	ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, diagProbeOpenAIAccount(1200), "", false)
	require.NoError(t, err, "传输失败不是降级：仍返回 nil error")
	require.False(t, ok)
	require.Equal(t, probeFailureTransportError, diag, "传输失败必须归类 transport_error")

	// 原函数签名与行为不变：同参数薄包装给出的 (ok, err) 与 Detailed 一致。
	okWrapped, errWrapped := p.probeUpstreamDataPlaneWithProtocolForModel(ctx, diagProbeOpenAIAccount(1201), "", false)
	require.Equal(t, ok, okWrapped)
	require.Equal(t, err, errWrapped)

	noModel := &Account{ID: 1202, Credentials: map[string]any{"api_key": "sk-probe-diag-test-only"}}
	ok, diag, err = p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, noModel, "", false)
	require.Error(t, err, "无模型仍走既有 degraded 语义（非 nil error）")
	require.False(t, ok)
	require.Equal(t, probeFailureNoModel, diag)
}

// TestProbeFailureDiagOAuthCandidateLoop 验证 OAuth 候选循环：403 模型级 continue、
// 404 模型级结束，最终 diag 是最后一次 404 的分类；候选顺序与请求次数不变。
func TestProbeFailureDiagOAuthCandidateLoop(t *testing.T) {
	ctx := context.Background()
	acc := oauthProbeFallbackAccount("gpt-5.6-sol", "gpt-6-astra")
	upstream := newOAuthProbeScriptedUpstream(t,
		oauthProbeScriptedResponse{status: http.StatusForbidden, body: `{"error":{"message":"forbidden"}}`},
		oauthProbeScriptedResponse{status: http.StatusNotFound, body: oauthProbeModelNotFoundBody},
	)
	p := &AccountHealthRecoveryProbeService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
		accountRepo:  &oauthProbeFakeRepo{},
	}

	ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, acc, "", false)
	require.NoError(t, err, "模型级拒绝不得走 degraded 语义")
	require.False(t, ok)
	require.Equal(t, classifyProbeFailureStatus(http.StatusNotFound), diag, "循环末尾带出最后一次 404 的分类")
	require.Equal(t, 2, upstream.requestCount(), "候选顺序/请求次数逐字不变")
	require.Equal(t, []string{"gpt-5.6-sol", "gpt-6-astra"}, upstream.requestedModels())
}

// TestProbeFailureDiagOAuthAccountLevelAndSuccess 验证账号级失败立即结束并带出分类，
// 以及模型级拒绝后换候选成功时诊断为零值。
func TestProbeFailureDiagOAuthAccountLevelAndSuccess(t *testing.T) {
	ctx := context.Background()

	t.Run("401_stops_immediately", func(t *testing.T) {
		acc := oauthProbeFallbackAccount("gpt-5.6-sol", "gpt-6-astra")
		upstream := newOAuthProbeScriptedUpstream(t,
			oauthProbeScriptedResponse{status: http.StatusUnauthorized, body: `{"error":{"message":"invalid token"}}`},
		)
		p := &AccountHealthRecoveryProbeService{
			cfg: &config.Config{}, httpUpstream: upstream, accountRepo: &oauthProbeFakeRepo{},
		}
		ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, acc, "", false)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, probeFailureHTTP401, diag)
		require.Equal(t, 1, upstream.requestCount(), "账号级失败立即结束")
	})

	t.Run("403_then_success", func(t *testing.T) {
		acc := oauthProbeFallbackAccount("gpt-5.6-sol", "gpt-6-astra")
		upstream := newOAuthProbeScriptedUpstream(t,
			oauthProbeScriptedResponse{status: http.StatusForbidden, body: `{"error":{"message":"forbidden"}}`},
			oauthProbeScriptedResponse{status: http.StatusOK, body: oauthProbeCompletedSSE},
		)
		p := &AccountHealthRecoveryProbeService{
			cfg: &config.Config{}, httpUpstream: upstream, accountRepo: &oauthProbeFakeRepo{},
		}
		ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, acc, "", false)
		require.NoError(t, err)
		require.True(t, ok)
		require.Empty(t, diag, "成功后不带失败诊断")
		require.Equal(t, 2, upstream.requestCount())
	})
}

// TestProbeFailureDiagCarriesNoSensitivePayload 坐实诊断只带枚举：响应体里的 key/文案
// 与传输错误文案都不得出现在 diag 中。
func TestProbeFailureDiagCarriesNoSensitivePayload(t *testing.T) {
	const secret = "sk-diag-secret-should-never-leak-12345"
	ctx := context.Background()

	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway,
		`{"error":{"message":"`+secret+`"}}`)
	p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: upstream}
	ok, diag, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, diagProbeOpenAIAccount(1300), "", false)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, "http_5xx", string(diag))
	require.NotContains(t, string(diag), secret)

	transportErr := "dial tcp: " + secret
	p2 := &AccountHealthRecoveryProbeService{
		cfg: &config.Config{}, httpUpstream: &failingProbeUpstream{err: errors.New(transportErr)},
	}
	_, diag, err = p2.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, diagProbeOpenAIAccount(1301), "", false)
	require.NoError(t, err)
	require.Equal(t, "transport_error", string(diag))
	require.NotContains(t, string(diag), secret)
}
