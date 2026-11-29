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
