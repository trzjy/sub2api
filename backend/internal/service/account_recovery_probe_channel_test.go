//go:build unit

// PROBE-C：通用恢复通道失败诊断 warn 日志的定向回归。
// 只断言本卡新增的脱敏 warn（级别/message 枚举/结构化字段）、分支行为不变与归一化，
// 不重复 PROBE-B 已覆盖的 gemini/anthropic/cursor-apikey 协议族分类。
package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/stretchr/testify/require"
)

type probeChannelLogSink struct {
	mu     sync.Mutex
	events []*logger.LogEvent
}

func (s *probeChannelLogSink) WriteLogEvent(event *logger.LogEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

// find 按 account_id + message 子串定位本卡新增的那条 warn。
func (s *probeChannelLogSink) find(accountID int64, messageContains string) *logger.LogEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if !strings.Contains(e.Message, messageContains) {
			continue
		}
		if id, ok := e.Fields["account_id"].(int64); ok && id == accountID {
			return e
		}
	}
	return nil
}

func (s *probeChannelLogSink) countMessage(messageContains string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.events {
		if strings.Contains(e.Message, messageContains) {
			n++
		}
	}
	return n
}

func captureProbeChannelLogs(t *testing.T) *probeChannelLogSink {
	t.Helper()
	require.NoError(t, logger.Init(logger.InitOptions{
		Level:       "debug",
		Format:      "json",
		ServiceName: "sub2api",
		Environment: "test",
		Output:      logger.OutputOptions{ToStdout: false, ToFile: false},
		Sampling:    logger.SamplingOptions{Enabled: false},
	}))
	sink := &probeChannelLogSink{}
	logger.SetSink(sink)
	t.Cleanup(func() { logger.SetSink(nil) })
	return sink
}

// probeChannelRepo 是分量仓储的窄面 recorder。clearResult 可注入，用来断言成功清除分支；
// 既有 anthropicProtoRecorderRepo 固定 cleared=false，不能复用。
type probeChannelRepo struct {
	AccountRepository
	acc         *Account
	clearResult bool
	clearCalls  int
	reschedules int
	lastComp    string
}

func (r *probeChannelRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	if r.acc != nil && r.acc.ID == id {
		return r.acc, nil
	}
	return nil, errors.New("account not found")
}

func (r *probeChannelRepo) ListProbeDueAccounts(context.Context, time.Time, int) ([]*Account, error) {
	return nil, nil
}

func (r *probeChannelRepo) ListTempUnschedulableAccounts(context.Context, time.Time, int) ([]*Account, error) {
	return nil, nil
}

func (r *probeChannelRepo) ClearTempUnschedulableIfGeneration(context.Context, int64, time.Time) (bool, error) {
	return false, nil
}

func (r *probeChannelRepo) BumpTempUnschedulableReasonIfGeneration(context.Context, int64, time.Time, string) (bool, error) {
	return false, nil
}

func (r *probeChannelRepo) ClearRecoveryProbeComponent(_ context.Context, _ int64, component string, _ int64) (bool, error) {
	r.clearCalls++
	r.lastComp = component
	return r.clearResult, nil
}

func (r *probeChannelRepo) RescheduleRecoveryProbeComponent(_ context.Context, _ int64, component string, _ int64, _ time.Time) (bool, error) {
	r.reschedules++
	r.lastComp = component
	return true, nil
}

