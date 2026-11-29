package service

// Cursor 参数拒绝请求取证钩子。
//
// 默认关闭：只有环境变量 SUB2API_CURSOR_REJECT_DUMP 严格等于 "1" 时才会把
// 命中固定拒绝模板的入站请求体脱敏落盘，供后续重放做根因 A/B 实测。
// 关闭时只有一次 os.Getenv + 字符串比较，零行为变化；任何落盘失败只 warn，
// 不向调用方返回错误、不改变错误分类、不改变输出。
//
// 取证完整性约束（2026-11-30 加固）：
//   - 必须落盘**原始入站 body**（req.RawBody），不能只存归一化后的 req.Chat：
//     协议转换会丢 thinking / tool_use / cache_control 的 wire 结构，重放体
//     必须与失败时一致，否则 A/B 实测没有意义。
//   - 消息正文里的普通文字（如 "token: something"、配置片段）必须原样保留；
//     脱敏只针对明确的敏感键与极少数高置信度凭据字面量，不得对整个正文做
//     宽泛的 "key: value" 正则替换——那会毁掉根因证据本身。
//   - 默认目录落在持久化挂载卷 /app/data，容器重建不丢证据。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

const (
	// cursorRejectDumpEnv 开启值必须严格为 "1"。
	cursorRejectDumpEnv = "SUB2API_CURSOR_REJECT_DUMP"
	// cursorRejectDumpRedacted 是统一脱敏占位符。
	cursorRejectDumpRedacted = "[REDACTED]"
	// cursorRejectDumpDefaultDir 落在 /app/data：生产 compose 把宿主机
	// /opt/sub2api-data/data 挂到容器 /app/data，容器重建不丢证据。
	cursorRejectDumpDefaultDir = "/app/data/cursor-reject-capture"
)

// cursorRejectDumpRootDir 是落盘根目录；仅在单测中被替换为临时目录。
var cursorRejectDumpRootDir = cursorRejectDumpDefaultDir

// 结构化键名匹配：归一化（小写、去 _/-）后精确命中，避免把 max_tokens 这类
// 非敏感字段误伤。这是脱敏的主手段，覆盖任意嵌套深度的敏感字段值。
var cursorRejectDumpSensitiveKeys = map[string]struct{}{
	"apikey": {}, "authorization": {}, "authtoken": {}, "accesstoken": {},
	"refreshtoken": {}, "idtoken": {}, "token": {}, "secret": {},
	"clientsecret": {}, "cookie": {}, "credential": {}, "credentials": {},
	"password": {}, "passwd": {}, "privatekey": {}, "bearer": {},
}

// cursorRejectDumpCredentialLiteralRE 只匹配**高置信度凭据字面量**：
// sk- / gh[pousr]_ / github_pat_ / AKIA / JWT 三段式 / Bearer + 长 token。
// 普通正文里的 "token: something"、"api_key: 只是配置说明" 不会命中，
// 原文完整保留；这正是一字不改重放 wire 做 A/B 所必需的前提。
var cursorRejectDumpCredentialLiteralRE = regexp.MustCompile(
	`(?i)\b(?:sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|AKIA[A-Z0-9]{12,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|bearer\s+[A-Za-z0-9._~+/=-]{16,})`,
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
	name, bytesWritten, err := dumpCursorRejectedRequest(ctx, cursorRejectDumpRootDir, req, accountID, model)
	if err != nil {
		zap.L().Warn("cursor_reject_dump_failed", zap.Error(err))
		return
	}
	cursorPhaseLog(ctx, zapcore.InfoLevel, "cursor_reject_dump_written", model,
		zap.String("file", name),
		zap.Int64("account_id", accountID),
		zap.Int("bytes", bytesWritten))
}

