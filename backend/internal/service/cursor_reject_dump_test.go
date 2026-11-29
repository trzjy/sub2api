//go:build unit

package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func rejectDumpTestChat(text string) *apicompat.ChatCompletionsRequest {
	content, err := json.Marshal(text)
	if err != nil {
		panic(err)
	}
	return &apicompat.ChatCompletionsRequest{
		Model:    "cursor-test-model",
		Messages: []apicompat.ChatMessage{{Role: "user", Content: json.RawMessage(content)}},
	}
}

func overrideRejectDumpDirForTest(t *testing.T, dir string) {
	t.Helper()
	old := cursorRejectDumpRootDir
	cursorRejectDumpRootDir = dir
	t.Cleanup(func() { cursorRejectDumpRootDir = old })
}

func readSingleRejectDump(t *testing.T, dir string) []byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	require.NoError(t, err)
	require.True(t, json.Valid(raw), "落盘内容必须是合法 JSON")
	return raw
}

func TestRejectDumpDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "")

	maybeDumpCursorRejectedRequest(context.Background(), &CursorExecutionRequest{
		Chat:  rejectDumpTestChat("api_key=sk-SHOULD-NOT-APPEAR"),
		Model: "m",
	}, 7, "m")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "钩子关闭时不得落盘")
}

func TestRejectDumpRequiresExactEnvValue(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "true")

	maybeDumpCursorRejectedRequest(context.Background(), &CursorExecutionRequest{
		Chat: rejectDumpTestChat("api_key=sk-SHOULD-NOT-APPEAR"),
	}, 7, "m")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "非 '1' 的值不得开启钩子")
}

func TestRejectDumpWritesRedactedJSON(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "1")

	secret := "api_key=sk-REJECTDUMP-SECRET1 Authorization: Bearer tok-REJECTDUMP-SECRET2"
	chat := rejectDumpTestChat(secret)
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "12345678-abcdef")
	maybeDumpCursorRejectedRequest(ctx, &CursorExecutionRequest{
		Chat:  chat,
		Model: "cursor-test-model",
	}, 42, "upstream-model")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	name := entries[0].Name()
	require.True(t, strings.HasSuffix(name, ".json"))
	require.Contains(t, name, "-acct42-12345678.json")

	path := filepath.Join(dir, name)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, json.Valid(raw), "落盘内容必须是合法 JSON")
	text := string(raw)
	require.Contains(t, text, `"messages"`)
	require.Contains(t, text, cursorRejectDumpRedacted)
	require.NotContains(t, text, "sk-REJECTDUMP-SECRET1")
	require.NotContains(t, text, "tok-REJECTDUMP-SECRET2")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), dirInfo.Mode().Perm()&0700)
}

func TestRejectDumpRedactsSensitiveKeysRecursively(t *testing.T) {
	in := map[string]any{
		"api_key": "sk-STRUCT-SECRET",
		"messages": []any{
			map[string]any{"role": "user", "content": "plain text"},
			map[string]any{"extra": map[string]any{
				"Authorization": "Bearer tok-STRUCT-SECRET",
				"max_tokens":    123,
			}},
		},
	}
	out, ok := redactCursorRejectDumpValue(in).(map[string]any)
	require.True(t, ok)
	require.Equal(t, cursorRejectDumpRedacted, out["api_key"])

	msgs, ok := out["messages"].([]any)
	require.True(t, ok)
	extra, ok := msgs[1].(map[string]any)["extra"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, cursorRejectDumpRedacted, extra["Authorization"])
	require.Equal(t, 123, extra["max_tokens"], "非敏感字段不应被误伤")
}

func TestRejectDumpWriteFailureDoesNotBreakCaller(t *testing.T) {
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0600))
	overrideRejectDumpDirForTest(t, filepath.Join(blocker, "child"))
	t.Setenv(cursorRejectDumpEnv, "1")

	require.NotPanics(t, func() {
		maybeDumpCursorRejectedRequest(context.Background(), &CursorExecutionRequest{
			Chat:  rejectDumpTestChat("api_key=sk-X"),
			Model: "m",
		}, 1, "m")
	})
}

// ---------------------------------------------------------------------------
// 2026-11-30 加固新增：证据完整性
// ---------------------------------------------------------------------------

