package postgres

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func str(v string) *string { return &v }

func testTarget() *model.EditTarget {
	return &model.EditTarget{
		Schema: str("My Schema"),
		Table:  `Order "Lines"`,
		Columns: []*model.EditColumn{
			{Name: "Id", TypeName: "integer"},
			{Name: "price", TypeName: "money"},
			nil,
			{Name: "code", TypeName: "text"},
		},
		Key: []int{0, 3},
	}
}

func cellValue(column int, value *string) model.CellValue {
	return model.CellValue{Column: column, Value: value}
}

func paramsOf(c *builtChange) []*string { return c.params }

func TestQuotesIdentifiers(t *testing.T) {
	cases := map[string]string{
		"a":          `"a"`,
		"Mixed Case": `"Mixed Case"`,
		`say "hi"`:   `"say ""hi"""`,
	}
	for in, want := range cases {
		if got := quoteIdent(in); got != want {
			t.Errorf("quoteIdent(%q) = %q, want %q", in, got, want)
		}
	}
	if got := qualifiedTable(testTarget()); got != `"My Schema"."Order ""Lines"""` {
		t.Errorf("qualifiedTable = %q", got)
	}
}

func TestBuildsUpdateWithNullKeyAndMoney(t *testing.T) {
	change := model.RowChange{
		Op:     model.OpUpdate,
		Key:    []*string{str("7"), nil},
		Values: []model.CellValue{cellValue(1, str("12.34")), cellValue(3, nil)},
	}
	built, err := buildChange(testTarget(), change)
	if err != nil {
		t.Fatal(err)
	}
	if built.kind != changeUpdate {
		t.Errorf("kind %v", built.kind)
	}
	want := `UPDATE "My Schema"."Order ""Lines""" SET "price" = $1::numeric::money, "code" = $2 WHERE "Id" = $3 AND "code" IS NULL`
	if built.sql != want {
		t.Errorf("sql %q", built.sql)
	}
	if !reflect.DeepEqual(paramsOf(built), []*string{str("12.34"), nil, str("7")}) {
		t.Errorf("params %v", built.params)
	}
}

func TestUpdateKeepsLastValueOfAColumnAndSkipsEmpty(t *testing.T) {
	change := model.RowChange{
		Op:     model.OpUpdate,
		Key:    []*string{str("1"), str("a")},
		Values: []model.CellValue{cellValue(3, str("x")), cellValue(3, str("y"))},
	}
	built, err := buildChange(testTarget(), change)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(built.sql, `SET "code" = $1 WHERE`) {
		t.Errorf("sql %q", built.sql)
	}
	if !reflect.DeepEqual(built.params, []*string{str("y"), str("1"), str("a")}) {
		t.Errorf("params %v", built.params)
	}
	empty := model.RowChange{Op: model.OpUpdate, Key: []*string{str("1"), str("a")}}
	if built, err := buildChange(testTarget(), empty); err != nil || built != nil {
		t.Errorf("empty update: %v, %v", built, err)
	}
}