// TestProbeChannelTransportFailureWarnHasEnumAndNoSecrets：transport (false,nil) 必须记
// warn 级、message 自带分类枚举，结构化字段含白名单 mode/分类/result，且全程脱敏。
func TestProbeChannelTransportFailureWarnHasEnumAndNoSecrets(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	const secret = "sk-channel-secret-should-never-leak-12345"
	acc := diagProbeOpenAIAccount(2401)
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway,
		`{"error":{"message":"`+secret+`"}}`)
	repo := &probeChannelRepo{}
	p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: upstream, accountRepo: repo}

	p.runTransportComponent(context.Background(), acc, 77, recoveryModeTransient)

	evt := sink.find(2401, "recovery probe failed: http_5xx")
	require.NotNil(t, evt, "transport 失败必须记一条带 http_5xx 的 warn")
	require.Equal(t, "warn", evt.Level, "必须 warn 级才会被运维面板索引")
	require.Equal(t, "recovery probe failed: http_5xx", evt.Message)
	require.Equal(t, "http_5xx", evt.Fields["diagnostic_class"])
	require.Equal(t, "transient", evt.Fields["mode"])
	require.Equal(t, recoveryProbeComponentTransport, evt.Fields["component"])
	require.Equal(t, int64(2401), evt.Fields["account_id"])
	require.Equal(t, "probe_not_ok", evt.Fields["result"])

	// 脱敏：message 与所有结构化字段都不得带响应体文案、key、带 key 的 URL、attempt/代际号。
	require.NotContains(t, evt.Message, secret)
	for k, v := range evt.Fields {
		require.NotContains(t, strings.ToLower(k), "attempt", "字段 %s 不得含 attempt", k)
		require.NotContains(t, strings.ToLower(k), "generation", "字段 %s 不得含代际号", k)
		require.NotContains(t, fmt.Sprint(v), secret, "字段 %s 泄露了响应文案/key", k)
	}
	require.Zero(t, repo.clearCalls, "失败不得清分量")
	require.Equal(t, 1, repo.reschedules, "续期次数逐字不变")
	require.Equal(t, recoveryProbeComponentTransport, repo.lastComp)
}

// TestProbeChannelNormalizesAbnormalModeAndKind：mode/kind 异常字符串必须归一化成 unknown，
// 绝不原样透传（防止 extra 被误填凭据后写回诊断字段）。
func TestProbeChannelNormalizesAbnormalModeAndKind(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	const badMode = "sk-mode-leak-not-in-whitelist"
	const badKind = "sk-kind-leak-not-in-whitelist"

	accTransport := diagProbeOpenAIAccount(2402)
	repoTransport := &probeChannelRepo{}
	pTransport := &AccountHealthRecoveryProbeService{
		cfg: &config.Config{},
		httpUpstream: newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway,
			`{"error":{"message":"down"}}`),
		accountRepo: repoTransport,
	}
	pTransport.runTransportComponent(context.Background(), accTransport, 78, badMode)
	evtTransport := sink.find(2402, "recovery probe failed: http_5xx")
	require.NotNil(t, evtTransport)
	require.Equal(t, probeDiagnosticUnknown, evtTransport.Fields["mode"])
	require.NotContains(t, fmt.Sprint(evtTransport.Fields["mode"]), "sk-mode-leak")
	require.Equal(t, 1, repoTransport.reschedules)

	accQuota := diagProbeOpenAIAccount(2403)
	repoQuota := &probeChannelRepo{}
	pQuota := &AccountHealthRecoveryProbeService{
		cfg: &config.Config{},
		httpUpstream: newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway,
			`{"error":{"message":"down"}}`),
		accountRepo: repoQuota,
	}
	pQuota.runQuotaComponent(context.Background(), accQuota, 79, badKind)
	evtQuota := sink.find(2403, "recovery probe failed: http_5xx")
	require.NotNil(t, evtQuota)
	require.Equal(t, probeDiagnosticUnknown, evtQuota.Fields["kind"])
	require.NotContains(t, fmt.Sprint(evtQuota.Fields["kind"]), "sk-kind-leak")
	require.Equal(t, 1, repoQuota.reschedules)
}

