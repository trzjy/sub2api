package service

// Devin 拒绝请求取证钩子（DVDUMP-E）。
//
// 默认关闭：只有环境变量 SUB2API_DEVIN_REJECT_DUMP 严格等于 "1" 时才会把
// 入站请求体与上游错误体脱敏落盘，供 DV200-B 后续重放做根因 A/B 实测。
// 关闭时只有一次 os.Getenv + 字符串比较，零落盘；任何落盘失败只 slog.Warn，
// 不向调用方返回错误、不改变错误分类、不改变输出。
//
// 形态照抄 cursor_reject_dump.go：独立 env 开关、默认落 /app/data 持久化卷、
// 结构化敏感键递归替换 + 高置信度凭据字面量正则替换；JSON 解析失败保留原文
// 字符串并同样过字面量正则，不丢证据。请求体落盘上限 512KiB，超限截断但
// body_bytes 记原始长度，避免 2.7MB 请求把磁盘写爆。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// devinRejectDumpEnv 开启值必须严格为 "1"。
	devinRejectDumpEnv = "SUB2API_DEVIN_REJECT_DUMP"
	// devinRejectDumpRedacted 是统一脱敏占位符。
	devinRejectDumpRedacted = "[REDACTED]"
	// devinRejectDumpDefaultDir 落在 /app/data：生产 compose 把宿主机
	// /opt/sub2api-data/data 挂到容器 /app/data，容器重建不丢证据。
	devinRejectDumpDefaultDir = "/app/data/devin-reject-capture"
	// devinRejectDumpMaxBodyBytes 是请求体落盘上限（512KiB）。
	devinRejectDumpMaxBodyBytes = 512 * 1024
)

// devinRejectDumpRootDir 是落盘根目录；仅在单测中被替换为临时目录。
var devinRejectDumpRootDir = devinRejectDumpDefaultDir

// 结构化键名匹配：归一化（小写、去 _/-）后精确命中，避免把 max_tokens 这类
// 非敏感字段误伤。键集与 Cursor 钩子保持一致，覆盖任意嵌套深度。
var devinRejectDumpSensitiveKeys = map[string]struct{}{
	"apikey": {}, "authorization": {}, "authtoken": {}, "accesstoken": {},
	"refreshtoken": {}, "idtoken": {}, "token": {}, "secret": {},
	"clientsecret": {}, "cookie": {}, "credential": {}, "credentials": {},
	"password": {}, "passwd": {}, "privatekey": {}, "bearer": {},
}

// devinRejectDumpCredentialLiteralRE 只匹配高置信度凭据字面量：
// sk- / gh[pousr]_ / github_pat_ / AKIA / JWT 三段式 / Bearer + 长 token。
var devinRejectDumpCredentialLiteralRE = regexp.MustCompile(
	`(?i)\b(?:sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,}|AKIA[A-Z0-9]{12,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|bearer\s+[A-Za-z0-9._~+/=-]{16,})`,
)

// maybeDumpDevinRejectedRequest 在 Devin 请求被拒绝时调用。
// 关闭时立即返回；开启时仅做脱敏落盘，失败只 warn，调用方无感。
func maybeDumpDevinRejectedRequest(ctx context.Context, accountID int64, requestID string, requestedModel string, upstreamModel string, body []byte, errBody []byte) {
	if os.Getenv(devinRejectDumpEnv) != "1" {
		return
	}
	capturedAt := time.Now().UTC()
	payload, err := buildDevinRejectDumpPayload(capturedAt, accountID, requestID, requestedModel, upstreamModel, body, errBody)
	if err != nil {
		slog.Warn("devin_reject_dump_failed", "error", err)
		return
	}

	name := fmt.Sprintf("%s-acct%d-%s.json",
		capturedAt.Format("20060102T150405.000000000Z"), accountID, devinRejectDumpShortID(requestID))
	if err := os.MkdirAll(devinRejectDumpRootDir, 0700); err != nil {
		slog.Warn("devin_reject_dump_failed", "error", err)
		return
	}
	if err := os.WriteFile(filepath.Join(devinRejectDumpRootDir, name), payload, 0600); err != nil {
		slog.Warn("devin_reject_dump_failed", "error", err)
	}
}

// buildDevinRejectDumpPayload 产出脱敏后的 indent JSON，始终保证是合法 JSON。
// body_bytes 记原始长度；truncated 表示是否达到 512KiB 落盘上限。
func buildDevinRejectDumpPayload(capturedAt time.Time, accountID int64, requestID, requestedModel, upstreamModel string, body, errBody []byte) ([]byte, error) {
	bodyBytes := len(body)
	truncated := bodyBytes > devinRejectDumpMaxBodyBytes
	storedBody := body
	if truncated {
		storedBody = body[:devinRejectDumpMaxBodyBytes]
	}

	payload := map[string]any{
		"captured_at":         capturedAt.Format(time.RFC3339Nano),
		"account_id":          accountID,
		"request_id":          requestID,
		"requested_model":     requestedModel,
		"upstream_model":      upstreamModel,
		"body_bytes":          bodyBytes,
		"truncated":           truncated,
		"request_redacted":    devinRejectDumpBodyValue(storedBody),
		"error_body_redacted": devinRejectDumpBodyValue(errBody),
	}
	return json.MarshalIndent(redactDevinRejectDumpValue(payload), "", "  ")
}

// devinRejectDumpBodyValue 把 raw body 转成可落盘的通用结构：
// JSON 解析成功保留结构，失败则保留原文字符串（不丢证据）。
func devinRejectDumpBodyValue(raw []byte) any {
	if len(raw) == 0 {
		return ""
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err == nil {
		return generic
	}
	return string(raw)
}

// devinRejectDumpShortID 取 requestID 前 8 位，并把不适合做文件名的字符替换为 _，
// 防止外部传入的 ID 造成路径穿越；正常 UUID 形态不受影响。
func devinRejectDumpShortID(requestID string) string {
	short := requestID
	if len(short) > 8 {
		short = short[:8]
	}
	var b strings.Builder
	for _, r := range short {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// redactDevinRejectDumpValue 递归脱敏：
//   - 敏感键的值统一替换为 [REDACTED]（任意嵌套深度均生效）；
//   - 普通字符串只对高置信度凭据字面量做替换，正文普通文字原样保留。
func redactDevinRejectDumpValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, val := range x {
			if isDevinRejectDumpSensitiveKey(key) {
				out[key] = devinRejectDumpRedacted
				continue
			}
			out[key] = redactDevinRejectDumpValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactDevinRejectDumpValue(item)
		}
		return out
	case string:
		return devinRejectDumpCredentialLiteralRE.ReplaceAllString(x, devinRejectDumpRedacted)
	default:
		return v
	}
}

func isDevinRejectDumpSensitiveKey(key string) bool {
	_, ok := devinRejectDumpSensitiveKeys[normalizeDevinRejectDumpKey(key)]
	return ok
}

func normalizeDevinRejectDumpKey(key string) string {
	key = strings.ToLower(key)
	key = strings.ReplaceAll(key, "_", "")
	return strings.ReplaceAll(key, "-", "")
}
