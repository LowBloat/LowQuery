package sqlite

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func set(column int, value *string) model.CellValue {
	return model.CellValue{Column: column, Value: value}
}

func s(v string) *string { return &v }

func key(values ...*string) []*string { return values }

func ec(name, typeName string) *model.EditColumn {
	return &model.EditColumn{Name: name, TypeName: typeName}
}

func update(k []*string, values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpUpdate, Key: k, Values: values}
}

func del(k []*string) model.RowChange { return model.RowChange{Op: model.OpDelete, Key: k} }

func insert(values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpInsert, Values: values}
}

func (db *tempDB) target(sql string) *model.EditTarget {
	db.t.Helper()
	r := db.run(sql)
	if r.ReadOnlyReason != nil {
		db.t.Fatalf("%s: %s", sql, *r.ReadOnlyReason)
	}
	if r.Editable == nil {
		db.t.Fatalf("%s: not editable", sql)
	}
	return r.Editable
}

func (db *tempDB) reason(sql string) string {
	db.t.Helper()
	r := db.run(sql)
	if r.Editable != nil {
		db.t.Fatalf("%s: editable", sql)
	}
	if r.ReadOnlyReason == nil {
		db.t.Fatalf("%s: no reason", sql)
	}
	return *r.ReadOnlyReason
}

func (db *tempDB) apply(target *model.EditTarget, changes ...model.RowChange) (*model.ApplyResult, error) {
	return db.s.ApplyChanges(bg, model.ApplyRequest{Target: *target, Changes: changes})
}

func (db *tempDB) mustApply(target *model.EditTarget, changes ...model.RowChange) *model.ApplyResult {
	db.t.Helper()
	r, err := db.apply(target, changes...)
	if err != nil {
		db.t.Fatal(err)
	}
	return r
}

func (db *tempDB) applyErr(target *model.EditTarget, changes ...model.RowChange) *apperr.Error {
	db.t.Helper()
	_, err := db.apply(target, changes...)
	if err == nil {
		db.t.Fatal("no error")
	}
	return asApp(db.t, err)
}

func TestAffinityRules(t *testing.T) {
	cases := map[string]affinityKind{
		"INTEGER": affInteger,
		"BIGINT":  affInteger,
		// "POINT" contains INT, as in SQLite.
		"POINT":            affInteger,
		"VARCHAR(20)":      affText,
		"CLOB":             affText,
		"BLOB":             affBlob,
		"":                 affBlob,
		"DOUBLE PRECISION": affReal,
		"FLOAT":            affReal,
		"NUMERIC(10,2)":    affNumeric,
		"DECIMAL":          affNumeric,
		"BOOLEAN":          affNumeric,
		"DATETIME":         affNumeric,
	}
	for decl, want := range cases {
		if got := affinity(decl); got != want {
			t.Errorf("affinity(%q) = %d, want %d", decl, got, want)
		}
	}
}

