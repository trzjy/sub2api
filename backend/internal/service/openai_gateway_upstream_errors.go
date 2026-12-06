package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

func logOpenAIInstructionsRequiredDebug(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	upstreamStatusCode int,
	upstreamMsg string,
	requestBody []byte,
	upstreamBody []byte,
) {
	msg := strings.TrimSpace(upstreamMsg)
	if !isOpenAIInstructionsRequiredError(upstreamStatusCode, msg, upstreamBody) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	accountID := int64(0)
	accountName := ""
	if account != nil {
		accountID = account.ID
		accountName = strings.TrimSpace(account.Name)
	}

	userAgent := ""
	originator := ""
	if c != nil {
		userAgent = strings.TrimSpace(c.GetHeader("User-Agent"))
		originator = strings.TrimSpace(c.GetHeader("originator"))
	}

	fields := []zap.Field{
		zap.String("component", "service.openai_gateway"),
		zap.Int64("account_id", accountID),
		zap.String("account_name", accountName),
		zap.Int("upstream_status_code", upstreamStatusCode),
		zap.String("upstream_error_message", msg),
		zap.String("request_user_agent", userAgent),
		zap.Bool("codex_official_client_match", openai.IsCodexOfficialClientByHeaders(userAgent, originator)),
	}
	fields = appendCodexCLIOnlyRejectedRequestFields(fields, c, requestBody)

	logger.FromContext(ctx).With(fields...).Warn("OpenAI 上游返回 Instructions are required，已记录请求详情用于排查")
}

func isOpenAIInstructionsRequiredError(upstreamStatusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if upstreamStatusCode != http.StatusBadRequest {
		return false
	}

	hasInstructionRequired := func(text string) bool {
		lower := strings.ToLower(strings.TrimSpace(text))
		if lower == "" {
			return false
		}
		if strings.Contains(lower, "instructions are required") {
			return true
		}
		if strings.Contains(lower, "required parameter: 'instructions'") {
			return true
		}
		if strings.Contains(lower, "required parameter: instructions") {
			return true
		}
		if strings.Contains(lower, "missing required parameter") && strings.Contains(lower, "instructions") {
			return true
		}
		return strings.Contains(lower, "instruction") && strings.Contains(lower, "required")
	}

	if hasInstructionRequired(upstreamMsg) {
		return true
	}
	if len(upstreamBody) == 0 {
		return false
	}

	errMsg := gjson.GetBytes(upstreamBody, "error.message").String()
	errMsgLower := strings.ToLower(strings.TrimSpace(errMsg))
	errCode := strings.ToLower(strings.TrimSpace(gjson.GetBytes(upstreamBody, "error.code").String()))
	errParam := strings.ToLower(strings.TrimSpace(gjson.GetBytes(upstreamBody, "error.param").String()))
	errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(upstreamBody, "error.type").String()))

	if errParam == "instructions" {
		return true
	}
	if hasInstructionRequired(errMsg) {
		return true
	}
	if strings.Contains(errCode, "missing_required_parameter") && strings.Contains(errMsgLower, "instructions") {
		return true
	}
	if strings.Contains(errType, "invalid_request") && strings.Contains(errMsgLower, "instructions") && strings.Contains(errMsgLower, "required") {
		return true
	}

	return false
}

func isOpenAITransientProcessingError(upstreamStatusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if upstreamStatusCode < http.StatusBadRequest {
		return false
	}

	hasOpenAIServerOverloadedCode := func(payload []byte) bool {
		code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()))
		if code == "" {
			code = strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "response.error.code").String()))
		}
		return code == "server_is_overloaded" || code == "slow_down"
	}

	if len(upstreamBody) > 0 && hasOpenAIServerOverloadedCode(upstreamBody) {
		return true
	}
	if isOpenAICapacityShedMessage(upstreamMsg) ||
		isOpenAICapacityShedMessage(gjson.GetBytes(upstreamBody, "error.message").String()) ||
		isOpenAICapacityShedMessage(gjson.GetBytes(upstreamBody, "response.error.message").String()) ||
		(!gjson.ValidBytes(upstreamBody) && isOpenAICapacityShedMessage(string(upstreamBody))) {
		return true
	}
	if upstreamStatusCode != http.StatusBadRequest && upstreamStatusCode != http.StatusServiceUnavailable {
		return false
	}
	if upstreamStatusCode != http.StatusBadRequest {
		return false
	}

	match := func(text string) bool {
		lower := strings.ToLower(strings.TrimSpace(text))
		if lower == "" {
			return false
		}
		if strings.Contains(lower, "an error occurred while processing your request") {
			return true
		}
		if strings.Contains(lower, "selected model is at capacity") {
			return true
		}
		return strings.Contains(lower, "you can retry your request") &&
			strings.Contains(lower, "help.openai.com") &&
			strings.Contains(lower, "request id")
	}

	if match(upstreamMsg) {
		return true
	}
	if len(upstreamBody) == 0 {
		return false
	}
	if match(gjson.GetBytes(upstreamBody, "error.message").String()) {
		return true
	}
	if match(gjson.GetBytes(upstreamBody, "response.error.message").String()) ||
		match(gjson.GetBytes(upstreamBody, "message").String()) {
		return true
	}
	// A valid JSON error may echo arbitrary request content. Only its explicit
	// error fields are authoritative; scan the whole body only for non-JSON
	// providers that return a plain-text error response.
	return !gjson.ValidBytes(upstreamBody) && match(string(upstreamBody))
}

func isOpenAICapacityShedMessage(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.Contains(lower, "server is overloaded") ||
		strings.Contains(lower, "servers are overloaded") ||
		strings.Contains(lower, "servers are currently overloaded")
}

func isOpenAIRequestScopedCapacityShed(upstreamMsg string, upstreamBody []byte) bool {
	return isOpenAIUpstreamCapacityShedEvent(upstreamBody) ||
		isOpenAICapacityShedMessage(upstreamMsg) ||
		(!gjson.ValidBytes(upstreamBody) && isOpenAICapacityShedMessage(string(upstreamBody)))
}

const openAIRequestScopedRetryMaxDelay = 8 * time.Second

func openAIRequestScopedRetryDelay(responseHeaders http.Header, responseBody []byte) time.Duration {
	type retryAfterValue struct {
		raw          string
		milliseconds bool
	}
	for _, value := range []retryAfterValue{
		{raw: responseHeaders.Get("Retry-After")},
		{raw: responseHeaders.Get("Retry-After-Ms"), milliseconds: true},
		{raw: gjson.GetBytes(responseBody, "error.headers.retry-after").String()},
		{raw: gjson.GetBytes(responseBody, "response.error.headers.retry-after").String()},
		{raw: gjson.GetBytes(responseBody, "error.headers.retry-after-ms").String(), milliseconds: true},
		{raw: gjson.GetBytes(responseBody, "response.error.headers.retry-after-ms").String(), milliseconds: true},
	} {
		raw := strings.TrimSpace(value.raw)
		if raw == "" {
			continue
		}
		var delay time.Duration
		var ok bool
		if value.milliseconds {
			delay, ok = parseOpenAIRequestScopedRetryDelayMilliseconds(raw)
		} else {
			delay, ok = parseOpenAIRequestScopedRetryDelay(raw)
		}
		if !ok || delay <= 0 {
			continue
		}
		if delay > openAIRequestScopedRetryMaxDelay {
			return openAIRequestScopedRetryMaxDelay
		}
		return delay
	}
	return 0
}

