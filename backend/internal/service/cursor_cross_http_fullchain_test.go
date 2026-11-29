//go:build unit

package service

// 本文件是 **W2-F：跨 HTTP 真实结果回写通道的端到端定向测试**。
//
// 与 cursor_cross_http_writeback_test.go（组件级）互补：这里走**完整生产链**，
// 不打桩任何环节——
//
//	HTTP1: 真实 Execute（gin writer + 真实 httptest 上游 + 真实原生双工/读循环）
//	        → 交付工具批 → 会话进入 waiting_tools 并**跨 HTTP 存活**（不 finalize）
//	HTTP2: 真实 ResumeCursorSession（探针 → 统一索引 → 整批接管 → 摘要校验）
//	        → CursorSessionIntake 生产实现把真实结果按 §25.3 四层编码写回原 exec 关联
//	        → 上游收到真实结果后继续跑 → turn_ended 真实 usage → finalizer 唯一结算
//
// 覆盖派发单要求：单工具两 HTTP 全链、同名并行两工具、唯一结算断言、长工具等待与断连终结、
// 附着期间断连终结。旧链语义（文本补历史 / 伪 McpError / half-close 冒充）在这里是
// **反证**：一旦回退到"收到 mcp_args 就回 McpResult.error 或直接收尾"，下列断言立刻红。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// 原生帧构造（不依赖 *testing.T，可在服务端 handler goroutine 里安全使用）
// ---------------------------------------------------------------------------

// fcTextDelta 构造 interaction_update{1 text_delta{1 text}}。
func fcTextDelta(text string) []byte {
	delta := cursorAppendStringField(nil, cursorFldTextDeltaText, text)
	update := cursorAppendBytesField(nil, cursorFldUpdateTextDelta, delta)
	return cursorAppendBytesField(nil, cursorFldServerInteractionUpdate, update)
}

// fcToolStarted 构造真实 tool_call_started 帧（活体取证布局，派发单 B1b 起为唯一布局）：
//
//	started.f1 (string) call_id        —— 对外委托 ID
//	started.f2 (msg)    ToolCall
//	   f15 (msg) mcp_tool_call   → 对外（external=true）
//	started.f3 (string) model_call_id  —— 本批归属键
//
// 不再使用旧合成帧布局（ToolCall 放在 started.f15、call_id 放在 ToolCall.f1）；解析器
// （noteToolCallStarted）自 B1b 起只认真实帧布局。端到端必须走**对外分支**，否则批次里
// 根本没有可交付的调用。
//
// modelCallID 是 started.f3（真实帧归属键）。续轮（secondBatch）必须用**不同于首轮**的
// model_call_id（如 "mc-2"）：解析侧按 model_call_id 维护 batchCounts.listedSeen，若续轮
// 复用 "mc-1"，gen-1 已 listedSeen=true 会使 gen-2 的 listed 被挂起丢失，进而 listedSeen
// 恒为 false（B2 以 listed 为准封口会失败关闭）。真实续轮本就是新的 AgentRun 代，model_call_id
// 自然不同，故夹具如实区分。
func fcToolStarted(callID, modelCallID string) []byte {
	// mcp_tool_call 消息（ToolCall.f15 内层）：f3 为其 call_id 字段（与真实帧一致）。
	mcpCall := cursorAppendStringField(nil, 3, callID)
	// ToolCall 消息：f15 = mcp_tool_call（对外分支）。
	toolCall := cursorAppendBytesField(nil, cursorFldToolCallStartedToolCall, mcpCall)
	// started 消息：f1=call_id、f2=ToolCall、f3=model_call_id（真实帧三元组）。
	started := cursorAppendStringField(nil, cursorFldToolCallID, callID)
	started = cursorAppendBytesField(started, cursorFldToolCallStartedToolCallMsg, toolCall)
	started = cursorAppendStringField(started, cursorFldToolCallStartedModelCallID, modelCallID)
	update := cursorAppendBytesField(nil, cursorFldUpdateToolCallStarted, started)
	return cursorAppendBytesField(nil, cursorFldServerInteractionUpdate, update)
}

// fcToolRequestsListed 构造 interaction_update{27 tool_requests_listed{1 call_count}}。
func fcToolRequestsListed(count uint64) []byte {
	listed := cursorAppendVarintField(nil, cursorFldToolRequestsListedCallCount, count)
	update := cursorAppendBytesField(nil, cursorFldUpdateToolRequestsListed, listed)
	return cursorAppendBytesField(nil, cursorFldServerInteractionUpdate, update)
}

// fcTurnEnded 构造 interaction_update{14 turn_ended{input/output/cache_read/cache_write}}。
//
// 四计费字段 f1–f4 全部显式编码（§25.17.5 A06①：proto optional 存在性与"真实 0"
// 是两回事，cache_write=0 也必须出现在 wire 上，缺失会被 R1 完整性判定视为不完整
// 而拒绝结算）。故 f4 即便为 0 也照常写入（非 0 值同样由编码产出）。
func fcTurnEnded(in, out, cacheRead, cacheWrite uint64) []byte {
	usage := cursorAppendVarintField(nil, cursorFldTurnEndedInputTokens, in)
	usage = cursorAppendVarintField(usage, cursorFldTurnEndedOutputTokens, out)
	usage = cursorAppendVarintField(usage, cursorFldTurnEndedCacheReadTokens, cacheRead)
	usage = cursorAppendVarintField(usage, cursorFldTurnEndedCacheWriteTokens, cacheWrite)
	update := cursorAppendBytesField(nil, cursorFldUpdateTurnEnded, usage)
	return cursorAppendBytesField(nil, cursorFldServerInteractionUpdate, update)
}

// fcExecMcpArgs 构造 exec{mcp_args}：AgentServerMessage.f2 ExecServerMessage{f1 exec_id, f15 id, f11 args}。
func fcExecMcpArgs(execID uint64, idField, args []byte) []byte {
	exec := cursorAppendVarintField(nil, 1, execID)
	exec = cursorAppendBytesField(exec, 15, idField)
	exec = cursorAppendBytesField(exec, 11, args)
	return cursorAppendBytesField(nil, cursorFldServerExecMessage, exec)
}

// fcEndStream 构造 EndStream 终态 envelope（flags bit1，空载荷）。
func fcEndStream() []byte { return []byte{0x02, 0, 0, 0, 0} }

// joinFrames 把若干帧载荷拼成带 envelope 的字节流。
func joinFrames(payloads ...[]byte) []byte {
	var out []byte
	for _, p := range payloads {
		out = append(out, cursorEncodeEnvelope(p)...)
	}
	return out
}

// ---------------------------------------------------------------------------
// 假上游：既是下游响应写端，也是真实结果回写的读端
// ---------------------------------------------------------------------------

// cursorFullChainCall 描述一个由模型委托、由客户端真实执行的工具调用。
type cursorFullChainCall struct {
	CallID string
	Name   string
	City   string
	// Args 是本次调用在 f11 里的**完整参数**（按工具声明等价的键值）。
	//
	// 缺省（nil）时用 {"city": <City>}。需要按工具 schema 出参时必须显式给：自 11-03 起
	// 还原侧消费 schema.required，缺必填即按"上游参数残缺"拒绝（CUR-EXEC-10）。custom 工具
	// 在 chat 桥上是 {"input": ...}（见 apicompat.customToolInputSchema），tool_search 代理
	// 是 {"query": ...}（见 apicompat.toolSearchProxySchema）——夹具必须与声明同形，否则测的
	// 只是"故意喂残缺参数"的失败路径。
	Args    []cursorToolTestMcpArgEntry
	ExecID  uint64
	IDField []byte
}

// cursorFullChainScript 是假上游的剧本。
type cursorFullChainScript struct {
	// calls 是本轮交付的工具批。
	calls []cursorFullChainCall
	// afterText 是收到真实结果后模型续跑产出的文本。
	afterText string
	// afterLeadText 在 afterText 之前先吐一段正常正文。
	//
	// 用于"已发布字节后账号级失败"场景：首段正文会真正写给客户端（本 HTTP 已发布），
	// 之后 afterText 命中额度/拒付模板时必须保持原错误、禁止重建（锁定项 3）。
	afterLeadText string
	// usage 是 turn_ended 的真实用量（input / output / cacheRead / cacheWrite）。
	usage [4]uint64
	// hangAfterPhase1 为 true 时上游交付批次后就挂着（用于长工具等待 / 断连场景）。
	hangAfterPhase1 bool
	// textOnly 为 true 时 phase1 只吐文本（不交付工具批），用于"附着期间断连"：
	// 首 HTTP 会一直挂在 drain 上（保持附着），直到客户端断连。
	textOnly bool
	// secondBatch 是**续轮恢复后**交付的第二批工具调用（非空时不再产出终态文本）。
	//
	// 用于证明"工具元数据跨 HTTP 保留"：第一批交付 → 客户端回写真实结果 → 模型在第二个
	// HTTP 里再交付同类型的调用；第二个 HTTP 的写出侧必须仍能还原 custom / namespace /
	// tool_search 类型（否则会降级成普通 function_call）。
	secondBatch []cursorFullChainCall
	// injectAfterBatchText 是**不等真实结果**就产出的正文（违反原生阶段契约的注入）。
	//
	// 非空时在交付首批后（见 injectAfterBatchReady）吐一段正文增量，再按 hangAfterPhase1
	// 挂着：读循环必须在 waiting_tools 期间把它判为显式协议失败。
	injectAfterBatchText string
	// injectAfterBatchReady 就绪后才注入（测试在观察到 waiting_tools 后关闭它），
	// 避免注入早于交付确认而把用例变成时间竞态。
	injectAfterBatchReady <-chan struct{}
}

