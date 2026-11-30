//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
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

// ---------------------------------------------------------------------------
// 会话序列取证（SUB2API_CURSOR_SEQUENCE_DUMP）
// ---------------------------------------------------------------------------

func sessionSequenceReq(rawBody string) *CursorExecutionRequest {
	return &CursorExecutionRequest{
		Chat:     rejectDumpTestChat("session sequence body"),
		RawBody:  []byte(rawBody),
		Model:    "deepseek-flash",
		Protocol: cursorProtocolResponses,
	}
}

func sessionSequenceSessionsDir(root string) string {
	return filepath.Join(root, cursorSequenceDumpDirName)
}

func sessionSequenceListDirs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func sessionSequenceListJSON(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func TestSessionSequenceGroupsByPromptCacheKey(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorSequenceDumpEnv, "1")

	// 同一会话键的连续 3 个请求（模拟同一 Codex CLI 会话的连续重试），
	// 每次 input 前缀不同——这正是单条 raw_body 无法复现的会话演进。
	rawBodies := []string{
		`{"model":"deepseek-flash","prompt_cache_key":"session-508308c5-aaaa","input":[{"type":"message","role":"user","content":"turn1"}]}`,
		`{"model":"deepseek-flash","prompt_cache_key":"session-508308c5-aaaa","input":[{"type":"reasoning","summary":[{"text":"r1"}]},{"type":"message","role":"user","content":"turn2"}]}`,
		`{"model":"deepseek-flash","prompt_cache_key":"session-508308c5-aaaa","input":[{"type":"reasoning","summary":[{"text":"r1"}]},{"type":"message","role":"user","content":"turn3"}]}`,
	}
	for i, raw := range rawBodies {
		ctx := context.WithValue(context.Background(), ctxkey.RequestID, fmt.Sprintf("req-%08d", i))
		maybeDumpCursorSessionRequest(ctx, sessionSequenceReq(raw), 1001)
	}

	sessionDirs := sessionSequenceListDirs(t, sessionSequenceSessionsDir(dir))
	require.Equal(t, []string{"session-508308c5-aaaa"}, sessionDirs, "同一 prompt_cache_key 必须落盘到同一会话目录")

	files := sessionSequenceListJSON(t, filepath.Join(sessionSequenceSessionsDir(dir), "session-508308c5-aaaa"))
	require.Len(t, files, 3, "连续 3 个请求应各落一个文件")
	for i, name := range files {
		require.True(t, strings.HasPrefix(name, fmt.Sprintf("%06d-", i+1)), "序号应按落盘顺序递增: %s", name)
		raw, err := os.ReadFile(filepath.Join(sessionSequenceSessionsDir(dir), "session-508308c5-aaaa", name))
		require.NoError(t, err)
		require.True(t, json.Valid(raw))
		var payload map[string]any
		require.NoError(t, json.Unmarshal(raw, &payload))
		require.Equal(t, "session-508308c5-aaaa", payload["session_key"])
		require.Equal(t, float64(1001), payload["account_id"])
		require.Equal(t, "responses", payload["inbound_protocol"])
		rb, ok := payload["raw_body"].(map[string]any)
		require.True(t, ok)
		require.Contains(t, rb, "input", "raw_body 必须保留原始 input 数组以便重放演进")
	}
	// 第二个请求起出现 reasoning item，必须原文落盘（顶层无 reasoning 参数的根因证据）。
	second, err := os.ReadFile(filepath.Join(sessionSequenceSessionsDir(dir), "session-508308c5-aaaa", files[1]))
	require.NoError(t, err)
	require.Contains(t, string(second), "reasoning")
	require.Contains(t, string(second), "turn2")
}

func TestSessionSequenceDifferentKeysSeparateDirs(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorSequenceDumpEnv, "1")

	raws := []string{
		`{"prompt_cache_key":"session-A","input":[]}`,
		`{"prompt_cache_key":"session-B","input":[]}`,
		`{"prompt_cache_key":"session-A","input":[]}`,
	}
	for i, raw := range raws {
		ctx := context.WithValue(context.Background(), ctxkey.RequestID, fmt.Sprintf("multi-%08d", i))
		maybeDumpCursorSessionRequest(ctx, sessionSequenceReq(raw), 7)
	}

	require.Equal(t, []string{"session-A", "session-B"}, sessionSequenceListDirs(t, sessionSequenceSessionsDir(dir)))
	require.Len(t, sessionSequenceListJSON(t, filepath.Join(sessionSequenceSessionsDir(dir), "session-A")), 2)
	require.Len(t, sessionSequenceListJSON(t, filepath.Join(sessionSequenceSessionsDir(dir), "session-B")), 1)
}

