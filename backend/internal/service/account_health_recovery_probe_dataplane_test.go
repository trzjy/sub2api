//go:build unit

// C1 定向测试：探针改探真实数据面 + 数据面判定 + 探测模型选择。
//
// 背景：旧实现探 GET {base}/v1/models，只要 2xx 即判定健康。中转站的 /models 由轻量
// 前端直接返回模型清单，与 chat/responses 数据面不共用链路——上游数据面全挂时 /models
// 照样 200，熔断 3~14 秒即被撤销（生产实证 2026-10-25 账号 137，11 次熔断全部在 3~14 秒
// 内被 attempt=1 的探测撤销，同期该账号持续报 cn upstream first byte timeout）。
//
// 本文件覆盖：
//   - evaluateProbeDataPlaneResponse：2xx 之外还要「合法 JSON + 无 error 信封 + 协议对应
//     成功体结构」，杜绝 200 + {"error":...} / 空体 / 非 JSON 误判健康；
//   - probeModelForAccount：熔断记录的触发模型优先，其次平台默认测试模型，最后
//     全局默认；空模型按降级处理；
//   - probeUpstreamDataPlane：按账号协议打真实数据面端点（非 /models）；无凭据等配置
//     错误按既有 degraded 语义返回 error，传输失败按「不健康」返回 (false, nil)。
package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

// --- evaluateProbeDataPlaneResponse：只有真数据面成功体才算健康 ---

func TestEvaluateProbeDataPlaneResponse(t *testing.T) {
	chatOK := `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"content":"hi"}}]}`
	responsesOK := `{"id":"resp-1","object":"response","status":"completed"}`
	cases := []struct {
		name         string
		statusCode   int
		body         string
		useResponses bool
		want         bool
	}{
		{"chat 2xx with choices", http.StatusOK, chatOK, false, true},
		{"chat 201 with choices", http.StatusCreated, chatOK, false, true},
		{"chat 2xx error envelope", http.StatusOK, `{"error":{"message":"first byte timeout","type":"upstream_error"}}`, false, false},
		{"chat 2xx empty body", http.StatusOK, ``, false, false},
		{"chat 2xx blank body", http.StatusOK, "   \n", false, false},
		{"chat 2xx non-json body", http.StatusOK, `<html>gateway</html>`, false, false},
		{"chat 2xx json without choices", http.StatusOK, `{"object":"list","data":[]}`, false, false},
		{"chat 2xx choices not array", http.StatusOK, `{"choices":"oops"}`, false, false},
		{"chat 4xx with choices", http.StatusBadRequest, chatOK, false, false},
		{"chat 5xx", http.StatusBadGateway, `{"error":{"message":"boom"}}`, false, false},
		{"responses 2xx with id", http.StatusOK, responsesOK, true, true},
		{"responses 2xx with only object", http.StatusOK, `{"object":"response"}`, true, true},
		{"responses 2xx error envelope", http.StatusOK, `{"error":{"message":"upstream first byte timeout"}}`, true, false},
		{"responses 2xx empty body", http.StatusOK, ``, true, false},
		{"responses 2xx without id/object", http.StatusOK, `{"status":"completed"}`, true, false},
		// error:null 误判回归：显式 null 不是错误信封，正常响应应判成功。
		{"responses success with error:null", http.StatusOK, `{"id":"resp-1","object":"response","status":"completed","error":null}`, true, true},
		{"chat success with error:null", http.StatusOK, `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"content":"hi"}}],"error":null}`, false, true},
		{"error object still fails", http.StatusOK, `{"id":"resp-1","object":"response","error":{"message":"first byte timeout"}}`, true, false},
		{"error:null without id/object fails", http.StatusOK, `{"status":"completed","error":null}`, true, false},
		{"error empty object fails", http.StatusOK, `{"id":"resp-1","object":"response","error":{}}`, true, false},
		{"error string fails", http.StatusOK, `{"id":"resp-1","object":"response","error":"text"}`, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, evaluateProbeDataPlaneResponse(tc.statusCode, []byte(tc.body), tc.useResponses))
		})
	}
}

// --- probeModelForAccount：熔断记录的触发模型优先 ---

func TestProbeModelForAccount(t *testing.T) {
	svc := &AccountHealthRecoveryProbeService{}

	// 1) 熔断 state 里记录的触发模型优先（探的就是故障模型）。
	withModel := parkedBreakerAccountWithState(1, 0, 0, "cn-upstream-model")
	require.Equal(t, "cn-upstream-model", svc.probeModelForAccount(withModel))

	// 2) state 无模型 → 账号自己维护的模型名单（唯一事实源）。
	withMapping := &Account{ID: 2, Credentials: map[string]any{
		"model_mapping": map[string]any{"client-a": "upstream-a"},
	}}
	require.Equal(t, "upstream-a", svc.probeModelForAccount(withMapping))

	// 3) reason 无法解析且账号没维护模型名单 → 空模型（调用方按降级处理），
	//    绝不回落任何硬编码模型（gpt-5.4 只在 OpenAI 官方上游存在，打第三方恒 404）。
	plain := &Account{ID: 3}
	require.Empty(t, svc.probeModelForAccount(plain))

	// 4) nil 账号 → 空模型（调用方按降级处理）。
	require.Empty(t, svc.probeModelForAccount(nil))
}