// cursorFullChainUpstream 扮演 AgentRun 端点。
type cursorFullChainUpstream struct {
	script cursorFullChainScript

	mu         sync.Mutex
	runCalls   int
	upBuf      []byte
	readOff    int
	clientData [][]byte // 上行每条 envelope 的 Data（初始 AgentRun 请求 + 回写）
	writebacks [][]byte // 其中承载 McpResult 的那些（按到达顺序）

	writebackCh chan struct{}
	writebackMu sync.Once
}

func newCursorFullChainUpstream(script cursorFullChainScript) *cursorFullChainUpstream {
	if len(script.calls) == 0 {
		panic("cursor full chain script needs at least one call")
	}
	return &cursorFullChainUpstream{script: script, writebackCh: make(chan struct{})}
}

func (u *cursorFullChainUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/Run") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		u.mu.Lock()
		u.runCalls++
		u.mu.Unlock()

		w.Header().Set("Content-Type", cursorConnectContentType)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		go u.readClientStream(r.Body)

		u.writeStream(w, flusher, u.phase1())
		if u.script.injectAfterBatchText != "" {
			if u.script.injectAfterBatchReady != nil {
				select {
				case <-u.script.injectAfterBatchReady:
				case <-r.Context().Done():
					return
				}
			}
			u.writeStream(w, flusher, joinFrames(fcTextDelta(u.script.injectAfterBatchText)))
		}
		if u.script.hangAfterPhase1 {
			// 交付批次后挂着：不放终态，只应由真实终态或客户端断连收尾。
			<-r.Context().Done()
			return
		}
		select {
		case <-u.writebackCh:
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Second):
			return
		}
		if len(u.script.secondBatch) > 0 {
			// 续轮的第二批：交付后挂着（等下一轮真实结果，或由测试收尾）。
			u.writeStream(w, flusher, u.batchFrames(u.script.secondBatch, "", "mc-2"))
			<-r.Context().Done()
			return
		}
		u.writeStream(w, flusher, u.phase2())
	})
}

// phase1 交付一个完整工具批：started×N → listed(N) → f11 委托×N。
//
// listed 刻意排在所有 started 之后、委托之前：只按"第一个 mcp_args"就交接的实现会在
// started 未等齐时提前封口 → 直接红（§25.3 要求 listed 数等齐才封口）。
func (u *cursorFullChainUpstream) phase1() []byte {
	if u.script.textOnly {
		return joinFrames(fcTextDelta("thinking"))
	}
	return u.batchFrames(u.script.calls, "checking the weather", "mc-1")
}

// batchFrames 构造一个完整工具批（started×N → listed(N) → f11 委托×N），leadText 非空时
// 先吐一段文本增量。第二批与首批走同一构造，避免两套帧语义；modelCallID 是 started.f3
// 归属键，续轮必须用不同于首轮的 ID（详见 fcToolStarted 注释）。
func (u *cursorFullChainUpstream) batchFrames(calls []cursorFullChainCall, leadText, modelCallID string) []byte {
	var payloads [][]byte
	if leadText != "" {
		payloads = append(payloads, fcTextDelta(leadText))
	}
	for _, call := range calls {
		payloads = append(payloads, fcToolStarted(call.CallID, modelCallID))
	}
	payloads = append(payloads, fcToolRequestsListed(uint64(len(calls))))
	for _, call := range calls {
		entries := call.Args
		if len(entries) == 0 {
			entries = []cursorToolTestMcpArgEntry{{key: "city", kind: "string", val: call.City}}
		}
		args := cursorToolTestBuildMcpArgs(call.CallID, call.Name, entries)
		payloads = append(payloads, fcExecMcpArgs(call.ExecID, call.IDField, args))
	}
	return joinFrames(payloads...)
}

// phase2 是模型收到真实结果后的续跑：文本 + 真实 usage + 正常终态。
func (u *cursorFullChainUpstream) phase2() []byte {
	payloads := make([][]byte, 0, 3)
	if u.script.afterLeadText != "" {
		payloads = append(payloads, fcTextDelta(u.script.afterLeadText))
	}
	payloads = append(payloads,
		fcTextDelta(u.script.afterText),
		fcTurnEnded(u.script.usage[0], u.script.usage[1], u.script.usage[2], u.script.usage[3]))
	return append(joinFrames(payloads...), fcEndStream()...)
}

// writeStream 把已带 envelope 的字节整体写出并 Flush（逐帧可读，客户端不会等到流结束）。
func (u *cursorFullChainUpstream) writeStream(w http.ResponseWriter, flusher http.Flusher, frames []byte) {
	if len(frames) == 0 {
		return
	}
	_, _ = w.Write(frames)
	if flusher != nil {
		flusher.Flush()
	}
}

// readClientStream 读上行帧：初始 AgentRun 请求 + 后续的真实结果回写。
func (u *cursorFullChainUpstream) readClientStream(body io.ReadCloser) {
	defer func() { _ = body.Close() }()
	tmp := make([]byte, 32*1024)
	for {
		n, err := body.Read(tmp)
		if n > 0 {
			u.consumeClientBytes(tmp[:n])
		}
		if err != nil {
			return
		}
	}
}

// consumeClientBytes 累积上行字节并切出完整 envelope（半帧留到下次）。
func (u *cursorFullChainUpstream) consumeClientBytes(chunk []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.upBuf = append(u.upBuf, chunk...)
	for u.readOff < len(u.upBuf) {
		frame, next, err := cursorReadEnvelopeFrame(u.upBuf, u.readOff)
		if err != nil {
			return // 半帧：等后续字节
		}
		data := append([]byte(nil), frame.Data...)
		u.clientData = append(u.clientData, data)
		if payload, ok := cursorFullChainMcpResultPayload(data); ok {
			u.writebacks = append(u.writebacks, payload)
			if len(u.writebacks) >= len(u.script.calls) {
				u.writebackMu.Do(func() { close(u.writebackCh) })
			}
		}
		u.readOff = next
	}
}

// cursorFullChainMcpResultPayload 判断一条上行 envelope 是否承载 McpResult（真实结果回写），
// 是则返回其 **ExecClientMessage 载荷**（§25.3 四层编码的外层消息，便于逐层解码）。
func cursorFullChainMcpResultPayload(data []byte) ([]byte, bool) {
	fields, err := cursorDecodeProtobuf(data)
	if err != nil {
		return nil, false
	}
	exec, ok := cursorFindField(fields, cursorFldClientMessage)
	if !ok {
		return nil, false
	}
	execFields, err := cursorDecodeProtobuf(exec.Bytes)
	if err != nil {
		return nil, false
	}
	if !cursorFindFieldOK(execFields, cursorFldClientMsgMcpResult) {
		return nil, false
	}
	return append([]byte(nil), exec.Bytes...), true
}

func (u *cursorFullChainUpstream) runCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.runCalls
}

// writebackPayloads 返回捕获到的真实结果回写（ExecClientMessage 载荷，按到达顺序）。
func (u *cursorFullChainUpstream) writebackPayloads() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([][]byte, len(u.writebacks))
	copy(out, u.writebacks)
	return out
}

// clientFirstField 返回第一条上行帧的消息类型字段（必须是 AgentRun 请求 = f1）。
func (u *cursorFullChainUpstream) clientFirstField() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.clientData) == 0 {
		return -1
	}
	fields, err := cursorDecodeProtobuf(u.clientData[0])
	if err != nil || len(fields) == 0 {
		return -1
	}
	return fields[0].Number
}

// clientRequestData 返回第一条上行帧（AgentRun 请求体）。
func (u *cursorFullChainUpstream) clientRequestData() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.clientData) == 0 {
		return nil
	}
	return u.clientData[0]
}

// ---------------------------------------------------------------------------
// 与生产同构的执行部件
// ---------------------------------------------------------------------------

// newCursorFullChainService 装配一个指向假上游的执行部件（依赖与生产同构，仅 transport 为替身）。
func newCursorFullChainService(t *testing.T, upstream *cursorFullChainUpstream) *CursorExecutionService {
	t.Helper()
	gin.SetMode(gin.TestMode)

	ts := httptest.NewUnstartedServer(upstream.handler())
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)

	nodes := NewCursorUpstreamNodesResolver(WithCursorNodesCacheTTL(time.Hour))
	nodes.cached = CursorUpstreamNodes{HTTP1Base: ts.URL, HTTP2Base: ts.URL}
	nodes.cachedAt = time.Now()

	repo := &identityCursorQuotaKeys{byID: map[int64]*ent.QuotaKey{
		7: {ID: 7, CodeEncrypted: "ACTIVATION-CODE-7"},
	}}
	return newCursorTestExecutionService(t, repo, NewCursorTestEncryptor(), cursorTestDeviceIDs(repo),
		NewCursorUpstreamForwarder(
			WithCursorUpstreamNodes(nodes),
			WithCursorUpstreamHTTPClient(ts.Client()),
		))
}