func TestConvertsTextByAffinity(t *testing.T) {
	v := func(text, decl string) any {
		t.Helper()
		out, err := toValue(&text, decl)
		if err != nil {
			t.Fatalf("%q %q: %v", text, decl, err)
		}
		return out
	}
	if out, err := toValue(nil, "INTEGER"); out != nil || err != nil {
		t.Errorf("NULL: %v %v", out, err)
	}
	cases := []struct {
		text, decl string
		want       any
	}{
		{"-42", "INTEGER", int64(-42)},
		{" 7 ", "INT", int64(7)},
		{"2.5", "INTEGER", 2.5},
		{"abc", "INTEGER", "abc"},
		{"3.0", "REAL", 3.0},
		{"1.0e+300", "REAL", 1e300},
		{"-1.5e-7", "DOUBLE", -1.5e-7},
		{"Inf", "REAL", math.Inf(1)},
		{"-Inf", "REAL", math.Inf(-1)},
		{"NaN", "REAL", "NaN"},
		{"12.5", "NUMERIC(10,2)", 12.5},
		{"12", "DECIMAL", int64(12)},
		{"0x10", "NUMERIC", "0x10"},
		{"true", "BOOLEAN", int64(1)},
		{"FALSE", "BOOL", int64(0)},
		{"true", "NUMERIC", "true"},
		{"2024-05-01 13:45:00.123", "DATETIME", "2024-05-01 13:45:00.123"},
		// TEXT affinity keeps everything as typed.
		{"42", "TEXT", "42"},
		{"X'00'", "VARCHAR", "X'00'"},
		// No affinity: the display format tells the storage class.
		{"X'00FF10'", "BLOB", []byte{0, 0xff, 0x10}},
		{"x''", "", []byte{}},
		{"X'0'", "BLOB", "X'0'"},
		{"X'ZZ'", "BLOB", "X'ZZ'"},
		{"42", "", int64(42)},
		{"007", "", "007"},
		{"3.0", "BLOB", 3.0},
		{"3.50", "", "3.50"},
		{"hello", "", "hello"},
		// Ordinary text with an ellipsis is not a preview.
		{"wait… (2)", "TEXT", "wait… (2)"},
	}
	for _, c := range cases {
		if got := v(c.text, c.decl); !reflect.DeepEqual(got, c.want) {
			t.Errorf("toValue(%q, %q) = %#v, want %#v", c.text, c.decl, got, c.want)
		}
	}

	_, err := toValue(s("X'0000'… (40000 bytes)"), "BLOB")
	if e := asApp(t, err); e.Kind != apperr.Invalid || e.Message != "This value is only a preview and cannot be saved." {
		t.Errorf("%+v", e)
	}
}

func TestBuildsStatements(t *testing.T) {
	target := model.EditTarget{
		Schema:  s("main"),
		Table:   `lq_edit Odd "T"`,
		Columns: []*model.EditColumn{ec("My Id", "INTEGER"), ec("v", "TEXT"), nil, ec("k2", "TEXT")},
		Key:     []int{0, 3},
	}
	steps, err := planChanges(target, []model.RowChange{
		update(key(s("1"), nil), set(1, s("it's")), set(0, s("2"))),
		update(key(s("9"), s("x"))),
		del(key(s("3"), s("b"))),
		insert(set(1, nil), set(3, s("k"))),
		insert(),
	})
	if err != nil {
		t.Fatal(err)
	}
	tbl := `"main"."lq_edit Odd ""T"""`
	want := []step{
		{1, opUpdate, `UPDATE ` + tbl + ` SET "v" = ?, "My Id" = ? WHERE "My Id" = ? AND "k2" IS NULL`,
			[]any{"it's", int64(2), int64(1)}},
		{3, opDelete, `DELETE FROM ` + tbl + ` WHERE "My Id" = ? AND "k2" = ?`, []any{int64(3), "b"}},
		{4, opInsert, `INSERT INTO ` + tbl + ` ("v", "k2") VALUES (?, ?)`, []any{nil, "k"}},
		{5, opInsert, `INSERT INTO ` + tbl + ` DEFAULT VALUES`, nil},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Errorf("steps\n%#v\nwant\n%#v", steps, want)
	}

	for _, changes := range [][]model.RowChange{
		{insert(set(2, s("x")))},
		{del(key(s("1")))},
		{update(key(s("1"), s("a")), set(1, s("X'00'… (9 bytes)")))},
		{{Op: "merge"}},
	} {
		_, err := planChanges(target, changes)
		if e := asApp(t, err); e.Kind != apperr.Invalid {
			t.Errorf("%+v: %+v", changes, e)
		}
	}
}