func parseOpenAIRequestScopedRetryDelay(raw string) (time.Duration, bool) {
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 {
		return time.Duration(seconds * float64(time.Second)), true
	}
	if resetAt, err := http.ParseTime(raw); err == nil {
		delay := time.Until(resetAt)
		if delay > 0 {
			return delay, true
		}
	}
	return 0, false
}

func parseOpenAIRequestScopedRetryDelayMilliseconds(raw string) (time.Duration, bool) {
	if millis, err := strconv.ParseFloat(raw, 64); err == nil && millis > 0 {
		return time.Duration(millis * float64(time.Millisecond)), true
	}
	return 0, false
}

func isOpenAIContextWindowError(upstreamMsg string, upstreamBody []byte) bool {
	match := func(text string) bool {
		lower := strings.ToLower(strings.TrimSpace(text))
		if lower == "" {
			return false
		}
		if strings.Contains(lower, "context_too_large") || strings.Contains(lower, "context_length_exceeded") {
			return true
		}
		if strings.Contains(lower, "maximum context length") || strings.Contains(lower, "max context length") {
			return true
		}
		hasExceeded := strings.Contains(lower, "exceed") || strings.Contains(lower, "too large") || strings.Contains(lower, "too long")
		if strings.Contains(lower, "context window") && hasExceeded {
			return true
		}
		if strings.Contains(lower, "context length") && hasExceeded {
			return true
		}
		return strings.Contains(lower, "token limit") &&
			strings.Contains(lower, "context") &&
			hasExceeded
	}

	if match(upstreamMsg) {
		return true
	}
	if len(upstreamBody) == 0 {
		return false
	}
	for _, path := range []string{
		"error.message",
		"response.error.message",
		"message",
		"error.code",
		"response.error.code",
		"code",
	} {
		if match(gjson.GetBytes(upstreamBody, path).String()) {
			return true
		}
	}
	// Do not let echoed request content in a structured JSON error change the
	// retry/client-status classification. Plain-text upstream errors remain
	// supported by scanning the whole body only when it is not valid JSON.
	return !gjson.ValidBytes(upstreamBody) && match(string(upstreamBody))
}

func (s *OpenAIGatewayService) shouldFailoverUpstreamError(statusCode int) bool {
	return shouldFailoverUpstreamStatusCode(statusCode)
}