// cursorFullChainIdentity 是本次会话的所有者身份。
var cursorFullChainIdentity = CursorSessionIdentity{UserID: 11, APIKeyID: 22, GroupID: 33}

// cursorFullChainFirstBody 是首 HTTP 的 Chat 请求体（声明一个工具）。
const cursorFullChainFirstBody = `{
  "model": "cursor-sonnet",
  "stream": true,
  "messages": [{"role": "user", "content": "weather please"}],
  "tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object"}}}]
}`

// cursorFullChainResumeBody 返回续轮 Chat 请求体（重复上下文 + 本批真实结果）。
func cursorFullChainResumeBody(calls []cursorFullChainCall, results map[string]string) string {
	var toolCalls, toolMsgs []string
	for _, call := range calls {
		toolCalls = append(toolCalls, `{"id":"`+call.CallID+`","type":"function","function":{"name":"`+
			call.Name+`","arguments":"{\"city\":\"`+call.City+`\"}"}}`)
	}
	for _, call := range calls {
		toolMsgs = append(toolMsgs, `{"role":"tool","tool_call_id":"`+call.CallID+`","content":"`+
			results[call.CallID]+`"}`)
	}
	return `{
  "model": "cursor-sonnet",
  "stream": true,
  "messages": [
    {"role": "user", "content": "weather please"},
    {"role": "assistant", "content": "checking the weather", "tool_calls": [` + strings.Join(toolCalls, ",") + `]},
    ` + strings.Join(toolMsgs, ",\n    ") + `
  ],
  "tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object"}}}]
}`
}

// cursorFullChainAccount 返回映射到 wire 模型的 cursor 账号。
func cursorFullChainAccount() *Account {
	return &Account{
		ID: 1, Platform: PlatformCursor, QuotaKeyID: qkID(7),
		Credentials: map[string]any{
			"model_mapping": map[string]any{"cursor-sonnet": "claude-opus-4-8-low"},
			"access_token":  cursorE2EAccountBearer,
		},
	}
}

// cursorFullChainSettlement 记录结算事件（唯一结算断言的来源）。
type cursorFullChainSettlement struct {
	mu       sync.Mutex
	events   []CursorSettlementEvent
	complete int
	calls    int
}

func (s *cursorFullChainSettlement) hook(_ context.Context, ev CursorSettlementEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.events = append(s.events, ev)
	if ev.UsageComplete {
		s.complete++
	}
}

func (s *cursorFullChainSettlement) snapshot() (calls int, complete int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.complete
}