func TestReadsQueryPlans(t *testing.T) {
	type line = planLine
	shape := func(lines ...line) [2]any {
		sh := readPlan(lines)
		return [2]any{sh.compound, sh.sources}
	}
	check := func(got [2]any, compound bool, sources int) {
		t.Helper()
		if got != [2]any{compound, sources} {
			t.Errorf("got %v, want %v %d", got, compound, sources)
		}
	}
	check(shape(line{2, 0, "SCAN t"}), false, 1)
	// OR over two indexes is one scan.
	check(shape(
		line{4, 0, "MULTI-INDEX OR"},
		line{5, 4, "INDEX 1"},
		line{11, 5, "SEARCH t USING INDEX t_name (name=?)"},
		line{16, 4, "INDEX 2"},
		line{22, 16, "SEARCH t USING INDEX t_n (n=?)"},
	), false, 1)
	// EXISTS as a semi-join, and subqueries in expressions.
	check(shape(
		line{4, 0, "SCAN t"},
		line{6, 0, "SEARCH u EXISTS USING PRIMARY KEY (a=?)"},
	), false, 1)
	check(shape(
		line{2, 0, "SEARCH t USING INTEGER PRIMARY KEY (rowid=?)"},
		line{6, 0, "LIST SUBQUERY 2"},
		line{8, 6, "MERGE (UNION)"},
		line{10, 8, "LEFT"},
		line{13, 10, "SCAN u"},
		line{23, 0, "CORRELATED SCALAR SUBQUERY 1"},
		line{29, 23, "SCAN u"},
	), false, 1)
	// Window functions read t through a co-routine.
	check(shape(
		line{3, 0, "CO-ROUTINE (subquery-2)"},
		line{6, 3, "SCAN t USING COVERING INDEX t_name"},
		line{18, 0, "SCAN (subquery-2)"},
	), false, 1)
	// A subquery aliased with the name of its table.
	check(shape(line{2, 0, "CO-ROUTINE t"}, line{5, 2, "SCAN t"}, line{9, 0, "SCAN t"}), false, 1)
	// Joins, self-joins and compounds.
	check(shape(
		line{3, 0, "SCAN a"},
		line{5, 0, "SEARCH b USING INTEGER PRIMARY KEY (rowid=?)"},
	), false, 2)
	check(shape(
		line{1, 0, "COMPOUND QUERY"},
		line{2, 1, "LEFT-MOST SUBQUERY"},
		line{4, 2, "SCAN t"},
		line{10, 1, "UNION ALL"},
		line{12, 10, "SCAN CONSTANT ROW"},
	), true, 1)
	if got := shape(
		line{2, 0, "CO-ROUTINE r"},
		line{5, 2, "SETUP"},
		line{7, 5, "SCAN t"},
		line{20, 2, "RECURSIVE STEP"},
		line{21, 20, "SCAN r"},
		line{31, 0, "SCAN r"},
	); got[0] != true {
		t.Error("recursive CTE is compound")
	}
	check(shape(line{2, 0, "SCAN CONSTANT ROW"}), false, 0)
}

func colsOf(columns []*model.EditColumn) []string {
	out := make([]string, len(columns))
	for i, c := range columns {
		if c == nil {
			out[i] = "<nil>"
		} else {
			out[i] = c.Name + ":" + c.TypeName
		}
	}
	return out
}