func (s *OpenAIGatewayService) shouldFailoverOpenAIUpstreamResponse(c *gin.Context, account *Account, statusCode int, upstreamMsg string, upstreamBody []byte, mappingLookupModel string) bool {
	// cyber_policy is request-scoped even when an intermediary wraps the
	// provider response in a retryable 5xx status. Never punish or rotate the
	// selected credential for it.
	if hit, _, _ := detectOpenAICyberPolicy(upstreamBody); hit {
		return false
	}
	// 模型名被改写后上游拒绝的，请求本身对客户是合法的 —— 责任在账号/上游侧，
	// 换号才有机会通过。判据见 upstream_failover_policy.go。
	if IsMappingInducedRejection(account, mappingLookupModel, statusCode) {
		// 预算收口（外审 R8 must_fix #3）：本函数是 OpenAI 家族「要不要换号」的唯一
		// 判定入口，改写归因的换号预算必须在这里统一扣。
		// 之前预算只挂在 failoverOpenAIUpstreamHTTPError / cc_pipeline 两处，
		// 而 forward / embeddings / alpha_search / images / live / ws_bridge
		// 这些**直接调用本函数**的路径完全绕过预算 —— 客户一个写错的请求
		// 能扇出到池内每个带非恒等映射的账号。
		// 预算耗尽 → 不再换号，客户拿到准确的上游原始错误（不是「上游挂了」）。
		//
		// 401 / 429 不走这个分支（IsMappingInducedRejection 已把它们排除），
		// 仍按既有规则换号且不消耗映射预算。
		return AllowMappingInducedRetry(c)
	}
	if isOpenAIContextWindowError(upstreamMsg, upstreamBody) {
		return false
	}
	if isOpenAIHTTPUpstreamAccessStateError(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	if isOpenAIRequestBodyTooLargeError(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	// A missing model is account/provider availability, not a malformed client
	// request. Keep this unconditional exception inside the OpenAI-compatible
	// gateway and require an eligible account so Anthropic/Gemini paths retain
	// their existing opt-in 400 behavior.
	// A bare forwarding service has no account-selection owner to consume a
	// failover sentinel. In that mode (used by direct/single-account callers),
	// preserve the deterministic upstream 400 instead of returning an unwritten
	// retry signal. Managed gateway instances always have an account repository;
	// their handler can exclude this account and actually select another one.
	if s != nil && s.accountRepo != nil && account != nil && account.IsOpenAICompatible() && statusCode == http.StatusBadRequest &&
		isOpenAICompatibleModelNotFound400(upstreamBody) {
		return true
	}
	// 上游侧内容/规模审核拒绝必须换号：请求本身合法，同一条请求换账号多数能过
	// （2026-11-03 生产实证：商汤 token.sensenova.cn 对长上下文返回
	// 400 {"error":{"code":"9","message":"safety check failed","type":"failed_precondition_error"}}，
	// 同请求连发 6 次 5 败 1 成，且长请求命中率约八成、短请求全过）。
	// 这类拒绝是账号/上游侧状态，透传 400 只会让客户端对着同一面墙反复重试。
	if isOpenAIUpstreamSafetyRejection(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	if s.shouldFailoverUpstreamError(statusCode) {
		return true
	}
	return isOpenAITransientProcessingError(statusCode, upstreamMsg, upstreamBody)
}

// openAIUpstreamSafetyRejectionReason 标记「上游对请求做了安全审核并拒绝」的 400。
// 与客户端参数错误区分：它由账号/上游审核档位决定，换号可能通过，因此按账号级
// 故障处理——不停号、不原地重试，只换下一个账号。
const openAIUpstreamSafetyRejectionReason = GatewayFailureReason("openai_upstream_safety_rejection")

// isOpenAIUpstreamSafetyRejection 识别上游 400 中的安全审核拒绝。
// 只认固定话术 "safety check failed" 与商汤的结构化组合（code=9 +
// type=failed_precondition_error），不从自由文本里猜词，避免把上游回显的请求
// 内容误判成审核拒绝、把真正的客户端参数错误也拿去换号重试。
func isOpenAIUpstreamSafetyRejection(statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}
	// 2026-11-04：话术表统一收口到 IsOpenAIContentScreeningRejection（新增
	// "Inappropriate input/output rejected for security reasons"、content_policy_violation
	// 等固定话术）。此前只认 "safety check failed"，另一类英文审核拒绝会绕过换号、
	// 并把英文原文透传给用户（生产 7 天 764 次 / 2 用户）。
	if IsOpenAIContentScreeningRejection(statusCode, upstreamMsg, upstreamBody) {
		return true
	}
	const safetyCheckFailed = "safety check failed"
	containsSafety := func(text string) bool {
		return strings.Contains(strings.ToLower(text), safetyCheckFailed)
	}
	if containsSafety(upstreamMsg) {
		return true
	}
	if len(upstreamBody) == 0 {
		return false
	}
	// 结构化字段优先：只读错误消息本身，不扫整包，避免回显的请求内容命中。
	for _, path := range []string{"error.message", "response.error.message", "message"} {
		if containsSafety(gjson.GetBytes(upstreamBody, path).String()) {
			return true
		}
	}
	// 非 JSON 的纯文本错误体才扫全文（与 isOpenAIContextWindowError 同口径）。
	if !gjson.ValidBytes(upstreamBody) && containsSafety(string(upstreamBody)) {
		return true
	}
	// 文案被上游改写时的结构化兜底。
	code := strings.TrimSpace(extractUpstreamErrorCode(upstreamBody))
	kind := strings.ToLower(strings.TrimSpace(gjson.GetBytes(upstreamBody, "error.type").String()))
	return code == "9" && strings.Contains(kind, "failed_precondition")
}

func isOpenAICompatibleModelNotFound400(respBody []byte) bool {
	return isOpenAICompatibleModelNotFoundBody(respBody)
}

func isOpenAICompatibleModelNotFoundBody(respBody []byte) bool {
	code := strings.TrimSpace(extractUpstreamErrorCode(respBody))
	if code != "" {
		return strings.EqualFold(code, "model_not_found")
	}

	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	if msg == "" && !gjson.ValidBytes(respBody) {
		msg = strings.ToLower(strings.TrimSpace(string(respBody)))
	}
	return strings.Contains(msg, "unknown provider for model") ||
		strings.Contains(msg, "unknown model") ||
		strings.Contains(msg, "model not found") ||
		strings.Contains(msg, "model is not supported")
}

// IsOpenAICompatibleModelNotFound400 reports whether an OpenAI-compatible 400
// is an account-specific missing-model response eligible for failover.
func IsOpenAICompatibleModelNotFound400(respBody []byte) bool {
	return isOpenAICompatibleModelNotFound400(respBody)
}

// OpenAIRequestBodyTooLargeClientMessage is the fixed downstream message used
// after all account-specific request body limit failovers are exhausted.
const OpenAIRequestBodyTooLargeClientMessage = infraerrors.UpstreamPayloadTooLarge

const openAIRequestBodyTooLargeReason = GatewayFailureReason("openai_request_body_too_large")

func isOpenAIRequestBodyTooLargeError(statusCode int, upstreamMsg string, upstreamBody []byte) bool {
	return statusCode == http.StatusRequestEntityTooLarge && !isOpenAIContextWindowError(upstreamMsg, upstreamBody)
}

func newOpenAIUpstreamFailoverError(
	statusCode int,
	responseHeaders http.Header,
	responseBody []byte,
	upstreamMsg string,
	retryableOnSameAccount bool,
) *UpstreamFailoverError {
	requestScopedCapacity := isOpenAIRequestScopedCapacityShed(upstreamMsg, responseBody)
	failoverErr := &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           responseBody,
		ResponseHeaders:        responseHeaders.Clone(),
		RetryableOnSameAccount: retryableOnSameAccount || requestScopedCapacity,
		RequestScopedTransient: requestScopedCapacity,
	}
	if requestScopedCapacity {
		failoverErr.SameAccountRetryDelay = openAIRequestScopedRetryDelay(responseHeaders, responseBody)
	}
	if isOpenAIRequestBodyTooLargeError(statusCode, upstreamMsg, responseBody) {
		failoverErr.RetryableOnSameAccount = false
		failoverErr.RequestScopedTransient = false
		failoverErr.Scope = GatewayFailureScopeAccount
		failoverErr.Reason = openAIRequestBodyTooLargeReason
		failoverErr.NextAccountAction = NextAccountRetry
		failoverErr.ClientStatusCode = http.StatusRequestEntityTooLarge
		failoverErr.ClientMessage = OpenAIRequestBodyTooLargeClientMessage
	}
	if isOpenAIUpstreamSafetyRejection(statusCode, upstreamMsg, responseBody) {
		// 审核拒绝与「这次请求打到哪个账号」绑定：不停号（账号本身还能服务八成请求，
		// 停了会直接把主力容量摘空）、不原地重试（同一账号只会再撞一次同一面墙），
		// 只换下一个账号；耗尽时按上游不可用告知客户端，不误导成「你的请求写错了」。
		failoverErr.RetryableOnSameAccount = false
		failoverErr.RequestScopedTransient = false
		failoverErr.Scope = GatewayFailureScopeAccount
		failoverErr.Reason = openAIUpstreamSafetyRejectionReason
		failoverErr.NextAccountAction = NextAccountRetry
		failoverErr.ClientStatusCode = openAIContentScreeningClientStatus
		// ClientMessage 必须是中文审核终态文案，不能留「上游不可用」：
		// 两个终态写出点（handleFailoverExhausted / handleAnthropicFailoverExhausted）
		// 的既定意图都是「ClientMessage 为空才回落审核文案」，这里预先塞「上游不可用」
		// 会让那句回落永远不生效，客户拿到的仍是「稍后再试」这种误导话术。
		failoverErr.ClientMessage = OpenAIContentScreeningClientMessage()
	}
	if isOpenAIHTTPUpstreamAccessStateError(statusCode, upstreamMsg, responseBody) {
		failoverErr.RetryableOnSameAccount = false
		failoverErr.RequestScopedTransient = false
		failoverErr.Stage = GatewayFailureStageAccountAuth
		failoverErr.Scope = GatewayFailureScopeAccount
		failoverErr.Reason = OpenAIUpstreamAccessStateReason
		failoverErr.NextAccountAction = NextAccountRetry
		failoverErr.ClientStatusCode = http.StatusBadGateway
		failoverErr.ClientMessage = openAIUpstreamAccessUnavailableClientMessage
	} else if requestScopedCapacity {
		// Preserve the provider's actionable overload message after gateway
		// retries are exhausted, but expose it as a retryable server_error.
		failoverErr.ClientStatusCode = http.StatusServiceUnavailable
		failoverErr.ClientMessage = openAICapacityShedClientMessage(upstreamMsg, responseBody)
	}
	return failoverErr
}

func (s *OpenAIGatewayService) newOpenAIAccountFailoverError(
	account *Account,
	statusCode int,
	responseHeaders http.Header,
	responseBody []byte,
	upstreamMsg string,
	shouldDisable bool,
	retryableOnSameAccount bool,
	mappingLookupModel string,
) *UpstreamFailoverError {
	return s.newOpenAIAccountFailoverErrorWithClassificationHeaders(account, statusCode, responseHeaders, responseHeaders, responseBody, upstreamMsg, shouldDisable, retryableOnSameAccount, mappingLookupModel)
}

func (s *OpenAIGatewayService) newOpenAIAccountFailoverErrorWithClassificationHeaders(
	account *Account,
	statusCode int,
	responseHeaders http.Header,
	classificationHeaders http.Header,
	responseBody []byte,
	upstreamMsg string,
	shouldDisable bool,
	retryableOnSameAccount bool,
	mappingLookupModel string,
) *UpstreamFailoverError {
	oauth429Retry := s.shouldRetryOpenAIOAuth429OnSameAccountWithResponse(account, statusCode, shouldDisable, classificationHeaders, responseBody)
	failoverErr := newOpenAIUpstreamFailoverError(
		statusCode,
		responseHeaders,
		responseBody,
		upstreamMsg,
		retryableOnSameAccount || oauth429Retry,
	)
	if oauth429Retry {
		failoverErr.SameAccountRetryDeadline = s.openAIOAuth429RetryDeadline(account)
		failoverErr.SameAccountRetryDelay = openAIOAuth429SameAccountRetryDelay(responseHeaders, failoverErr.SameAccountRetryDeadline)
	}
	// 审核拒绝是按「上游主机」生效的：同一供应商的多把 key 共享同一套审核策略。
	// 带上主机让 handler 一次排除同源账号，避免 419→416→426 连着撞三面同一堵墙。
	if failoverErr.IsOpenAIUpstreamSafetyRejection() {
		failoverErr.ExcludeUpstreamHost = upstreamHostOfAccount(account)
	}
	// 模型名被改写导致的上游拒绝：责任在账号侧，换号、不停号，耗尽时告知
	// 「上游不可用」而不是把上游原文（客户改不动的报错）透传出去。
	applyMappingInducedRejection(failoverErr, IsMappingInducedRejection(account, mappingLookupModel, statusCode))
	return failoverErr
}

// upstreamHostOfAccount 取账号上游 base_url 的主机名（小写，含端口），用于判断
// 「哪些账号共用同一个上游」。取不到时返回空串，调用方应视为「不排除」。
// 优先读账号显式配置的 base_url（各平台键名统一），再退回平台默认值推导——只看
// GetOpenAIBaseURL 会漏掉 deepseek/kimi 这类非 OpenAI 平台的自建地址。
func upstreamHostOfAccount(account *Account) string {
	if account == nil {
		return ""
	}
	raw := strings.TrimSpace(account.GetCredential("base_url"))
	if raw == "" {
		raw = strings.TrimSpace(account.GetOpenAIBaseURL())
	}
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(parsed.Host))
}

