package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/stretchr/testify/require"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
)

// cursorQuotaAccountRow 构造一行账号记录，until / reason 由调用方指定，值序必须与
// dbaccount.Columns 一致（与 probeCandidateAccountRow 同款，仅放开 reason）。
func cursorQuotaAccountRow(id int64, until time.Time, reason string) *sqlmock.Rows {
	now := time.Now()
	return sqlmock.NewRows(dbaccount.Columns).AddRow(
		id, now, now, nil, "test", nil, "openai", "", "api-key",
		[]byte(`{"api_key":"sk-test"}`), nil, nil, []byte(`{}`), nil, nil, nil, 1, nil, 1, 1.0,
		"active", nil, nil, nil, false, true, nil, nil, nil, &until, reason,
		nil, /* probe_due_at */
		nil, nil, nil, nil, "global",
	)
}

// TestCursorQuotaMarker_PredicateMatchesBothMarkers 直接验证 devinQuotaMarkerReasonPredicate
// 的语义：生成的 SQL 必须有两个 LIKE 分支，参数必须同时包含 devin 与 cursor marker 的
// 子串模式。这是「两个 marker 都认」的核心断言，不依赖 sqlmock 是否真实过滤。
func TestCursorQuotaMarker_PredicateMatchesBothMarkers(t *testing.T) {
	sel := entsql.Select(dbaccount.FieldTempUnschedulableReason).From(entsql.Table(dbaccount.Table))
	devinQuotaMarkerReasonPredicate()(sel)
	query, args := sel.Query()

	require.Equal(t, 2, strings.Count(strings.ToUpper(query), "LIKE"),
		"谓词必须同时匹配 devin 与 cursor 两个 marker: %s", query)
	// ent 的 escapedLike 会把 LIKE 模式中的下划线转义为 `\_`。
	escapedCursor := strings.ReplaceAll(cursorQuotaMarkerLiteral, "_", `\_`)
	require.Contains(t, args, `%devin\_upstream\_quota\_exhausted%`,
		"必须保留原有 devin marker 语义")
	require.Contains(t, args, "%"+escapedCursor+"%",
		"必须新增 cursor marker 语义（单一常量定义）")
}

