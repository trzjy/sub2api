package service

import (
	"context"
	"fmt"
)

// ensureModelProbeAlertFiring 为单个失败模型幂等 fire 一条可定位告警。
//
// 与账号级额度耗尽告警（quotaAlertDims，kind=quota_exhausted）严格隔离：本链
// 使用独立的 kind=model_probe_failed，并按 model 维度区分，不会污染账号级告警。
// 本函数只负责告警落盘，不做自动 resolve、不新增通知接线；任何错误原样返回给
// 调用方，由调用方决定是否保持账号级冻结。不记录 API key、请求体或 URL。
func (s *CNQuotaLifecycleService) ensureModelProbeAlertFiring(ctx context.Context, account *Account, model, class string, status int) error {
	if s == nil || s.alerts == nil || account == nil {
		return fmt.Errorf("model probe alert: service, alert store or account is nil")
	}

	dims := map[string]any{
		freshnessDimKind:      "model_probe_failed",
		freshnessDimAccountID: account.ID,
		"model":               model,
	}

	active, err := s.alerts.GetActiveQuotaAlert(ctx, dims)
	if err != nil {
		return err
	}
	if active != nil {
		return nil
	}

	_, err = s.alerts.CreateAlertEvent(ctx, &OpsAlertEvent{
		Status:      OpsAlertStatusFiring,
		Severity:    quotaAlertSeverity,
		Title:       fmt.Sprintf("账号 %d 模型 %s 探测失败 class=%s status=%d", account.ID, model, class, status),
		Description: fmt.Sprintf("账号 %d 模型 %s 探测失败：class=%s status=%d", account.ID, model, class, status),
		Dimensions:  dims,
		FiredAt:     s.now(),
	})
	if err != nil {
		return err
	}
	return nil
}