// runFirstHTTP 走真实 Execute 发首 HTTP（交付工具批后应立即返回，会话跨 HTTP 存活）。
//
// 不使用 require（本函数可能在测试 goroutine 里调用）：错误一律回传。
func runFirstHTTP(
	ctx context.Context, svc *CursorExecutionService, handover CursorSessionHandover,
) (*httptest.ResponseRecorder, *ForwardResult, error) {
	var ccReq apicompat.ChatCompletionsRequest
	if err := json.Unmarshal([]byte(cursorFullChainFirstBody), &ccReq); err != nil {
		return nil, nil, err
	}
	plan, err := cursorPlanFromChat(&ccReq, "cursor-sonnet")
	if err != nil {
		return nil, nil, err
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if handover != nil {
		ctx = WithCursorSessionHandover(ctx, handover)
	}
	result, err := svc.Execute(ctx, c, cursorFullChainAccount(), &CursorExecutionRequest{
		Chat:             &ccReq,
		SemanticMessages: cursorDecodeChatSemantic(&ccReq),
		Model:            "cursor-sonnet",
		Stream:           true,
		StartTime:        time.Now(),
		Protocol:         cursorProtocolChat,
		Identity:         cursorFullChainIdentity,
		Plan:             plan,
	})
	return w, result, err
}

// onlySession 返回当前唯一会话（测试断言用；多于/少于一个即失败）。
func onlySession(t *testing.T, svc *CursorExecutionService) *cursorSessionRecord {
	t.Helper()
	svc.sessions.mu.Lock()
	defer svc.sessions.mu.Unlock()
	require.Len(t, svc.sessions.sessions, 1, "本次链路只应存在一个会话")
	for _, record := range svc.sessions.sessions {
		return record
	}
	return nil
}

// waitForSingleSession 在并发场景下等待会话出现（避免与 Execute 内部登记竞争）。
func waitForSingleSession(t *testing.T, svc *CursorExecutionService) *cursorSessionRecord {
	t.Helper()
	var record *cursorSessionRecord
	require.Eventually(t, func() bool {
		svc.sessions.mu.Lock()
		defer svc.sessions.mu.Unlock()
		for _, r := range svc.sessions.sessions {
			record = r
			return true
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "会话必须在发起 AgentRun 时登记")
	require.NotNil(t, record)
	return record
}

// resumeSession 走真实续轮入口：探针 → 统一索引定位 → 整批接管 + 摘要 + 串行写入 + drain。
func resumeSession(
	t *testing.T, svc *CursorExecutionService, body string,
) (*httptest.ResponseRecorder, *ForwardResult, error) {
	t.Helper()
	probe, err := CursorProbeResumeRequest(CursorResumeProtocolChat, []byte(body))
	require.NoError(t, err)
	ticket, err := svc.IdentifyResume(probe)
	require.NoError(t, err)
	require.NotNil(t, ticket, "续轮必须定位到唯一待完成批")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	result, serveErr := svc.ResumeCursorSession(context.Background(), c, ticket, cursorFullChainAccount(),
		CursorResumeServeInput{Body: []byte(body), Stream: true, Identity: cursorFullChainIdentity})
	return w, result, serveErr
}

// ===========================================================================
// 1. 单工具两 HTTP 全链（含唯一结算）
// ===========================================================================

func TestCursorCrossHTTPFullChainSingleTool(t *testing.T) {
	calls := []cursorFullChainCall{{CallID: "call_1", Name: "get_weather", City: "hangzhou", ExecID: 101, IDField: []byte("exec-101")}}
	upstream := newCursorFullChainUpstream(cursorFullChainScript{
		calls:     calls,
		afterText: "Hangzhou is sunny, 25C",
		usage:     [4]uint64{12601, 15, 128, 0},
	})
	svc := newCursorFullChainService(t, upstream)

	userSlot := newCursorTestResource("user_slot")
	accountSlot := newCursorTestResource("account_slot")
	settlement := &cursorFullChainSettlement{}
	handover := &cursorTestHandover{
		resources:  []CursorTransferableResource{userSlot, accountSlot},
		settlement: settlement.hook,
	}

	// ---- HTTP1：交付工具批 → waiting_tools 且跨 HTTP 存活 ----
	w1, result1, err1 := runFirstHTTP(t.Context(), svc, handover)
	require.NoError(t, err1, "首 HTTP 交付工具批后必须正常返回（不 finalize）")
	require.NotNil(t, result1)

	out1 := w1.Body.String()
	require.Contains(t, out1, `"tool_calls"`, "首 HTTP 必须把工具交接吐给客户端")
	require.Contains(t, out1, `"call_1"`)
	require.Contains(t, out1, `"finish_reason":"tool_calls"`)
	require.Contains(t, out1, cursorSSEDoneSentinel)
	require.NotContains(t, out1, "Hangzhou is sunny", "首 HTTP 不得包含续轮才产生的文本")

	record := onlySession(t, svc)
	record.mu.Lock()
	state1 := record.state
	hasIntake := record.intake != nil
	record.mu.Unlock()
	require.Equal(t, cursorSessionWaitingTools, state1, "交付批后会话必须进入 waiting_tools")
	require.True(t, hasIntake, "交付批时必须装配 CursorSessionIntake 生产实现")

	calls0, complete0 := settlement.snapshot()
	require.Zero(t, calls0, "首 HTTP（无真实 usage）绝不能结算")
	require.Zero(t, complete0)
	require.EqualValues(t, 0, userSlot.releases.Load(), "资源跨 HTTP 保留在会话里")
	require.EqualValues(t, 0, accountSlot.releases.Load())

	// 旧链反证：此刻上游只收到初始 AgentRun 请求，**没有任何** McpResult 回包。
	// 上游读取 goroutine 与 HTTP 返回并发，故用 Eventually 等待其解析完首帧（避免负载下误判）。
	require.Eventually(t, func() bool { return upstream.clientFirstField() == cursorFldAgentRunRequest },
		5*time.Second, 5*time.Millisecond, "首帧必须是 AgentRun 请求")
	require.Empty(t, upstream.writebackPayloads(), "mcp_args 委托阶段不得回任何 McpResult（旧链已斩）")

	// ---- HTTP2：续轮写回真实结果 → 模型续跑 → turn_ended → 唯一结算 ----
	w2, result2, err2 := resumeSession(t, svc, cursorFullChainResumeBody(calls, map[string]string{
		"call_1": "sunny, 25C",
	}))
	require.NoError(t, err2, "续轮必须成功：通道已装配且结果整批合法")
	require.NotNil(t, result2)
	require.Equal(t, 1, upstream.runCount(), "续轮不得新建 AgentRun（同一原生连接）")

	// 真实回写的字节形状：四层编码 + 原 exec 关联。
	writebacks := upstream.writebackPayloads()
	require.Len(t, writebacks, 1, "单工具必须恰好写回一条真实结果")
	decoded := decodeWritebackExec(t, writebacks[0])
	require.False(t, decoded.isError, "客户端成功结果不得写成错误")
	require.Equal(t, []string{"sunny, 25C"}, decoded.texts)
	require.EqualValues(t, 101, decoded.execID, "必须写回原 exec_id")
	require.Equal(t, []byte("exec-101"), decoded.idField, "必须原样带回原 f15 id")

	// 续轮 HTTP 只输出"自本次附着以来"的新内容。
	out2 := w2.Body.String()
	require.Contains(t, out2, "Hangzhou is sunny, 25C", "续轮必须收到模型续跑的真实文本")
	require.NotContains(t, out2, `"call_1"`, "已交付的 tool_calls 不得在续轮重播（不重放）")

	// 唯一结算：turn_ended 真实 usage → noteTurnUsage → finalizer 只结算一次。
	calls1, complete1 := settlement.snapshot()
	require.Equal(t, 1, calls1, "整条链路只允许一次结算事件")
	require.Equal(t, 1, complete1, "必须带完整真实 usage 结算一次")

	settlement.mu.Lock()
	settled := settlement.events[0]
	settlement.mu.Unlock()
	require.EqualValues(t, 12601, settled.Result.Usage.InputTokens)
	require.EqualValues(t, 15, settled.Result.Usage.OutputTokens)
	require.EqualValues(t, 128, settled.Result.Usage.CacheReadInputTokens)
	require.Equal(t, record.BillingEventID(), settled.BillingEventID, "结算必须使用会话级不可变账单事件 ID")

	require.EqualValues(t, 1, userSlot.releases.Load(), "finalizer 释放用户槽一次")
	require.EqualValues(t, 1, accountSlot.releases.Load(), "finalizer 释放账号槽一次")

	// pump 在投递终态事件后才执行 finalizer 的收尾（结算/释放/清索引），二者并发：
	// 用 Eventually 等待唯一 finalizer 走完，避免负载下把"正在收尾"误判成"未终结"。
	require.Eventually(t, func() bool {
		record.mu.Lock()
		defer record.mu.Unlock()
		return record.state == cursorSessionClosed
	}, 5*time.Second, 5*time.Millisecond, "续轮真实终态后会话必须被唯一 finalizer 收口")
	require.Eventually(t, func() bool { return svc.sessions.indexCount() == 0 },
		5*time.Second, 5*time.Millisecond, "finalizer 必须清理全部索引关联")
}

// ===========================================================================
// 2. 同名并行两工具两 HTTP 全链
// ===========================================================================

func TestCursorCrossHTTPFullChainParallelSameName(t *testing.T) {
	calls := []cursorFullChainCall{
		{CallID: "call_a", Name: "get_weather", City: "hangzhou", ExecID: 201, IDField: []byte("exec-201")},
		{CallID: "call_b", Name: "get_weather", City: "shanghai", ExecID: 202, IDField: []byte("exec-202")},
	}
	upstream := newCursorFullChainUpstream(cursorFullChainScript{
		calls:     calls,
		afterText: "Hangzhou sunny, Shanghai rainy",
		usage:     [4]uint64{900, 40, 12, 0},
	})
	svc := newCursorFullChainService(t, upstream)

	settlement := &cursorFullChainSettlement{}
	handover := &cursorTestHandover{
		resources:  []CursorTransferableResource{newCursorTestResource("user_slot")},
		settlement: settlement.hook,
	}

	w1, _, err1 := runFirstHTTP(t.Context(), svc, handover)
	require.NoError(t, err1)
	out1 := w1.Body.String()
	require.Contains(t, out1, `"call_a"`, "同名并行两工具必须都交付给客户端")
	require.Contains(t, out1, `"call_b"`)
	require.Contains(t, out1, `"finish_reason":"tool_calls"`)

	record := onlySession(t, svc)
	record.mu.Lock()
	state1 := record.state
	record.mu.Unlock()
	require.Equal(t, cursorSessionWaitingTools, state1, "整批（listed=2）等齐后才进入 waiting_tools")
	require.Empty(t, upstream.writebackPayloads())

	w2, _, err2 := resumeSession(t, svc, cursorFullChainResumeBody(calls, map[string]string{
		"call_a": "hangzhou sunny",
		"call_b": "shanghai rainy",
	}))
	require.NoError(t, err2)

	// 两条真实结果各自成帧、各自带原 exec 关联（同名不按名字猜配对）。
	writebacks := upstream.writebackPayloads()
	require.Len(t, writebacks, 2, "同名并行两工具必须各写回一条结果")
	first := decodeWritebackExec(t, writebacks[0])
	second := decodeWritebackExec(t, writebacks[1])
	require.EqualValues(t, 201, first.execID)
	require.Equal(t, []byte("exec-201"), first.idField)
	require.Equal(t, []string{"hangzhou sunny"}, first.texts)
	require.EqualValues(t, 202, second.execID)
	require.Equal(t, []byte("exec-202"), second.idField)
	require.Equal(t, []string{"shanghai rainy"}, second.texts)

	require.Contains(t, w2.Body.String(), "Hangzhou sunny, Shanghai rainy")

	calls0, complete0 := settlement.snapshot()
	require.Equal(t, 1, calls0, "并行两工具也只允许一次结算")
	require.Equal(t, 1, complete0)
}

// ===========================================================================
// 3. 工具失败文案逐字回写（不得被本层改写成"成功以外"的内容）
// ===========================================================================

func TestCursorCrossHTTPFullChainToolFailureText(t *testing.T) {
	calls := []cursorFullChainCall{{CallID: "call_err", Name: "get_weather", City: "hangzhou", ExecID: 301, IDField: []byte("exec-301")}}
	upstream := newCursorFullChainUpstream(cursorFullChainScript{
		calls:     calls,
		afterText: "工具失败，改为文字说明",
		usage:     [4]uint64{500, 20, 0, 0},
	})
	svc := newCursorFullChainService(t, upstream)
	settlement := &cursorFullChainSettlement{}
	handover := &cursorTestHandover{settlement: settlement.hook}

	_, _, err1 := runFirstHTTP(t.Context(), svc, handover)
	require.NoError(t, err1)

	_, _, err2 := resumeSession(t, svc, cursorFullChainResumeBody(calls, map[string]string{
		"call_err": "tool failed: timeout",
	}))
	require.NoError(t, err2)

	writebacks := upstream.writebackPayloads()
	require.Len(t, writebacks, 1)
	decoded := decodeWritebackExec(t, writebacks[0])
	require.Equal(t, []string{"tool failed: timeout"}, decoded.texts, "工具正文必须逐字回写，不得改写")
	require.EqualValues(t, 301, decoded.execID)

	calls0, complete0 := settlement.snapshot()
	require.Equal(t, 1, calls0)
	require.Equal(t, 1, complete0)
}

// ===========================================================================
// 5. 附着期间断连终结（一个会话只终结一次）
// ===========================================================================

func TestCursorCrossHTTPFullChainAttachDisconnectTerminates(t *testing.T) {
	upstream := newCursorFullChainUpstream(cursorFullChainScript{
		calls:           []cursorFullChainCall{{CallID: "call_1", Name: "get_weather", City: "hangzhou", ExecID: 501}},
		hangAfterPhase1: true, // 吐文本后挂着：首 HTTP 保持附着，直到客户端断连
		textOnly:        true,
	})
	svc := newCursorFullChainService(t, upstream)

	settlement := &cursorFullChainSettlement{}
	userSlot := newCursorTestResource("user_slot")
	handover := &cursorTestHandover{
		resources:  []CursorTransferableResource{userSlot},
		settlement: settlement.hook,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := runFirstHTTP(ctx, svc, handover)
		done <- err
	}()

	// 等到本 HTTP 确实附着在会话上（pump 在读、会话已登记），再模拟客户端断连。
	record := waitForSingleSession(t, svc)
	require.Eventually(t, func() bool {
		record.mu.Lock()
		defer record.mu.Unlock()
		return record.attached && record.output != nil
	}, 5*time.Second, 5*time.Millisecond, "首 HTTP 必须已附着在会话上")

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("断连后 Execute 必须返回")
	}

	// 附着期间的真实断连 → 唯一 finalizer 终结会话（只终结一次）。
	require.Eventually(t, func() bool {
		record.mu.Lock()
		defer record.mu.Unlock()
		return record.state == cursorSessionClosed
	}, 5*time.Second, 10*time.Millisecond, "附着期间断连必须终结会话")

	// 断连终结不产生任何结算（无真实 usage），也不得出现重复结算。
	calls0, complete0 := settlement.snapshot()
	require.Zero(t, complete0, "断连不产生假成功结算")
	require.LessOrEqual(t, calls0, 1)
	require.EqualValues(t, 1, userSlot.releases.Load(), "终结时资源只释放一次")
	require.Zero(t, svc.sessions.indexCount())
	require.Zero(t, upstream.runCount()-1, "断连后不得重连重放（只有首 HTTP 一次 AgentRun）")
	require.Empty(t, upstream.writebackPayloads(), "断连后不得写回任何结果（零重放）")
	_ = atomic.Int32{}
}

// ===========================================================================
// 6. §25.17.3「A05续轮顺序」（S2b-2）：两个 ServeCursorResume 入口接资格核验
// ===========================================================================
//
// 本段只钉接线语义，不重测资格判定本身（判定由 verifyResumeEligibility 的定向测试覆盖）：
//
//	① 两个生产入口（GatewayService / OpenAIGatewayService 的 ServeCursorResume）都在
//	   "定位到已登记会话 + 取回本次读取的原账号"之后、写工具结果之前做同一处核验；
//	② 拒绝按类返回（403/400/503），**零工具结果写入**，旧会话沿**原 finalizer** 终结
//	   （唯一结算规则、槽位释放与索引清理都来自 finishCursorSession，无平行收尾）；
//	③ 并发 1 且旧会话仍占槽的合法续轮必须成功，且**零新 Acquire**（不换号、不重建
//	   AgentRun、不重计费）。

// cursorResumeGateAccountRepo 是两入口"本次读取的原账号"的唯一替身：只覆盖 GetByID，
// 其余方法沿用接口（嵌入即满足 AccountRepository，绝不另造第二套账号读取链）。
type cursorResumeGateAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *cursorResumeGateAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	if r.account == nil {
		return nil, errors.New("account not found")
	}
	return r.account, nil
}

// cursorResumeGateEligibleAccount 构造"本次读取"的原账号：cursor 平台、可用、并发 1、
// 仍挂在会话身份所属分组、绑定来源 7 且模型映射未变（资格应通过）。
func cursorResumeGateEligibleAccount() *Account {
	account := cursorFullChainAccount()
	account.Status = StatusActive
	account.Schedulable = true
	account.Concurrency = 1
	account.AccountGroups = []AccountGroup{{
		AccountID: account.ID,
		GroupID:   cursorFullChainIdentity.GroupID,
	}}
	account.GroupIDs = []int64{cursorFullChainIdentity.GroupID}
	return account
}

// installCursorResumeGateSource 安装来源读取器：状态 active + 新鲜额度快照，A04 共同
// 来源门放行（读取器与生产同一窄接口，不另加放行条件）。
func installCursorResumeGateSource(t *testing.T) {
	t.Helper()
	installCursorQuotaKeySourceForTest(t, cursorQuotaKeySourceStub{
		statuses: map[int64]string{7: domain.QuotaKeyStatusActive},
		snapshots: map[int64][]byte{7: []byte(fmt.Sprintf(
			`{"total":400,"used":86,"status_code":200,"checked_at":%q,"error_code":""}`,
			time.Now().Add(-time.Minute).Format(time.RFC3339),
		))},
	})
}

// cursorResumeGateEntryNames 是本段必须逐一遍历的两个生产入口。
var cursorResumeGateEntryNames = []string{"gateway_service", "openai_gateway_service"}

// cursorResumeGateServe 返回指定生产入口的 ServeCursorResume（同一执行部件 + 同一份
// "本次读取"账号），用于证明两个入口都接了同一处核验。
func cursorResumeGateServe(
	t *testing.T, name string, svc *CursorExecutionService, repo AccountRepository,
) func(context.Context, *gin.Context, *CursorResumeTicket, CursorResumeServeInput) (*ForwardResult, error) {
	t.Helper()
	switch name {
	case "gateway_service":
		return (&GatewayService{cursorExecution: svc, accountRepo: repo}).ServeCursorResume
	case "openai_gateway_service":
		return (&OpenAIGatewayService{cursorExecution: svc, accountRepo: repo}).ServeCursorResume
	default:
		t.Fatalf("unknown resume entry %q", name)
		return nil
	}
}

// cursorResumeGateFixture 是一次"首 HTTP 已交付工具批、会话跨 HTTP 存活"的完整夹具。
type cursorResumeGateFixture struct {
	svc         *CursorExecutionService
	quotaKeys   *identityCursorQuotaKeys
	upstream    *cursorFullChainUpstream
	record      *cursorSessionRecord
	settlement  *cursorFullChainSettlement
	userSlot    *cursorTestResource
	accountSlot *cursorTestResource
	body        string
	probe       *CursorResumeProbe
}

// newCursorResumeGateFixture 走真实首 HTTP（真实 Execute + 假上游 + 真实原生双工）。
func newCursorResumeGateFixture(t *testing.T) *cursorResumeGateFixture {
	t.Helper()
	installCursorResumeGateSource(t)

	calls := []cursorFullChainCall{{
		CallID: "call_1", Name: "get_weather", City: "hangzhou", ExecID: 101, IDField: []byte("exec-101"),
	}}
	upstream := newCursorFullChainUpstream(cursorFullChainScript{
		calls:     calls,
		afterText: "Hangzhou is sunny, 25C",
		usage:     [4]uint64{12601, 15, 128, 0},
	})
	svc := newCursorFullChainService(t, upstream)
	quotaKeys, ok := svc.quotaKeys.(*identityCursorQuotaKeys)
	require.True(t, ok, "夹具必须能触达来源行（换码用例需要）")

	settlement := &cursorFullChainSettlement{}
	userSlot := newCursorTestResource("user_slot")
	accountSlot := newCursorTestResource("account_slot")
	handover := &cursorTestHandover{
		resources:  []CursorTransferableResource{userSlot, accountSlot},
		settlement: settlement.hook,
	}

	_, _, err := runFirstHTTP(t.Context(), svc, handover)
	require.NoError(t, err, "首 HTTP 交付工具批后必须正常返回（不 finalize）")

	record := onlySession(t, svc)
	record.mu.Lock()
	state := record.state
	record.mu.Unlock()
	require.Equal(t, cursorSessionWaitingTools, state, "交付批后会话必须进入 waiting_tools 并跨 HTTP 存活")
	require.Eventually(t, func() bool { return upstream.clientFirstField() == cursorFldAgentRunRequest },
		5*time.Second, 5*time.Millisecond, "首帧必须是 AgentRun 请求")
	require.Empty(t, upstream.writebackPayloads(), "首 HTTP 阶段不得有任何结果写入")
	require.EqualValues(t, 1, userSlot.transfers.Load(), "首 HTTP 把用户槽转交给会话一次")
	require.EqualValues(t, 1, accountSlot.transfers.Load(), "首 HTTP 把账号槽转交给会话一次")

	body := cursorFullChainResumeBody(calls, map[string]string{"call_1": "sunny, 25C"})
	probe, probeErr := CursorProbeResumeRequest(CursorResumeProtocolChat, []byte(body))
	require.NoError(t, probeErr)

	return &cursorResumeGateFixture{
		svc:         svc,
		quotaKeys:   quotaKeys,
		upstream:    upstream,
		record:      record,
		settlement:  settlement,
		userSlot:    userSlot,
		accountSlot: accountSlot,
		body:        body,
		probe:       probe,
	}
}

// ticket 用真实探针定位唯一待完成批（两入口的调用前提）。
func (f *cursorResumeGateFixture) ticket(t *testing.T) *CursorResumeTicket {
	t.Helper()
	ticket, err := f.svc.IdentifyResume(f.probe)
	require.NoError(t, err)
	require.NotNil(t, ticket, "续轮必须定位到唯一待完成批")
	return ticket
}

// serve 经指定生产入口发起续轮（入口自己读账号 → 资格核验 → 唯一执行入口）。
func (f *cursorResumeGateFixture) serve(
	t *testing.T, entry string, account *Account,
) (*httptest.ResponseRecorder, *ForwardResult, error) {
	t.Helper()
	serve := cursorResumeGateServe(t, entry, f.svc, &cursorResumeGateAccountRepo{account: account})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	result, err := serve(context.Background(), c, f.ticket(t), CursorResumeServeInput{
		Body:     []byte(f.body),
		Stream:   true,
		Identity: cursorFullChainIdentity,
	})
	return w, result, err
}

// requireCursorResumeGateDenied 断言一次拒绝的完整语义：按类返回、零工具结果写入、
// 不换号不重建 AgentRun、不新占槽，旧会话沿原 finalizer 终结。
func requireCursorResumeGateDenied(
	t *testing.T, f *cursorResumeGateFixture, w *httptest.ResponseRecorder,
	result *ForwardResult, serveErr error, wantStatus int, wantReason string, wantSentinel error,
) {
	t.Helper()
	require.Error(t, serveErr)
	require.Nil(t, result, "拒绝不得返回成功结果")
	status, reason := CursorResumeHTTPStatus(serveErr)
	require.Equal(t, wantStatus, status, "拒绝必须按类返回既有状态码")
	require.Equal(t, wantReason, reason, "拒绝原因串必须是稳定枚举")
	require.ErrorIs(t, serveErr, wantSentinel)
	require.Zero(t, w.Body.Len(), "服务入口不写响应体（由 handler 按状态码拒付）")

	// 零工具结果写入：上游一条 McpResult 都没收到，也没有新建 AgentRun。
	require.Empty(t, f.upstream.writebackPayloads(), "拒绝后必须零工具结果写入")
	require.Equal(t, 1, f.upstream.runCount(), "拒绝不得新建 AgentRun（不换号、不重执行）")

	// 旧会话沿原 finalizer 终结：终态 + 索引清理 + 两槽各释放一次。
	require.Eventually(t, func() bool {
		f.record.mu.Lock()
		defer f.record.mu.Unlock()
		return f.record.state == cursorSessionClosed
	}, 5*time.Second, 5*time.Millisecond, "拒绝后旧会话必须沿原 finalizer 终结")
	require.Eventually(t, func() bool { return f.svc.sessions.indexCount() == 0 },
		5*time.Second, 5*time.Millisecond, "finalizer 必须清理全部索引关联")
	require.EqualValues(t, 1, f.userSlot.releases.Load(), "用户槽释放一次")
	require.EqualValues(t, 1, f.accountSlot.releases.Load(), "账号槽释放一次")
	require.EqualValues(t, 1, f.userSlot.transfers.Load(), "拒绝不得新占/重转交槽位")
	require.EqualValues(t, 1, f.accountSlot.transfers.Load())

	// 唯一结算规则的投影：本会话没有完整真实 usage → 只记录中断原因，不估算扣费。
	calls, complete := f.settlement.snapshot()
	require.Equal(t, 1, calls, "终结必须走唯一结算入口且只走一次")
	require.Zero(t, complete, "无完整真实 usage 时不得计费")
}

// 覆盖 ① ②：disabled 账号续轮 → 403 + 零写入 + 会话清理（两个入口逐一验证）。
func TestCursorResumeGateDeniedDisabledAccountZeroWrite(t *testing.T) {
	for _, entry := range cursorResumeGateEntryNames {
		t.Run(entry, func(t *testing.T) {
			f := newCursorResumeGateFixture(t)
			account := cursorResumeGateEligibleAccount()
			account.Status = StatusDisabled

			w, result, serveErr := f.serve(t, entry, account)
			requireCursorResumeGateDenied(t, f, w, result, serveErr,
				http.StatusForbidden, "not_schedulable", ErrCursorResumeAccountIneligible)

			// 会话已被清理：同一批结果**不得**再被重新定位（不重放、不留墓碑）。
			// A08 失败关闭语义：这批 ID 已全部不在统一索引（含重启后孤儿），探针拿到的是
			// **可区分的「未知关联」哨兵**（不是 (nil, nil)）：helper 只把这一类交回原路由
			// 判定供应方，进入 Cursor 分支则在出站前 400——不猜最近会话、不接管、不重放。
			ticket, identifyErr := f.svc.IdentifyResume(f.probe)
			require.ErrorIs(t, identifyErr, ErrCursorResumeUnknownAssociation,
				"终结后的批必须按未知关联失败关闭，不得静默当作未命中")
			identifyStatus, _ := CursorResumeHTTPStatus(identifyErr)
			require.Equal(t, http.StatusBadRequest, identifyStatus, "未知关联按既有契约 400 拒绝")
			require.Nil(t, ticket, "终结后的批不得再被定位")
			require.Zero(t, f.svc.sessions.indexCount(), "终结后不得残留任何索引关联")
		})
	}
}

// 覆盖 ① ②：换码（来源行 ID 不变、激活码明文已变）→ 400 失效关联 + 零写入。
func TestCursorResumeGateDeniedRotatedSourceCode(t *testing.T) {
	for _, entry := range cursorResumeGateEntryNames {
		t.Run(entry, func(t *testing.T) {
			f := newCursorResumeGateFixture(t)
			// 换码：会话固定的是首次鉴权那一次的来源 MAC，这里把同一行的明文换成另一串。
			f.quotaKeys.byID[7].CodeEncrypted = "ACTIVATION-CODE-ROTATED"

			w, result, serveErr := f.serve(t, entry, cursorResumeGateEligibleAccount())
			requireCursorResumeGateDenied(t, f, w, result, serveErr,
				http.StatusBadRequest, "source_changed", ErrCursorResumeSourceChanged)
		})
	}
}

// 覆盖 ③：并发 1 且旧会话仍占槽的合法续轮必须成功，且零新 Acquire / 零重建 AgentRun /
// 唯一结算一次（核对"资格核验不选号、不排队、不并发 Acquire"）。
func TestCursorResumeGateAllowsEligibleResumeSingleConcurrency(t *testing.T) {
	for _, entry := range cursorResumeGateEntryNames {
		t.Run(entry, func(t *testing.T) {
			f := newCursorResumeGateFixture(t)
			account := cursorResumeGateEligibleAccount()
			require.Equal(t, 1, account.Concurrency, "账号并发上限为 1，旧会话仍占着这个槽")

			w, result, serveErr := f.serve(t, entry, account)
			require.NoError(t, serveErr, "旧会话仍占槽不得否决自己仍占槽的合法续轮")
			require.NotNil(t, result)

			// 真实回写 + 模型续跑的真实文本：链路仍是唯一执行路径。
			require.Len(t, f.upstream.writebackPayloads(), 1, "合法续轮必须恰好写回一条真实结果")
			require.Contains(t, w.Body.String(), "Hangzhou is sunny, 25C", "续轮必须收到模型续跑的真实文本")
			require.Equal(t, 1, f.upstream.runCount(), "续轮不得新建 AgentRun")

			// 零新 Acquire：槽位只在首 HTTP 转交一次，续轮全程不再转交/新占。
			require.EqualValues(t, 1, f.userSlot.transfers.Load(), "续轮零新 Acquire（用户槽）")
			require.EqualValues(t, 1, f.accountSlot.transfers.Load(), "续轮零新 Acquire（账号槽）")

			calls, complete := f.settlement.snapshot()
			require.Equal(t, 1, calls, "整条链路只允许一次结算事件")
			require.Equal(t, 1, complete, "必须带完整真实 usage 结算一次")
			require.Eventually(t, func() bool {
				f.record.mu.Lock()
				defer f.record.mu.Unlock()
				return f.record.state == cursorSessionClosed
			}, 5*time.Second, 5*time.Millisecond, "续轮真实终态后会话必须被唯一 finalizer 收口")
			require.EqualValues(t, 1, f.userSlot.releases.Load(), "finalizer 释放用户槽一次")
			require.EqualValues(t, 1, f.accountSlot.releases.Load(), "finalizer 释放账号槽一次")
		})
	}
}

// 覆盖 ②：拒绝时旧会话**已有完整真实 usage** —— 仍按唯一结算规则结算一次后再终结
// （残留检查：核验接线不得绕开或重复既有结算路径）。
//
// usage 只经会话既有入口 noteTurnUsage 注入（与解析器收到 turn_ended 后走的是同一条
// 记账入口），不新造第二条结算入口。
func TestCursorResumeGateDeniedAfterCompleteUsageSettlesOnce(t *testing.T) {
	for _, entry := range cursorResumeGateEntryNames {
		t.Run(entry, func(t *testing.T) {
			f := newCursorResumeGateFixture(t)
			// 等价于本会话此前已经收到过真实 turn_ended：四个计费字段齐全。
			// 四个计费字段逐一 Seen（R1 Seen 语义）：F1InputSeen..F4CacheWriteSeen
			// 全置位，否则 billingFieldsComplete 判不完整、结算入口不记 complete（红线：
			// proto optional 缺失一律按"无完整 usage"处理，不结算、不写零账假成功）。
			f.record.noteTurnUsage(cursorTurnUsage{
				Seen: true, Input: 12601, Output: 15, CacheRead: 128, EndedAtMS: 1700000000000,
				F1InputSeen: true, F2OutputSeen: true, F3CacheReadSeen: true, F4CacheWriteSeen: true,
			}, "turn_ended")

			account := cursorResumeGateEligibleAccount()
			account.Status = StatusDisabled

			w, result, serveErr := f.serve(t, entry, account)
			require.Error(t, serveErr)
			require.Nil(t, result)
			status, _ := CursorResumeHTTPStatus(serveErr)
			require.Equal(t, http.StatusForbidden, status)
			require.Zero(t, w.Body.Len())
			require.Empty(t, f.upstream.writebackPayloads(), "拒绝后必须零工具结果写入")
			require.Equal(t, 1, f.upstream.runCount(), "拒绝不得新建 AgentRun")

			require.Eventually(t, func() bool {
				f.record.mu.Lock()
				defer f.record.mu.Unlock()
				return f.record.state == cursorSessionClosed
			}, 5*time.Second, 5*time.Millisecond, "结算后必须终结旧会话")
			calls, complete := f.settlement.snapshot()
			require.Equal(t, 1, calls, "完整真实 usage 只允许结算一次")
			require.Equal(t, 1, complete, "完整真实 usage 必须按唯一结算规则结算")
			require.EqualValues(t, 1, f.userSlot.releases.Load(), "用户槽释放一次")
			require.EqualValues(t, 1, f.accountSlot.releases.Load(), "账号槽释放一次")
		})
	}
}

// ===========================================================================
// 7. 孤儿续轮（本站无会话登记）+ 完整历史 → 真的新建 AgentRun 并交付内容
// ===========================================================================
//
// 生产事故的核心疑虑不是"准入是否放行"，而是"放行后到底有没有真的跑起来"。
// 本用例用**空的会话表**直接走 Execute（等价于站点重启/会话已被清理后客户端原样重试）：
// 请求体是 cursorFullChainResumeBody —— assistant tool_calls + 对应 tool 结果的完整历史，
// 但本站没有任何会话登记。断言必须看到新 AgentRun、真实工具交接与已登记的新会话。
//
// 反证（historyComplete=false：只有孤儿 tool 结果、正文无对应 tool_calls）已在
// cursor_resume_digest_test.go 的 TestCursorResumeRestartOrphanAllProtocolsRejected
// 覆盖（四协议均 400 ErrCursorResumeUnknownAssociation），此处不重复。
// ---------------------------------------------------------------------------
// 孤儿重建专用上游：先解析验证 native resume 锚点，再从真实结果生成文本
// ---------------------------------------------------------------------------

// cursorNativeResumeUpstream 只服务下面的孤儿重建用例。与通用剧本上游不同，它**不预设**
// "模型会说什么"：文本只能由请求里真实存在的最后一条 tool-result 派生；锚点校验不通过
// 就落 validateErr，绝不无条件返回预设成功文本。
type cursorNativeResumeUpstream struct {
	mu          sync.Mutex
	runs        int
	validateErr error
	resultText  string
}

func (u *cursorNativeResumeUpstream) validationError() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.validateErr
}

