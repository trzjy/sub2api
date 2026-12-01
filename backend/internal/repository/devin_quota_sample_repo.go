package repository

import (
	"context"
	"errors"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Devin 官方额度快照历史：accountRepository 上的原生 SQL 方法。
//
// 表 devin_quota_samples 是每次 GetUserStatus 成功观测的时间序列，
// 与账号 Extra 里的「最新值」互补：Extra 供 UI 即时展示，本表供事后回看曲线。
// 方法挂在 accountRepository 上，供 AccountUsageService 经窄接口类型断言调用；
// 不加入 service.AccountRepository 大接口，避免所有测试桩被迫实现。

// InsertDevinQuotaSample 追加一条 Devin 额度快照。
// 每次 GetUserStatus 成功调用一次；同一窗口多次采样是预期行为，不去重。
// 指针字段为 nil 表示本次官方未回传该值，落库为 NULL（不写 0 冒充观测）。
func (r *accountRepository) InsertDevinQuotaSample(ctx context.Context, rec *service.DevinQuotaSampleRecord) error {
	if r == nil || rec == nil {
		return errors.New("nil devin quota sample record")
	}
	_, err := r.sql.ExecContext(ctx, `
		INSERT INTO devin_quota_samples (
			account_id, sampled_at, plan, balance_usd,
			daily_remaining_percent, weekly_remaining_percent,
			daily_reset_at, weekly_reset_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, rec.AccountID, rec.SampledAt, rec.Plan, rec.BalanceUSD,
		rec.DailyRemainingPercent, rec.WeeklyRemainingPercent,
		rec.DailyResetAt, rec.WeeklyResetAt)
	return err
}

const (
	devinQuotaHistoryDefaultLimit = 200
	devinQuotaHistoryMaxLimit     = 2000
)

// ListDevinQuotaSamples 按采样时间倒序返回某账号的额度快照。
// limit<=0 取默认 200 条，超过上限收敛到 2000 条（防单次读取产生过大结果集）。
func (r *accountRepository) ListDevinQuotaSamples(ctx context.Context, accountID int64, limit int) ([]service.DevinQuotaSample, error) {
	if r == nil {
		return nil, errors.New("nil account repository")
	}
	if limit <= 0 {
		limit = devinQuotaHistoryDefaultLimit
	}
	if limit > devinQuotaHistoryMaxLimit {
		limit = devinQuotaHistoryMaxLimit
	}
	rows, err := r.sql.QueryContext(ctx, `
		SELECT id, account_id, sampled_at, plan, balance_usd,
		       daily_remaining_percent, weekly_remaining_percent,
		       daily_reset_at, weekly_reset_at
		FROM devin_quota_samples
		WHERE account_id = $1
		ORDER BY sampled_at DESC
		LIMIT $2
	`, accountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []service.DevinQuotaSample
	for rows.Next() {
		var s service.DevinQuotaSample
		if err := rows.Scan(
			&s.ID, &s.AccountID, &s.SampledAt, &s.Plan, &s.BalanceUSD,
			&s.DailyRemainingPercent, &s.WeeklyRemainingPercent,
			&s.DailyResetAt, &s.WeeklyResetAt,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