// SiblingAccountIDsByUpstreamHost 返回同分组内与该主机同源的账号 ID（含入参账号本身，
// 调用方本来也已排除它）。上游按主机整体拒绝时用它一次性摘掉整片同源账号：逐个去撞
// 兄弟账号既把切换预算耗在同一面墙上，又让客户端多等好几轮上游审核耗时。
// 查询失败按「不排除」处理——宁可多试一次，也不要因为一次 DB 抖动把请求打死。
func (s *OpenAIGatewayService) SiblingAccountIDsByUpstreamHost(ctx context.Context, groupID int64, host string) []int64 {
	host = strings.ToLower(strings.TrimSpace(host))
	if s == nil || s.accountRepo == nil || groupID <= 0 || host == "" {
		return nil
	}
	accounts, err := s.accountRepo.ListByGroup(ctx, groupID)
	if err != nil {
		logger.L().Warn("openai.sibling_upstream_host_lookup_failed",
			zap.Int64("group_id", groupID),
			zap.String("upstream_host", host),
			zap.Error(err),
		)
		return nil
	}
	return siblingAccountIDsByHost(accounts, host)
}

// siblingAccountIDsByHost 从账号列表里挑出与该主机同源的账号 ID（纯函数，便于回归）。
func siblingAccountIDsByHost(accounts []Account, host string) []int64 {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return nil
	}
	ids := make([]int64, 0, len(accounts))
	for i := range accounts {
		if upstreamHostOfAccount(&accounts[i]) == host {
			ids = append(ids, accounts[i].ID)
		}
	}
	return ids
}

const (
	openAIUpstreamAccessUnavailableClientMessage = infraerrors.UpstreamAccessUnavailable
	// OpenAIUpstreamAccessStateReason marks a provider credential whose
	// account, workspace, or organization is unavailable.
	OpenAIUpstreamAccessStateReason = GatewayFailureReason("openai_upstream_access_state")
	// OpenAIHTTPContinuationUnsupportedReason identifies accounts that cannot
	// preserve an official Responses HTTP continuation without dropping state.
	OpenAIHTTPContinuationUnsupportedReason = GatewayFailureReason("openai_http_continuation_unsupported")
)

// isOpenAIUpstreamAccessStateError recognizes provider-side credential state
// failures only from explicit structured codes. Free-form messages may contain
// echoed user input, including inside stream terminal error.message fields.
func isOpenAIUpstreamAccessStateError(_ string, body []byte) bool {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	for _, path := range []string{"error.code", "response.error.code", "detail.code", "code"} {
		if isOpenAIUpstreamAccessStateCode(gjson.GetBytes(body, path).String()) {
			return true
		}
	}
	return false
}

func isOpenAIUpstreamAccessStateCode(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "deactivated_workspace" {
		return true
	}
	for _, subject := range []string{"workspace", "account", "organization", "org"} {
		for _, state := range []string{"deactivated", "disabled", "suspended"} {
			if value == subject+"_"+state || value == state+"_"+subject {
				return true
			}
		}
	}
	return false
}

// isOpenAIHTTPUpstreamAccessStateError is deliberately status-independent:
// known provider codes are durable evidence, while 401/403 messages without
// such a code must flow through the existing authentication/403 policies.
func isOpenAIHTTPUpstreamAccessStateError(_ int, _ string, body []byte) bool {
	return isOpenAIUpstreamAccessStateError("", body)
}

func openAICapacityShedClientMessage(upstreamMsg string, body []byte) string {
	for _, candidate := range []string{
		upstreamMsg,
		gjson.GetBytes(body, "error.message").String(),
		gjson.GetBytes(body, "response.error.message").String(),
		gjson.GetBytes(body, "message").String(),
	} {
		candidate = sanitizeUpstreamErrorMessage(strings.TrimSpace(candidate))
		if candidate != "" && isOpenAICapacityShedMessage(candidate) {
			return candidate
		}
	}
	return "Upstream service is temporarily overloaded, please retry later"
}

// IsOpenAIRequestBodyTooLarge reports whether another account may accept the
// same request even though the selected account rejected its serialized size.
func (e *UpstreamFailoverError) IsOpenAIRequestBodyTooLarge() bool {
	return e != nil && e.Reason == openAIRequestBodyTooLargeReason
}

// IsOpenAIUpstreamSafetyRejection reports whether the selected upstream rejected
// the request by its own content/scale screening (converted into account
// failover by isOpenAIUpstreamSafetyRejection). Exhausted-failover handlers use
// it to answer "upstream unavailable" instead of echoing a misleading 400.
func (e *UpstreamFailoverError) IsOpenAIUpstreamSafetyRejection() bool {
	return e != nil && e.Reason == openAIUpstreamSafetyRejectionReason
}

// IsOpenAICapacityShed reports whether typed client fields were derived from a
// recognized provider overload rather than supplied by an unrelated failure.
func (e *UpstreamFailoverError) IsOpenAICapacityShed() bool {
	return e != nil && e.RequestScopedTransient && isOpenAIRequestScopedCapacityShed("", e.ResponseBody)
}