// TestCursorQuotaMarker_ListTempUnschedulable_ExpiredWithCursorMarker 锁定正向场景：
// until 已过期但 reason 带 cursor marker 的账号必须进入探针候选结果集。
func TestCursorQuotaMarker_ListTempUnschedulable_ExpiredWithCursorMarker(t *testing.T) {
	var queries []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(captureAllQueries{queries: &queries}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	repo := newAccountRepositoryWithSQL(client, db, nil)

	expiredUntil := time.Now().Add(-5 * time.Minute)
	reason := `{"kind":"` + cursorQuotaMarkerLiteral + `","probe_attempts":1}`

	// 主查询返回一行 until 已过期、但 reason 带 cursor marker 的账号。
	mock.ExpectQuery("probe candidates main query").
		WillReturnRows(cursorQuotaAccountRow(int64(4101), expiredUntil, reason))
	// accountsToService 加载 account_groups（返回空）。
	mock.ExpectQuery("account groups load").
		WillReturnRows(sqlmock.NewRows(nil))

	got, err := repo.ListTempUnschedulableAccounts(context.Background(), time.Now(), 10)
	require.NoError(t, err)
	require.Len(t, got, 1, "until 过期但带 cursor marker 的账号必须仍能被列出")
	require.Equal(t, int64(4101), got[0].ID)
	require.NoError(t, mock.ExpectationsWereMet())

	// 主查询 WHERE 必须带两个 marker 的 LIKE 分支，且其它过滤条件保持不变。
	require.NotEmpty(t, queries)
	mainSQL := normalizeSQLWhitespace(queries[0])
	_, whereClause, found := strings.Cut(mainSQL, " WHERE ")
	require.True(t, found, "expected WHERE clause in main query: %s", mainSQL)
	whereClause, _, _ = strings.Cut(whereClause, " ORDER BY ")
	require.GreaterOrEqual(t, strings.Count(strings.ToUpper(whereClause), "LIKE"), 2,
		"WHERE 必须同时 OR 上 devin 与 cursor marker 谓词: %s", whereClause)
	require.Contains(t, whereClause, `"accounts"."temp_unschedulable_until" IS NOT NULL`)
	require.Contains(t, whereClause, `"accounts"."temp_unschedulable_until" > $`)
	require.Contains(t, whereClause, `"accounts"."schedulable"`)
	require.Contains(t, whereClause, `"accounts"."deleted_at" IS NULL`)
}

// TestCursorQuotaMarker_ListTempUnschedulable_ExpiredWithoutMarkerExcluded 回归保护：
// until 已过期且 reason 不带任何 marker 的账号仍不得进入候选（不得无条件放宽到所有过期账号）。
func TestCursorQuotaMarker_ListTempUnschedulable_ExpiredWithoutMarkerExcluded(t *testing.T) {
	var queries []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(captureAllQueries{queries: &queries}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	repo := newAccountRepositoryWithSQL(client, db, nil)

	// 模拟真实 DB 执行过滤后的空结果集：过期且无 marker 的账号被 WHERE 排除。
	mock.ExpectQuery("probe candidates main query").
		WillReturnRows(sqlmock.NewRows(dbaccount.Columns))

	got, err := repo.ListTempUnschedulableAccounts(context.Background(), time.Now(), 10)
	require.NoError(t, err)
	require.Empty(t, got, "不带 marker 的过期账号仍不得被列出")
	require.NoError(t, mock.ExpectationsWereMet())

	require.Len(t, queries, 1)
	mainSQL := normalizeSQLWhitespace(queries[0])
	_, whereClause, found := strings.Cut(mainSQL, " WHERE ")
	require.True(t, found, "expected WHERE clause in main query: %s", mainSQL)
	whereClause, _, _ = strings.Cut(whereClause, " ORDER BY ")
	// 未过期账号仍走 until > now 分支；过期账号仅在带 marker 时经 LIKE 分支入选。
	require.Contains(t, whereClause, `"accounts"."temp_unschedulable_until" > $`,
		"不得移除 until > now 守卫，否则所有过期账号都会被无谓探测")
	require.GreaterOrEqual(t, strings.Count(strings.ToUpper(whereClause), "LIKE"), 2,
		"marker 分支必须仍在 WHERE 中")
	require.Contains(t, whereClause, `"accounts"."deleted_at" IS NULL`)
}

// TestCursorQuotaMarker_BumpTempUnsched_ExpiredWithCursorMarker 锁定回写原语：
// until 已过期但 reason 带 cursor marker 时，首探成功计数仍可回写（返回 true），
// 且 SQL WHERE 同时保留 devin 与 cursor 两个 marker 分支。
func TestCursorQuotaMarker_BumpTempUnsched_ExpiredWithCursorMarker(t *testing.T) {
	exec := &recordingSQLExecutor{result: rowsAffectedResult(1)}
	repo := newAccountRepositoryWithSQL(nil, exec, nil)

	expiredUntil := time.Date(2024, 5, 29, 12, 0, 0, 0, time.UTC)
	const newReason = `{"probe_attempts":1,"kind":"cursor_upstream_quota_exhausted"}`
	bumped, err := repo.BumpTempUnschedulableReasonIfGeneration(
		context.Background(), 4101, expiredUntil, newReason)
	require.NoError(t, err)
	require.True(t, bumped, "until 已过期但带 cursor marker 的账号，Bump 必须返回 true")

	require.Len(t, exec.execQueries, 1)
	normalized := normalizeSQLWhitespace(exec.execQueries[0])
	require.Contains(t, normalized, "UPDATE accounts")
	require.Contains(t, normalized, "temp_unschedulable_reason = $3")
	require.Contains(t, normalized, "temp_unschedulable_until = $2")
	require.Contains(t, normalized, "temp_unschedulable_until > NOW()")
	require.Contains(t, normalized, "deleted_at IS NULL")
	require.Contains(t, normalized, "LIKE '%devin_upstream_quota_exhausted%'",
		"原有 devin marker 回写语义必须保留")
	require.Contains(t, normalized, "LIKE '%"+cursorQuotaMarkerLiteral+"%'",
		"必须 OR 上 cursor marker 回写分支（单一常量定义）")
	require.NotContains(t, normalized, "EXTRACT(EPOCH", "AC-G2R6：全精度等值，禁止截断")
	require.Equal(t, expiredUntil, exec.execArgs[0][1])
	require.Equal(t, newReason, exec.execArgs[0][2])
}

// TestCursorQuotaMarker_BumpTempUnsched_ExpiredWithoutMarkerExcluded 回归保护：
// 不带 marker 的过期账号不得被回写（模拟 WHERE 失配 rows==0 → 返回 false），
// 且 SQL 不得放宽 until > NOW() 守卫。
func TestCursorQuotaMarker_BumpTempUnsched_ExpiredWithoutMarkerExcluded(t *testing.T) {
	exec := &recordingSQLExecutor{result: rowsAffectedResult(0)}
	repo := newAccountRepositoryWithSQL(nil, exec, nil)

	expiredUntil := time.Date(2024, 5, 29, 12, 0, 0, 0, time.UTC)
	bumped, err := repo.BumpTempUnschedulableReasonIfGeneration(
		context.Background(), 4102, expiredUntil, `{"probe_attempts":1}`)
	require.NoError(t, err)
	require.False(t, bumped, "不带 marker 的过期账号不得被回写")

	require.Len(t, exec.execQueries, 1)
	normalized := normalizeSQLWhitespace(exec.execQueries[0])
	require.Contains(t, normalized, "temp_unschedulable_until > NOW()",
		"不得移除 until > NOW() 守卫，否则所有停调账号都会被回写")
	require.Contains(t, normalized, "temp_unschedulable_until = $2")
	require.Contains(t, normalized, "LIKE '%devin_upstream_quota_exhausted%'")
	require.Contains(t, normalized, "LIKE '%"+cursorQuotaMarkerLiteral+"%'")
}