// TestProbeChannelUncertainBranchUnchanged：构造阶段失败（no_model）走既有 uncertain 分支，
// 原 Info(zap.Error) 保留、clear/reschedule 不变，只额外补一条仅枚举脱敏 warn。
func TestProbeChannelUncertainBranchUnchanged(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	// 无 model_mapping ⇒ probeModelForAccount 空 ⇒ no_model 构造失败（不发出请求）。
	acc := &Account{ID: 2404, Credentials: map[string]any{"api_key": "sk-no-model-test"}}
	repo := &probeChannelRepo{}
	p := &AccountHealthRecoveryProbeService{
		cfg:          &config.Config{},
		httpUpstream: newCodeBuddyProbeUpstreamStub(t, http.StatusOK, ""),
		accountRepo:  repo,
	}

	p.runTransportComponent(context.Background(), acc, 80, recoveryModeTransient)

	require.Zero(t, repo.clearCalls)
	require.Equal(t, 1, repo.reschedules, "uncertain 续期逐字不变")
	require.Equal(t, recoveryProbeComponentTransport, repo.lastComp)
	require.NotNil(t, sink.find(2404, "account_recovery_transport_probe_uncertain"),
		"原 uncertain Info 日志保留（已知遗留泄漏口本轮不改）")

	warn := sink.find(2404, "recovery probe failed: no_model")
	require.NotNil(t, warn, "构造失败补一条仅枚举脱敏 warn")
	require.Equal(t, "warn", warn.Level)
	require.Equal(t, "no_model", warn.Fields["diagnostic_class"])
	require.Equal(t, "probe_not_ok", warn.Fields["result"])
	require.NotContains(t, fmt.Sprint(warn.Fields["diagnostic_class"]), "sk-no-model-test")
}

// TestProbeChannelSuccessClearsOnFirstOK：成功路径首次 ok=true 即 CAS 清分量回池，
// 不得套用另一条链的"连续 2 次成功"阈值；成功路径不记失败 warn。
func TestProbeChannelSuccessClearsOnFirstOK(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	acc := diagProbeOpenAIAccount(2405)
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusOK,
		`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"content":"hi"}}]}`)
	repo := &probeChannelRepo{clearResult: true}
	p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: upstream, accountRepo: repo}

	p.runTransportComponent(context.Background(), acc, 81, recoveryModeTransient)

	require.Equal(t, 1, repo.clearCalls, "首次 ok=true 即清分量，不得套用连续 2 次阈值")
	require.Zero(t, repo.reschedules)
	require.Equal(t, 0, sink.countMessage("recovery probe failed:"), "成功路径不记失败 warn")
}

// TestProbeChannelQuotaBothShortCircuitKeepsDiag：both 的 !quotaOK 短路保留数据面 diag，
// 记 warn；返回与请求次数不变（数据面失败后不再二次调用）。
func TestProbeChannelQuotaBothShortCircuitKeepsDiag(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	acc := diagProbeOpenAIAccount(2406)
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway, `{"error":{"message":"upstream down"}}`)
	repo := &probeChannelRepo{}
	p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: upstream, accountRepo: repo}

	p.runQuotaComponent(context.Background(), acc, 82, recoveryKindBoth)

	evt := sink.find(2406, "recovery probe failed: http_5xx")
	require.NotNil(t, evt, "both 短路必须保留数据面 diag 并记 warn")
	require.Equal(t, "warn", evt.Level)
	require.Equal(t, "both", evt.Fields["kind"])
	require.Equal(t, "http_5xx", evt.Fields["diagnostic_class"])
	require.Equal(t, 1, repo.reschedules)
	require.Zero(t, repo.clearCalls)
	require.Len(t, upstream.records, 1, "短路后不再打数据面第二次，请求次数不变")
}

// TestProbeChannelQuotaBalanceShortCircuitStaysSilent：专用额度观测（balance 502 返回
// Valid:true + Error ⇒ quotaOK=false 但无数据面 diag）保持空分类、不新造分类、不记新日志。
func TestProbeChannelQuotaBalanceShortCircuitStaysSilent(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	acc := diagProbeOpenAIAccount(2407)
	acc.Credentials[BalanceProbeConfigCredentialKey] = map[string]any{
		"enabled": true,
		"url":     "https://probe-balance.example.com/usage",
	}
	repo := &probeChannelRepo{acc: acc}
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway, `{"error":{"message":"balance down"}}`)
	balanceProbe := NewAccountBalanceProbeService(repo, upstream)
	p := &AccountHealthRecoveryProbeService{
		cfg: &config.Config{}, httpUpstream: upstream, accountRepo: repo, balanceProbe: balanceProbe,
	}

	p.runQuotaComponent(context.Background(), acc, 83, recoveryKindBoth)

	require.Zero(t, sink.countMessage("recovery probe failed:"),
		"专用额度观测失败无数据面 diag，不记新日志")
	require.Equal(t, 1, repo.reschedules, "该短路的续期不变")
	require.Zero(t, repo.clearCalls)
	require.Len(t, upstream.records, 1, "只发 balance 请求，不打数据面第二次")
}