func TestSessionSequenceRejectMarkerAndSessionKey(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorRejectDumpEnv, "1")
	t.Setenv(cursorSequenceDumpEnv, "1")

	raw := `{"model":"deepseek-flash","prompt_cache_key":"session-marker-01","input":[{"type":"message","role":"user","content":"hi"}]}`
	req := sessionSequenceReq(raw)
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "marker-req-01")
	maybeDumpCursorSessionRequest(ctx, req, 1009)
	maybeDumpCursorRejectedRequest(ctx, req, 1009, "upstream-deepseek-flash")

	// 单条 dump 仍在根目录，格式向后兼容，仅新增 session_key 顶层字段。
	var single []string
	for _, e := range mustReadDir(t, dir) {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			single = append(single, e.Name())
		}
	}
	require.Len(t, single, 1, "单条拒绝 dump 仍落在根目录")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(mustReadFile(t, filepath.Join(dir, single[0])), &payload))
	require.Equal(t, "session-marker-01", payload["session_key"])
	require.Equal(t, "upstream-deepseek-flash", payload["model"])
	require.Equal(t, "marker-req-01", payload["request_id"])
	require.Equal(t, "responses", payload["inbound_protocol"], "既有字段不得被改动")

	// marker 为 JSONL：每次拒绝追加一行，含时间戳/request_id/model/account_id/session_key。
	markerPath := filepath.Join(sessionSequenceSessionsDir(dir), "session-marker-01", cursorSequenceRejectMarkerName)
	lines := strings.Split(strings.TrimSpace(string(mustReadFile(t, markerPath))), "\n")
	require.Len(t, lines, 1)
	var event map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &event))
	require.Equal(t, "REJECTED", event["marker"])
	require.Equal(t, "session-marker-01", event["session_key"])
	require.Equal(t, "marker-req-01", event["request_id"])
	require.Equal(t, "upstream-deepseek-flash", event["model"])
	require.Equal(t, float64(1009), event["account_id"])
	require.NotEmpty(t, event["captured_at"])
}

func TestSessionSequenceRetainsOnlyLatest20(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorSequenceDumpEnv, "1")

	key := "session-trim-20"
	raw := fmt.Sprintf(`{"prompt_cache_key":%q,"input":[]}`, key)
	for i := 0; i < 25; i++ {
		ctx := context.WithValue(context.Background(), ctxkey.RequestID, fmt.Sprintf("trim-%08d", i))
		maybeDumpCursorSessionRequest(ctx, sessionSequenceReq(raw), 3)
	}

	sessionDir := filepath.Join(sessionSequenceSessionsDir(dir), key)
	files := sessionSequenceListJSON(t, sessionDir)
	require.Len(t, files, cursorSequenceMaxFiles, "每个会话目录最多保留 20 个请求文件")
	require.True(t, strings.HasPrefix(files[0], "000006-"), "最旧的 5 个应被删除: %s", files[0])
	require.True(t, strings.HasPrefix(files[len(files)-1], "000025-"), "最新一个应保留: %s", files[len(files)-1])
}

func TestSessionSequenceSanitizesPathTraversal(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorSequenceDumpEnv, "1")

	key := "../../etc/passwd"
	raw := fmt.Sprintf(`{"prompt_cache_key":%q,"input":[]}`, key)
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "traverse-01")
	maybeDumpCursorSessionRequest(ctx, sessionSequenceReq(raw), 1)

	safe := sanitizeCursorSessionKey(key)
	require.Equal(t, "______etc_passwd", safe)
	require.Equal(t, []string{safe}, sessionSequenceListDirs(t, sessionSequenceSessionsDir(dir)),
		"路径穿越字符必须被替换为安全字符，且只能落在 sessions/ 下")
	require.NoDirExists(t, filepath.Join(dir, "etc"), "不得逃逸出 sessions 目录")
	require.Equal(t, []string{cursorSequenceDumpDirName}, sessionSequenceListDirs(t, dir),
		"落盘根目录下只应有 sessions 一个子目录，不得因路径穿越创建其它目录")

	files := sessionSequenceListJSON(t, filepath.Join(sessionSequenceSessionsDir(dir), safe))
	require.Len(t, files, 1)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(mustReadFile(t, filepath.Join(sessionSequenceSessionsDir(dir), safe, files[0])), &payload))
	require.Equal(t, key, payload["session_key"], "脱敏后的目录名不影响原始 session_key 的关联")

	// 超长键截断（防超长文件名）。
	longKey := strings.Repeat("a", 200)
	require.Len(t, sanitizeCursorSessionKey(longKey), cursorSessionKeyMaxLen)
}

func TestSessionSequenceDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorSequenceDumpEnv, "")

	raw := `{"prompt_cache_key":"session-disabled","input":[]}`
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "disabled-01")
	maybeDumpCursorSessionRequest(ctx, sessionSequenceReq(raw), 1)
	require.NoDirExists(t, sessionSequenceSessionsDir(dir), "开关关闭时不得创建 sessions 目录")
}

func TestSessionSequenceFallbackKeyWithoutPromptCacheKey(t *testing.T) {
	dir := t.TempDir()
	overrideRejectDumpDirForTest(t, dir)
	t.Setenv(cursorSequenceDumpEnv, "1")

	// 非 responses 入站或缺失 prompt_cache_key：回退 APIKeyID+model 分组。
	req := sessionSequenceReq(`{"model":"deepseek-flash","input":[]}`)
	req.Identity.APIKeyID = 4242
	ctx := context.WithValue(context.Background(), ctxkey.RequestID, "fallback-01")
	maybeDumpCursorSessionRequest(ctx, req, 1)

	require.Equal(t, "key4242-deepseek-flash", sanitizeCursorSessionKey(cursorRejectDumpSessionKey(req)))
	require.Equal(t, []string{"key4242-deepseek-flash"}, sessionSequenceListDirs(t, sessionSequenceSessionsDir(dir)))
}

func mustReadDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	return entries
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}