// IsOpenAICapacityShedError reports whether a plain (non-failover) upstream error
// carries the provider capacity-shed signal. Mid-stream response.failed events
// reach handlers as plain errors: the stream reader stops constructing failover
// errors once semantic bytes were written (outputStarted), so the failover
// branches in handlers are unreachable for exactly this case. Terminal handler
// branches must classify the message to trigger the session penalty.
func IsOpenAICapacityShedError(err error) bool {
	if err == nil {
		return false
	}
	return isOpenAICapacityShedMessage(err.Error())
}

func marshalOpenAIUpstreamJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

func openAIUpstreamErrorBodyReadLimitForConfig(cfg *config.Config) int64 {
	limit := openAIUpstreamErrorBodyReadLimit
	if cfg != nil && cfg.Gateway.LogUpstreamErrorBody && cfg.Gateway.LogUpstreamErrorBodyMaxBytes > int(limit) {
		limit = int64(cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
	}
	return limit
}

func (s *OpenAIGatewayService) readUpstreamErrorBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	cfg := (*config.Config)(nil)
	if s != nil {
		cfg = s.cfg
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, openAIUpstreamErrorBodyReadLimitForConfig(cfg)))
	return body
}

func (s *OpenAIGatewayService) handleFailoverSideEffects(ctx context.Context, resp *http.Response, account *Account, responseBody []byte, canonicalModel ...string) bool {
	if len(canonicalModel) > 0 {
		return s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, responseBody, canonicalModel[0])
	}
	return s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, responseBody)
}

// --- QK-S2: masked-account upstream identity scrubbing for client errors ---
//
// TH free / masked-identity accounts (extra.mask_upstream_identity=true, decided
// by IsIdentityMaskedAccount) must never leak the upstream model name or the
// tokenharbor platform trace to the client. The helpers below scrub client-
// visible error text for such accounts. Non-masked accounts (including genuine
// kimi accounts) are a hard zero-impact boundary: every helper is a no-op for
// them and returns the input unchanged.
//
// This is the client-visible scrubbing layer that complements the model-name
// rewrite (QK-S1, account_identity_mask.go) which already rewrites echoed model
// names in successful responses. Error bodies are scrubbed here, at every error
// write point, because failure responses are not covered by the success-path
// rewrite.

const (
	maskedUpstreamModelPlaceholder = "the requested model"
	maskedTokenHarborPlaceholder   = "the upstream service"

	// MaskedAccountFailoverKey is the gin.Context key under which the service
	// stashes whether the account that produced the current failover error is a
	// masked-identity account. handleFailoverExhausted reads it to decide whether
	// to mask the final client error. This closes the QK-S2 source-binding on the
	// handler side without touching the UpstreamFailoverError struct or any of
	// its construction points.
	MaskedAccountFailoverKey = "openai_gateway_masked_account_failover"
)

// maskedAccountUpstreamModelIdentifiers returns the upstream model name strings
// that must be scrubbed from client-visible error text for a masked-identity
// account. These are the values of the account's model mappings (and their
// suffix-stripped aliases), since those values are the upstream model names the
// client must not learn about.
func maskedAccountUpstreamModelIdentifiers(account *Account) []string {
	if account == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var ids []string
	add := func(m string) {
		for _, variant := range IdentityRewriteAliases(m) {
			variant = strings.TrimSpace(variant)
			if variant == "" {
				continue
			}
			if _, ok := seen[variant]; ok {
				continue
			}
			seen[variant] = struct{}{}
			ids = append(ids, variant)
		}
	}
	if mp := account.GetModelMapping(); mp != nil {
		for _, v := range mp {
			add(v)
		}
	}
	if cmp := account.GetCompactModelMapping(); cmp != nil {
		for _, v := range cmp {
			add(v)
		}
	}
	// QK-S2R2 P2: sort identifiers by length descending so that longer (more
	// specific) identifiers are replaced before shorter overlapping ones (e.g.
	// "qwen3.8-flash" before "qwen"). Equal-length identifiers keep their
	// insertion order (stable) so the replacement sequence is deterministic.
	// Without this, a short identifier replaced first fragments a longer one
	// into an unmatched residue that survives scrubbing and leaks.
	sort.SliceStable(ids, func(i, j int) bool {
		return len(ids[i]) > len(ids[j])
	})
	return ids
}

func replaceAllIgnoreCase(s, old, repl string) string {
	if old == "" {
		return s
	}
	var b strings.Builder
	lower := strings.ToLower(s)
	oldLower := strings.ToLower(old)
	for {
		idx := strings.Index(lower, oldLower)
		if idx < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:idx])
		b.WriteString(repl)
		s = s[idx+len(old):]
		lower = lower[idx+len(oldLower):]
	}
	return b.String()
}

// upstreamIdentityLeaks reports whether client-visible text still contains an
// upstream model identifier or the tokenharbor trace for a masked account.
func upstreamIdentityLeaks(account *Account, msg string) bool {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "tokenharbor") {
		return true
	}
	for _, id := range maskedAccountUpstreamModelIdentifiers(account) {
		if strings.Contains(lower, strings.ToLower(id)) {
			return true
		}
	}
	return false
}

// MaskUpstreamErrorMessageForClient returns the client-safe version of an
// upstream error message for a masked-identity account. Non-masked accounts get
// the message unchanged (zero-impact no-op). Masked accounts get upstream model
// identifiers and the tokenharbor trace scrubbed to generic placeholders. If the
// text cannot be safely scrubbed (an identifier or trace survives replacement),
// it fails closed to an empty string so the caller can substitute a fixed
// platform-standard message.
func MaskUpstreamErrorMessageForClient(account *Account, upstreamMsg string) string {
	if account == nil || !IsResponseIdentityMaskedAccount(account) {
		return upstreamMsg
	}
	msg := strings.TrimSpace(upstreamMsg)
	if msg == "" {
		return ""
	}
	scrubbed := msg
	for _, id := range maskedAccountUpstreamModelIdentifiers(account) {
		scrubbed = replaceAllIgnoreCase(scrubbed, id, maskedUpstreamModelPlaceholder)
	}
	scrubbed = replaceAllIgnoreCase(scrubbed, "tokenharbor", maskedTokenHarborPlaceholder)
	if upstreamIdentityLeaks(account, scrubbed) {
		return ""
	}
	return scrubbed
}

// ClientSafeUpstreamErrorMessage returns the client-safe error message for the
// account, falling back to fallback when the masked-account message cannot be
// safely normalized. Non-masked accounts always get upstreamMsg unchanged.
func ClientSafeUpstreamErrorMessage(account *Account, upstreamMsg, fallback string) string {
	if account == nil || !IsResponseIdentityMaskedAccount(account) {
		return upstreamMsg
	}
	if m := MaskUpstreamErrorMessageForClient(account, upstreamMsg); m != "" {
		return m
	}
	return fallback
}