func (u *cursorNativeResumeUpstream) runCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.runs
}

func (u *cursorNativeResumeUpstream) writeFrames(w http.ResponseWriter, flusher http.Flusher, payload []byte) {
	_, _ = w.Write(payload)
	if flusher != nil {
		flusher.Flush()
	}
}

func (u *cursorNativeResumeUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/Run") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		u.mu.Lock()
		u.runs++
		u.mu.Unlock()

		payload, err := cursorNativeResumeReadFirstFrame(r.Body)
		if err == nil {
			var resultText string
			resultText, err = cursorNativeResumeValidate(payload)
			if err == nil {
				u.mu.Lock()
				u.resultText = resultText
				u.mu.Unlock()
			}
		}
		u.mu.Lock()
		u.validateErr = err
		u.mu.Unlock()
		// Drain the rest of the client stream without blocking the response.
		go func() { _, _ = io.Copy(io.Discard, r.Body); _ = r.Body.Close() }()

		w.Header().Set("Content-Type", cursorConnectContentType)
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if err != nil {
			u.writeFrames(w, flusher, append(joinFrames(
				fcTextDelta("VALIDATION-FAILED:"+err.Error()),
				fcTurnEnded(1, 1, 1, 1)), fcEndStream()...))
			return
		}
		// The tool was already completed in the previous session: deliver no tool frame.
		// The text is derived from the real result in the request, never from a preset.
		u.writeFrames(w, flusher, append(joinFrames(
			fcTextDelta("RESUMED-FROM-RESULT:"+u.resultText),
			fcTurnEnded(9101, 23, 11, 3)), fcEndStream()...))
	})
}

