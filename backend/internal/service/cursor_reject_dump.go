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
//
// 会话序列取证（2026-11-30 加固，默认关闭）：
//   - 独立开关 SUB2API_CURSOR_SEQUENCE_DUMP=1：开启后在 Cursor Execute 入口把
//     **每个请求**的脱敏 raw_body 落盘到按会话分组的序列目录，拒绝时再写 marker。
//     目的是下次遇到"无顶层 reasoning 的 deepseek 拒绝"时，能拿到同一会话的
//     前置连续请求，按时间顺序重放整个会话演进定位根因（单条 raw_body 因依赖
//     会话前置状态而无法复现）。
//   - 会话键取 responses 入站 raw_body.prompt_cache_key（Codex CLI 会话键，
//     同一会话连续请求共享）；缺失时回退 APIKeyID+model 分组。
//   - 与单条拒绝 dump 完全独立：关闭序列开关时零落盘、零行为变化；单条 dump
//     格式保持向后兼容，仅新增 session_key 顶层字段便于关联。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

	// cursorSequenceDumpEnv 会话序列开关，独立于单条拒绝 dump。
	cursorSequenceDumpEnv = "SUB2API_CURSOR_SEQUENCE_DUMP"
	// cursorSequenceDumpDirName 序列目录固定放在落盘根目录下的 sessions/ 子目录。
	cursorSequenceDumpDirName = "sessions"
	// cursorSequenceRejectMarkerName 拒绝标记文件名（JSONL，每行一次拒绝事件）。
	cursorSequenceRejectMarkerName = "REJECTED.marker"
	// cursorSequenceMaxFiles 每个会话序列目录最多保留的请求文件数（防磁盘爆炸）。
	cursorSequenceMaxFiles = 20
	// cursorSessionKeyMaxLen sanitize 后的会话键最大长度（防超长文件名）。
	cursorSessionKeyMaxLen = 96
)

// cursorRejectDumpRootDir 是落盘根目录；仅在单测中被替换为临时目录。
var cursorRejectDumpRootDir = cursorRejectDumpDefaultDir

// cursorSessionSequenceCounters 为每个会话键维护独立的递增序号，保证同一目录内
// 文件名按序号字典序递增（配合时间前缀），供超限时删除最旧文件。
var cursorSessionSequenceCounters sync.Map // map[string]*atomic.Uint64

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

// cursorRejectDumpEnabled 判定单条拒绝 dump 钩子是否开启；未设置或任何非 "1" 的值都视为关闭。
func cursorRejectDumpEnabled() bool {
	return os.Getenv(cursorRejectDumpEnv) == "1"
}

// cursorSequenceDumpEnabled 判定会话序列钩子是否开启；未设置或任何非 "1" 的值都视为关闭。
func cursorSequenceDumpEnabled() bool {
	return os.Getenv(cursorSequenceDumpEnv) == "1"
}

// ---------------------------------------------------------------------------
// 会话序列取证（默认关闭）
// ---------------------------------------------------------------------------

// maybeDumpCursorSessionRequest 由 Cursor Execute 入口在每次请求时调用。
// 关闭时只一次 Getenv+比较，零落盘、零行为变化；失败只 warn，调用方无感。
func maybeDumpCursorSessionRequest(ctx context.Context, req *CursorExecutionRequest, accountID int64) {
	if !cursorSequenceDumpEnabled() {
		return
	}
	if req == nil || req.Chat == nil {
		return
	}
	name, bytesWritten, err := dumpCursorSessionRequest(ctx, cursorRejectDumpRootDir, req, accountID)
	if err != nil {
		zap.L().Warn("cursor_session_sequence_dump_failed", zap.Error(err))
		return
	}
	cursorPhaseLog(ctx, zapcore.InfoLevel, "cursor_session_sequence_written", strings.TrimSpace(req.Model),
		zap.String("file", name),
		zap.String("session_key", sanitizeCursorSessionKey(cursorRejectDumpSessionKey(req))),
		zap.Int64("account_id", accountID),
		zap.Int("bytes", bytesWritten))
}

// dumpCursorSessionRequest 把一个请求的脱敏 raw_body 写入会话序列目录。
// 目录：sessions/<sanitized-session-key>/，文件：<序号>-<UTC时间戳>-<req短id>.json。
func dumpCursorSessionRequest(ctx context.Context, dir string, req *CursorExecutionRequest, accountID int64) (string, int, error) {
	rawKey := cursorRejectDumpSessionKey(req)
	safeKey := sanitizeCursorSessionKey(rawKey)
	sessionDir := filepath.Join(dir, cursorSequenceDumpDirName, safeKey)
	if err := os.MkdirAll(sessionDir, 0700); err != nil {
		return "", 0, fmt.Errorf("cursor session sequence: mkdir %q: %w", sessionDir, err)
	}

	requestID, _ := ctx.Value(ctxkey.RequestID).(string)
	capturedAt := time.Now().UTC()
	seq := nextCursorSessionSequence(safeKey)
	shortID := requestID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	if shortID == "" {
		shortID = "noid"
	}
	payload, err := buildCursorSessionDumpPayload(req, accountID, rawKey, requestID, seq, capturedAt)
	if err != nil {
		return "", 0, fmt.Errorf("cursor session sequence: build payload: %w", err)
	}
	name := fmt.Sprintf("%06d-%s-%s.json", seq, capturedAt.Format("20060102T150405.000000000Z"), shortID)
	if err := os.WriteFile(filepath.Join(sessionDir, name), payload, 0600); err != nil {
		return "", 0, fmt.Errorf("cursor session sequence: write %q: %w", name, err)
	}
	if err := trimCursorSessionFiles(sessionDir); err != nil {
		return "", 0, fmt.Errorf("cursor session sequence: trim %q: %w", sessionDir, err)
	}
	return name, len(payload), nil
}