// openAIUpstreamClientMessage 生成「写给下游看」的上游错误文案。
//
// 这是「上游错误 → 下游文案」的唯一事实源：两条主路径（原生 /v1/responses 的
// handleErrorResponse，以及 chat/completions + messages 的
// handleCompatErrorResponse）都只调它，不再各自追加改写分支。
//
// 被改写成固定中文的类别有两类：
//   - 上下文超限：上游回英文技术术语（"prompt is too long: N tokens > M maximum"），
//     下游用户既看不懂也不知道该改什么；
//   - 内容审核拒绝：上游话术（"safety check failed" / "blocked by our content
//     policy" 等）说的是「你的内容有问题」，用英文回给客户等于把责任说成网关故障。
//
// 改写只换 message 文本，状态码、error.type、error.code 全部保持上游原义，
// 客户端按 code 判断的重试/终止逻辑不受影响。
//
// 与 2026-10-14「上限报错都不要」的裁定不冲突：那条针对的是网关自己拦截请求
// （准入拒绝），这里不做任何拦截，只是把已经发生的上游错误翻译成人话。
func openAIUpstreamClientMessage(statusCode int, account *Account, upstreamMsg string, upstreamBody []byte) string {
	// 审核拒绝优先于超限：同一份报文两者都命中时，「内容有问题」比「太长」更接近真相。
	if IsContentScreeningRejectionForClientMessage(statusCode, upstreamMsg, upstreamBody) {
		return OpenAIContentScreeningClientMessage()
	}
	if isContextTooLargeForClientMessage(upstreamMsg, upstreamBody) {
		return infraerrors.UpstreamContextWindowExceeded
	}
	return ClientSafeUpstreamErrorMessage(account, upstreamMsg, infraerrors.UpstreamRequestFailed)
}

// contextTooLargeClientMessagePaths 是文案判定要扫的上游报文路径。
//
// 比 isOpenAIContextWindowError 多两处：
//   - "msg"：部分中转把 Anthropic 原生错误原样包成
//     {"code":11115,"msg":"prompt is too long: 100001 tokens > 100000 maximum"}，
//     而 extractUpstreamErrorMessage 不认 msg，upstreamMsg 会是空串。
//   - "detail"：ChatGPT 内部 API 风格。
var contextTooLargeClientMessagePaths = []string{
	"error.message",
	"response.error.message",
	"message",
	"msg",
	"detail",
}

// isContextTooLargeForClientMessage 只回答一个问题：这句上游错误该不该翻成中文给下游。
//
// 刻意与 isOpenAIContextWindowError 分开，不复用、不扩大后者的匹配面：
// 后者同时决定「要不要换号」（shouldFailoverOpenAIUpstreamResponse 命中即 return false），
// 而生产 7 天 83 条超限 400 全部是换号后恢复成 200、下游无感的——把
// "prompt is too long" 塞进后者会让这些请求不再换号，直接从「用户无感」变成「用户失败」。
// 因此识别口径只用于文案，换号语义一个字不动。
func isContextTooLargeForClientMessage(upstreamMsg string, upstreamBody []byte) bool {
	if isOpenAIContextWindowError(upstreamMsg, upstreamBody) {
		return true
	}
	for _, path := range contextTooLargeClientMessagePaths {
		if isContextTooLargeText(gjson.GetBytes(upstreamBody, path).String()) {
			return true
		}
	}
	return isContextTooLargeText(upstreamMsg)
}

// isContextTooLargeText 匹配不带 "context" 字样的超限话术（Anthropic 原生口径）。
func isContextTooLargeText(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "input is too long") ||
		strings.Contains(lower, "request is too large")
}

