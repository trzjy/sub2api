package service

// Cursor 参数拒绝请求取证钩子。
//
// 默认关闭：只有环境变量 SUB2API_CURSOR_REJECT_DUMP 严格等于 "1" 时才会把
// 命中固定拒绝模板的入站请求体脱敏落盘，供后续重放做根因 A/B 实测。
// 关闭时只有一次 os.Getenv + 字符串比较，零行为变化；任何落盘失败只 warn，
// 不向调用方返回错误、不改变错误分类、不改变输出。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

const (
	// cursorRejectDumpEnv 开启值必须严格为 "1"。
	cursorRejectDumpEnv = "SUB2API_CURSOR_REJECT_DUMP"
	// cursorRejectDumpRedacted 是统一脱敏占位符。
	cursorRejectDumpRedacted = "[REDACTED]"
)

// cursorRejectDumpRootDir 是落盘根目录；生产固定为 /tmp/cursor-reject-capture，
// 仅在单测中被替换为临时目录。
var cursorRejectDumpRootDir = "/tmp/cursor-reject-capture"

// 结构化键名匹配：归一化（小写、去 _/-）后精确命中，避免把 max_tokens 这类
// 非敏感字段误伤。文本片段匹配则允许 api-key / API_KEY / bearer 等写法。
var cursorRejectDumpSensitiveKeys = map[string]struct{}{
	"apikey": {}, "authorization": {}, "authtoken": {}, "accesstoken": {},
	"refreshtoken": {}, "idtoken": {}, "token": {}, "secret": {},
	"clientsecret": {}, "cookie": {}, "credential": {}, "credentials": {},
	"password": {}, "passwd": {}, "privatekey": {}, "bearer": {},
}

const cursorRejectDumpTextKeyPattern = `api[_-]?key|apikey|authorization|auth[_-]?token|access[_-]?token|refresh[_-]?token|id[_-]?token|token|secret|cookie|credential|password|passwd|private[_-]?key|bearer`

var cursorRejectDumpEmbeddedSecretRE = regexp.MustCompile(
	`(?i)("?(` + cursorRejectDumpTextKeyPattern + `)"?\s*[:=]\s*)(?:(?:bearer|basic)\s+)?([^\s,;&}]+)`,
)

// cursorRejectDumpEnabled 判定钩子是否开启；未设置或任何非 "1" 的值都视为关闭。
func cursorRejectDumpEnabled() bool {
	return os.Getenv(cursorRejectDumpEnv) == "1"
}

// maybeDumpCursorRejectedRequest 由 upstream_parameter_notice 取证处调用。
// 关闭时立即返回；开启时仅做脱敏落盘，失败只 warn，调用方无感。
func maybeDumpCursorRejectedRequest(ctx context.Context, req *CursorExecutionRequest, accountID int64, model string) {
	if !cursorRejectDumpEnabled() {
		return
	}
	if req == nil || req.Chat == nil {
		return
	}
	name, bytesWritten, err := dumpCursorRejectedChat(ctx, cursorRejectDumpRootDir, req.Chat, accountID, model)
	if err != nil {
		zap.L().Warn("cursor_reject_dump_failed", zap.Error(err))
		return
	}
	cursorPhaseLog(ctx, zapcore.InfoLevel, "cursor_reject_dump_written", model,
		zap.String("file", name),
		zap.Int64("account_id", accountID),
		zap.Int("bytes", bytesWritten))
}

// dumpCursorRejectedChat 执行实际落盘，返回（basename, 字节数, error）。
// 目录 0700、文件 0600；文件名 <UTC时间戳>-acct<accountID>-<requestID前8位>.json。
func dumpCursorRejectedChat(ctx context.Context, dir string, chat *apicompat.ChatCompletionsRequest, accountID int64, model string) (string, int, error) {
	payload, err := buildCursorRejectDumpPayload(chat)
	if err != nil {
		return "", 0, fmt.Errorf("cursor reject dump: marshal chat: %w", err)
	}
	requestID, _ := ctx.Value(ctxkey.RequestID).(string)
	shortID := requestID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	name := fmt.Sprintf("%s-acct%d-%s.json", stamp, accountID, shortID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", 0, fmt.Errorf("cursor reject dump: mkdir %q: %w", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0600); err != nil {
		return "", 0, fmt.Errorf("cursor reject dump: write %q: %w", name, err)
	}
	return name, len(payload), nil
}

// buildCursorRejectDumpPayload 产出脱敏后的 indent JSON，始终保证是合法 JSON。
func buildCursorRejectDumpPayload(chat *apicompat.ChatCompletionsRequest) ([]byte, error) {
	if chat == nil {
		return []byte("null"), nil
	}
	raw, err := json.Marshal(chat)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	return json.MarshalIndent(redactCursorRejectDumpValue(generic), "", "  ")
}

// redactCursorRejectDumpValue 递归脱敏：
//   - 敏感键的值统一替换为 [REDACTED]；
//   - 普通字符串值里出现的 "api_key: xxx" / "Bearer xxx" 等片段也做正则替换。
func redactCursorRejectDumpValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, val := range x {
			if isCursorRejectDumpSensitiveKey(key) {
				out[key] = cursorRejectDumpRedacted
				continue
			}
			out[key] = redactCursorRejectDumpValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactCursorRejectDumpValue(item)
		}
		return out
	case string:
		return cursorRejectDumpEmbeddedSecretRE.ReplaceAllString(x, "${1}"+cursorRejectDumpRedacted)
	default:
		return v
	}
}

func isCursorRejectDumpSensitiveKey(key string) bool {
	_, ok := cursorRejectDumpSensitiveKeys[normalizeCursorRejectDumpKey(key)]
	return ok
}

func normalizeCursorRejectDumpKey(key string) string {
	key = strings.ToLower(key)
	key = strings.ReplaceAll(key, "_", "")
	return strings.ReplaceAll(key, "-", "")
}