// buildCursorSessionDumpPayload 产出序列文件的脱敏 JSON；与单条 dump 共用
// cursorRejectDumpRawBody + redactCursorRejectDumpValue，口径一致。
func buildCursorSessionDumpPayload(req *CursorExecutionRequest, accountID int64, sessionKey, requestID string, seq uint64, capturedAt time.Time) ([]byte, error) {
	rawBody, err := cursorRejectDumpRawBody(req)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"schema_version":   1,
		"sequence":         seq,
		"captured_at":      capturedAt.Format(time.RFC3339Nano),
		"request_id":       requestID,
		"session_key":      sessionKey,
		"account_id":       accountID,
		"model":            strings.TrimSpace(req.Model),
		"inbound_protocol": cursorRejectDumpProtocolName(req.Protocol),
		"raw_body":         rawBody,
	}
	return json.MarshalIndent(redactCursorRejectDumpValue(payload), "", "  ")
}

// writeCursorSessionRejectMarker 在会话序列目录追加一条拒绝事件（JSONL）。
// 每个拒绝请求一行，含时间戳/request_id/model/account_id/session_key，脱敏。
func writeCursorSessionRejectMarker(ctx context.Context, dir string, req *CursorExecutionRequest, accountID int64, model string) error {
	rawKey := cursorRejectDumpSessionKey(req)
	sessionDir := filepath.Join(dir, cursorSequenceDumpDirName, sanitizeCursorSessionKey(rawKey))
	if err := os.MkdirAll(sessionDir, 0700); err != nil {
		return fmt.Errorf("cursor session marker: mkdir %q: %w", sessionDir, err)
	}
	requestID, _ := ctx.Value(ctxkey.RequestID).(string)
	event := map[string]any{
		"marker":      "REJECTED",
		"captured_at": time.Now().UTC().Format(time.RFC3339Nano),
		"request_id":  requestID,
		"session_key": rawKey,
		"account_id":  accountID,
		"model":       model,
	}
	payload, err := json.Marshal(redactCursorRejectDumpValue(event))
	if err != nil {
		return fmt.Errorf("cursor session marker: marshal: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(sessionDir, cursorSequenceRejectMarkerName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return fmt.Errorf("cursor session marker: open: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("cursor session marker: write: %w", err)
	}
	return nil
}

// trimCursorSessionFiles 只保留每个会话目录里最近 cursorSequenceMaxFiles 个
// .json 请求文件（marker 不算），按文件名排序删除最旧的。
func trimCursorSessionFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) <= cursorSequenceMaxFiles {
		return nil
	}
	sort.Strings(names)
	for _, name := range names[:len(names)-cursorSequenceMaxFiles] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// nextCursorSessionSequence 返回该会话键的下一个递增序号。
func nextCursorSessionSequence(safeKey string) uint64 {
	v, _ := cursorSessionSequenceCounters.LoadOrStore(safeKey, &atomic.Uint64{})
	return v.(*atomic.Uint64).Add(1)
}

// cursorRejectDumpSessionKey 返回会话键原文：优先 responses 入站的
// prompt_cache_key；缺失时回退 "<APIKeyID>-<model>" 作为分组键。
func cursorRejectDumpSessionKey(req *CursorExecutionRequest) string {
	if req == nil {
		return ""
	}
	if len(req.RawBody) > 0 {
		var probe struct {
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		if err := json.Unmarshal(req.RawBody, &probe); err == nil {
			if k := strings.TrimSpace(probe.PromptCacheKey); k != "" {
				return k
			}
		}
	}
	model := strings.TrimSpace(req.Model)
	if model == "" && req.Chat != nil {
		model = strings.TrimSpace(req.Chat.Model)
	}
	return fmt.Sprintf("key%d-%s", req.Identity.APIKeyID, model)
}

// sanitizeCursorSessionKey 只保留 alphanumeric/-/_，其余字符（含路径分隔符）
// 统一替换为 '_'，超长截断，防路径穿越与超长文件名。
func sanitizeCursorSessionKey(key string) string {
	var b strings.Builder
	for i := 0; i < len(key) && b.Len() < cursorSessionKeyMaxLen; i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "unknown"
	}
	return out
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
	// 会话序列开关开启时，同步在该会话目录写一条拒绝标记，便于按会话关联重放。
	// marker 属于序列目录，故与序列同开关；失败只 warn，不影响单条 dump 语义。
	if cursorSequenceDumpEnabled() {
		if err := writeCursorSessionRejectMarker(ctx, cursorRejectDumpRootDir, req, accountID, model); err != nil {
			zap.L().Warn("cursor_session_reject_marker_failed", zap.Error(err))
		}
	}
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
// session_key 为新增字段（向后兼容：不删改任何既有字段），用于与会话序列关联。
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
		"session_key":       cursorRejectDumpSessionKey(req),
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