func TestDetectsEditableResults(t *testing.T) {
	db := newTempDB(t, "edit-detect")
	db.run("CREATE TABLE lq_edit_t (id INTEGER PRIMARY KEY, name TEXT NOT NULL, n NUMERIC(10,2), " +
		"g TEXT GENERATED ALWAYS AS (name || '!') VIRTUAL)")
	db.run("CREATE INDEX lq_edit_t_name ON lq_edit_t (name)")
	db.run("CREATE INDEX lq_edit_t_n ON lq_edit_t (n)")
	db.run("INSERT INTO lq_edit_t (name, n) VALUES ('a', 1), ('b', 2)")
	db.run("CREATE TABLE lq_edit_c (b TEXT, a INT, v TEXT, PRIMARY KEY (b, a)) WITHOUT ROWID")
	db.run("CREATE TABLE lq_edit_nk (x INT, y TEXT)")
	db.run("CREATE TABLE lq_edit_u (code TEXT NOT NULL UNIQUE, maybe TEXT UNIQUE, v TEXT)")
	db.run("CREATE VIEW lq_edit_v AS SELECT id, name FROM lq_edit_t WHERE id > 0")
	db.run("CREATE VIEW lq_edit_vu AS SELECT id, name FROM lq_edit_t UNION ALL SELECT x, y FROM lq_edit_nk")

	tg := db.target("SELECT id, name, name || '?' AS e, n, g FROM lq_edit_t")
	if deref(tg.Schema) != "main" || tg.Table != "lq_edit_t" || !reflect.DeepEqual(tg.Key, []int{0}) {
		t.Errorf("%+v", tg)
	}
	// Generated columns cannot be written.
	if got := colsOf(tg.Columns); !reflect.DeepEqual(got, []string{"id:INTEGER", "name:TEXT", "<nil>", "n:NUMERIC(10,2)", "<nil>"}) {
		t.Errorf("columns %q", got)
	}
	if k := db.target("SELECT name, id AS k FROM lq_edit_t").Key; !reflect.DeepEqual(k, []int{1}) {
		t.Errorf("key %v", k)
	}
	// rowid of a table with INTEGER PRIMARY KEY is the key column.
	if got := colsOf(db.target("SELECT rowid, name FROM lq_edit_t").Columns)[0]; got != "id:INTEGER" {
		t.Errorf("rowid %q", got)
	}
	// Composite key in key order, whatever the result order.
	if k := db.target("SELECT v, a, b FROM lq_edit_c").Key; !reflect.DeepEqual(k, []int{2, 1}) {
		t.Errorf("composite key %v", k)
	}
	// Filters, sorting, OR over indexes, subqueries and window functions.
	for _, sql := range []string{
		"SELECT * FROM lq_edit_t WHERE name = 'a' OR n = 2 ORDER BY name",
		"SELECT * FROM lq_edit_t WHERE id IN (SELECT a FROM lq_edit_c)",
		"SELECT * FROM lq_edit_t t WHERE EXISTS (SELECT 1 FROM lq_edit_c c WHERE c.b = t.name)",
		"SELECT id, (SELECT count(*) FROM lq_edit_c) AS c FROM lq_edit_t",
		"SELECT id, name, row_number() OVER (ORDER BY name) FROM lq_edit_t",
		"SELECT * FROM (SELECT id, name FROM lq_edit_t ORDER BY name LIMIT 5)",
		"WITH c AS (SELECT * FROM lq_edit_t) SELECT * FROM c",
		// SQLite resolves view columns to the base table.
		"SELECT * FROM lq_edit_v",
	} {
		tg := db.target(sql)
		if tg.Table != "lq_edit_t" || !reflect.DeepEqual(tg.Key, []int{0}) {
			t.Errorf("%s: %+v", sql, tg)
		}
	}
	if got := colsOf(db.target("SELECT id, (SELECT 1) FROM lq_edit_t").Columns)[1]; got != "<nil>" {
		t.Errorf("expression %q", got)
	}

	reasons := []struct{ sql, want string }{
		{"SELECT t.id, c.v FROM lq_edit_t t JOIN lq_edit_c c ON c.b = t.name",
			"Read-only: the result combines columns from several tables."},
		{"SELECT a.id, b.name FROM lq_edit_t a JOIN lq_edit_t b ON b.id = a.id + 1",
			"Read-only: the result combines rows from several tables."},
		{"SELECT id, name FROM lq_edit_t UNION ALL SELECT 9, 'z'",
			"Read-only: the result combines rows from several queries."},
		{"SELECT * FROM lq_edit_vu", "Read-only: the result combines rows from several queries."},
		{"SELECT 1, 'x'", "Read-only: only rows from a table can be edited."},
		{"SELECT count(*) FROM lq_edit_t", "Read-only: only rows from a table can be edited."},
		{"SELECT name, n FROM lq_edit_t", "Read-only: add the primary key columns (id) to the query to edit rows."},
		{"SELECT v, a FROM lq_edit_c", "Read-only: add the primary key columns (b, a) to the query to edit rows."},
		{"SELECT * FROM lq_edit_nk",
			"Read-only: table lq_edit_nk has no primary key; add rowid to the query to edit rows."},
	}
	for _, c := range reasons {
		if got := db.reason(c.sql); got != c.want {
			t.Errorf("%s: %q", c.sql, got)
		}
	}
	// Without a primary key: rowid, oid or _rowid_ in the result.
	for _, sql := range []string{
		"SELECT rowid, * FROM lq_edit_nk",
		"SELECT x, oid FROM lq_edit_nk",
		"SELECT _rowid_, y FROM lq_edit_nk",
	} {
		tg := db.target(sql)
		if got := colsOf(tg.Columns)[tg.Key[0]]; got != "rowid:INTEGER" {
			t.Errorf("%s: %q", sql, got)
		}
	}
	// A UNIQUE NOT NULL key; the nullable one does not count.
	if k := db.target("SELECT v, code FROM lq_edit_u").Key; !reflect.DeepEqual(k, []int{1}) {
		t.Errorf("unique key %v", k)
	}
	if got := db.reason("SELECT v, maybe FROM lq_edit_u"); got !=
		"Read-only: table lq_edit_u has no primary key; add rowid to the query to edit rows." {
		t.Errorf("nullable unique: %q", got)
	}

	// Attached and temporary schemas.
	db.attach("edit-detect-other", "extra")
	db.run("CREATE TABLE extra.lq_edit_t (k TEXT PRIMARY KEY, v)")
	db.run("CREATE TEMP TABLE lq_edit_tmp (k INTEGER PRIMARY KEY, v)")
	tg = db.target("SELECT v, k FROM extra.lq_edit_t")
	if deref(tg.Schema) != "extra" || !reflect.DeepEqual(tg.Key, []int{1}) || colsOf(tg.Columns)[0] != "v:" {
		t.Errorf("attached %+v %q", tg, colsOf(tg.Columns))
	}
	if tg := db.target("SELECT * FROM lq_edit_tmp"); deref(tg.Schema) != "temp" {
		t.Errorf("temp %+v", tg)
	}

	// Statements that are not queries say nothing.
	for _, sql := range []string{
		"PRAGMA table_info(lq_edit_t)",
		"INSERT INTO lq_edit_nk VALUES (1, 'r') RETURNING *",
		"EXPLAIN QUERY PLAN SELECT * FROM lq_edit_t",
	} {
		if r := db.run(sql); r.Editable != nil || r.ReadOnlyReason != nil {
			t.Errorf("%s: %+v", sql, r)
		}
	}

	// Keys are reloaded after DDL.
	db.run("DROP TABLE lq_edit_nk")
	db.run("CREATE TABLE lq_edit_nk (x INT PRIMARY KEY, y TEXT)")
	if k := db.target("SELECT y, x FROM lq_edit_nk").Key; !reflect.DeepEqual(k, []int{1}) {
		t.Errorf("reloaded key %v", k)
	}

	db.run("DETACH DATABASE extra")
}

