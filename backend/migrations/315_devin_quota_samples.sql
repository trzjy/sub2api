-- Devin 官方额度快照历史：每次 GetUserStatus 成功都记一条，供按时间查曲线/回看。
--
-- 背景：此前 Devin 额度只在 getUsageForAccount 现查现用、不落库；查完即弃，
-- 平台侧没有任何历史，事后无法回看「哪天用了多少、哪天撞到上限」。
-- Anthropic 的 passive_usage_* 走 Extra 回写，但那是「覆盖式最新值」，不是时间序列；
-- 本表补的是历史维度，与 Extra 最新值互补，互不覆盖。
--
-- 口径：
--   · 只在 GetUserStatus 成功时插入；失败不写 0、不写 sentinel（无观测就是没记录）。
--   · daily/weekly_remaining_percent：0..100 剩余百分比；balance_usd：账户余额。
--   · daily/weekly_reset_at：官方给的窗口重置时间；sampled_at：本网关采样时刻。
--   · 一条记录 = 一次成功观测；同一窗口多次采样是预期行为（曲线更密）。
--   · account_id 外键 ON DELETE CASCADE：历史是账号的附属数据，删账号即删其历史，
--     与 usage_logs 等既有表的生命周期一致，不留无主记录。
--
-- 可重入：CREATE TABLE IF NOT EXISTS + IF NOT EXISTS 索引，重复执行零副作用。
-- 可逆：DROP TABLE devin_quota_samples 即完全还原，不触 accounts 任何数据。
--
-- 还原 SQL：
--   DROP TABLE IF EXISTS devin_quota_samples;

CREATE TABLE IF NOT EXISTS devin_quota_samples (
    id                       BIGSERIAL PRIMARY KEY,
    account_id               BIGINT      NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    sampled_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    plan                     TEXT,
    balance_usd              NUMERIC(18, 6),
    daily_remaining_percent  INTEGER,
    weekly_remaining_percent INTEGER,
    daily_reset_at           TIMESTAMPTZ,
    weekly_reset_at          TIMESTAMPTZ,

    CONSTRAINT devin_quota_samples_pct_daily_chk
        CHECK (daily_remaining_percent IS NULL OR (daily_remaining_percent >= 0 AND daily_remaining_percent <= 100)),
    CONSTRAINT devin_quota_samples_pct_weekly_chk
        CHECK (weekly_remaining_percent IS NULL OR (weekly_remaining_percent >= 0 AND weekly_remaining_percent <= 100))
);

CREATE INDEX IF NOT EXISTS idx_devin_quota_samples_account_sampled
    ON devin_quota_samples (account_id, sampled_at DESC);
