package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/redis"
	"github.com/LowBloat/LowQuery/internal/engines"
	"github.com/LowBloat/LowQuery/internal/model"
)

func ptr(s string) *string { return &s }

func TestCassandraSearchFiltersAndRanks(t *testing.T) {
	k := &cassandraKeyspace{
		tables: []string{"users", "events", "UserLog"},
		views:  []string{"users_by_email"},
		types:  []string{"user_address", "money"},
		columns: [][3]string{
			{"users", "id", "uuid"},
			{"users", "email", "text"},
			{"users_by_email", "email", "text"},
			{"events", "user_id", "uuid"},
		},
	}
	found := cassandraMatches("shop", k, "USER")
	rankMatches(found, "user", ptr("other"))
	got := []string{}
	for _, m := range found {
		c := ""
		if m.Column != nil {
			c = *m.Column
		}
		got = append(got, m.Table+"/"+m.Kind+"/"+c)
	}
	want := []string{
		"users/table/",
		"UserLog/table/",
		"users_by_email/materialized view/",
		"user_address/type/",
		"events/table/user_id",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}
	if *found[4].ColumnType != "uuid" {
		t.Fatal(found[4])
	}
	found = cassandraMatches("shop", k, "email")
	if len(found) != 3 {
		t.Fatalf("%+v", found)
	}
	if !slices.ContainsFunc(found, func(m objectMatch) bool {
		return m.Table == "users_by_email" && m.Kind == "materialized view"
	}) {
		t.Fatalf("%+v", found)
	}
	if len(cassandraMatches("shop", k, "zzz")) != 0 {
		t.Fatal("zzz")
	}
}

func TestLiteralsPerDialect(t *testing.T) {
	cases := []struct {
		d    litDialect
		in   string
		want string
	}{
		{lPostgres, "o'k", "'o''k'"},
		{lPostgres, `a\'b`, `E'a\\''b'`},
		{lOracle, "it's", "'it''s'"},
		{lSqlite, `a\b`, `'a\b'`},
		{lSQLServer, "o'k", "N'o''k'"},
		{lMysql, `a'\é`, "_utf8mb4 X'61275CC3A9'"},
		{lMysql, "", "_utf8mb4 X''"},
	}
	for _, c := range cases {
		if got, err := literal(c.d, c.in); err != nil || got != c.want {
			t.Errorf("%q: %q %v", c.in, got, err)
		}
	}
	for _, d := range []litDialect{lPostgres, lOracle, lMysql, lSQLServer, lSqlite} {
		if _, err := literal(d, "a\x00b"); err == nil {
			t.Errorf("%d: NUL accepted", d)
		}
	}
}

func TestLikeEscaping(t *testing.T) {
	if got := likeEscape(lPostgres, "a_b%c!d[e"); got != "a!_b!%c!!d[e" {
		t.Error(got)
	}
	if got := likeEscape(lSQLServer, "a[b]_"); got != "a![b]!_" {
		t.Error(got)
	}
	n, err := newNameTest(lOracle, "x_y")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.filter("n"); got != "LOWER(n) LIKE LOWER('%x!_y%') ESCAPE '!'" {
		t.Error(got)
	}
	if !strings.Contains(n.rank("n"), "LOWER(n) = LOWER('x_y')") || !strings.Contains(n.rank("n"), "LIKE LOWER('x!_y%') ESCAPE '!'") {
		t.Error(n.rank("n"))
	}
}