func TestAppliesUpdatesDeletesAndInserts(t *testing.T) {
	db := newTempDB(t, "edit-apply")
	db.run("CREATE TABLE lq_edit_t (id INTEGER PRIMARY KEY, name TEXT NOT NULL DEFAULT 'none', n INT DEFAULT 5)")
	db.run("INSERT INTO lq_edit_t (name, n) VALUES ('a', 1), ('b', 2), ('c', 3)")
	tg := db.target("SELECT id, name, n, n * 2 FROM lq_edit_t")
	r := db.mustApply(tg,
		update(key(s("1")), set(1, s("a'2\nline")), set(2, nil)),
		del(key(s("2"))),
		insert(set(1, s("d"))),
		insert(),
	)
	if r.Updated != 1 || r.Deleted != 1 || r.Inserted != 2 || r.InTransaction || db.s.TxState().InTransaction {
		t.Errorf("%+v", r)
	}
	want := texts(
		[]string{"1", "a'2\nline", "<nil>"},
		[]string{"3", "c", "3"},
		[]string{"4", "d", "5"},
		[]string{"5", "none", "5"},
	)
	if got := db.rows("SELECT id, name, n FROM lq_edit_t ORDER BY id"); !reflect.DeepEqual(got, want) {
		t.Errorf("rows %v", got)
	}
	// Changing the key itself.
	db.mustApply(tg, update(key(s("5")), set(0, s("50"))))
	if got := deref(db.scalar("SELECT name FROM lq_edit_t WHERE id = 50")); got != "none" {
		t.Errorf("moved row %q", got)
	}
	// A column that is not in the table.
	if e := db.applyErr(tg, update(key(s("1")), set(3, s("1")))); e.Kind != apperr.Invalid {
		t.Errorf("%+v", e)
	}

	// A table without a key, edited through rowid.
	db.run("CREATE TABLE lq_edit_nk (x INT, y TEXT)")
	db.run("INSERT INTO lq_edit_nk VALUES (1, 'same'), (2, 'same')")
	tg = db.target("SELECT rowid, x, y FROM lq_edit_nk")
	db.mustApply(tg, update(key(s("2")), set(2, s("other"))), del(key(s("1"))))
	if got := db.rows("SELECT rowid, x, y FROM lq_edit_nk"); !reflect.DeepEqual(got, texts([]string{"2", "2", "other"})) {
		t.Errorf("rows %v", got)
	}
}