// cursorNativeResumeReadFirstFrame 同步读第一条 AgentRun envelope，避免把整个双向流 ReadAll 到 EOF。
func cursorNativeResumeReadFirstFrame(r io.Reader) ([]byte, error) {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for len(buf) < 4<<20 {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if frame, _, ferr := cursorReadEnvelopeFrame(buf, 0); ferr == nil {
				return append([]byte(nil), frame.Data...), nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("read first AgentRun frame: %w", err)
		}
	}
	return nil, errors.New("first AgentRun frame exceeds 4 MiB")
}

// cursorNativeResumeValidate 校验 native resume 三层锚点，返回最后一条真实 tool-result 文本。
// 任何一步不成立都报错：上游不会用预设文本掩盖错误的 builder 输出。
func cursorNativeResumeValidate(payload []byte) (string, error) {
	fail := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("native resume validation: "+format, args...)
	}
	outer, err := cursorDecodeProtobuf(payload)
	if err != nil {
		return fail("outer: %v", err)
	}
	runField, ok := cursorFindField(outer, cursorFldAgentRunRequest)
	if !ok {
		return fail("missing run_request")
	}
	run, err := cursorDecodeProtobuf(runField.Bytes)
	if err != nil {
		return fail("run: %v", err)
	}

	stateField, ok := cursorFindField(run, cursorFldRunConversationState)
	if !ok {
		return fail("missing conversation_state")
	}
	state, err := cursorDecodeProtobuf(stateField.Bytes)
	if err != nil {
		return fail("state: %v", err)
	}
	if mode, ok := cursorFindField(state, cursorFldStateMode); !ok || mode.Varint != cursorConversationModeAgent {
		return fail("state mode is not agent")
	}
	roots := cursorAllFields(state, cursorFldStateRootPromptBlobs)
	turns := cursorAllFields(state, cursorFldStateTurns)
	if len(roots) < 3 {
		return fail("full root history missing: %d blobs", len(roots))
	}
	if len(turns) != 1 {
		return fail("native turn anchor missing: %d", len(turns))
	}

	actionField, ok := cursorFindField(run, cursorFldRunAction)
	if !ok {
		return fail("missing action")
	}
	action, err := cursorDecodeProtobuf(actionField.Bytes)
	if err != nil {
		return fail("action: %v", err)
	}
	if _, ok := cursorFindField(action, cursorFldActionUserMessage); ok {
		return fail("resume must not carry user_message_action")
	}
	resume, ok := cursorFindField(action, cursorFldActionResumeAction)
	if !ok || len(resume.Bytes) != 0 {
		return fail("resume_action f2 must be an empty message")
	}

	blobs := make(map[string][]byte)
	for _, f := range cursorAllFields(run, cursorFldRunPreFetchedBlobs) {
		fields, err := cursorDecodeProtobuf(f.Bytes)
		if err != nil {
			return fail("blob: %v", err)
		}
		id, ok1 := cursorFindField(fields, cursorFldBlobID)
		value, ok2 := cursorFindField(fields, cursorFldBlobValue)
		if !ok1 || !ok2 {
			return fail("blob missing id/value")
		}
		sum := sha256.Sum256(value.Bytes)
		if !bytes.Equal(sum[:], id.Bytes) {
			return fail("blob id is not sha256(value)")
		}
		blobs[string(id.Bytes)] = value.Bytes
	}
	for _, root := range roots {
		if _, ok := blobs[string(root.Bytes)]; !ok {
			return fail("root blob not prefetched")
		}
	}
	turnBlob, ok := blobs[string(turns[0].Bytes)]
	if !ok {
		return fail("turn blob not prefetched")
	}
	turnFields, err := cursorDecodeProtobuf(turnBlob)
	if err != nil {
		return fail("turn blob: %v", err)
	}
	agentTurn, ok := cursorFindField(turnFields, cursorFldTurnAgentConversationTurn)
	if !ok {
		return fail("turn blob missing ConversationTurnStructure.f1")
	}
	agentFields, err := cursorDecodeProtobuf(agentTurn.Bytes)
	if err != nil {
		return fail("agent turn: %v", err)
	}
	userID, ok := cursorFindField(agentFields, cursorFldAgentTurnUserMessageBlob)
	if !ok {
		return fail("agent turn missing user blob id")
	}
	userBlob, ok := blobs[string(userID.Bytes)]
	if !ok {
		return fail("user blob not prefetched")
	}
	userFields, err := cursorDecodeProtobuf(userBlob)
	if err != nil {
		return fail("user blob: %v", err)
	}
	text, ok := cursorFindField(userFields, cursorFldUserMsgText)
	if !ok || !strings.Contains(text.String(), "weather please") {
		return fail("user anchor is not the real user message")
	}

	// The last root blob must be the final real tool result, not a rewritten user instruction.
	var last cursorHistoryToolBlob
	if err := json.Unmarshal(blobs[string(roots[len(roots)-1].Bytes)], &last); err != nil {
		return fail("last root blob is not a tool result: %v", err)
	}
	if last.Role != "tool" || len(last.Content) == 0 || strings.TrimSpace(last.Content[0].Result) == "" {
		return fail("final real tool result missing from history")
	}
	return last.Content[0].Result, nil
}