// --- probeUpstreamDataPlane：配置类错误按 degraded 返回 error ---

func TestProbeUpstreamDataPlaneConfigErrors(t *testing.T) {
	p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: &failingProbeUpstream{}}
	ctx := context.Background()

	// nil 账号。
	_, err := p.probeUpstreamDataPlane(ctx, nil)
	require.Error(t, err, "nil 账号必须返回 error（降级），不得伪造失败")

	// 无可用凭据 → 配置错误降级。
	noKey := parkedBreakerAccount(11, 0)
	noKey.Credentials = map[string]any{}
	_, err = p.probeUpstreamDataPlane(ctx, noKey)
	require.Error(t, err, "无 api key 必须返回 error（降级到期恢复）")
}

// probeUpstreamDataPlane 打的是真实数据面端点（POST chat/completions），不再打
// /v1/models；成功判定走响应体，200 + error 信封不得判健康。
func TestProbeUpstreamDataPlaneUsesChatCompletionsAndJudgesBody(t *testing.T) {
	rlRepo := &probeRateLimitRepo{}
	rl := NewRateLimitService(rlRepo, nil, &config.Config{}, nil, nil)
	cand := parkedBreakerAccount(21, 0)
	// 夹具必须配账号自己维护的模型名单：探针只探账号提供的实际模型，
	// 没有模型 ⇒ 探针拿不到模型 ⇒ 无从验证数据面请求形态。
	cand.Credentials = map[string]any{
		"api_key":       "sk-probe-test",
		"model_mapping": map[string]any{"probe-model": "probe-upstream-model"},
	}
	cand.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}
	repo := &probeRepoMock{
		accounts:   map[int64]*Account{21: cand},
		candidates: []*Account{cand},
	}
	// 200 + error 信封（部分中转站的业务失败形态）：必须判失败、保持停调。
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusOK, `{"error":{"message":"first byte timeout"}}`)
	p := newProbeServiceWithUpstream(t, upstream, rl, repo)
	setFastProbeRetry(p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream.cancelAfterRequests(2, cancel)

	p.RunOnce(ctx)
	p.wg.Wait()

	require.Zero(t, repo.clearTempIfReasonCalls, "200 + error 信封不得判健康（这正是熔断被误撤销的形态）")
	rec := upstream.lastRecord(t)
	require.Equal(t, http.MethodPost, rec.Method, "必须发真实 POST 数据面请求")
	require.Equal(t, "/v1/chat/completions", rec.Path, "不得再探 /v1/models")
	require.Equal(t, "Bearer sk-probe-test", rec.Header.Get("Authorization"))
	require.Equal(t, "application/json", rec.Header.Get("Content-Type"))

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body, &body))
	messages, ok := body["messages"].([]any)
	require.True(t, ok, "探测体必须是最小 chat 请求（含 messages）")
	require.Equal(t, "user", messages[0].(map[string]any)["role"])
	// 输出上限必须给足：部分自建反代把「没产出助手文本」判成 502（qoder-bridge 即如此），
	// max_tokens=1 会让探针永远失败、熔断后账号永远恢复不了（账号 406 实证）。
	// 阈值也不能只提到 16——思考型模型先把预算花在 reasoning_content 上，实测 32 仍挂、
	// 48 才通过，故要求至少 128 留出采样波动余量。
	require.Equal(t, float64(accountHealthProbeDataPlaneMaxTokens), body["max_tokens"], "探测体输出上限")
	require.GreaterOrEqual(t, body["max_tokens"].(float64), float64(128), "不得用被思考过程吃光的极小 max_tokens 探测")
	require.Equal(t, false, body["stream"], "非流式探测")
}