func TestRoundTripsDisplayedValues(t *testing.T) {
	db := newTempDB(t, "edit-roundtrip")
	db.run("CREATE TABLE lq_edit_types (id INTEGER PRIMARY KEY, i INTEGER, bi BIGINT, r REAL, " +
		"d DOUBLE, num NUMERIC(10,2), dec DECIMAL(20,6), b BOOLEAN, dt DATE, ts DATETIME, " +
		"tz TIMESTAMP WITH TIME ZONE, t TEXT, vc VARCHAR(40), bl BLOB, u, nu TEXT)")
	db.run("INSERT INTO lq_edit_types VALUES (1, -42, 9223372036854775807, 2.5, 0.30000000000000004, " +
		"12.5, 1234567.125, 1, '2024-02-29', '2024-05-01 13:45:00.123456', " +
		"'2024-05-01T13:45:00.123+02:00', 'it''s \"q\"' || char(10) || 'line 2', 'olá', " +
		"x'00FF10', 7, NULL)")
	db.run("INSERT INTO lq_edit_types VALUES (2, 0, -9223372036854775808, 1e300, -1.5e-7, " +
		"100, -0.5, 0, '1999-12-31', '2000-01-01 00:00:00', '2000-01-01T00:00:00Z', '', " +
		"'42', x'', 2.5, 'x')")
	db.run("INSERT INTO lq_edit_types VALUES (3, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, " +
		"NULL, NULL, NULL, NULL, NULL, 'text in untyped', NULL)")
	typed := "SELECT * FROM lq_edit_types ORDER BY id"
	classes := "SELECT id, typeof(i), typeof(bi), typeof(r), typeof(d), typeof(num), " +
		"typeof(dec), typeof(b), typeof(dt), typeof(ts), typeof(tz), typeof(t), " +
		"typeof(vc), typeof(bl), typeof(u), typeof(nu) FROM lq_edit_types ORDER BY id"
	before := db.run(typed)
	classesBefore := db.rows(classes)
	tg := before.Editable
	if tg == nil || !reflect.DeepEqual(tg.Key, []int{0}) {
		t.Fatalf("%+v", before.ReadOnlyReason)
	}

	// Write every displayed value back, keys included.
	var changes []model.RowChange
	for _, row := range before.Rows {
		var values []model.CellValue
		for i, v := range row {
			values = append(values, set(i, v))
		}
		changes = append(changes, update(key(row[0]), values...))
	}
	if r := db.mustApply(tg, changes...); r.Updated != 3 {
		t.Errorf("%+v", r)
	}
	if got := db.rows(typed); !reflect.DeepEqual(got, before.Rows) {
		t.Errorf("values changed\n%v\n%v", got, before.Rows)
	}
	if got := db.rows(classes); !reflect.DeepEqual(got, classesBefore) {
		t.Errorf("storage classes changed\n%v\n%v", got, classesBefore)
	}

	// Values typed in the grid.
	db.mustApply(tg, update(key(s("3")),
		set(1, s("12")), set(3, s("3")), set(5, s("9.99")), set(7, s("true")), set(13, s("X'CAFE'"))))
	got := db.rows("SELECT typeof(i), r, typeof(r), num, b, hex(bl) FROM lq_edit_types WHERE id = 3")
	if want := texts([]string{"integer", "3.0", "real", "9.99", "1", "CAFE"}); !reflect.DeepEqual(got, want) {
		t.Errorf("typed values %v", got)
	}

	// A preview of a large blob cannot be saved.
	db.run("UPDATE lq_edit_types SET bl = zeroblob(40000) WHERE id = 1")
	preview := db.scalar("SELECT bl FROM lq_edit_types WHERE id = 1")
	e := db.applyErr(tg, update(key(s("1")), set(13, preview)))
	if e.Kind != apperr.Invalid || e.Message != "This value is only a preview and cannot be saved." {
		t.Errorf("%+v", e)
	}
}