func TestBuildsDeleteAndInsert(t *testing.T) {
	built, err := buildChange(testTarget(), model.RowChange{Op: model.OpDelete, Key: []*string{str("1"), str("a'b")}})
	if err != nil {
		t.Fatal(err)
	}
	if built.sql != `DELETE FROM "My Schema"."Order ""Lines""" WHERE "Id" = $1 AND "code" = $2` {
		t.Errorf("sql %q", built.sql)
	}
	if !reflect.DeepEqual(built.params, []*string{str("1"), str("a'b")}) {
		t.Errorf("params %v", built.params)
	}

	built, err = buildChange(testTarget(), model.RowChange{
		Op:     model.OpInsert,
		Values: []model.CellValue{cellValue(0, str("5")), cellValue(1, str("1.00")), cellValue(3, nil)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `INSERT INTO "My Schema"."Order ""Lines""" ("Id", "price", "code") VALUES ($1, $2::numeric::money, $3)`
	if built.sql != want {
		t.Errorf("sql %q", built.sql)
	}
	if !reflect.DeepEqual(built.params, []*string{str("5"), str("1.00"), nil}) {
		t.Errorf("params %v", built.params)
	}

	built, err = buildChange(testTarget(), model.RowChange{Op: model.OpInsert})
	if err != nil {
		t.Fatal(err)
	}
	if built.sql != `INSERT INTO "My Schema"."Order ""Lines""" DEFAULT VALUES` || len(built.params) != 0 {
		t.Errorf("defaults: %q %v", built.sql, built.params)
	}
}

func TestRejectsInvalidChanges(t *testing.T) {
	_, err := buildChange(testTarget(), model.RowChange{
		Op:     model.OpUpdate,
		Key:    []*string{str("1"), str("a")},
		Values: []model.CellValue{cellValue(3, str(`\x0102… (40000 bytes)`))},
	})
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Invalid || e.Message != "This value is only a preview and cannot be saved." {
		t.Errorf("preview: %v", err)
	}
	invalid := []model.RowChange{
		{Op: model.OpInsert, Values: []model.CellValue{cellValue(2, str("x"))}},
		{Op: model.OpInsert, Values: []model.CellValue{cellValue(9, str("x"))}},
		{Op: model.OpInsert, Values: []model.CellValue{cellValue(-1, str("x"))}},
		{Op: model.OpDelete, Key: []*string{str("1")}},
		{Op: "merge"},
	}
	for _, c := range invalid {
		_, err := buildChange(testTarget(), c)
		if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func testMeta(kind string, key []int16, primary bool) *tableMeta {
	return &tableMeta{
		schema: "public",
		name:   "orders",
		kind:   kind,
		columns: []metaColumn{
			{1, "id", "integer"},
			{2, "name", "character varying(20)"},
			{3, "total", "numeric(10,2)"},
		},
		key:     key,
		primary: primary,
	}
}

func TestDetectsEditableResults(t *testing.T) {
	origins := []origin{{10, 2}, {0, 0}, {10, 1}, {10, 3}}
	target, reason := targetFor(testMeta("r", []int16{1}, true), 10, origins)
	if target == nil {
		t.Fatal(reason)
	}
	if *target.Schema != "public" || target.Table != "orders" || !reflect.DeepEqual(target.Key, []int{2}) {
		t.Errorf("target %+v", target)
	}
	if target.Columns[1] != nil {
		t.Error("expression column is editable")
	}
	if c := target.Columns[0]; c.Name != "name" || c.TypeName != "character varying(20)" {
		t.Errorf("column 0: %+v", c)
	}

	// Key in key order, not result order.
	target, _ = targetFor(testMeta("p", []int16{3, 1}, false), 10, origins)
	if target == nil || !reflect.DeepEqual(target.Key, []int{3, 2}) {
		t.Errorf("target %+v", target)
	}
}

func TestExplainsReadOnlyResults(t *testing.T) {
	origins := []origin{{10, 2}, {10, 3}}
	reasons := []struct {
		meta *tableMeta
		want string
	}{
		{testMeta("r", []int16{1}, true), "Read-only: add the primary key columns (id) to the query to edit rows."},
		{testMeta("r", []int16{1, 2}, false), "Read-only: add the key columns (id, name) to the query to edit rows."},
		{testMeta("r", nil, false), "Read-only: table orders has no primary key."},
		{testMeta("v", []int16{2}, true), notATable},
	}
	for _, c := range reasons {
		if target, reason := targetFor(c.meta, 10, origins); target != nil || reason != c.want {
			t.Errorf("got %q, want %q", reason, c.want)
		}
	}
	if _, reason := singleTable([]origin{{0, 0}}); reason != notATable {
		t.Errorf("no table: %q", reason)
	}
	if _, reason := singleTable([]origin{{1, 1}, {0, 0}, {2, 1}}); reason != severalTabs {
		t.Errorf("several: %q", reason)
	}
	if oid, reason := singleTable([]origin{{0, 0}, {5, 1}, {5, 2}}); oid != 5 || reason != "" {
		t.Errorf("one table: %d %q", oid, reason)
	}
}

func TestParsesCatalogRows(t *testing.T) {
	row := func(attnum, name, ty string) []*string {
		return []*string{str("public"), str("orders"), str("r"), str(attnum), str(name), str(ty), str("2,1"), str("t")}
	}
	m := parseTableMeta([][]*string{row("1", "id", "integer"), row("2", "Name", "text")})
	if m == nil {
		t.Fatal("nil meta")
	}
	if !reflect.DeepEqual(m.key, []int16{2, 1}) || !m.primary {
		t.Errorf("key %v primary %v", m.key, m.primary)
	}
	if m.columns[1] != (metaColumn{2, "Name", "text"}) {
		t.Errorf("column %+v", m.columns[1])
	}

	noKey := []*string{str("s"), str("t"), str("r"), str("1"), str("a"), str("integer"), nil, nil}
	m = parseTableMeta([][]*string{noKey})
	if m == nil || m.key != nil || m.primary {
		t.Errorf("no key: %+v", m)
	}
	if parseTableMeta(nil) != nil {
		t.Error("empty rows parsed")
	}
}

func joins(sql string) bool { return joinsTablesIn(sqlTokens(sql)) }
func union(sql string) bool { return hasUnion(sqlTokens(sql)) }

func TestFindsJoinsAtAnyDepth(t *testing.T) {
	yes := []string{
		"SELECT a.id, a.x FROM t a JOIN t b ON b.id = a.parent",
		"select a.id from t a cross join t b",
		"SELECT a.id FROM t a NATURAL JOIN t b",
		"SELECT a.id, b.x FROM t a, t b WHERE a.id = b.id",
		"SELECT * FROM (SELECT a.id, b.x FROM t a, t b) s ORDER BY 1",
		"SELECT * FROM (SELECT a.id FROM t a JOIN t b USING (id)) s",
		"SELECT a.id FROM t a, LATERAL (SELECT 1) l",
	}
	no := []string{
		"select a, b from t",
		"select f(a, b) from t where x in (1,2)",
		"select * from t order by a, b",
		"SELECT a, b FROM t GROUP BY a, b LIMIT 5",
		"SELECT extract(year FROM d), b FROM t",
		"SELECT a FROM t WHERE b IN (SELECT x FROM u) AND c = 'x, y'",
		"SELECT a FROM t FOR UPDATE OF t, u",
		"SELECT a FROM \"join, x\" -- join\n WHERE b = 'join'",
		"WITH c AS (SELECT 1) SELECT a FROM t",
		"SELECT a, (SELECT max(b) FROM u WHERE u.a = t.a) FROM t",
	}
	for _, sql := range yes {
		if !joins(sql) {
			t.Errorf("no join found in %q", sql)
		}
	}
	for _, sql := range no {
		if joins(sql) {
			t.Errorf("join found in %q", sql)
		}
	}
}

func TestFindsUnionOutsideLiterals(t *testing.T) {
	yes := []string{
		"SELECT 1 UNION SELECT 2",
		"select a from t\nunion all select a from u",
		"SELECT 'a''b' union SELECT 'c'",
	}
	no := []string{
		"SELECT 'union' FROM t",
		`SELECT "union" FROM t`,
		"SELECT 1 -- union\nFROM t",
		"SELECT 1 /* a /* union */ b */ FROM t",
		"SELECT $$ union $$, $q$ union $q$ FROM t",
		`SELECT E'it\'s union' FROM t`,
		"SELECT reunion, union_id, x$union FROM t WHERE a = $1",
		"SELECT 'olá' AS união FROM t",
	}
	for _, sql := range yes {
		if !union(sql) {
			t.Errorf("no union found in %q", sql)
		}
	}
	for _, sql := range no {
		if union(sql) {
			t.Errorf("union found in %q", sql)
		}
	}
}

func TestStatementsOutsideTransactions(t *testing.T) {
	outside := []string{
		"VACUUM t", "vacuum", "CREATE DATABASE x", "drop tablespace x", "ALTER SYSTEM SET x = 1",
		"CREATE INDEX CONCURRENTLY i ON t (a)", "reindex table concurrently t",
		"DROP INDEX CONCURRENTLY i",
	}
	inside := []string{"CREATE INDEX i ON t (a)", "ALTER TABLE t ADD c int", "SELECT 1", "DROP TABLE t"}
	for _, sql := range outside {
		if !mustRunOutsideTransaction(sql) {
			t.Errorf("%q should run outside a transaction", sql)
		}
	}
	for _, sql := range inside {
		if mustRunOutsideTransaction(sql) {
			t.Errorf("%q can run inside a transaction", sql)
		}
	}
}

func TestMapsServerErrors(t *testing.T) {
	e := mapError(errFromServer("42P01", 15))
	if e.Kind != apperr.Database || e.Code != "42P01" || e.Position == nil || *e.Position != 14 ||
		e.Detail != "d" || e.Hint != "h" || e.Message != "m" {
		t.Errorf("%+v", e)
	}
	if e := mapError(errFromServer("57014", 0)); e.Kind != apperr.Cancelled || e.Position != nil {
		t.Errorf("%+v", e)
	}
	for _, code := range []string{"28P01", "08006"} {
		if e := mapError(errFromServer(code, 0)); e.Kind != apperr.Connection || e.Code != code {
			t.Errorf("%+v", e)
		}
	}
}

func TestRefusedConnectionsFailFast(t *testing.T) {
	profile := model.DefaultProfile()
	profile.Host = "127.0.0.1"
	profile.Port = 1
	profile.User = "x"
	profile.Database = "x"
	started := time.Now()
	s, err := Connect(context.Background(), profile, str("x"))
	if err == nil {
		s.Close()
		t.Fatal("connected to a closed port")
	}
	t.Log(err)
	if e := apperr.From(err); e.Kind != apperr.Connection {
		t.Errorf("kind %q: %v", e.Kind, err)
	}
	if time.Since(started) > 20*time.Second {
		t.Errorf("took %v", time.Since(started))
	}
}

func errFromServer(code string, position int32) error {
	return fmt.Errorf("wrapped: %w", &pgconn.PgError{
		Severity: "ERROR", Code: code, Message: "m", Detail: "d", Hint: "h", Position: position,
	})
}