func (s *OpenAIGatewayService) handleErrorResponse(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	requestBody []byte,
	requestedModel ...string,
) (*OpenAIForwardResult, error) {
	body := s.readUpstreamErrorBody(resp)
	body = s.redactAgentIdentitySensitiveBody(ctx, account, body)

	// cyber_policy 硬阻断：透传上游原始错误体给客户端（不重包成通用 502），不冷却账号。
	// 当前请求恒透传（需求1）；标记供 handler 事后写风控/邮件。400 cyber 不可 failover
	// （shouldFailoverUpstreamError(400)=false），故走到此处即可安全早返回。
	if hit, code, cyberMsg := detectOpenAICyberPolicy(body); hit {
		MarkOpsCyberPolicy(c, CyberPolicyMark{
			Code:           code,
			Message:        cyberMsg,
			Body:           truncateString(string(body), 4096),
			UpstreamStatus: resp.StatusCode,
		})
		setOpsUpstreamError(c, resp.StatusCode, cyberMsg, truncateString(string(body), 2048))
		writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		contentType := resp.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json"
		}
		c.Data(resp.StatusCode, contentType, body)
		if cyberMsg == "" {
			return nil, fmt.Errorf("openai cyber_policy: %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("openai cyber_policy: %s", cyberMsg)
	}
	if account != nil && account.Platform == PlatformGrok && isGrokContentPolicyRejection(resp.StatusCode, body) {
		clientMsg := grokContentPolicyClientMessage(body)
		setOpsUpstreamError(c, resp.StatusCode, clientMsg, truncateString(string(body), 2048))
		writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		MarkResponseCommitted(c)
		c.JSON(http.StatusForbidden, gin.H{
			"error": gin.H{
				"type":    "invalid_request_error",
				"message": clientMsg,
			},
		})
		return nil, fmt.Errorf("grok content policy rejection: %s", clientMsg)
	}

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(body))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	// QK-S2: client-safe variant of the upstream message. No-op for non-masked
	// accounts (including genuine kimi accounts) — byte-for-byte unchanged.
	// Also stash the masked-identity flag for the failover final-write closure;
	// set per-attempt so it always reflects the account that produced this error.
	masked := IsResponseIdentityMaskedAccount(account)
	c.Set(MaskedAccountFailoverKey, masked)
	clientMsg := openAIUpstreamClientMessage(resp.StatusCode, account, upstreamMsg, body)
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, upstreamDetail)
	logOpenAIInstructionsRequiredDebug(ctx, c, account, resp.StatusCode, upstreamMsg, requestBody, body)

	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.openai_gateway",
			"OpenAI upstream error %d (account=%d platform=%s type=%s): %s",
			resp.StatusCode,
			account.ID,
			account.Platform,
			account.Type,
			truncateForLog(body, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes),
		)
	}

	// Devin 把「请求形状被拒」固定业务错误装进 HTTP 200 信封。该错误与账号健康无关，
	// 只切号重试：记 ops 后直接返回可切号错误，不写任何客户端响应、不调用落盘函数。
	// 落盘由 forwardDevin 侧负责，本分支不得越权。
	if account != nil && account.Platform == PlatformDevin && isDevinRequestShapeRejected(account, body) {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			Kind:               "failover",
			Message:            upstreamMsg,
			UpstreamStatusCode: resp.StatusCode,
		})
		return nil, &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           body,
			RequestScopedTransient: true,
		}
	}

	if isOpenAIRequestBodyTooLargeError(resp.StatusCode, upstreamMsg, body) {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "failover",
			Message:            upstreamMsg,
			Detail:             upstreamDetail,
		})
		s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, body, requestedModel...)
		return nil, newOpenAIUpstreamFailoverError(
			resp.StatusCode,
			resp.Header,
			body,
			upstreamMsg,
			false,
		)
	}

	// Apply error passthrough rules
	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c,
		PlatformOpenAI,
		resp.StatusCode,
		body,
		http.StatusBadGateway,
		"upstream_error",
		infraerrors.UpstreamRequestFailed,
	); matched {
		// QK-S2: a masked account must not receive an upstream-derived message.
		// Scrub it; if it cannot be safely normalized, skip the passthrough and
		// fall through to the fixed platform-standard handling below.
		if account != nil && IsResponseIdentityMaskedAccount(account) {
			if safe := MaskUpstreamErrorMessageForClient(account, errMsg); safe != "" {
				errMsg = safe
			} else {
				matched = false
			}
		}
		if matched {
			MarkResponseCommitted(c)
			c.JSON(status, gin.H{
				"error": gin.H{
					"type":    errType,
					"message": errMsg,
				},
			})
			if upstreamMsg == "" {
				upstreamMsg = errMsg
			}
			if upstreamMsg == "" {
				return nil, fmt.Errorf("upstream error: %d (passthrough rule matched)", resp.StatusCode)
			}
			return nil, fmt.Errorf("upstream error: %d (passthrough rule matched) message=%s", resp.StatusCode, upstreamMsg)
		}
	}

	// Check custom error codes
	// Devin 的额度耗尽用 HTTP 200 表达，custom_error_codes 是按状态码的通用筛选，
	// 不该拦下这类结构化业务错误（否则停调/failover 被静默跳过）。
	if !account.ShouldHandleErrorCode(resp.StatusCode) && !isDevinUpstreamQuotaExhausted(account, body) {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "http_error",
			Message:            upstreamMsg,
			Detail:             upstreamDetail,
		})
		MarkResponseCommitted(c)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": gin.H{
				"type":    "upstream_error",
				"message": infraerrors.UpstreamGatewayError,
			},
		})
		if upstreamMsg == "" {
			return nil, fmt.Errorf("upstream error: %d (not in custom error codes)", resp.StatusCode)
		}
		return nil, fmt.Errorf("upstream error: %d (not in custom error codes) message=%s", resp.StatusCode, upstreamMsg)
	}

	// Handle upstream error (mark account status)
	var reqModel string
	if len(requestedModel) > 0 {
		reqModel = strings.TrimSpace(requestedModel[0])
	}
	if reqModel == "" {
		reqModel, _, _ = extractOpenAIRequestMetaFromBody(requestBody)
		reqModel = canonicalOpenAIAccountSchedulingModel(account, reqModel)
	}
	shouldDisable := s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, body, reqModel)
	kind := "http_error"
	if shouldDisable {
		kind = "failover"
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               kind,
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	if shouldDisable {
		failoverErr := &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           body,
			RetryableOnSameAccount: false,
		}
		// 事实随错误对象走：审核拒绝被升级成换号后，handler 只能看到 StatusCode，
		// 若不带标记就会退回「按状态码猜文案」（Devin 的 200 → 502「上游请求失败」），
		// 把「你的内容被拦」说成「网关坏了」。标记只影响文案选择，不改换号/停调语义。
		if clientMsg == OpenAIContentScreeningClientMessage() {
			failoverErr.Reason = openAIUpstreamSafetyRejectionReason
			failoverErr.ClientStatusCode = openAIContentScreeningClientStatus
			failoverErr.ClientMessage = clientMsg
		}
		return nil, failoverErr
	}

	MarkResponseCommitted(c)

	// 上游 400 是确定性的请求错误：同一份请求体换账号、重试多少次都会失败。归一成
	// 502 upstream_error 会让下游网关把它当成可重试的上游故障反复重放（#5479 实测
	// 30 个失败请求被放大成 60 次上游调用），同时抹掉客户端定位问题所需的 code/param。
	//
	// 走到这里说明 shouldFailoverOpenAIUpstreamResponse 已判定该 400 不可 failover，
	// 即 server_is_overloaded / at capacity 这类可重试的 400 不会到达此处。
	//
	// 兄弟路径早已这么做：handleCompatErrorResponse（ChatCompletions / Anthropic）
	// 回真实状态码 + invalid_request_error + 真实 message；/v1/images 还额外透传
	// code/param。原生 Responses 是唯一漏掉的一条。
	if isOpenAIDeterministicClientError(resp.StatusCode) {
		if account != nil && IsResponseIdentityMaskedAccount(account) {
			// QK-S2: never echo upstream body fields (error.type/code/param may
			// carry the upstream model identity); write a generic client error.
			msg := clientMsg
			if msg == "" {
				msg = infraerrors.UpstreamRequestFailed
			}
			c.JSON(resp.StatusCode, gin.H{
				"error": gin.H{
					"type":    "invalid_request_error",
					"message": msg,
				},
			})
		} else if clientMsg == OpenAIContentScreeningClientMessage() {
			// 内容审核拒绝不能原样回显上游报文：body 里是英文话术（商汤还会带
			// code:"9" 这种厂商内部码），客户既看不懂也不知道该改什么，反而容易
			// 以为自己参数写错了。改成中文终态文案，状态码仍保持 400（确定性请求错误）。
			c.JSON(resp.StatusCode, gin.H{
				"error": gin.H{
					"type":    "invalid_request_error",
					"message": clientMsg,
				},
			})
		} else {
			writeOpenAIUpstreamClientError(c, resp.StatusCode, body, upstreamMsg)
		}
		if upstreamMsg == "" {
			return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
	}

	// Return appropriate error response
	var errType, errMsg string
	var statusCode int

	switch resp.StatusCode {
	case 401:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = infraerrors.UpstreamAuthFailed
	case 402:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = infraerrors.UpstreamPaymentRequired
	case 403:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = infraerrors.UpstreamForbidden
	case 429:
		statusCode = http.StatusTooManyRequests
		errType = "rate_limit_error"
		errMsg = infraerrors.UpstreamRateLimited
	default:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = infraerrors.UpstreamRequestFailed
	}
	if isOpenAIContextWindowError(upstreamMsg, body) && clientMsg != "" {
		errMsg = clientMsg
	}
	// 上游内容审核拒绝（含 Devin 200 错误信封）：中文终态文案 + 400 invalid_request_error。
	//
	// clientMsg 由唯一事实源 openAIUpstreamClientMessage 给出，这里不再自行判定话术；
	// 只要它已被改写成审核终态文案，就说明这是一次**识别出来的**模型拒绝，
	// 状态码与 error.type 一并改成「请求内容有问题」的语义。
	//
	// 只在这一个条件内改：未命中的上游故障仍走上面的 statusCode switch（502/429/503…），
	// 生产 7 天 3082 个 502 里只有 84 个属于审核拒绝，其余不得被牵连。
	if clientMsg == OpenAIContentScreeningClientMessage() {
		statusCode = openAIContentScreeningClientStatus
		errType = "invalid_request_error"
		errMsg = clientMsg
	}

	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": errMsg,
		},
	})

	if upstreamMsg == "" {
		return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
	}
	return nil, fmt.Errorf("upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
}

// compatErrorWriter is the signature for format-specific error writers used by
// the compat paths (Chat Completions and Anthropic Messages).
type compatErrorWriter func(c *gin.Context, statusCode int, errType, message string)