// newCursorNativeResumeService 装配指向专用上游的执行部件（与生产同构，仅 transport 为替身）。
func newCursorNativeResumeService(t *testing.T, handler http.Handler) *CursorExecutionService {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ts := httptest.NewUnstartedServer(handler)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)

	nodes := NewCursorUpstreamNodesResolver(WithCursorNodesCacheTTL(time.Hour))
	nodes.cached = CursorUpstreamNodes{HTTP1Base: ts.URL, HTTP2Base: ts.URL}
	nodes.cachedAt = time.Now()
	repo := &identityCursorQuotaKeys{byID: map[int64]*ent.QuotaKey{
		7: {ID: 7, CodeEncrypted: "ACTIVATION-CODE-7"},
	}}
	return newCursorTestExecutionService(t, repo, NewCursorTestEncryptor(), cursorTestDeviceIDs(repo),
		NewCursorUpstreamForwarder(
			WithCursorUpstreamNodes(nodes),
			WithCursorUpstreamHTTPClient(ts.Client()),
		))
}

func TestCursorRebuildOrphanFullHistoryStartsFreshAgentRun(t *testing.T) {
	const resultNonce = "orphan-result-NONCE-5c19"
	calls := []cursorFullChainCall{{
		CallID: "call_1", Name: "get_weather", City: "hangzhou", ExecID: 101, IDField: []byte("exec-101"),
	}}
	upstream := &cursorNativeResumeUpstream{}
	svc := newCursorNativeResumeService(t, upstream.handler())

	// 关键前提：新服务实例的会话表为空 —— 这是"本站没有任何会话登记"的孤儿形状。
	require.Zero(t, svc.sessions.sessionCount(), "用例前提：会话表必须为空")
	require.Zero(t, svc.sessions.indexCount(), "用例前提：统一索引必须为空")

	body := cursorFullChainResumeBody(calls, map[string]string{"call_1": "sunny, 25C " + resultNonce})
	var ccReq apicompat.ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(body), &ccReq))
	plan, planErr := cursorPlanFromChat(&ccReq, "cursor-sonnet")
	require.NoError(t, planErr)
	require.True(t, plan.claimsContinuation(), "正文必须声明续轮（携带本批工具结果）")
	require.True(t, plan.historySupportsRebuild(), "正文必须携带可独立重建的完整历史")

	settlement := &cursorFullChainSettlement{}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ctx = WithCursorSessionHandover(ctx, &cursorTestHandover{settlement: settlement.hook})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	result, execErr := svc.Execute(ctx, c, cursorFullChainAccount(), &CursorExecutionRequest{
		Chat:             &ccReq,
		SemanticMessages: cursorDecodeChatSemantic(&ccReq),
		Model:            "cursor-sonnet",
		Stream:           true,
		StartTime:        time.Now(),
		Protocol:         cursorProtocolChat,
		Identity:         cursorFullChainIdentity,
		Plan:             plan,
	})

	// ① 上游必须先真的解析并验证 native resume / 完整 root / 真实 user 锚点成功。
	// 校验失败时上游返回的是 VALIDATION-FAILED 文本，下面 nonce 断言会立刻变红。
	require.NoError(t, upstream.validationError(), "上游必须先验证 native resume 锚点成功")
	require.Contains(t, upstream.resultText, resultNonce, "上游文本必须来自请求里的真实结果")

	// ② 不得按"未知关联"拒绝；更不得以 400 失败关闭。
	require.NotErrorIs(t, execErr, ErrCursorResumeUnknownAssociation,
		"完整历史的孤儿续轮不得返回 ErrCursorResumeUnknownAssociation")
	if execErr != nil {
		status, _ := CursorResumeHTTPStatus(execErr)
		require.NotEqual(t, http.StatusBadRequest, status, "完整历史的孤儿续轮不得按 400 拒绝")
	}
	require.NoError(t, execErr, "完整历史的孤儿续轮必须真的重建并向原上游发起新 AgentRun")
	require.NotNil(t, result)

	// ③ 真的发起了新 AgentRun（不是复用/空转）。
	require.Equal(t, 1, upstream.runCount(), "孤儿重建必须真的向原上游发起一次新 AgentRun")

	// ④ 客户端拿到的是真实结果 nonce，且已完成工具没有被重复委派。
	out := w.Body.String()
	require.Contains(t, out, "RESUMED-FROM-RESULT:sunny, 25C "+resultNonce,
		"客户端文本必须由上游从真实 tool-result 生成，不能是预设文本")
	require.NotContains(t, out, `"tool_calls"`, "已完成工具不得重复委派")
	require.NotContains(t, out, "call_1", "已完成工具 ID 不得在新 AgentRun 重播")
	require.NotContains(t, out, `"finish_reason":"tool_calls"`, "恢复后不得再吐工具交接")

	// ⑤ 真实 usage 触发唯一结算，且非零。
	callsN, complete := settlement.snapshot()
	require.Equal(t, 1, callsN, "整条链只允许一次结算事件")
	require.Equal(t, 1, complete, "必须带完整真实 usage 结算一次")
	settlement.mu.Lock()
	settled := settlement.events[0]
	settlement.mu.Unlock()
	require.NotZero(t, settled.Result.Usage.InputTokens, "结算必须含真实 input usage")
	require.NotZero(t, settled.Result.Usage.OutputTokens, "结算必须含真实 output usage")

	// ⑥ 恢复后无新工具批：会话走真实终态唯一收口，不留在 waiting_tools 空转。
	require.Eventually(t, func() bool {
		return svc.sessions.indexCount() == 0
	}, 5*time.Second, 5*time.Millisecond, "真实终态后 finalizer 必须清理全部索引关联")
}

