//go:build unit

package repository

import (
	"context"
	"fmt"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// shareAISiblingQueryMatcher 校验兄弟账号查询携带「反向隔离」过滤条件：
// ShareAI = cursor 平台且非 apikey 型账号，必须从通用整池排除的兄弟候选中剔除。
// sqlmock 不执行 WHERE 子句，因此过滤条件只能针对生成的 SQL 文本断言；
// WillReturnRows 模拟的是「过滤后」真实 DB 会返回的行集合。
func shareAISiblingQueryMatcher() sqlmock.QueryMatcherFunc {
	return func(_, actualSQL string) error {
		normalized := strings.Join(strings.Fields(actualSQL), " ")
		for _, frag := range []string{
			"FROM accounts a",
			"JOIN account_groups",
			"JOIN quota_keys",
			"WHERE a.deleted_at IS NULL",
			"AND NOT (a.platform = 'cursor' AND a.type <> 'apikey')",
			"AND qk.upstream_key = (",
			"ORDER BY a.id",
		} {
			if !strings.Contains(normalized, frag) {
				return fmt.Errorf("兄弟账号查询缺少预期片段 %q；实际 SQL: %s", frag, actualSQL)
			}
		}
		// 负向断言：过滤谓词必须真正生效。仅断言文本存在还不够——攻击者/回归
		// 可以在保留片段的同时追加 OR TRUE / OR 1=1 之类恒真条件把 ShareAI 放回来。
		// sqlmock 不执行 WHERE，所以这类架空只能靠规范化后的 SQL 文本识别。
		upper := strings.ToUpper(normalized)
		for _, tautology := range []string{
			"OR TRUE",
			"OR 1=1",
			"OR 1 = 1",
			"OR '1'='1'",
			"OR '1' = '1'",
			`OR "1"="1"`,
			`OR "1" = "1"`,
		} {
			if strings.Contains(upper, tautology) {
				return fmt.Errorf("兄弟账号查询的 ShareAI 过滤谓词被恒真片段架空（命中 %q）；实际 SQL: %s", tautology, actualSQL)
			}
		}
		return nil
	}
}

func TestShareAISiblingExcludedFromCursorUpstreamKey(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(shareAISiblingQueryMatcher()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const (
		groupID    = int64(100)
		quotaKeyID = int64(7)
	)
	// 同分组、同 upstream_key 下混有：
	//   - ShareAI(cursor oauth) id=10、11  → 被新增的 WHERE 条件过滤
	//   - cursor apikey 反代号 id=1、2      → 保留（既有行为）
	//   - 非 cursor 平台兄弟 id=3          → 保留（通用路径不受影响）
	// 过滤后 DB 只返回 1、2、3，ShareAI 不进入兄弟候选。
	rows := sqlmock.NewRows([]string{"id"}).
		AddRow(int64(1)).AddRow(int64(2)).AddRow(int64(3))
	mock.ExpectQuery(`SELECT a\.id`).
		WithArgs(groupID, quotaKeyID).
		WillReturnRows(rows)

	repo := newAccountRepositoryWithSQL(nil, db, nil)
	got, err := repo.SiblingAccountIDsByCursorUpstreamKey(context.Background(), groupID, quotaKeyID)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3}, got)
	require.NotContains(t, got, int64(10))
	require.NotContains(t, got, int64(11))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestShareAISiblingFilterKeepsNonCursorOAuth(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(shareAISiblingQueryMatcher()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const (
		groupID    = int64(200)
		quotaKeyID = int64(9)
	)
	// 过滤条件只针对 cursor 平台；非 cursor 平台即使 type=oauth 也应照常返回。
	// 若误写成 blanket 的 type='apikey'，matcher 会因缺少 compound 条件而失败。
	rows := sqlmock.NewRows([]string{"id"}).AddRow(int64(42))
	mock.ExpectQuery(`SELECT a\.id`).
		WithArgs(groupID, quotaKeyID).
		WillReturnRows(rows)

	repo := newAccountRepositoryWithSQL(nil, db, nil)
	got, err := repo.SiblingAccountIDsByCursorUpstreamKey(context.Background(), groupID, quotaKeyID)
	require.NoError(t, err)
	require.Equal(t, []int64{42}, got)
	require.NoError(t, mock.ExpectationsWereMet())
}