// base_url 已经写到具体端点时，探测必须照用该端点，不得再派生 /v1/responses。
//
// 生产实证（账号 451）：base_url = http://kiro-go:8080/v1/chat/completions，extra 里
// 没有 openai_responses_supported 标记（未探测按"保留旧行为=走 Responses"处理），旧
// 实现把请求打到 /v1/chat/completions/v1/responses，探针 50ms 秒失败、账号停到 9999 年
// 永远恢复不了；而同一 base_url 的业务链路完全正常（线上 419/416 号各 2~3 万次请求）。
func TestProbeDataPlaneKeepsConcreteEndpointBaseURL(t *testing.T) {
	rlRepo := &probeRateLimitRepo{}
	rl := NewRateLimitService(rlRepo, nil, &config.Config{}, nil, nil)
	cand := parkedBreakerAccount(22, 0)
	cand.Credentials = map[string]any{
		"api_key":       "sk-probe-test",
		"base_url":      "https://example.com/v1/chat/completions",
		"model_mapping": map[string]any{"probe-model": "probe-upstream-model"},
	}
	// 前提校验：不带能力标记时 ShouldUseResponsesAPI 确实会返回 true，
	// 否则这条用例就退化成"本来就选 chat"，测不到派生逻辑。
	require.True(t, openai_compat.ShouldUseResponsesAPI(cand.SnapshotExtra()),
		"未探测账号默认按走 Responses 处理，这正是需要被 base_url 具体端点覆盖的情形")

	repo := &probeRepoMock{
		accounts:   map[int64]*Account{22: cand},
		candidates: []*Account{cand},
	}
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusOK,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}]}`)
	p := newProbeServiceWithUpstream(t, upstream, rl, repo)
	setFastProbeRetry(p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream.cancelAfterRequests(2, cancel)

	p.RunOnce(ctx)
	p.wg.Wait()

	rec := upstream.lastRecord(t)
	require.Equal(t, "/v1/chat/completions", rec.Path,
		"base_url 已带具体端点时不得再派生 /v1/responses（会拼出不存在的路径）")

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body, &body))
	require.Contains(t, body, "messages", "具体端点是非 Responses 端点，探测体按 chat 形状构造")
}

// probeConcreteEndpoint 的判定边界：只有真正写到端点的 base 才算具体端点，
// 主机与 /v1 前缀仍走能力标记派生的老路。
func TestProbeConcreteEndpointClassification(t *testing.T) {
	cases := []struct {
		base        string
		concrete    bool
		isResponses bool
	}{
		{"https://api.openai.com", false, false},
		{"https://api.openai.com/v1", false, false},
		{"https://api.openai.com/v1/", false, false},
		{"http://kiro-go:8080/v1/chat/completions", true, false},
		{"https://token.sensenova.cn/v1/chat/completions", true, false},
		{"https://api.openai.com/v1/responses", true, true},
	}
	for _, c := range cases {
		concrete, isResponses := probeConcreteEndpoint(c.base)
		require.Equal(t, c.concrete, concrete, "concrete: %s", c.base)
		require.Equal(t, c.isResponses, isResponses, "isResponses: %s", c.base)
	}
}

// 传输层失败（上游不可达）按「不健康」处理，返回 (false, nil) 而非 error——保持停调，
// 不得误触降级到期恢复。
func TestProbeUpstreamDataPlaneTransportFailureIsUnhealthy(t *testing.T) {
	p := &AccountHealthRecoveryProbeService{
		cfg:          &config.Config{},
		httpUpstream: &failingProbeUpstream{err: errors.New("dial tcp: connection refused")},
	}
	cand := parkedBreakerAccount(22, 0)
	// 夹具必须配账号自己维护的模型名单：探针只探账号提供的实际模型，
	// 没有模型 ⇒ 探针拿不到模型 ⇒ 无从验证"传输失败判不健康"这一语义。
	cand.Credentials = map[string]any{
		"api_key":       "sk-probe-test",
		"model_mapping": map[string]any{"probe-model": "probe-upstream-model"},
	}

	ok, err := p.probeUpstreamDataPlane(context.Background(), cand)
	require.NoError(t, err, "传输失败不是降级：不得返回 error")
	require.False(t, ok, "上游不可达即不健康，保持停调")
}

// failingProbeUpstream 模拟上游不可达（DoWithTLS 直接返回错误）。
type failingProbeUpstream struct {
	err error
}

func (f *failingProbeUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	return nil, f.err
}

func (f *failingProbeUpstream) DoWithTLS(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error) {
	return nil, f.err
}

// --- 恢复探针补 Codex 身份头：OpenAI apikey 命中，其它平台不误伤，账号覆写优先 ---
//
// 回归目标：恢复探针裸探测请求被上游前置 Cloudflare 以 403 error 1010
// （browser_signature_banned）拒绝，导致 probe_due_at 永不清空、账号卡"临时不可调度"。
// 修复只对 OpenAI 平台 apikey 账号补能力探测同款身份头；CN provider / grok / cursor
// 必须逐字不带，账号显式 header override 必须最终生效。

// codexIdentityCaptureUpstream 捕获发出的探测请求头，并返回同时满足 chat/responses
// 判定器的 2xx 响应体，让 probeUpstreamDataPlaneWithProtocolForModelDetailed 走完整条发送路径。
type codexIdentityCaptureUpstream struct {
	header http.Header
}

func (u *codexIdentityCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.DoWithTLS(req, "", 0, 0, nil)
}

func (u *codexIdentityCaptureUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.header = req.Header.Clone()
	const body = `{"id":"resp-1","object":"response","status":"completed","choices":[{"index":0,"message":{"content":"hi"}}]}`
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// apikeyProbeAccount 构造带上游模型映射的 apikey 账号（探针模型由调用方显式传入，
// model_mapping 仅保证账号具备可探模型，避免走 probeModelForAccount 的平台分支）。
func apikeyProbeAccount(id int64, platform, baseURL string) *Account {
	return &Account{
		ID:       id,
		Platform: platform,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":       "sk-probe-test",
			"base_url":      baseURL,
			"model_mapping": map[string]any{"client-model": "upstream-model"},
		},
	}
}

// runCodexIdentityProbe 走真实探测发送路径，返回捕获到的请求头。
func runCodexIdentityProbe(t *testing.T, acc *Account) http.Header {
	t.Helper()
	up := &codexIdentityCaptureUpstream{}
	p := &AccountHealthRecoveryProbeService{
		cfg:          &config.Config{},
		httpUpstream: up,
	}
	_, _, err := p.probeUpstreamDataPlaneWithProtocolForModelDetailed(context.Background(), acc, "upstream-model", false)
	require.NoError(t, err, "探测构造/发送不应报错")
	require.NotNil(t, up.header, "探测必须向上游发出请求")
	return up.header
}

func requireCodexIdentityHeadersAbsent(t *testing.T, h http.Header) {
	t.Helper()
	require.Empty(t, h.Get("User-Agent"), "CN/grok/cursor 不得被补 Codex UA")
	require.Empty(t, h.Get("Originator"), "CN/grok/cursor 不得被补 originator")
	require.Empty(t, h.Get("Version"), "CN/grok/cursor 不得被补 version")
	require.Empty(t, h.Get("OpenAI-Beta"), "CN/grok/cursor 不得被补 OpenAI-Beta")
	require.Empty(t, h.Get("X-Codex-Window-ID"), "CN/grok/cursor 不得被补 X-Codex-Window-ID")
}

func TestRecoveryProbeCodexIdentity(t *testing.T) {
	// 1) OpenAI 平台 apikey：必须带全套 Codex 身份头。
	t.Run("openai apikey 带头", func(t *testing.T) {
		h := runCodexIdentityProbe(t, apikeyProbeAccount(41, PlatformOpenAI, "https://api.openai.com"))
		require.NotEmpty(t, h.Get("User-Agent"))
		require.NotEmpty(t, h.Get("Originator"))
		require.NotEmpty(t, h.Get("Version"))
		require.Contains(t, h.Get("OpenAI-Beta"), "responses")
		require.NotEmpty(t, h.Get("X-Codex-Window-ID"))
	})

	// 2) CN provider 形态（kimi / deepseek / zhipu，RoutesProtocolByInbound()=true）：不误伤。
	t.Run("CN provider 不带头", func(t *testing.T) {
		for _, platform := range []string{PlatformKimi, PlatformDeepseek, PlatformZhipu} {
			acc := apikeyProbeAccount(42, platform, "https://example.com")
			require.True(t, acc.RoutesProtocolByInbound(), "前提：%s 应按入站协议分流", platform)
			require.Equal(t, "openai", probeProtocolFamily(acc), "前提：family 为 openai，确保负向断言真正验证平台闸门")
			requireCodexIdentityHeadersAbsent(t, runCodexIdentityProbe(t, acc))
		}
	})

	// 3) grok / cursor 平台：不误伤。
	t.Run("grok/cursor 不带头", func(t *testing.T) {
		for _, platform := range []string{PlatformGrok, PlatformCursor} {
			acc := apikeyProbeAccount(43, platform, "https://example.com")
			require.Equal(t, "openai", probeProtocolFamily(acc), "前提：family 为 openai，确保负向断言真正验证平台闸门")
			requireCodexIdentityHeadersAbsent(t, runCodexIdentityProbe(t, acc))
		}
	})

	// 4) 账号显式 header override 自定义 UA：补头在 ApplyHeaderOverrides 之前，必须被覆盖。
	t.Run("账号自定义 UA 覆写优先", func(t *testing.T) {
		acc := apikeyProbeAccount(44, PlatformOpenAI, "https://api.openai.com")
		acc.Credentials[credKeyHeaderOverrideEnabled] = true
		acc.Credentials[credKeyHeaderOverrides] = map[string]any{"user-agent": "my-custom-ua/1.0"}
		require.Equal(t, "my-custom-ua/1.0", runCodexIdentityProbe(t, acc).Get("User-Agent"))
	})
}