func TestRejectDumpDefaultDirIsPersistentVolume(t *testing.T) {
	require.Equal(t, "/app/data/cursor-reject-capture", cursorRejectDumpDefaultDir)
	require.Equal(t, cursorRejectDumpDefaultDir, cursorRejectDumpRootDir,
		"默认目录必须落在生产持久化挂载卷；单测 override 会在 Cleanup 还原")
}

func TestRejectDumpPreservesPlainTextInMessageContent(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "1")

	plain := "我们讨论 token: something 这段普通文字，还有 api_key: 只是配置说明，不要脱敏"
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "plain-text-01")
	maybeDumpCursorRejectedRequest(ctx, &CursorExecutionRequest{
		Chat:          rejectDumpTestChat(plain),
		Protocol:      cursorProtocolAnthropic,
		IndexProtocol: "anthropic",
	}, 9, "plain-model")

	text := string(readSingleRejectDump(t, dir))
	require.Contains(t, text, "token: something", "正文里的普通文字不得被误脱敏")
	require.Contains(t, text, "api_key: 只是配置说明", "正文里的普通文字不得被误脱敏")
	require.NotContains(t, text, cursorRejectDumpRedacted, "没有真实密钥时不应出现脱敏占位符")
}

func TestRejectDumpTopLevelMetadata(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "1")

	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "meta-req-1234")
	maybeDumpCursorRejectedRequest(ctx, &CursorExecutionRequest{
		Chat:          rejectDumpTestChat("hello"),
		Protocol:      cursorProtocolResponses,
		IndexProtocol: "responses-index",
	}, 77, "meta-model")

	var payload map[string]any
	require.NoError(t, json.Unmarshal(readSingleRejectDump(t, dir), &payload))
	require.Equal(t, "responses", payload["inbound_protocol"])
	require.Equal(t, "responses-index", payload["index_protocol"])
	require.Equal(t, float64(77), payload["account_id"])
	require.Equal(t, "meta-model", payload["model"])
	require.Equal(t, "meta-req-1234", payload["request_id"], "必须保留完整 request_id 以便定位原请求")
	require.NotEmpty(t, payload["captured_at"])
}

func TestRejectDumpIncludesRawBody(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "1")

	// 原始 wire 含协议转换会丢的结构：thinking / cache_control / tool_use。
	rawBody := []byte(`{
		"model":"wire-model",
		"thinking":{"type":"enabled","budget_tokens":4096},
		"messages":[{"role":"user","content":[
			{"type":"text","text":"当前轮 user_message 正文","cache_control":{"type":"ephemeral"}},
			{"type":"tool_use","id":"tu_1","name":"Read","input":{}}
		]}]
	}`)
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "raw-body-01")
	maybeDumpCursorRejectedRequest(ctx, &CursorExecutionRequest{
		Chat:          rejectDumpTestChat("当前轮 user_message 正文"),
		RawBody:       rawBody,
		Protocol:      cursorProtocolAnthropic,
		IndexProtocol: "anthropic",
	}, 5, "wire-model")

	raw := readSingleRejectDump(t, dir)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	rb, ok := payload["raw_body"].(map[string]any)
	require.True(t, ok, "raw_body 必须是结构化对象，不能只存归一化 Chat")
	require.Contains(t, rb, "thinking")
	require.Contains(t, rb, "messages")

	text := string(raw)
	require.Contains(t, text, "当前轮 user_message 正文", "原始消息正文必须原文落盘")
	require.Contains(t, text, "cache_control")
	require.Contains(t, text, "tool_use")
	require.Contains(t, text, "budget_tokens")
}

func TestRejectDumpStillRedactsStructuredSecrets(t *testing.T) {
	in := map[string]any{
		"api_key": "sk-STRUCT-SECRET",
		"headers": map[string]any{"Authorization": "Bearer tok-STRUCT-SECRET"},
	}
	out, ok := redactCursorRejectDumpValue(in).(map[string]any)
	require.True(t, ok)
	require.Equal(t, cursorRejectDumpRedacted, out["api_key"])
	headers, ok := out["headers"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, cursorRejectDumpRedacted, headers["Authorization"])
}