// dumpCursorRejectedRequest 执行实际落盘，返回（basename, 字节数, error）。
// 目录 0700、文件 0600；文件名 <UTC时间戳>-acct<accountID>-<requestID前8位>.json。
func dumpCursorRejectedRequest(ctx context.Context, dir string, req *CursorExecutionRequest, accountID int64, model string) (string, int, error) {
	requestID, _ := ctx.Value(ctxkey.RequestID).(string)
	capturedAt := time.Now().UTC()
	payload, err := buildCursorRejectDumpPayload(req, accountID, model, requestID, capturedAt)
	if err != nil {
		return "", 0, fmt.Errorf("cursor reject dump: build payload: %w", err)
	}
	shortID := requestID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	stamp := capturedAt.Format("20060102T150405.000000000Z")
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
// 顶层同时带齐定位字段与两份请求体：raw_body（原始入站 wire）与 chat（归一化
// Chat），语义序列只记结构/长度/hash，不含提示正文。
func buildCursorRejectDumpPayload(req *CursorExecutionRequest, accountID int64, model, requestID string, capturedAt time.Time) ([]byte, error) {
	if req == nil || req.Chat == nil {
		return []byte("null"), nil
	}
	rawBody, err := cursorRejectDumpRawBody(req)
	if err != nil {
		return nil, err
	}
	chatGeneric, err := cursorRejectDumpGeneric(req.Chat)
	if err != nil {
		return nil, fmt.Errorf("marshal chat: %w", err)
	}
	payload := map[string]any{
		"schema_version":    2,
		"captured_at":       capturedAt.Format(time.RFC3339Nano),
		"request_id":        requestID,
		"account_id":        accountID,
		"model":             model,
		"inbound_protocol":  cursorRejectDumpProtocolName(req.Protocol),
		"index_protocol":    req.IndexProtocol,
		"raw_body":          rawBody,
		"chat":              chatGeneric,
		"semantic_messages": cursorRejectDumpSemanticMetadata(req.SemanticMessages),
	}
	return json.MarshalIndent(redactCursorRejectDumpValue(payload), "", "  ")
}

// cursorRejectDumpRawBody 取原始入站 body：
//   - req.RawBody 非空时按 JSON 解析成通用结构（保留 thinking/tool_use/cache_control
//     等全部字段）；非 JSON 则保留原文字符串，绝不丢证据。
//   - 仅有归一化 Chat 的旧调用方退化为 Chat 的 JSON 表示。
func cursorRejectDumpRawBody(req *CursorExecutionRequest) (any, error) {
	if len(req.RawBody) > 0 {
		var generic any
		if err := json.Unmarshal(req.RawBody, &generic); err == nil {
			return generic, nil
		}
		return string(req.RawBody), nil
	}
	return cursorRejectDumpGeneric(req.Chat)
}

// cursorRejectDumpGeneric 把任意值经 JSON round-trip 转成通用结构（map/slice）。
func cursorRejectDumpGeneric(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	return generic, nil
}

// cursorRejectDumpProtocolName 把协议枚举写成可读且稳定的字符串。
func cursorRejectDumpProtocolName(p cursorProtocol) string {
	switch p {
	case cursorProtocolChat:
		return "chat"
	case cursorProtocolAnthropic:
		return "anthropic"
	case cursorProtocolResponses:
		return "responses"
	case cursorProtocolGemini:
		return "gemini"
	default:
		return fmt.Sprintf("unknown(%d)", int(p))
	}
}

// cursorRejectDumpSemanticMetadata 只记语义序列的角色/结构/字节长度/hash，
// 不记任何提示正文——正文已由 raw_body 与 chat 完整承载。
func cursorRejectDumpSemanticMetadata(sems []cursorSemanticMessage) []any {
	out := make([]any, 0, len(sems))
	for _, sem := range sems {
		raw, err := json.Marshal(sem.raw)
		if err != nil {
			raw = []byte{}
		}
		sum := sha256.Sum256(raw)
		out = append(out, map[string]any{
			"role":                   sem.role,
			"container":              fmt.Sprint(sem.container),
			"source_container_index": sem.sourceContainerIndex,
			"content_bytes":          len(raw),
			"content_sha256":         hex.EncodeToString(sum[:]),
		})
	}
	return out
}

// redactCursorRejectDumpValue 递归脱敏：
//   - 敏感键的值统一替换为 [REDACTED]（任意嵌套深度均生效）；
//   - 普通字符串只对高置信度凭据字面量做替换，消息正文中的普通文字原样保留。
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
		return cursorRejectDumpCredentialLiteralRE.ReplaceAllString(x, cursorRejectDumpRedacted)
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
