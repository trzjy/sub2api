package migrations

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMigration315_DevinQuotaSamples 锚定 Devin 额度历史表的迁移可被 embed.FS 读到，
// 且关键结构（表、百分比约束、账号+时间索引）都在。
func TestMigration315_DevinQuotaSamples(t *testing.T) {
	const name = "315_devin_quota_samples.sql"

	content, err := FS.ReadFile(name)
	require.NoError(t, err, "315 迁移必须存在且被嵌入（embed.FS 覆盖 *.sql）")

	sql := string(content)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS devin_quota_samples",
		"daily_remaining_percent",
		"weekly_remaining_percent",
		"idx_devin_quota_samples_account_sampled",
		"DROP TABLE IF EXISTS devin_quota_samples",
	} {
		require.True(t, strings.Contains(sql, want), "315 迁移缺少关键片段: %s", want)
	}

	num, ok := migrationNumber(name)
	require.True(t, ok)
	require.Equal(t, 315, num)
}