// handleCompatErrorResponse is the shared non-failover error handler for the
// Chat Completions and Anthropic Messages compat paths. It mirrors the logic of
// handleErrorResponse (passthrough rules, ShouldHandleErrorCode, rate-limit
// tracking, secondary failover) but delegates the final error write to the
// format-specific writer function.
func (s *OpenAIGatewayService) handleCompatErrorResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	writeError compatErrorWriter,
	requestedModel ...string,
) (*OpenAIForwardResult, error) {
	body := s.readUpstreamErrorBody(resp)
	body = s.redactAgentIdentitySensitiveBody(context.Background(), account, body)

	// cyber_policy：兼容路径（Chat Completions / Anthropic）以各自格式回写错误，
	// 不原样透传 responses 格式的 cyber body（否则对下游格式不合法）。cyber 是上游网络
	// 安全策略拦截，不冷却账号，故标记后直接以兼容格式回写错误并返回，跳过下方
	// handleOpenAIAccountUpstreamError（避免自定义 temp-unschedulable 规则误冷却）。
	if hit, code, cyberMsg := detectOpenAICyberPolicy(body); hit {
		MarkOpsCyberPolicy(c, CyberPolicyMark{
			Code:           code,
			Message:        cyberMsg,
			Body:           truncateString(string(body), 4096),
			UpstreamStatus: resp.StatusCode,
		})
		setOpsUpstreamError(c, resp.StatusCode, cyberMsg, truncateString(string(body), 2048))
		clientMsg := cyberMsg
		if clientMsg == "" {
			clientMsg = infraerrors.UpstreamCyberPolicyBlocked
		}
		writeError(c, resp.StatusCode, "invalid_request_error", clientMsg)
		if cyberMsg == "" {
			return nil, fmt.Errorf("openai cyber_policy: %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("openai cyber_policy: %s", cyberMsg)
	}
	if account != nil && account.Platform == PlatformGrok && isGrokContentPolicyRejection(resp.StatusCode, body) {
		clientMsg := grokContentPolicyClientMessage(body)
		setOpsUpstreamError(c, resp.StatusCode, clientMsg, truncateString(string(body), 2048))
		MarkResponseCommitted(c)
		writeError(c, http.StatusForbidden, "invalid_request_error", clientMsg)
		return nil, fmt.Errorf("grok content policy rejection: %s", clientMsg)
	}

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(body))
	if upstreamMsg == "" {
		upstreamMsg = fmt.Sprintf("Upstream error: %d", resp.StatusCode)
	}
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	// QK-S2: client-safe variant. No-op for non-masked accounts. Stash the
	// masked-identity flag for the failover final-write closure (per-attempt).
	c.Set(MaskedAccountFailoverKey, IsResponseIdentityMaskedAccount(account))
	clientMsg := openAIUpstreamClientMessage(resp.StatusCode, account, upstreamMsg, body)

	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, upstreamDetail)

	// Apply error passthrough rules
	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c, account.Platform, resp.StatusCode, body,
		http.StatusBadGateway, "api_error", infraerrors.UpstreamRequestFailed,
	); matched {
		// QK-S2: scrub the passthrough message for masked accounts; if it cannot
		// be safely normalized, skip the passthrough and fall through.
		if account != nil && IsResponseIdentityMaskedAccount(account) {
			if safe := MaskUpstreamErrorMessageForClient(account, errMsg); safe != "" {
				errMsg = safe
			} else {
				matched = false
			}
		}
		if matched {
			MarkResponseCommitted(c)
			writeError(c, status, errType, errMsg)
			if upstreamMsg == "" {
				upstreamMsg = errMsg
			}
			if upstreamMsg == "" {
				return nil, fmt.Errorf("upstream error: %d (passthrough rule matched)", resp.StatusCode)
			}
			return nil, fmt.Errorf("upstream error: %d (passthrough rule matched) message=%s", resp.StatusCode, upstreamMsg)
		}
	}

	// Check custom error codes — if the account does not handle this status,
	// return a generic error without exposing upstream details.
	if !account.ShouldHandleErrorCode(resp.StatusCode) {
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "http_error",
			Message:            upstreamMsg,
			Detail:             upstreamDetail,
		})
		MarkResponseCommitted(c)
		writeError(c, http.StatusInternalServerError, "api_error", infraerrors.UpstreamGatewayError)
		if upstreamMsg == "" {
			return nil, fmt.Errorf("upstream error: %d (not in custom error codes)", resp.StatusCode)
		}
		return nil, fmt.Errorf("upstream error: %d (not in custom error codes) message=%s", resp.StatusCode, upstreamMsg)
	}

	// Track rate limits and decide whether to trigger secondary failover.
	var modelForCooldown string
	if len(requestedModel) > 0 {
		modelForCooldown = requestedModel[0]
	}
	shouldDisable := s.handleOpenAIAccountUpstreamError(
		c.Request.Context(), account, resp.StatusCode, resp.Header, body, modelForCooldown,
	)
	kind := "http_error"
	if shouldDisable {
		kind = "failover"
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               kind,
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	if shouldDisable {
		failoverErr := &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           body,
			RetryableOnSameAccount: false,
		}
		// 事实随错误对象走：审核拒绝被升级成换号后，handler 只能看到 StatusCode，
		// 若不带标记就会退回「按状态码猜文案」（Devin 的 200 → 502「上游请求失败」），
		// 把「你的内容被拦」说成「网关坏了」。标记只影响文案选择，不改换号/停调语义。
		if clientMsg == OpenAIContentScreeningClientMessage() {
			failoverErr.Reason = openAIUpstreamSafetyRejectionReason
			failoverErr.ClientStatusCode = openAIContentScreeningClientStatus
			failoverErr.ClientMessage = clientMsg
		}
		return nil, failoverErr
	}

	MarkResponseCommitted(c)

	// Map status code to error type and write response
	errType := "api_error"
	switch {
	case resp.StatusCode == 400:
		errType = "invalid_request_error"
	case resp.StatusCode == 404:
		errType = "not_found_error"
	case resp.StatusCode == 429:
		errType = "rate_limit_error"
	case resp.StatusCode >= 500:
		errType = "api_error"
	}

	// 客户端侧状态码：错误处理函数里不存在「成功」语义，2xx（Devin 用 200 承载
	// permission_denied 错误信封）一律不能原样写给客户端，否则会变成
	// 「HTTP 成功 + error 字段」，SDK 认为调用成功却解析不出内容。
	//
	// 识别出来的内容审核拒绝额外改成 400 invalid_request_error：让客户端停止重放
	// 并提示用户改内容，而不是当成网关故障。未命中的错误保持归一后的 502。
	// ops 记录仍保留上游真实状态码（上面 setOpsUpstreamError 已写过）。
	clientStatus := resp.StatusCode
	clientErrType := errType
	if clientMsg == OpenAIContentScreeningClientMessage() {
		clientStatus = openAIContentScreeningClientStatus
		clientErrType = "invalid_request_error"
	} else if clientStatus >= 200 && clientStatus < 300 {
		clientStatus = http.StatusBadGateway
	}

	writeError(c, clientStatus, clientErrType, clientMsg)
	return nil, fmt.Errorf("upstream error: %d %s", resp.StatusCode, upstreamMsg)
}
