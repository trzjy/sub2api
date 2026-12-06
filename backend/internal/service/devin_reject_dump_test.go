//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func overrideDevinRejectDumpDirForTest(t *testing.T, dir string) {
	t.Helper()
	old := devinRejectDumpRootDir
	devinRejectDumpRootDir = dir
	t.Cleanup(func() { devinRejectDumpRootDir = old })
}

func readSingleDevinRejectDump(t *testing.T, dir string) (string, map[string]any) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	name := entries[0].Name()
	require.True(t, strings.HasSuffix(name, ".json"))
	raw, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	require.True(t, json.Valid(raw), "落盘内容必须是合法 JSON")
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	return string(raw), got
}

func TestDevinRejectDumpDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	overrideDevinRejectDumpDirForTest(t, dir)
	t.Setenv(devinRejectDumpEnv, "")

	maybeDumpDevinRejectedRequest(context.Background(), 7, "12345678-disabled", "req-model", "up-model",
		[]byte(`{"api_key":"sk-SHOULD-NOT-APPEAR"}`), nil)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "钩子关闭时不得落盘")
}

func TestDevinRejectDumpWritesRedactedJSON(t *testing.T) {
	dir := t.TempDir()
	overrideDevinRejectDumpDirForTest(t, dir)
	t.Setenv(devinRejectDumpEnv, "1")

	body := []byte(`{"api_key":"sk-DEVIN-SECRET1","authorization":"Bearer tok-DEVIN-SECRET2","messages":[{"role":"user","content":"plain token: keep this text"}]}`)
	errBody := []byte(`{"error":{"message":"bad ghp_DEVINSECRET123456","type":"invalid_request_error"}}`)
	maybeDumpDevinRejectedRequest(context.Background(), 42, "12345678-abcdef", "requested-model", "upstream-model", body, errBody)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Contains(t, entries[0].Name(), "-acct42-12345678.json")

	text, got := readSingleDevinRejectDump(t, dir)
	for _, field := range []string{
		`"captured_at"`, `"account_id"`, `"request_id"`, `"requested_model"`,
		`"upstream_model"`, `"body_bytes"`, `"truncated"`,
		`"request_redacted"`, `"error_body_redacted"`,
	} {
		require.Contains(t, text, field, "缺少字段: %s", field)
	}
	require.Contains(t, text, devinRejectDumpRedacted)
	require.NotContains(t, text, "sk-DEVIN-SECRET1")
	require.NotContains(t, text, "tok-DEVIN-SECRET2")
	require.NotContains(t, text, "ghp_DEVINSECRET123456")

	require.Equal(t, float64(42), got["account_id"])
	require.Equal(t, "12345678-abcdef", got["request_id"])
	require.Equal(t, "requested-model", got["requested_model"])
	require.Equal(t, "upstream-model", got["upstream_model"])
	require.Equal(t, float64(len(body)), got["body_bytes"])
	require.Equal(t, false, got["truncated"])

	req := got["request_redacted"].(map[string]any)
	require.Equal(t, devinRejectDumpRedacted, req["api_key"])
	require.Equal(t, devinRejectDumpRedacted, req["authorization"])
	messages := req["messages"].([]any)
	first := messages[0].(map[string]any)
	require.Equal(t, "plain token: keep this text", first["content"], "普通正文不得被宽泛脱敏")

	errObj := got["error_body_redacted"].(map[string]any)
	// error 不是敏感键，其字符串值里的高置信度字面量应被替换。
	errDetail := errObj["error"].(map[string]any)
	require.Contains(t, errDetail["message"].(string), devinRejectDumpRedacted)
}

func TestDevinRejectDumpTruncatesLargeBody(t *testing.T) {
	dir := t.TempDir()
	overrideDevinRejectDumpDirForTest(t, dir)
	t.Setenv(devinRejectDumpEnv, "1")

	originalSize := devinRejectDumpMaxBodyBytes + 1024
	large := bytes.Repeat([]byte("x"), originalSize)
	maybeDumpDevinRejectedRequest(context.Background(), 9, "large-req", "m", "m", large, nil)

	_, got := readSingleDevinRejectDump(t, dir)
	require.Equal(t, float64(originalSize), got["body_bytes"], "body_bytes 记原始长度")
	require.Equal(t, true, got["truncated"])
	stored, ok := got["request_redacted"].(string)
	require.True(t, ok, "截断后的非 JSON 原文应以字符串落盘")
	require.Len(t, stored, devinRejectDumpMaxBodyBytes)
}
