//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestDevinForwardUsageMapping 覆盖 ModelUsageStats → ChatUsage → OpenAIUsage 的映射：
// input/output/cacheWrite/cacheRead 四方向一一对应，nil 输入返回全零。
func TestDevinForwardUsageMapping(t *testing.T) {
	stats := &ModelUsageStats{
		InputTokens:      120,
		OutputTokens:     45,
		CacheWriteTokens: 7,
		CacheReadTokens:  88,
	}
	chatUsage := devinUsageFromStats(stats)
	require.Equal(t, ChatUsage{Input: 120, Output: 45, CacheWrite: 7, CacheRead: 88}, chatUsage)

	got := DevinUsageToOpenAI(&chatUsage)
	require.Equal(t, OpenAIUsage{
		InputTokens:              120,
		OutputTokens:             45,
		CacheCreationInputTokens: 7,
		CacheReadInputTokens:     88,
	}, got)

	// nil 输入全零。
	require.Equal(t, ChatUsage{}, devinUsageFromStats(nil))
	zero := devinUsageFromStats(nil)
	require.Equal(t, OpenAIUsage{}, DevinUsageToOpenAI(&zero))
}

// TestDevinForwardChunkEnvelope 覆盖 chat.completion.chunk 包络构造：
// 固定字段、content/reasoning/tool_calls delta、finish_reason、可选 usage。
func TestDevinForwardChunkEnvelope(t *testing.T) {
	usage := &OpenAIUsage{InputTokens: 10, OutputTokens: 5}
	envelope := devinChunkEnvelope(
		"resp-1", "client-model",
		gin.H{
			"content":           "hello",
			"reasoning_content": "think",
			"tool_calls":        []gin.H{{"index": 0, "id": "call_1"}},
		},
		"tool_calls", usage,
	)

	require.Equal(t, "resp-1", envelope["id"])
	require.Equal(t, "chat.completion.chunk", envelope["object"])
	require.Equal(t, "client-model", envelope["model"])
	require.NotZero(t, envelope["created"])
	require.Same(t, usage, envelope["usage"])

	choices, ok := envelope["choices"].([]gin.H)
	require.True(t, ok)
	require.Len(t, choices, 1)
	require.Equal(t, 0, choices[0]["index"])
	require.Equal(t, "tool_calls", choices[0]["finish_reason"])

	delta, ok := choices[0]["delta"].(gin.H)
	require.True(t, ok)
	require.Equal(t, "hello", delta["content"])
	require.Equal(t, "think", delta["reasoning_content"])
	require.Contains(t, delta, "tool_calls")

	// usage 为 nil 时不写入 usage 键。
	without := devinChunkEnvelope("r", "m", gin.H{}, "", nil)
	_, hasUsage := without["usage"]
	require.False(t, hasUsage)
}

// TestDevinForwardUsageFrame 覆盖独立 usage 帧：choices 为空、携带 usage。
func TestDevinForwardUsageFrame(t *testing.T) {
	usage := &OpenAIUsage{InputTokens: 3, OutputTokens: 9}
	frame := devinUsageFrame("resp-x", "model-x", usage)
	require.Equal(t, "resp-x", frame["id"])
	require.Equal(t, "chat.completion.chunk", frame["object"])
	require.Same(t, usage, frame["usage"])
	choices, ok := frame["choices"].([]gin.H)
	require.True(t, ok)
	require.Empty(t, choices)
}

// TestDevinForwardShouldEmitUsage 覆盖三协议 usage 帧策略：include_usage 仅对 chat 生效，
// responses / anthropic 无条件回传 usage 帧供回桥填充（外审 R3 改动 3）。
func TestDevinForwardShouldEmitUsage(t *testing.T) {
	// chat：仅 include_usage=true 才写 usage 帧。
	require.True(t, devinShouldEmitUsage(webResponseModeChat, true))
	require.False(t, devinShouldEmitUsage(webResponseModeChat, false))

	// responses / anthropic：无论 include_usage 都为真。
	require.True(t, devinShouldEmitUsage(webResponseModeResponses, true))
	require.True(t, devinShouldEmitUsage(webResponseModeResponses, false))
	require.True(t, devinShouldEmitUsage(webResponseModeAnthropic, true))
	require.True(t, devinShouldEmitUsage(webResponseModeAnthropic, false))
}