func TestFailedChangeRollsBackTheBatch(t *testing.T) {
	db := newTempDB(t, "edit-rollback")
	db.run("CREATE TABLE lq_edit_t (id INTEGER PRIMARY KEY, name TEXT UNIQUE)")
	db.run("INSERT INTO lq_edit_t VALUES (1, 'a'), (2, 'b')")
	tg := db.target("SELECT id, name FROM lq_edit_t")
	before := db.rows("SELECT * FROM lq_edit_t ORDER BY id")

	e := db.applyErr(tg,
		update(key(s("1")), set(1, s("changed"))),
		insert(set(1, s("new"))),
		update(key(s("99")), set(1, s("gone"))),
	)
	if e.Kind != apperr.Database ||
		e.Message != "Row 3 was not saved: 0 rows matched its key (changed or removed by someone else)." {
		t.Errorf("%+v", e)
	}
	if got := db.rows("SELECT * FROM lq_edit_t ORDER BY id"); !reflect.DeepEqual(got, before) {
		t.Errorf("rows %v", got)
	}
	if db.s.TxState().InTransaction {
		t.Error("left a transaction")
	}

	// Server errors keep their code and name the row.
	e = db.applyErr(tg,
		del(key(s("1"))),
		update(key(s("2")), set(1, s("x"))),
		insert(set(1, s("x"))),
	)
	if e.Code != "SQLITE_CONSTRAINT_UNIQUE" || !strings.HasPrefix(e.Message, "Row 3 was not saved: UNIQUE") ||
		e.Position != nil {
		t.Errorf("%+v", e)
	}
	if got := db.rows("SELECT * FROM lq_edit_t ORDER BY id"); !reflect.DeepEqual(got, before) {
		t.Errorf("rows %v", got)
	}

	// The session is still usable.
	db.mustApply(tg, del(key(s("2"))))
	if got := deref(db.scalar("SELECT count(*) FROM lq_edit_t")); got != "1" {
		t.Errorf("count %s", got)
	}
}