// A rebuilt native session can delegate a new tool and consume its result on the
// same connection. The notice after that result belongs to the second HTTP only.
func TestCursorNativeRebuildContinuesNewToolAndNoticeEvidence(t *testing.T) {
	old := []cursorFullChainCall{{CallID: "old_call", Name: "get_weather", City: "hangzhou"}}
	next := []cursorFullChainCall{{CallID: "next_call", Name: "get_weather", City: "shanghai", ExecID: 202, IDField: []byte("exec-next")}}
	up := newCursorFullChainUpstream(cursorFullChainScript{calls: next, afterText: cursorNoticeWithEvent, usage: [4]uint64{901, 27, 11, 3}})
	svc := newCursorNativeResumeService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := cursorNativeResumeReadFirstFrame(r.Body)
		if err != nil {
			http.Error(w, "invalid resume envelope", http.StatusBadRequest)
			return
		}
		result, err := cursorNativeResumeValidate(payload)
		if err != nil || !strings.Contains(result, "OLD-RESULT-NONCE") {
			http.Error(w, "invalid complete history", http.StatusBadRequest)
			return
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(cursorEncodeEnvelope(payload)), r.Body), r.Body}
		up.handler().ServeHTTP(w, r)
	}))
	var req apicompat.ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(cursorFullChainResumeBody(old, map[string]string{"old_call": "OLD-RESULT-NONCE"})), &req))
	plan, err := cursorPlanFromChat(&req, "cursor-sonnet")
	require.NoError(t, err)
	ctx, logs := cursorPhaseObserverCtx(t, "req-rebuilt-initial")
	settlement := &cursorFullChainSettlement{}
	ctx = WithCursorSessionHandover(ctx, &cursorTestHandover{settlement: settlement.hook})
	w1 := httptest.NewRecorder()
	c1, _ := gin.CreateTestContext(w1)
	_, err = svc.Execute(ctx, c1, cursorFullChainAccount(), &CursorExecutionRequest{
		Chat: &req, SemanticMessages: cursorDecodeChatSemantic(&req), Model: "cursor-sonnet", Stream: true,
		StartTime: time.Now(), Protocol: cursorProtocolChat, Identity: cursorFullChainIdentity, Plan: plan,
	})
	require.NoError(t, err)
	require.Contains(t, w1.Body.String(), "next_call")
	require.NotContains(t, w1.Body.String(), "old_call")
	require.Equal(t, "resume", frameEvidencePhaseField(logs, "agent_run_wire_evidence", "action"))
	require.Equal(t, "1", frameEvidencePhaseField(logs, "agent_run_wire_evidence", "state_turns"))
	require.Zero(t, phaseCount(logs, "upstream_parameter_notice"))
	var tail apicompat.ChatCompletionsRequest
	require.NoError(t, json.Unmarshal([]byte(cursorFullChainResumeBody(next, map[string]string{"next_call": "NEW-RESULT-NONCE"})), &tail))
	req.Messages = append(req.Messages, tail.Messages[1:]...)
	body, err := json.Marshal(req)
	require.NoError(t, err)
	probe, err := CursorProbeResumeRequest(CursorResumeProtocolChat, body)
	require.NoError(t, err)
	ticket, err := svc.IdentifyResume(probe)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	current, currentLogs := cursorPhaseObserverCtx(t, "req-rebuilt-tool-result")
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	res, err := svc.ResumeCursorSession(current, c2, ticket, cursorFullChainAccount(), CursorResumeServeInput{Body: body, Stream: true, Identity: cursorFullChainIdentity})
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)
	require.Nil(t, res)
	require.NotContains(t, w2.Body.String(), `"tool_calls"`)
	require.NotContains(t, w2.Body.String(), `"finish_reason":"stop"`)
	require.NotContains(t, w2.Body.String(), `"usage"`)
	require.Equal(t, 1, up.runCount())
	writes := up.writebackPayloads()
	require.Len(t, writes, 1)
	require.Equal(t, []string{"NEW-RESULT-NONCE"}, decodeWritebackExec(t, writes[0]).texts)
	require.Equal(t, 1, phaseCount(currentLogs, "tool_result_wire_evidence"))
	require.Equal(t, "req-rebuilt-tool-result", frameEvidencePhaseField(currentLogs, "upstream_parameter_notice", "request_id"))
	require.Equal(t, 1, phaseCount(currentLogs, "upstream_parameter_notice"))
	require.Equal(t, "parameter_unsupported", frameEvidencePhaseField(currentLogs, "response_parse_done", "outcome"))
	sessionID := frameEvidencePhaseField(logs, "agent_run_wire_evidence", "session_id")
	require.NotEmpty(t, sessionID)
	require.Equal(t, sessionID, frameEvidencePhaseField(currentLogs, "upstream_parameter_notice", "session_id"))
	require.Equal(t, sessionID, frameEvidencePhaseField(currentLogs, "response_parse_done", "session_id"))
	require.Equal(t, "200", frameEvidencePhaseField(currentLogs, "response_parse_done", "agent_run_http_status"))
	require.NotEmpty(t, frameEvidencePhaseField(currentLogs, "response_parse_done", "agent_run_target_host"))
	require.Eventually(t, func() bool { n, complete := settlement.snapshot(); return n == 1 && complete == 0 }, time.Second, time.Millisecond)
}