// TestDevinForwardNonStreamMessage 覆盖非流式原文空白保留：content / reasoning 均为未
// Trim 原文，仅用 Trim 副本判断 reasoning 是否有实际内容（外审 R3 改动 4）。
func TestDevinForwardNonStreamMessage(t *testing.T) {
	msg := devinNonStreamMessage("  hello \n", "  think\n  ")
	require.Equal(t, "assistant", msg["role"])
	require.Equal(t, "  hello \n", msg["content"])
	require.Equal(t, "  think\n  ", msg["reasoning_content"])

	// reasoning 全为空白：不写入该键；content 原文空白依旧保留。
	blank := devinNonStreamMessage(" \tline \n", "  \n\t ")
	require.Equal(t, " \tline \n", blank["content"])
	require.NotContains(t, blank, "reasoning_content")
}

// TestDevinForwardTrailerError 覆盖 END_STREAM trailer 解析：数字/字符串 code、
// 正常 trailer、非法 JSON。
func TestDevinForwardTrailerError(t *testing.T) {
	code, msg := devinTrailerError([]byte(`{"error":{"code":"invalid_argument","message":"bad request"}}`))
	require.Equal(t, "invalid_argument", code)
	require.Equal(t, "bad request", msg)

	code, msg = devinTrailerError([]byte(`{"error":{"code":13,"message":"rate limited"}}`))
	require.Equal(t, "13", code)
	require.Equal(t, "rate limited", msg)

	// 数字 0 视为无错误。
	code, _ = devinTrailerError([]byte(`{"error":{"code":0,"message":"ok"}}`))
	require.Empty(t, code)

	// 正常 trailer（无 error 节点）。
	code, msg = devinTrailerError([]byte(`{"creditCost":5}`))
	require.Empty(t, code)
	require.Empty(t, msg)

	// 非法/空输入。
	code, msg = devinTrailerError([]byte(`not json`))
	require.Empty(t, code)
	require.Empty(t, msg)
	code, msg = devinTrailerError(nil)
	require.Empty(t, code)
	require.Empty(t, msg)
}

// TestDevinForwardReadResultFrame 覆盖数据帧/trailer 帧首字节标记。
func TestDevinForwardReadResultFrame(t *testing.T) {
	data := devinReadResultFrame([]byte("abc"), false)
	require.Equal(t, byte(0x00), data[0])
	require.Equal(t, []byte("abc"), data[1:])

	trailer := devinReadResultFrame([]byte(`{"error":{"code":"x"}}`), true)
	require.Equal(t, byte(0x01), trailer[0])
	require.Equal(t, []byte(`{"error":{"code":"x"}}`), trailer[1:])
}

// TestDevinForwardStreamingToolDelta 覆盖工具调用增量：首帧带 id/type/name，
// 后续只带 arguments，index 稳定。
func TestDevinForwardStreamingToolDelta(t *testing.T) {
	deltas := []ChatToolCallDelta{
		{ChatToolCall: ChatToolCall{ID: "call_1", Name: "get_weather", ArgumentsJSON: "{\"c"}, Index: 0},
		{ChatToolCall: ChatToolCall{ID: "call_1", ArgumentsJSON: "ity\":\"sz\"}"}, Index: 0},
	}
	sent := make(map[int]bool)
	out := devinStreamingToolDelta(deltas, sent)

	require.Len(t, out, 2)
	require.Equal(t, 0, out[0]["index"])
	require.Equal(t, "call_1", out[0]["id"])
	require.Equal(t, "function", out[0]["type"])
	firstFn := out[0]["function"].(gin.H)
	require.Equal(t, "get_weather", firstFn["name"])
	require.Equal(t, "{\"c", firstFn["arguments"])

	// 第二帧：无 id、function 无 name，仅 arguments 增量。
	require.NotContains(t, out[1], "id")
	secondFn := out[1]["function"].(gin.H)
	require.NotContains(t, secondFn, "name")
	require.Equal(t, "ity\":\"sz\"}", secondFn["arguments"])
	require.True(t, sent[0])
}

// TestDevinForwardAssembleToolCalls 覆盖非流式工具调用完整聚合（按 index 排序、
// 参数片段拼接），零参由调用方在 Finish 后补 {}（此处测聚合本身）。
func TestDevinForwardAssembleToolCalls(t *testing.T) {
	var calls []*devinAssembledToolCall
	appendDevinToolDeltas(&calls, []ChatToolCallDelta{
		{ChatToolCall: ChatToolCall{ID: "a", Name: "fn_a", ArgumentsJSON: "{\"x\":"}, Index: 0},
		{ChatToolCall: ChatToolCall{ID: "b", Name: "fn_b", ArgumentsJSON: "{}"}, Index: 1},
		{ChatToolCall: ChatToolCall{ArgumentsJSON: "1}"}, Index: 0},
	})
	require.Len(t, calls, 2)
	require.Equal(t, "a", calls[0].id)
	require.Equal(t, "fn_a", calls[0].name)
	require.Equal(t, "{\"x\":1}", calls[0].args.String())
	require.Equal(t, "b", calls[1].id)
	require.Equal(t, "{}", calls[1].args.String())
}