// TestProbeChannelCursorAPIKeyCarriesDiag 钉住终审 blocker：Cursor 必须按形态二分。
// Cursor APIKey 反代型走共享数据面（forced Chat Completions），必须拿到 http_5xx 诊断；
// 只有 Cursor Connect 会话型才排除诊断（走原生 AgentRun）。
func TestProbeChannelCursorAPIKeyCarriesDiag(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	acc := &Account{ID: 2410, Platform: PlatformCursor, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":       "sk-cursor-apikey",
			"base_url":      "https://cursor-relay.example",
			"model_mapping": map[string]any{"probe-model": "probe-upstream-model"},
		}}
	// 不设 Responses 能力标记：forced-CC 必须由 shouldForwardOpenAIResponsesViaRawChatCompletions
	// 真正推导出来。若移除 forced-CC 参数，会打向 /v1/responses，下面的路径断言会失败。
	require.False(t, acc.IsCursorConnectSessionAccount(), "测试前提是 Cursor APIKey 反代型")
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusBadGateway, `{"error":{"message":"upstream forbidden"}}`)
	repo := &probeChannelRepo{}
	p := &AccountHealthRecoveryProbeService{cfg: &config.Config{}, httpUpstream: upstream, accountRepo: repo}

	p.runTransportComponent(context.Background(), acc, 78, recoveryModeTransient)

	// forced-CC 回归：必须发出 1 次 /v1/chat/completions，body 带 messages。
	rec := upstream.lastRecord(t)
	require.Contains(t, rec.Path, "/chat/completions", "Cursor APIKey 必须走 forced Chat Completions")
	require.Contains(t, string(rec.Body), "messages", "探针请求体必须带 messages")

	evt := sink.find(2410, "recovery probe failed: http_5xx")
	require.NotNil(t, evt, "Cursor APIKey 的 502 必须带 http_5xx 诊断，不得变成 unknown")
	require.Equal(t, "warn", evt.Level)
	require.Equal(t, "http_5xx", evt.Fields["diagnostic_class"])
	require.Zero(t, repo.clearCalls)
	require.Equal(t, 1, repo.reschedules)
}

// TestProbeChannelExcludedPathsStaySilent：显式排除路径（Cursor Connect AgentRun）不产出诊断，
// diag 为空时必须静默——不得把空值转成 unknown warn。既有 uncertain 与续期行为保留。
func TestProbeChannelExcludedPathsStaySilent(t *testing.T) {
	sink := captureProbeChannelLogs(t)
	acc := &Account{ID: 2411, Platform: PlatformCursor, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "connect-token"}}
	require.True(t, acc.IsCursorConnectSessionAccount(), "测试前提是 Cursor Connect 会话型")
	repo := &probeChannelRepo{}
	p := &AccountHealthRecoveryProbeService{
		cfg:          &config.Config{},
		httpUpstream: newCodeBuddyProbeUpstreamStub(t, http.StatusOK, ""),
		accountRepo:  repo,
	}

	p.runTransportComponent(context.Background(), acc, 79, recoveryModeTransient)

	require.Zero(t, repo.clearCalls)
	require.Equal(t, 1, repo.reschedules, "续期逐字不变")
	require.Zero(t, sink.countMessage("recovery probe failed:"),
		"排除路径 diag 为空，不得产生新 warn（含 unknown）")
}
