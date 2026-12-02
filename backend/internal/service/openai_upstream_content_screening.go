package service

import (
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// 上游「内容安全审核」拒绝的下游中文化（2026-11-04 用户裁定）。
//
// 背景：上游（商汤/DeepSeek 等）对长上下文或敏感内容会回 400，正文是英文话术：
//
//	400 {"error":{"code":"9","message":"safety check failed","type":"failed_precondition_error"}}
//	400 {"error":{"message":"Inappropriate input/output rejected for security reasons","type":"invalid_request_error"}}
//
// 生产实测（ops_error_logs，近 7 天）这两类合计 1643 次。其中 "safety check failed" 已被
// isOpenAIUpstreamSafetyRejection 纳入换号（多数换号后成功，用户无感）；但
// "Inappropriate input/output rejected ..." 没有被识别，会**把英文原文原样甩给用户**，
// 用户既看不懂也不知道该怎么办。
//
// 处置分两层，缺一不可：
//  1. 识别 → 纳入换号（同一条请求换账号常能过，这是账号/上游审核档位问题，不是客户端参数错）；
//  2. 换号耗尽 → 用中文终态文案，绝不透传英文。
const openAIContentScreeningClientMessage = "内容触发了上游安全审核，已被拒绝处理。请调整或缩短内容后重试。"

// openAIContentScreeningClientStatus 是内容审核拒绝写给客户端的 HTTP 状态码。
//
// 2026-12-02 用户裁定：审核拒绝是「你自己的请求内容有问题」，不是网关故障。
// 给 502 会让客户端 SDK 按「上游不可用」自动重放同一条注定被拒的请求，用户永远
// 看不到该改什么；给 400 才能让它停下来，把中文说明直接摆到用户面前。
//
// 只对**识别出来**的审核拒绝生效。生产 7 天 3082 个 502 里只有 84 个属于这一类，
// 其余（账号故障、上游超时、容量不足）必须保持原状态码，绝不能一把梭改。
const openAIContentScreeningClientStatus = http.StatusBadRequest

// OpenAIContentScreeningClientMessage 返回上游内容审核拒绝耗尽后的中文终态文案。
func OpenAIContentScreeningClientMessage() string {
	return openAIContentScreeningClientMessage
}

// openAIContentScreeningMarkers 是各家上游审核拒绝的固定话术（全部小写比较）。
//
// 只认**可枚举的固定话术**，不从自由文本里猜词：上游常把请求原文回显在错误里，
// 泛化匹配会把「用户问了一句为什么被拒绝」误判成审核拒绝，进而错误换号。
var openAIContentScreeningMarkers = []string{
	"safety check failed",
	"inappropriate input/output rejected",
	"rejected for security reasons",
	"content_policy_violation",
	"content policy violation",
	"blocked by content moderation",
}

// clientMessageOnlyScreeningMarkers 是**只用于下游文案改写**的话术，绝不进入换号判定。
//
// 2026-12-02 Devin HTTP 200 错误信封实测：
//
//	200 {"error":{"code":"permission_denied","message":"Your request was blocked by our content policy..."}}
//
// 为什么单独一张表（外审 must_fix）：openAIContentScreeningMarkers 同时被
// IsOpenAIContentScreeningRejection（仅 400）→ isOpenAIUpstreamSafetyRejection →
// shouldFailoverOpenAIUpstreamResponse 用于换号。把新话术加进共享表会让「400 + 该话术」
// 从「不换号」变成「换号」，污染既有 400 换号语义（线上 7 天 1643 次多数换号成功、无感）。
// 因此文案判定用两表并集，换号判定仍只用原表。
var clientMessageOnlyScreeningMarkers = []string{
	"blocked by our content policy",
}

// containsClientMessageOnlyMarker 判断文本是否含「仅文案」话术（小写子串匹配）。
func containsClientMessageOnlyMarker(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, marker := range clientMessageOnlyScreeningMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// containsContentScreeningMarkerForClientMessage 是文案判定的话术匹配口径：
// 换号表（原 6 条） ∪ 文案专用表（新增 1 条）。只用于文案，不改换号表的语义。
func containsContentScreeningMarkerForClientMessage(text string) bool {
	return containsContentScreeningMarker(text) || containsClientMessageOnlyMarker(text)
}

// IsContentScreeningRejectionForClientMessage 判定一条上游错误是否该给下游换中文审核文案。
//
// 与 IsOpenAIContentScreeningRejection 刻意分开（沿用 isContextTooLargeForClientMessage
// 与 isOpenAIContextWindowError 的分离先例）：
//   - 本函数**只服务文案改写**，不参与换号判定；
//   - 判定范围 = 400，或 200 且 body 带错误信封（error.code / error.message 任一存在）；
//   - 200 必须带错误信封结构门槛，避免把正常成功响应（同样可能是合法 JSON）误判；
//   - 话术匹配走结构化字段优先、不扫整包，避免把上游回显的请求内容误判成审核话术。
func IsContentScreeningRejectionForClientMessage(statusCode int, msg string, body []byte) bool {
	if statusCode != http.StatusBadRequest && statusCode != http.StatusOK {
		return false
	}
	if statusCode == http.StatusOK {
		if len(body) == 0 || !gjson.ValidBytes(body) {
			return false
		}
		if !gjson.GetBytes(body, "error.code").Exists() && !gjson.GetBytes(body, "error.message").Exists() {
			return false
		}
	}
	if containsContentScreeningMarkerForClientMessage(msg) {
		return true
	}
	if len(body) == 0 {
		return false
	}
	for _, path := range []string{"error.message", "response.error.message", "message"} {
		if containsContentScreeningMarkerForClientMessage(gjson.GetBytes(body, path).String()) {
			return true
		}
	}
	if !gjson.ValidBytes(body) && containsContentScreeningMarkerForClientMessage(string(body)) {
		return true
	}
	return false
}

// IsOpenAIContentScreeningRejection 判定上游 400 是否为内容安全审核拒绝。
//
// msg 是上游错误消息（已在调用方解析），body 是原始响应体（可为空）。
func IsOpenAIContentScreeningRejection(statusCode int, msg string, body []byte) bool {
	if statusCode != http.StatusBadRequest {
		return false
	}
	if containsContentScreeningMarker(msg) {
		return true
	}
	if len(body) == 0 {
		return false
	}
	// 结构化字段优先，不扫整包：避免把上游回显的请求内容误判成审核话术。
	for _, path := range []string{"error.message", "response.error.message", "message"} {
		if containsContentScreeningMarker(gjson.GetBytes(body, path).String()) {
			return true
		}
	}
	// 非 JSON 纯文本体才扫全文（与 isOpenAIUpstreamSafetyRejection 同口径）。
	if !gjson.ValidBytes(body) && containsContentScreeningMarker(string(body)) {
		return true
	}
	return false
}

// IsOpenAIContentScreeningRejectionBody 是只拿到响应体时的便捷入口（handler 侧透传分支用）。
func IsOpenAIContentScreeningRejectionBody(statusCode int, body []byte) bool {
	if len(body) == 0 {
		return false
	}
	return IsOpenAIContentScreeningRejection(statusCode, ExtractUpstreamErrorMessage(body), body)
}

func containsContentScreeningMarker(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, marker := range openAIContentScreeningMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