func TestPatternsAreNormalized(t *testing.T) {
	if got, err := normalizePattern("  %cust*  "); err != nil || got != "cust" {
		t.Error(got, err)
	}
	if got, err := normalizePattern("a%b"); err != nil || got != "a%b" {
		t.Error(got, err)
	}
	for _, p := range []string{" %% ", strings.Repeat("x", maxPattern+1), "a\x00"} {
		if _, err := normalizePattern(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestSearchSQLEmbedsOnlyLiterals(t *testing.T) {
	evil := "x'; drop table t; --"
	for _, d := range []litDialect{lPostgres, lMysql, lSQLServer} {
		tables, columns, err := searchSQL(d, evil, ptr("pub'lic"))
		if err != nil {
			t.Fatal(err)
		}
		for _, sql := range []string{tables, columns} {
			if strings.Contains(sql, "x'; drop") {
				t.Errorf("%d: %s", d, sql)
			}
		}
	}
	tables, _, _ := searchSQL(lPostgres, "cust", ptr("public"))
	if !strings.Contains(tables, "LIKE LOWER('%cust%') ESCAPE '!'") || !strings.Contains(tables, "CASE WHEN n.nspname::text = 'public' THEN 0") {
		t.Error(tables)
	}
	_, columns, _ := searchSQL(lMysql, "id", nil)
	if !strings.Contains(columns, "LOWER(_utf8mb4 X'25696425')") {
		t.Error(columns)
	}
	tables, _, _ = searchSQL(lSQLServer, "a[1]", nil)
	if !strings.Contains(tables, "N'%a![1]%'") {
		t.Error(tables)
	}

	modern, _, _ := oracleSearchSQL("emp", ptr("HR"), true)
	if !strings.Contains(modern, "oracle_maintained = 'Y'") || !strings.Contains(modern, "o.owner = 'HR' or") {
		t.Error(modern)
	}
	if !strings.Contains(modern, "o.name not like 'BIN$%'") {
		t.Error(modern)
	}
	_, legacy, _ := oracleSearchSQL("emp", nil, false)
	if !strings.Contains(legacy, "'SYSTEM'") || strings.Contains(legacy, "oracle_maintained") || !strings.Contains(legacy, "'APEX!_%' escape '!'") {
		t.Error(legacy)
	}

	tables, columns, _ = sqliteSearchSQL(`we"ird`, "a'b")
	if !strings.Contains(tables, `FROM "we""ird".sqlite_schema m`) {
		t.Error(tables)
	}
	if !strings.Contains(columns, `pragma_table_info(m.name, 'we"ird')`) || !strings.Contains(columns, "'%a''b%'") {
		t.Error(columns)
	}
}

func TestFKSQLQuotesNames(t *testing.T) {
	sql, _ := fkSQL(lSQLServer, "dbo", "o'rders")
	if !strings.Contains(sql, "QUOTENAME(N'dbo') + N'.' + QUOTENAME(N'o''rders')") {
		t.Error(sql)
	}
	sql, _ = fkSQL(lMysql, "db", "t")
	if !strings.Contains(sql, "TABLE_SCHEMA = _utf8mb4 X'6462' AND TABLE_NAME = _utf8mb4 X'74'") {
		t.Error(sql)
	}
	sql, _ = fkSQL(lOracle, "HR", "EMP")
	if !strings.Contains(sql, "c.owner = 'HR' and c.table_name = 'EMP'") || !strings.Contains(sql, "r.owner = 'HR' and r.table_name = 'EMP'") {
		t.Error(sql)
	}
	sql, _ = fkSQL(lPostgres, "public", `a\b`)
	if !strings.Contains(sql, `c.relname = E'a\\b'`) {
		t.Error(sql)
	}
}

func resultOf(rows ...[]string) *model.ExecResult {
	r := &model.ExecResult{}
	for _, row := range rows {
		out := model.Row{}
		for _, v := range row {
			out = append(out, model.Str(v))
		}
		r.Rows = append(r.Rows, out)
	}
	return r
}

func TestGroupsForeignKeyRows(t *testing.T) {
	r := resultOf(
		[]string{"out", "fk_a", "s", "t", "s", "p", "1", "a1", "id1"},
		[]string{"out", "fk_a", "s", "t", "s", "p", "2", "a2", "id2"},
		[]string{"out", "fk_b", "s", "t", "x", "q", "1", "b", "id"},
		[]string{"in", "fk_c", "s", "child", "s", "t", "1", "t_id", "id"},
	)
	out, in := groupForeignKeys(r)
	if len(out) != 2 || !slices.Equal(out[0].Columns, []string{"a1", "a2"}) || !slices.Equal(out[0].RefColumns, []string{"id1", "id2"}) {
		t.Fatalf("%+v", out)
	}
	if *out[1].RefSchema != "x" {
		t.Fatalf("%+v", out[1])
	}
	if len(in) != 1 || *in[0].Schema != "s" || in[0].Table != "child" || in[0].Key.RefTable != "t" {
		t.Fatalf("%+v", in)
	}
}

func TestRanksTablesThenExactThenPrefix(t *testing.T) {
	m := func(schema, table string, column *string) objectMatch {
		return objectMatch{Schema: ptr(schema), Table: table, Kind: "table", Column: column}
	}
	found := []objectMatch{
		m("public", "orders", ptr("customer")),
		m("public", "old_customer", nil),
		m("other", "Customer", nil),
		m("public", "customers", nil),
		m("public", "customer", nil),
	}
	rankMatches(found, "customer", ptr("public"))
	got := []string{}
	for _, f := range found {
		got = append(got, *f.Schema+"."+f.Table)
	}
	want := []string{"public.customer", "other.Customer", "public.customers", "public.old_customer", "public.orders"}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
}

func TestRedisPatterns(t *testing.T) {
	if got := redisGlob("a*1"); got != `*[aA]\*1*` {
		t.Error(got)
	}
	if got := redisGlob("[x]?"); got != `*\[[xX]\]\?*` {
		t.Error(got)
	}
	if got := redisQuote("a\"b\\c\n"); got != `"a\"b\\c\x0a"` {
		t.Error(got)
	}
	args, err := redis.SplitArgs("SCAN 0 MATCH " + redisQuote(`a"\x41 b`))
	if err != nil || string(args[3]) != `a"\x41 b` {
		t.Error(args, err)
	}
	if c, ok := nextCursor([]string{"Next cursor: 1234"}); !ok || c != "1234" {
		t.Error(c)
	}
	if c, ok := nextCursor([]string{"Next cursor: 0 (the scan is complete)."}); !ok || c != "0" {
		t.Error(c)
	}
}

func TestExplainAcceptsOnlyQueriesAndDML(t *testing.T) {
	ok := []struct {
		e   model.Engine
		sql string
	}{
		{model.Postgres, "-- c\n select 1"},
		{model.Postgres, "(select 1) union select 2"},
		{model.MySQL, "# c\nselect 1"},
		{model.MySQL, "select ';' from t"},
		{model.MySQL, "select 1 -- ; x"},
	}
	for _, c := range ok {
		if err := checkExplainable(c.e, c.sql); err != nil {
			t.Errorf("%s: %v", c.sql, err)
		}
	}
	refused := []struct {
		e   model.Engine
		sql string
	}{
		{model.Postgres, "ANALYZE select 1"},
		{model.Postgres, "explain select 1"},
		{model.Oracle, "drop table t"},
		{model.SQLite, "  "},
		{model.MySQL, "/*!ANALYZE*/ select 1"},
		{model.MariaDB, "select /*M!100000 1 */ 2"},
		{model.MySQL, "select 1; drop table t"},
		// Without backslash escapes the string ends at \' and `;` is outside.
		{model.MySQL, `select 'a\'; drop table t; -- '`},
		{model.MySQL, "select 1 --; x"},
	}
	for _, c := range refused {
		if err := checkExplainable(c.e, c.sql); err == nil {
			t.Errorf("%s accepted", c.sql)
		}
	}
	err := checkExplainable(model.Postgres, "drop table t")
	if err == nil || err.Error() != "Only queries and INSERT, UPDATE, DELETE, MERGE, VALUES, TABLE statements can be explained. Pass the statement itself, without EXPLAIN." {
		t.Error(err)
	}
}

func TestPositionsAndTerminators(t *testing.T) {
	e := apperr.New(apperr.Invalid, "x")
	p := 25
	e.Position = &p
	if got := apperr.From(shifted(e, "EXPLAIN (FORMAT TEXT) ")); got.Position == nil || *got.Position != 3 {
		t.Error(got.Position)
	}
	e = apperr.New(apperr.Invalid, "x")
	p = 2
	e.Position = &p
	if got := apperr.From(shifted(e, "EXPLAIN ")); got.Position != nil {
		t.Error(*got.Position)
	}
	if got := stripTerminator("select 1 ;; \n"); got != "select 1" {
		t.Error(got)
	}
}

func TestDrawsSqlitePlansAndTables(t *testing.T) {
	rows := []planRow{
		{2, 0, "SCAN a"},
		{5, 0, "SEARCH b USING INDEX i (x=?)"},
		{7, 5, "LIST SUBQUERY 1"},
		{9, 0, "USE TEMP B-TREE FOR ORDER BY"},
	}
	if got := sqlitePlanTree(rows); got != "QUERY PLAN\n|--SCAN a\n|--SEARCH b USING INDEX i (x=?)\n|  `--LIST SUBQUERY 1\n`--USE TEMP B-TREE FOR ORDER BY" {
		t.Error(got)
	}
	cols := []model.ColumnInfo{{Name: "id"}, {Name: "table"}}
	if got := textTable(cols, []model.Row{{model.Str("1"), nil}}); got != "id | table\n---+------\n1  | NULL" {
		t.Errorf("%q", got)
	}
}

// ---- SQLite, end to end.

func mustExec(t *testing.T, s drivers.Session, sql string) *model.ExecResult {
	t.Helper()
	r, err := execOn(context.Background(), s, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func TestSqliteCatalog(t *testing.T) {
	ctx := context.Background()
	p := sqliteProfile("", "", filepath.Join(t.TempDir(), "catalog.db"), "off")
	p.CreateFile = true
	s, err := engines.Open(ctx, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustExec(t, s, "CREATE TABLE lq_mcp_customer (id INTEGER PRIMARY KEY, name TEXT)")
	mustExec(t, s, `CREATE TABLE "lq mcp order" (id INTEGER PRIMARY KEY, customer_id INTEGER REFERENCES lq_mcp_customer, "it's" TEXT)`)
	mustExec(t, s, `CREATE TABLE lq_mcp_line (order_id INTEGER, n INTEGER, FOREIGN KEY (order_id) REFERENCES "lq mcp order" (id))`)
	mustExec(t, s, "CREATE VIEW lq_mcp_customer_v AS SELECT * FROM lq_mcp_customer")
	mustExec(t, s, "INSERT INTO lq_mcp_customer VALUES (1, 'a')")

	// Tables first (exact, then prefix), then columns.
	found, err := search(ctx, s, "LQ_MCP_CUSTOMER", 50)
	if err != nil {
		t.Fatal(err)
	}
	if found[0].Table != "lq_mcp_customer" || found[0].Kind != "table" || *found[0].Schema != "main" {
		t.Fatalf("%+v", found[0])
	}
	if found[1].Table != "lq_mcp_customer_v" || found[1].Kind != "view" {
		t.Fatalf("%+v", found[1])
	}
	found, _ = search(ctx, s, "customer", 50)
	if found[0].Column != nil {
		t.Fatalf("%+v", found[0])
	}
	i := slices.IndexFunc(found, func(m objectMatch) bool { return m.Column != nil && *m.Column == "customer_id" })
	if i < 0 || found[i].Table != "lq mcp order" || *found[i].ColumnType != "INTEGER" {
		t.Fatalf("%+v", found)
	}
	if found, _ := search(ctx, s, "customer", 1); len(found) != 1 {
		t.Fatal(found)
	}
	// `_` is literal: "q m" in "lq mcp order" does not match "q_m".
	found, _ = search(ctx, s, "q_m", 50)
	if slices.ContainsFunc(found, func(m objectMatch) bool { return m.Table == "lq mcp order" }) ||
		!slices.ContainsFunc(found, func(m objectMatch) bool { return m.Table == "lq_mcp_line" }) {
		t.Fatalf("%+v", found)
	}
	// Quotes are data.
	found, _ = search(ctx, s, "it's", 50)
	if found[0].Column == nil || *found[0].Column != "it's" {
		t.Fatalf("%+v", found)
	}
	if _, err := search(ctx, s, "%", 50); err == nil {
		t.Fatal("% accepted")
	}

	// Foreign keys: implicit target columns resolve to the primary key.
	out, in, err := foreignKeys(ctx, s, nil, "lq mcp order")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || !slices.Equal(out[0].Columns, []string{"customer_id"}) || out[0].RefTable != "lq_mcp_customer" || !slices.Equal(out[0].RefColumns, []string{"id"}) {
		t.Fatalf("%+v", out)
	}
	if len(in) != 1 || in[0].Table != "lq_mcp_line" || !slices.Equal(in[0].Key.Columns, []string{"order_id"}) || !slices.Equal(in[0].Key.RefColumns, []string{"id"}) {
		t.Fatalf("%+v", in)
	}
	out, in, err = foreignKeys(ctx, s, ptr("main"), "lq_mcp_customer")
	if err != nil || len(out) != 0 || in[0].Table != "lq mcp order" || !slices.Equal(in[0].Key.RefColumns, []string{"id"}) {
		t.Fatalf("%+v %+v %v", out, in, err)
	}

	// Explain: a tree, nothing runs, only queries and DML.
	plan, err := explainPlan(ctx, s, "SELECT * FROM lq_mcp_customer WHERE id = 1;")
	if err != nil || !strings.HasPrefix(plan, "QUERY PLAN\n`--SEARCH") {
		t.Fatalf("%s %v", plan, err)
	}
	if _, err := explainPlan(ctx, s, "DELETE FROM lq_mcp_customer"); err != nil {
		t.Fatal(err)
	}
	if r := mustExec(t, s, "SELECT count(*) FROM lq_mcp_customer"); cellText(r.Rows[0], 0) != "1" {
		t.Fatal("explain ran the delete")
	}
	if _, err := explainPlan(ctx, s, "DROP TABLE lq_mcp_customer"); err == nil {
		t.Fatal("drop explained")
	}
	if _, err := explainPlan(ctx, s, "SELECT nope FROM lq_mcp_customer"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatal(err)
	}

	// Read-only session, as the MCP server opens it.
	mustExec(t, s, "PRAGMA query_only = ON")
	if found, err := search(ctx, s, "order", 10); err != nil || len(found) < 2 {
		t.Fatal(found, err)
	}
	if _, _, err := foreignKeys(ctx, s, nil, "lq_mcp_line"); err != nil {
		t.Fatal(err)
	}
	if plan, err := explainPlan(ctx, s, "INSERT INTO lq_mcp_customer VALUES (2, 'b')"); err != nil || !strings.HasPrefix(plan, "QUERY PLAN") {
		t.Fatal(plan, err)
	}
}

// ---- Against real servers, with the variables of the driver tests; each
// test skips when its server is not configured.

// targetOf returns the profile and password of one engine's test server,
// or skips the test.
func targetOf(t *testing.T, engine string) (model.ConnectionProfile, *string) {
	t.Helper()
	p := model.DefaultProfile()
	p.Name = "test"
	var pw string
	switch engine {
	case "postgres":
		p.Engine = model.Postgres
		p.Host = env("LQ_PG_HOST")
		p.Port = port("LQ_PG_PORT", 5432)
		p.User = envOr("LQ_PG_USER", "postgres")
		p.Database = envOr("LQ_PG_DB", "postgres")
		p.SslMode = model.SslPrefer
		pw = env("LQ_PG_PASSWORD")
	case "oracle":
		p.Engine = model.Oracle
		p.Host = env("LQ_ORA_HOST")
		p.Port = port("LQ_ORA_PORT", 1521)
		p.User = env("LQ_ORA_USER")
		p.Database = envOr("LQ_ORA_SERVICE", "FREEPDB1")
		p.OracleConnectType = model.OracleService
		pw = env("LQ_ORA_PASSWORD")
		if p.User == "" {
			p.Host = ""
		}
	case "mysql":
		p.Engine = model.MySQL
		if env("LQ_MYSQL_ENGINE") == "mariadb" {
			p.Engine = model.MariaDB
		}
		p.Host = env("LQ_MYSQL_HOST")
		p.Port = port("LQ_MYSQL_PORT", 3306)
		p.User = envOr("LQ_MYSQL_USER", "root")
		p.Database = envOr("LQ_MYSQL_DB", "lowquery")
		p.SslMode = model.SslPrefer
		pw = env("LQ_MYSQL_PASSWORD")
	case "sqlserver":
		p.Engine = model.SQLServer
		p.Host = env("LQ_MSSQL_HOST")
		p.Port = port("LQ_MSSQL_PORT", 1433)
		p.User = envOr("LQ_MSSQL_USER", "sa")
		p.Database = envOr("LQ_MSSQL_DB", "master")
		p.SslMode = model.SslPrefer
		pw = env("LQ_MSSQL_PASSWORD")
		// SQL Server always signs in with a password, empty or not.
		return skipWithout(t, p, &pw)
	case "redis":
		p.Engine = model.Redis
		p.Host = env("LQ_REDIS_HOST")
		p.Port = port("LQ_REDIS_PORT", 6379)
		p.Database = "0"
		p.SslMode = model.SslDisable
		pw = env("LQ_REDIS_PASSWORD")
	case "cassandra":
		p.Engine = model.Cassandra
		p.Host = env("LQ_CASSANDRA_HOST")
		p.Port = port("LQ_CASSANDRA_PORT", 9042)
		p.User = env("LQ_CASSANDRA_USER")
		p.Datacenter = env("LQ_CASSANDRA_DC")
		p.SslMode = model.SslDisable
		pw = env("LQ_CASSANDRA_PASSWORD")
	case "clickhouse":
		p.Engine = model.ClickHouse
		p.Host = env("LQ_CLICKHOUSE_HOST")
		p.Port = port("LQ_CLICKHOUSE_PORT", 8123)
		p.User = envOr("LQ_CLICKHOUSE_USER", "default")
		p.SslMode = model.SslDisable
		pw = env("LQ_CLICKHOUSE_PASSWORD")
	case "mongodb":
		p.Engine = model.MongoDB
		p.Host = env("LQ_MONGODB_HOST")
		p.Port = port("LQ_MONGODB_PORT", 27017)
		p.User = env("LQ_MONGODB_USER")
		p.Database = "lq_mcp_e2e"
		p.SslMode = model.SslDisable
		pw = env("LQ_MONGODB_PASSWORD")
	}
	if pw == "" {
		return skipWithout(t, p, nil)
	}
	return skipWithout(t, p, &pw)
}

func skipWithout(t *testing.T, p model.ConnectionProfile, pw *string) (model.ConnectionProfile, *string) {
	t.Helper()
	if p.Host == "" {
		t.Skipf("no %s test server configured", p.Engine)
	}
	return p, pw
}

func openTarget(t *testing.T, engine string) drivers.Session {
	t.Helper()
	p, pw := targetOf(t, engine)
	s, err := engines.Open(context.Background(), p, pw)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// checkCatalog runs the shared checks: parent and child exist,
// child.parent_id references parent.id.
func checkCatalog(t *testing.T, s drivers.Session, prefix, parent, child, querySQL string) {
	t.Helper()
	ctx := context.Background()
	found, err := search(ctx, s, prefix, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{parent, child} {
		if !slices.ContainsFunc(found, func(m objectMatch) bool { return m.Table == table && m.Column == nil }) {
			t.Fatalf("%s: %+v", table, found)
		}
	}
	found, err = search(ctx, s, "PARENT_ID", 50)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(found, func(m objectMatch) bool { return m.Table == child })
	if i < 0 || !equalFoldASCII(*found[i].Column, "parent_id") || found[i].ColumnType == nil {
		t.Fatalf("%+v", found)
	}
	if found[0].Column == nil || !equalFoldASCII(*found[0].Column, "parent_id") {
		t.Fatalf("%+v", found[0])
	}
	if _, err := search(ctx, s, "x'; --", 5); err != nil {
		t.Fatal(err)
	}

	out, in, err := foreignKeys(ctx, s, nil, child)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].RefTable != parent || !equalFoldASCII(out[0].Columns[0], "parent_id") ||
		!equalFoldASCII(out[0].RefColumns[0], "id") || out[0].Name == nil || len(in) != 0 {
		t.Fatalf("%+v %+v", out, in)
	}
	out, in, err = foreignKeys(ctx, s, nil, parent)
	if err != nil || len(out) != 0 || len(in) != 1 || in[0].Table != child {
		t.Fatalf("%+v %+v %v", out, in, err)
	}

	plan, err := explainPlan(ctx, s, querySQL)
	if err != nil || strings.TrimSpace(plan) == "" {
		t.Fatalf("%q %v", plan, err)
	}
}

// runTag is a short tag that keeps the names of one test run apart.
func runTag() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func TestPostgresCatalog(t *testing.T) {
	s := openTarget(t, "postgres")
	ctx := context.Background()
	tag := "lq_mcp_" + runTag()
	parent, child := tag+"_parent", tag+" Child"
	cleanup := func() { _, _ = execOn(ctx, s, fmt.Sprintf(`DROP TABLE IF EXISTS "%s", %s`, child, parent)) }
	cleanup()
	t.Cleanup(cleanup)
	mustExec(t, s, fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY)", parent))
	mustExec(t, s, fmt.Sprintf(`CREATE TABLE "%s" (id int PRIMARY KEY, parent_id int CONSTRAINT %s_fk REFERENCES %s (id))`, child, tag, parent))
	mustExec(t, s, fmt.Sprintf("INSERT INTO %s VALUES (1)", parent))
	checkCatalog(t, s, tag, parent, child, fmt.Sprintf(`SELECT * FROM "%s"`, child))

	mustExec(t, s, "SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY")
	plan, err := explainPlan(ctx, s, "DELETE FROM "+parent)
	if err != nil || !strings.Contains(plan, "Delete on "+parent) {
		t.Fatal(plan, err)
	}
	if _, err := search(ctx, s, tag, 5); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE")
	if r := mustExec(t, s, "SELECT count(*) FROM "+parent); cellText(r.Rows[0], 0) != "1" {
		t.Fatal("explain ran the delete")
	}
	_, err = explainPlan(ctx, s, "SELECT nope FROM "+parent)
	if e := apperr.From(err); err == nil || e.Position == nil || *e.Position != 7 {
		t.Fatalf("%v", err)
	}
}

func TestOracleCatalog(t *testing.T) {
	s := openTarget(t, "oracle")
	ctx := context.Background()
	tag := "lq_mcp_" + runTag()
	parent, child := strings.ToUpper(tag+"_parent"), tag+" Child"
	cleanup := func() {
		_, _ = execOn(ctx, s, fmt.Sprintf(`drop table "%s" purge`, child))
		_, _ = execOn(ctx, s, fmt.Sprintf("drop table %s purge", parent))
	}
	cleanup()
	t.Cleanup(cleanup)
	mustExec(t, s, fmt.Sprintf("create table %s (id number primary key)", parent))
	mustExec(t, s, fmt.Sprintf(`create table "%s" (id number primary key, parent_id number constraint %s_fk references %s (id))`, child, tag, parent))
	mustExec(t, s, fmt.Sprintf("insert into %s values (1)", parent))
	mustExec(t, s, "commit")
	checkCatalog(t, s, tag, parent, child, fmt.Sprintf(`select * from "%s"`, child))

	// As the MCP server runs reads: manual commit, read-only transaction.
	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "set transaction read only")
	plan, err := explainPlan(ctx, s, "delete from "+parent)
	if err != nil || !strings.Contains(plan, "DELETE") {
		t.Fatal(plan, err)
	}
	_, err = execOn(ctx, s, fmt.Sprintf("insert into %s values (2)", parent))
	if apperr.From(err).Code != "ORA-01456" {
		t.Fatalf("%v", err)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(ctx, true); err != nil {
		t.Fatal(err)
	}
	if r := mustExec(t, s, "select count(*) from plan_table where statement_id like 'LQ_MCP_%'"); cellText(r.Rows[0], 0) != "0" {
		t.Fatal("plan rows left behind")
	}
	if r := mustExec(t, s, "select count(*) from "+parent); cellText(r.Rows[0], 0) != "1" {
		t.Fatal("explain ran the delete")
	}
}

func TestMySQLCatalog(t *testing.T) {
	s := openTarget(t, "mysql")
	ctx := context.Background()
	tag := "lq_mcp_" + runTag()
	parent, child := tag+"_parent", tag+" Child"
	cleanup := func() { _, _ = execOn(ctx, s, fmt.Sprintf("DROP TABLE IF EXISTS `%s`, %s", child, parent)) }
	cleanup()
	t.Cleanup(cleanup)
	mustExec(t, s, fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY) ENGINE=InnoDB", parent))
	mustExec(t, s, fmt.Sprintf("CREATE TABLE `%s` (id int PRIMARY KEY, parent_id int, CONSTRAINT %s_fk FOREIGN KEY (parent_id) REFERENCES %s (id)) ENGINE=InnoDB", child, tag, parent))
	mustExec(t, s, fmt.Sprintf("INSERT INTO %s VALUES (1)", parent))
	checkCatalog(t, s, tag, parent, child, fmt.Sprintf("SELECT * FROM `%s`", child))

	mustExec(t, s, "SET SESSION TRANSACTION READ ONLY")
	if _, err := explainPlan(ctx, s, "DELETE FROM "+parent); err != nil {
		t.Fatal(err)
	}
	// Backslashes and quotes in the pattern stay data in both modes.
	if _, err := search(ctx, s, `a\'b`, 5); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "SET SESSION sql_mode = CONCAT_WS(',', NULLIF(@@sql_mode, ''), 'NO_BACKSLASH_ESCAPES')")
	if _, err := search(ctx, s, `a\'b`, 5); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "SET SESSION TRANSACTION READ WRITE")
	if r := mustExec(t, s, "SELECT count(*) FROM "+parent); cellText(r.Rows[0], 0) != "1" {
		t.Fatal("explain ran the delete")
	}
}

func TestSQLServerCatalog(t *testing.T) {
	s := openTarget(t, "sqlserver")
	ctx := context.Background()
	tag := "lq_mcp_" + runTag()
	parent, child := tag+"_parent", tag+" Child"
	cleanup := func() { _, _ = execOn(ctx, s, fmt.Sprintf("DROP TABLE IF EXISTS [%s], %s", child, parent)) }
	cleanup()
	t.Cleanup(cleanup)
	mustExec(t, s, fmt.Sprintf("CREATE TABLE %s (id int PRIMARY KEY)", parent))
	mustExec(t, s, fmt.Sprintf("CREATE TABLE [%s] (id int PRIMARY KEY, parent_id int CONSTRAINT %s_fk REFERENCES %s (id))", child, tag, parent))
	mustExec(t, s, fmt.Sprintf("INSERT INTO %s VALUES (1)", parent))
	checkCatalog(t, s, tag, parent, child, fmt.Sprintf("SELECT * FROM [%s]", child))

	// Nothing runs under SHOWPLAN, and the session is back to normal.
	plan, err := explainPlan(ctx, s, "DELETE FROM "+parent)
	if err != nil || !strings.Contains(plan, "Delete") {
		t.Fatal(plan, err)
	}
	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := explainPlan(ctx, s, "SELECT * FROM "+parent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(ctx, true); err != nil {
		t.Fatal(err)
	}
	if r := mustExec(t, s, "SELECT count(*) FROM "+parent); cellText(r.Rows[0], 0) != "1" {
		t.Fatal("explain ran the delete")
	}
}

func TestRedisSearch(t *testing.T) {
	s := openTarget(t, "redis")
	ctx := context.Background()
	tag := "lq_mcp_" + runTag()
	user, star := tag+":User:1", tag+":*star"
	t.Cleanup(func() { _, _ = execOn(ctx, s, fmt.Sprintf(`DEL %s "%s"`, user, star)) })
	mustExec(t, s, fmt.Sprintf("SET %s a", user))
	mustExec(t, s, fmt.Sprintf(`SET "%s" b`, star))
	found, err := search(ctx, s, strings.ToUpper(tag)+":user", 10)
	if err != nil || !slices.ContainsFunc(found, func(m objectMatch) bool { return m.Table == user }) {
		t.Fatalf("%+v %v", found, err)
	}
	found, err = search(ctx, s, tag[len(tag)-6:]+":*st", 10)
	if err != nil || len(found) != 1 || found[0].Kind != "key" {
		t.Fatalf("%+v %v", found, err)
	}
	if out, _, err := foreignKeys(ctx, s, nil, "x"); err != nil || len(out) != 0 {
		t.Fatal(out, err)
	}
	if _, err := explainPlan(ctx, s, "GET x"); err == nil {
		t.Fatal("explained")
	}
}