// devinForwardIdentityAccount 构造带 identity_disguise 配置的 Devin 测试账号；
// profile 为空表示完全不配置该 extra 键（作为零影响基线）。
func devinForwardIdentityAccount(profile string) *Account {
	a := &Account{
		ID:          992,
		Platform:    PlatformDevin,
		Credentials: map[string]any{"api_key": "devin-identity-test-token"},
	}
	if profile != "" {
		a.Extra = map[string]any{
			"identity_disguise": map[string]any{"profile": profile},
		}
	}
	return a
}

// devinForwardSystemPrompt 跑完整 forwardDevin 链路：auth 出站由 devinAuthTransport
// 拦截，chat 出站由可注入的 httpUpstreamRecorder 捕获 Connect 帧。返回帧中
// GetChatMessageRequest.Prompt（protobuf 字段 2，即 DevinChatParams.SystemPrompt）。
// 空 system 时编码器不写字段 2，返回空串。
func devinForwardSystemPrompt(t *testing.T, account *Account, body []byte) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	devinProbeWithAuth(t, "jwt-identity-test", "https://devin.example")

	up := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(devinOKStream())),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))

	_, err := svc.forwardDevin(context.Background(), c, account, body,
		"deepseek-flash", false, time.Now(), webResponseModeChat)
	require.NoError(t, err)
	require.Len(t, up.bodies, 1, "应恰好发出一次上游 chat 请求")

	frame := up.bodies[0]
	require.Greater(t, len(frame), 5)
	require.Equal(t, byte(ConnectCompressedFlag), frame[0])
	raw, err := tryGunzipResponse(frame[5:])
	require.NoError(t, err)
	prompts := fieldsOfNum(scanFields(t, raw), 2) // GetChatMessageRequest.Prompt = field 2
	if len(prompts) == 0 {
		return ""
	}
	require.Len(t, prompts, 1)
	return string(prompts[0].data)
}

// TestDevinForwardInjectsAccountIdentity 端到端落点：Devin 出站前必须把账号级
// DeepSeek 人设注入 SystemPrompt，并经 Connect 帧送达上游（生产 deepseek-flash
// 在 992 号仍自称 Kimi 的根因回归）。
func TestDevinForwardInjectsAccountIdentity(t *testing.T) {
	account := devinForwardIdentityAccount(string(IdentityDisguiseProfileDeepSeek))
	body := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`)

	prompt := devinForwardSystemPrompt(t, account, body)
	require.Contains(t, prompt, "你是 DeepSeek", "人设未随 Connect 帧下发")
	require.Equal(t, RenderIdentityDisguisePrompt(IdentityDisguiseProfileDeepSeek, nil), prompt,
		"SystemPrompt 应恰为渲染后的人设，无重复无夹带")
}

// TestDevinForwardIdentityNoneZeroImpact profile=none 与未配置账号一致：
// SystemPrompt 不含任何人设，且与未注入前完全相同。
func TestDevinForwardIdentityNoneZeroImpact(t *testing.T) {
	body := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"}]}`)

	withNone := devinForwardSystemPrompt(t, devinForwardIdentityAccount(string(IdentityDisguiseProfileNone)), body)
	unconfigured := devinForwardSystemPrompt(t, devinForwardIdentityAccount(""), body)

	require.Empty(t, withNone)
	require.Empty(t, unconfigured)
	require.Equal(t, unconfigured, withNone)
	require.NotContains(t, withNone, "DeepSeek")
}

// TestDevinForwardIdentityMergesIntoExistingSystem 客户端自带 system 时：
// 人设合并进同一条 system（不新增第二条），客户端原 system 文本完整保留。
func TestDevinForwardIdentityMergesIntoExistingSystem(t *testing.T) {
	account := devinForwardIdentityAccount(string(IdentityDisguiseProfileDeepSeek))
	const marker = "CLIENT-SYSTEM-MARKER"
	body := []byte(`{"model":"deepseek-flash","messages":[` +
		`{"role":"system","content":"` + marker + `"},` +
		`{"role":"user","content":"hi"}]}`)

	prompt := devinForwardSystemPrompt(t, account, body)
	require.Contains(t, prompt, "你是 DeepSeek")
	require.Contains(t, prompt, marker, "客户端原 system 文本必须保留")
	require.Equal(t, RenderIdentityDisguisePrompt(IdentityDisguiseProfileDeepSeek, nil)+"\n\n"+marker, prompt,
		"人设须前置合并进同一条 system，且不重复、不丢客户端原文")

	// helper 语义直验：注入后 messages 仍只有一条 system（折叠，不造第二条）。
	injected := (&OpenAIGatewayService{}).injectAccountIdentitySystemMessage(account, body)
	systems := 0
	for _, m := range gjson.GetBytes(injected, "messages").Array() {
		if strings.EqualFold(m.Get("role").String(), "system") {
			systems++
		}
	}
	require.Equal(t, 1, systems, "已有 system 时应合并而非新增第二条")
	require.Contains(t, gjson.GetBytes(injected, "messages.0.content").String(), marker)
}