func TestManualCommitKeepsTheTransaction(t *testing.T) {
	db := newTempDB(t, "edit-manual")
	db.run("CREATE TABLE lq_edit_t (id INTEGER PRIMARY KEY, v TEXT)")
	db.run("INSERT INTO lq_edit_t VALUES (1, 'a')")
	tg := db.target("SELECT id, v FROM lq_edit_t")
	if _, err := db.s.SetAutocommit(bg, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.s.EndTransaction(bg, false); err != nil {
		t.Fatal(err)
	}

	r := db.mustApply(tg, insert(set(1, s("b"))))
	if !r.InTransaction || !db.s.TxState().InTransaction {
		t.Error("apply did not keep the transaction")
	}
	if _, err := db.s.EndTransaction(bg, false); err != nil {
		t.Fatal(err)
	}
	if got := deref(db.scalar("SELECT count(*) FROM lq_edit_t")); got != "1" {
		t.Errorf("count %s", got)
	}

	// Inside an open transaction a failed batch undoes only itself.
	db.run("INSERT INTO lq_edit_t VALUES (2, 'mine')")
	e := db.applyErr(tg, update(key(s("1")), set(1, s("z"))), del(key(s("7"))))
	if !strings.HasPrefix(e.Message, "Row 2 was not saved") {
		t.Errorf("%+v", e)
	}
	if !db.s.TxState().InTransaction {
		t.Error("failed batch ended the transaction")
	}
	if got := db.rows("SELECT id, v FROM lq_edit_t ORDER BY id"); !reflect.DeepEqual(got, texts([]string{"1", "a"}, []string{"2", "mine"})) {
		t.Errorf("rows %v", got)
	}
	if r := db.mustApply(tg, update(key(s("1")), set(1, s("z")))); !r.InTransaction {
		t.Error("apply ended the transaction")
	}
	if _, err := db.s.EndTransaction(bg, true); err != nil {
		t.Fatal(err)
	}
	if got := db.rows("SELECT id, v FROM lq_edit_t ORDER BY id"); !reflect.DeepEqual(got, texts([]string{"1", "z"}, []string{"2", "mine"})) {
		t.Errorf("rows %v", got)
	}

	// Autocommit with a transaction the user opened: it stays open.
	if _, err := db.s.SetAutocommit(bg, true); err != nil {
		t.Fatal(err)
	}
	db.run("BEGIN")
	if r := db.mustApply(tg, del(key(s("2")))); !r.InTransaction {
		t.Error("apply ended the user's transaction")
	}
	db.run("ROLLBACK")
	if got := deref(db.scalar("SELECT count(*) FROM lq_edit_t")); got != "2" {
		t.Errorf("count %s", got)
	}
}

func TestEditsNamesThatNeedQuoting(t *testing.T) {
	db := newTempDB(t, "edit-quoting")
	db.run(`CREATE TABLE "lq_edit Mixed Case" ("My Id" INTEGER PRIMARY KEY, "Some ""Value""" TEXT)`)
	db.run(`INSERT INTO "lq_edit Mixed Case" VALUES (1, 'a'), (2, 'b')`)
	tg := db.target(`SELECT "Some ""Value""" AS v, "My Id" FROM "lq_edit Mixed Case" AS "q r"`)
	if tg.Table != "lq_edit Mixed Case" || !reflect.DeepEqual(tg.Key, []int{1}) || colsOf(tg.Columns)[0] != `Some "Value":TEXT` {
		t.Errorf("%+v %q", tg, colsOf(tg.Columns))
	}
	r := db.mustApply(tg,
		update(key(s("1")), set(0, s("A"))),
		del(key(s("2"))),
		insert(set(0, s("c")), set(1, s("10"))),
	)
	if r.Updated != 1 || r.Deleted != 1 || r.Inserted != 1 {
		t.Errorf("%+v", r)
	}
	if got := db.rows(`SELECT * FROM "lq_edit Mixed Case" ORDER BY 1`); !reflect.DeepEqual(got, texts([]string{"1", "A"}, []string{"10", "c"})) {
		t.Errorf("rows %v", got)
	}
}