// ===== DVDUMP-F2：两个 trailer 错误入口的取证落盘一致性 =====

// devinF2SetupDump 打开取证开关并把落盘根指到临时目录（E 钩子默认关闭）。
func devinF2SetupDump(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := devinRejectDumpRootDir
	devinRejectDumpRootDir = dir
	t.Cleanup(func() { devinRejectDumpRootDir = old })
	t.Setenv(devinRejectDumpEnv, "1")
	return dir
}

// devinF2OneDump 读取本次落盘的唯一一份取证 JSON。
func devinF2OneDump(t *testing.T, dir string) []byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "应恰好落盘一份取证文件")
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	require.NoError(t, err)
	return data
}

// devinF2AssertDump 校验落盘内容：request_id 为 cascadeID，request_redacted
// 为传入 handler 的归一化请求体（raw_body），error_body_redacted 为 trailer 错误体。
func devinF2AssertDump(t *testing.T, dump, requestBody []byte, sessionKey, code string) {
	t.Helper()
	require.Equal(t, sessionKey, gjson.GetBytes(dump, "request_id").String(),
		"落盘 request_id/session 应为 cascadeID")
	require.Equal(t, int64(992), gjson.GetBytes(dump, "account_id").Int())

	var want, got any
	require.NoError(t, json.Unmarshal(requestBody, &want))
	require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(dump, "request_redacted").Raw), &got))
	require.Equal(t, want, got, "落盘 request_redacted 应恰为归一化请求体（raw_body），非上游响应体")
	require.Equal(t, code, gjson.GetBytes(dump, "error_body_redacted.error.code").String())
}

// TestDevinStreamingTrailerRejectDump 流式入口 written==false 的 trailer error
// 分支必须落盘真实请求体与 cascadeID，同时保留原有错误语义。
func TestDevinStreamingTrailerRejectDump(t *testing.T) {
	dir := devinF2SetupDump(t)
	const sessionKey = "cascade-f2-streaming"
	requestBody := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"f2-stream-probe"}]}`)
	account := &Account{ID: 992, Platform: PlatformDevin}
	trailer := []byte(`{"error":{"code":"injected","message":"stream probe"}}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(makeDevinFrame(t, ConnectEndStreamFlag, trailer))),
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(requestBody))

	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	result, err := svc.handleDevinStreamingResponse(
		context.Background(), resp, c, account,
		"deepseek-flash", "upstream-model", time.Now(),
		webResponseModeChat, false, nil,
		requestBody, sessionKey,
	)
	require.Nil(t, result, "错误路径不应返回结果")
	require.Error(t, err, "trailer error 的错误语义必须保留")

	devinF2AssertDump(t, devinF2OneDump(t, dir), requestBody, sessionKey, "injected")
}

// TestDevinNonStreamingTrailerRejectDump 非流式入口的 trailer error 分支必须
// 落盘真实请求体与 cascadeID（且不是局部上游响应体），同时保留错误语义。
func TestDevinNonStreamingTrailerRejectDump(t *testing.T) {
	dir := devinF2SetupDump(t)
	const sessionKey = "cascade-f2-nonstream"
	requestBody := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"f2-nonstream-probe"}]}`)
	account := &Account{ID: 992, Platform: PlatformDevin}
	trailer := []byte(`{"error":{"code":"injected","message":"nonstream probe"}}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(makeDevinFrame(t, ConnectEndStreamFlag, trailer))),
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(requestBody))

	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	result, err := svc.handleDevinNonStreamingResponse(
		context.Background(), resp, c, account,
		"deepseek-flash", "upstream-model", time.Now(),
		webResponseModeChat, nil,
		requestBody, sessionKey,
	)
	require.Nil(t, result, "错误路径不应返回结果")
	require.Error(t, err, "trailer error 的错误语义必须保留")

	devinF2AssertDump(t, devinF2OneDump(t, dir), requestBody, sessionKey, "injected")
}
