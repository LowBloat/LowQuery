package sqlite

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/model"
)

var bg = context.Background()

func profile(path string, create bool) model.ConnectionProfile {
	p := model.DefaultProfile()
	p.Engine = model.SQLite
	p.Database = path
	p.CreateFile = create
	return p
}

type tempDB struct {
	t   *testing.T
	dir string
	s   *Session
}

// newTempDB opens a new database file in a test directory; the session is
// closed before the directory is removed.
func newTempDB(t *testing.T, name string) *tempDB {
	t.Helper()
	dir := tempDir(t)
	s, err := Connect(bg, profile(filepath.Join(dir, name+".db"), true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &tempDB{t: t, dir: dir, s: s}
}

// tempDir is t.TempDir without failing the test when the folder cannot be
// removed: on Windows an antivirus may still hold a database file that was
// just closed.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lq-sqlite-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for range 20 {
			if os.RemoveAll(dir) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	return dir
}

func (db *tempDB) run(sql string) *model.ExecResult {
	db.t.Helper()
	return db.runLimit(sql, 0)
}

func (db *tempDB) runLimit(sql string, maxRows int) *model.ExecResult {
	db.t.Helper()
	r, err := db.tryRun(sql, maxRows)
	if err != nil {
		db.t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func (db *tempDB) tryRun(sql string, maxRows int) (*model.ExecResult, error) {
	return db.s.Execute(bg, model.ExecRequest{SQL: sql, MaxRows: maxRows})
}

func (db *tempDB) fail(sql string) *apperr.Error {
	db.t.Helper()
	_, err := db.tryRun(sql, 0)
	if err == nil {
		db.t.Fatalf("%s: no error", sql)
	}
	var e *apperr.Error
	if !errors.As(err, &e) {
		db.t.Fatalf("%s: %T %v", sql, err, err)
	}
	return e
}

func (db *tempDB) scalar(sql string) *string {
	db.t.Helper()
	return db.run(sql).Rows[0][0]
}

func (db *tempDB) rows(sql string) []model.Row {
	db.t.Helper()
	return db.run(sql).Rows
}

func (db *tempDB) attach(name, alias string) {
	db.t.Helper()
	path := filepath.Join(db.dir, name+".db")
	db.run("ATTACH DATABASE '" + strings.ReplaceAll(path, "'", "''") + "' AS " + alias)
}

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func strs(row model.Row) []string {
	out := make([]string, len(row))
	for i, v := range row {
		out[i] = deref(v)
	}
	return out
}

func texts(rows ...[]string) []model.Row {
	out := make([]model.Row, len(rows))
	for i, r := range rows {
		out[i] = make(model.Row, len(r))
		for j, v := range r {
			if v != "<nil>" {
				out[i][j] = model.Str(v)
			}
		}
	}
	return out
}

func asApp(t *testing.T, err error) *apperr.Error {
	t.Helper()
	var e *apperr.Error
	if !errors.As(err, &e) {
		t.Fatalf("not an app error: %T %v", err, err)
	}
	return e
}

func TestFormatsRealsShortest(t *testing.T) {
	// Variables, so the sum is computed in float64 and not as an exact
	// constant.
	a, b := 0.1, 0.2
	cases := map[float64]string{
		3.0:           "3.0",
		-0.5:          "-0.5",
		a + b:         "0.30000000000000004",
		1e300:         "1.0e+300",
		-1.5e-7:       "-1.5e-7",
		123456789.125: "123456789.125",
		math.Inf(1):   "Inf",
		0.0:           "0.0",
	}
	for v, want := range cases {
		if got := formatReal(v); got != want {
			t.Errorf("formatReal(%v) = %q, want %q", v, got, want)
		}
	}
}

func TestKindsFollowAffinity(t *testing.T) {
	cases := map[string]model.ValueKind{
		"INTEGER":          model.KindNumber,
		"bigint":           model.KindNumber,
		"NUMERIC(10,2)":    model.KindNumber,
		"DOUBLE PRECISION": model.KindNumber,
		"VARCHAR(20)":      model.KindText,
		"DATETIME":         model.KindTemporal,
		"BOOLEAN":          model.KindBool,
		"JSON":             model.KindJSON,
		"BLOB":             model.KindBinary,
		"GEOMETRY":         model.KindOther,
	}
	for decl, want := range cases {
		if got := declaredKind(decl); got != want {
			t.Errorf("declaredKind(%q) = %q, want %q", decl, got, want)
		}
	}
}

func TestNamesResultCodes(t *testing.T) {
	if got := codeName(int(sqlite3.ERROR)); got != "SQLITE_ERROR" {
		t.Error(got)
	}
	if got := codeName(int(sqlite3.CONSTRAINT_UNIQUE)); got != "SQLITE_CONSTRAINT_UNIQUE" {
		t.Error(got)
	}
	if got := codeName(int(sqlite3.IOERR) | 99<<8); got != "SQLITE_IOERR" {
		t.Error(got)
	}
}

func TestBlankStatements(t *testing.T) {
	if !isBlank(" ; -- x\n /* y */ ;") {
		t.Error("comments and semicolons are blank")
	}
	if isBlank("-- x\nselect 1") {
		t.Error("a statement is not blank")
	}
}

func TestFormatsEveryStorageClass(t *testing.T) {
	db := newTempDB(t, "values")
	if !strings.HasPrefix(db.s.ServerVersion(), "SQLite 3.") {
		t.Errorf("version %q", db.s.ServerVersion())
	}
	if got := deref(db.s.CurrentSchema()); got != "main" {
		t.Errorf("schema %q", got)
	}
	db.run("CREATE TABLE v (i INTEGER, r REAL, t TEXT, b BLOB, n NUMERIC, d DATETIME, j JSON, f BOOLEAN)")
	db.run(`INSERT INTO v VALUES (-42, 2.5, 'olá', x'00ff10', 12.50, '2024-05-01 13:45:00', '{"a":1}', 1)`)
	db.run("INSERT INTO v VALUES (NULL, 3, NULL, NULL, NULL, NULL, NULL, NULL)")
	r := db.run("SELECT * FROM v")
	var types []string
	var kinds []model.ValueKind
	for _, c := range r.Columns {
		types = append(types, c.TypeName)
		kinds = append(kinds, c.Kind)
	}
	if want := []string{"INTEGER", "REAL", "TEXT", "BLOB", "NUMERIC", "DATETIME", "JSON", "BOOLEAN"}; !reflect.DeepEqual(types, want) {
		t.Errorf("types %q", types)
	}
	wantKinds := []model.ValueKind{model.KindNumber, model.KindNumber, model.KindText, model.KindBinary,
		model.KindNumber, model.KindTemporal, model.KindJSON, model.KindBool}
	if !reflect.DeepEqual(kinds, wantKinds) {
		t.Errorf("kinds %q", kinds)
	}
	want := []string{"-42", "2.5", "olá", "X'00FF10'", "12.5", "2024-05-01 13:45:00", `{"a":1}`, "1"}
	if got := strs(r.Rows[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("row 0 %q", got)
	}
	// REAL affinity stores 3 as 3.0.
	if got := deref(r.Rows[1][1]); got != "3.0" {
		t.Errorf("real %q", got)
	}
	if r.Rows[1][0] != nil {
		t.Error("NULL expected")
	}

	r = db.run("SELECT 1 + 1 AS a, 0.1 + 0.2, 'x', x'0A', NULL, 1e300, typeof(1)")
	types = nil
	for _, c := range r.Columns {
		types = append(types, c.TypeName)
	}
	if want := []string{"INTEGER", "REAL", "TEXT", "BLOB", "NULL", "REAL", "TEXT"}; !reflect.DeepEqual(types, want) {
		t.Errorf("expression types %q", types)
	}
	if r.Columns[0].Name != "a" || r.Columns[4].Kind != model.KindOther {
		t.Errorf("columns %+v", r.Columns)
	}
	want = []string{"2", "0.30000000000000004", "x", "X'0A'", "<nil>", "1.0e+300", "integer"}
	if got := strs(r.Rows[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("expressions %q", got)
	}

	big := deref(db.scalar("SELECT zeroblob(40000)"))
	suffix := "'… (40000 bytes)"
	if !strings.HasPrefix(big, "X'0000") || !strings.HasSuffix(big, suffix) {
		t.Errorf("big blob %q...", big[:20])
	}
	if len(big) != 2+binaryPreviewBytes*2+len(suffix) {
		t.Errorf("big blob length %d", len(big))
	}
	// In full when the caller asks for it.
	full, err := db.s.Execute(drivers.WithFullValues(bg), model.ExecRequest{SQL: "SELECT zeroblob(40000)"})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(deref(full.Rows[0][0])); got != 2+40000*2+1 {
		t.Errorf("full blob length %d", got)
	}
}

func TestAppliesRowLimit(t *testing.T) {
	db := newTempDB(t, "limit")
	sql := "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 10) SELECT x FROM c"
	r := db.runLimit(sql, 5)
	if len(r.Rows) != 5 || !r.Truncated || deref(r.Rows[4][0]) != "5" {
		t.Errorf("limit 5: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = db.runLimit(sql, 10)
	if len(r.Rows) != 10 || r.Truncated {
		t.Errorf("limit 10: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = db.runLimit(sql, 0)
	if len(r.Rows) != 10 || r.Truncated {
		t.Errorf("no limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
}

func affected(r *model.ExecResult) string {
	if r.RowsAffected == nil {
		return "none"
	}
	return strconv.FormatUint(*r.RowsAffected, 10)
}

func TestReportsRowsAffected(t *testing.T) {
	db := newTempDB(t, "affected")
	r := db.run("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")
	if r.RowsAffected != nil || r.Columns != nil {
		t.Errorf("DDL: %+v", r)
	}
	if got := affected(db.run("INSERT INTO t (v) VALUES ('a'), ('b'), ('c');")); got != "3" {
		t.Errorf("insert %s", got)
	}
	if got := affected(db.run("UPDATE t SET v = 'z' WHERE id > 1")); got != "2" {
		t.Errorf("update %s", got)
	}
	// A DDL right after keeps no stale count.
	if got := affected(db.run("CREATE INDEX t_v ON t (v)")); got != "none" {
		t.Errorf("index %s", got)
	}
	if got := affected(db.run("DELETE FROM t")); got != "3" {
		t.Errorf("delete %s", got)
	}
	// INSERT ... RETURNING returns rows.
	if r := db.run("INSERT INTO t (v) VALUES ('r') RETURNING id, v"); len(r.Rows) != 1 {
		t.Errorf("returning %d rows", len(r.Rows))
	}
	// Comments only: nothing to do.
	if r := db.run("-- nothing\n;"); r.Columns != nil {
		t.Error("comments returned columns")
	}
	// Trigger bodies arrive as one statement.
	db.run("CREATE TABLE log (msg TEXT)")
	db.run("CREATE TRIGGER t_ins AFTER INSERT ON t BEGIN\n  INSERT INTO log VALUES (new.v);\n  INSERT INTO log VALUES ('again');\nEND;")
	db.run("INSERT INTO t (v) VALUES ('x')")
	if got := deref(db.scalar("SELECT count(*) FROM log")); got != "2" {
		t.Errorf("trigger ran %s times", got)
	}
}

func TestMapsErrors(t *testing.T) {
	db := newTempDB(t, "errors")
	e := db.fail("SELEC 1")
	if e.Kind != apperr.Database || e.Code != "SQLITE_ERROR" || e.Position == nil || *e.Position != 0 ||
		!strings.Contains(e.Message, "syntax error") {
		t.Errorf("syntax error: %+v", e)
	}
	// Character offset, not bytes: 'ção' has multibyte characters.
	if e := db.fail("SELECT 'ção', FROM t"); e.Position == nil || *e.Position != 14 {
		t.Errorf("position: %+v", e)
	}
	if e := db.fail("SELECT * FROM missing"); e.Code != "SQLITE_ERROR" || !strings.Contains(e.Message, "no such table") {
		t.Errorf("missing table: %+v", e)
	}

	db.run("CREATE TABLE u (k TEXT UNIQUE)")
	db.run("INSERT INTO u VALUES ('a')")
	if e := db.fail("INSERT INTO u VALUES ('a')"); e.Code != "SQLITE_CONSTRAINT_UNIQUE" || e.Kind != apperr.Database {
		t.Errorf("unique: %+v", e)
	}

	// Foreign keys are enforced.
	db.run("CREATE TABLE p (id INTEGER PRIMARY KEY)")
	db.run("CREATE TABLE c (p INTEGER REFERENCES p (id))")
	if e := db.fail("INSERT INTO c VALUES (7)"); e.Code != "SQLITE_CONSTRAINT_FOREIGNKEY" {
		t.Errorf("foreign key: %+v", e)
	}

	if e := db.fail("SELECT 1; SELECT 2"); e.Kind != apperr.Invalid {
		t.Errorf("two statements: %+v", e)
	}
	// A syntax error in a second statement points into the whole text.
	if e := db.fail("SELECT 1; SELEC 2"); e.Position == nil || *e.Position != 10 {
		t.Errorf("tail position: %+v", e)
	}
}

func TestManualTransactions(t *testing.T) {
	db := newTempDB(t, "manual")
	db.run("CREATE TABLE t (v INTEGER)")
	st, err := db.s.SetAutocommit(bg, false)
	if err != nil || st.Autocommit || st.InTransaction {
		t.Fatalf("%+v %v", st, err)
	}

	if r := db.run("INSERT INTO t VALUES (1)"); !r.InTransaction || !db.s.TxState().InTransaction {
		t.Error("insert did not open a transaction")
	}
	if st, _ := db.s.EndTransaction(bg, false); st.InTransaction {
		t.Error("rollback left a transaction")
	}
	r := db.run("SELECT count(*) FROM t")
	if deref(r.Rows[0][0]) != "0" {
		t.Error("rollback kept the row")
	}
	// Reads also open the transaction in manual mode.
	if !r.InTransaction {
		t.Error("read did not open a transaction")
	}

	db.run("INSERT INTO t VALUES (2)")
	if st, _ := db.s.EndTransaction(bg, true); st.InTransaction {
		t.Error("commit left a transaction")
	}
	if got := deref(db.scalar("SELECT count(*) FROM t")); got != "1" {
		t.Errorf("count %s", got)
	}
	if _, err := db.s.EndTransaction(bg, true); err != nil {
		t.Fatal(err)
	}

	// A failing first statement does not leave an empty transaction.
	if e := db.fail("SELEC 1"); e.Code != "SQLITE_ERROR" {
		t.Errorf("%+v", e)
	}
	if db.s.TxState().InTransaction {
		t.Error("failed statement left a transaction")
	}

	// A failing statement inside a transaction keeps earlier work.
	db.run("INSERT INTO t VALUES (3)")
	db.fail("INSERT INTO nope VALUES (1)")
	if !db.s.TxState().InTransaction {
		t.Error("failed statement ended the transaction")
	}

	// COMMIT typed by the user ends it.
	if r := db.run("COMMIT"); r.InTransaction || db.s.TxState().InTransaction {
		t.Error("COMMIT left a transaction")
	}
	if got := deref(db.scalar("SELECT count(*) FROM t")); got != "2" {
		t.Errorf("count %s", got)
	}

	// Back to autocommit commits pending work.
	db.run("INSERT INTO t VALUES (4)")
	st, err = db.s.SetAutocommit(bg, true)
	if err != nil || !st.Autocommit || st.InTransaction {
		t.Fatalf("%+v %v", st, err)
	}
	if got := deref(db.scalar("SELECT count(*) FROM t")); got != "3" {
		t.Errorf("count %s", got)
	}
	if db.s.TxState().InTransaction {
		t.Error("autocommit left a transaction")
	}
}

func TestUserTypedTransactionControl(t *testing.T) {
	db := newTempDB(t, "typed")
	db.run("CREATE TABLE t (v INTEGER)")
	if r := db.run("BEGIN"); !r.InTransaction {
		t.Error("BEGIN")
	}
	db.run("INSERT INTO t VALUES (1)")
	db.run("SAVEPOINT sp")
	db.run("INSERT INTO t VALUES (2)")
	if r := db.run("ROLLBACK TO sp"); !r.InTransaction {
		t.Error("ROLLBACK TO ended the transaction")
	}
	if r := db.run("COMMIT"); r.InTransaction {
		t.Error("COMMIT")
	}
	if got := deref(db.scalar("SELECT count(*) FROM t")); got != "1" {
		t.Errorf("count %s", got)
	}

	db.run("BEGIN")
	db.run("DELETE FROM t")
	if r := db.run("ROLLBACK"); r.InTransaction {
		t.Error("ROLLBACK")
	}
	if got := deref(db.scalar("SELECT count(*) FROM t")); got != "1" {
		t.Errorf("count %s", got)
	}
	if !db.s.TxState().Autocommit {
		t.Error("autocommit changed")
	}
}

const longQuery = "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 1000000000) SELECT count(*) FROM c"

func TestInterruptsLongQuery(t *testing.T) {
	db := newTempDB(t, "cancel")
	done := make(chan error, 1)
	go func() {
		_, err := db.tryRun(longQuery, 0)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	started := time.Now()
	if err := db.s.Cancel(bg); err != nil {
		t.Fatal(err)
	}
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the query was not interrupted")
	}
	e := asApp(t, err)
	if e.Kind != apperr.Cancelled || e.Code != "SQLITE_INTERRUPT" || e.Message != "The statement was cancelled." {
		t.Errorf("%+v", e)
	}
	if time.Since(started) > 5*time.Second {
		t.Error("cancel was slow")
	}
	// The session is usable afterwards.
	if got := deref(db.scalar("SELECT 1")); got != "1" {
		t.Errorf("after cancel: %s", got)
	}
}

func TestContextStopsQuery(t *testing.T) {
	db := newTempDB(t, "ctx")
	ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
	defer cancel()
	_, err := db.s.Execute(ctx, model.ExecRequest{SQL: longQuery})
	if e := asApp(t, err); e.Kind != apperr.Cancelled {
		t.Errorf("%+v", e)
	}
	if got := deref(db.scalar("SELECT 1")); got != "1" {
		t.Errorf("after cancel: %s", got)
	}
}

func TestCreatesFileOnlyWhenAsked(t *testing.T) {
	dir := tempDir(t)
	path := filepath.Join(dir, "create.db")
	_, err := Connect(bg, profile(path, false))
	e := asApp(t, err)
	if e.Kind != apperr.Connection || e.Message != "Database file not found: "+path {
		t.Errorf("%+v", e)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("file was created")
	}

	s, err := Connect(bg, profile(path, true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("file was not created")
	}
	_ = s.Close()
	// An existing file opens without CreateFile.
	s, err = Connect(bg, profile(path, false))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	// A file that is not a database fails at connect time.
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, []byte(strings.Repeat("x", 4096)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Connect(bg, profile(junk, false))
	if e := asApp(t, err); e.Kind != apperr.Connection || e.Code != "SQLITE_NOTADB" {
		t.Errorf("%+v", e)
	}

	_, err = Connect(bg, profile("  ", true))
	if e := asApp(t, err); e.Kind != apperr.Invalid || e.Message != "Choose the database file." {
		t.Errorf("%+v", e)
	}
}

func TestListsMetadata(t *testing.T) {
	db := newTempDB(t, "meta")
	db.run("CREATE TABLE person (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, " +
		"score NUMERIC(10,2), full TEXT GENERATED ALWAYS AS (name || '!') VIRTUAL)")
	db.run("INSERT INTO person (name) VALUES ('a')")
	db.run("CREATE VIEW people AS SELECT name FROM person")
	db.run("CREATE TABLE another (x)")
	db.attach("meta-other", "extra")
	db.run("CREATE TABLE extra.ext (k TEXT, v BLOB, PRIMARY KEY (k, v))")
	db.run("CREATE TEMP TABLE scratch (z)")

	schemas, err := db.s.ListSchemas(bg)
	if err != nil || !reflect.DeepEqual(schemas, []string{"main", "extra", "temp"}) {
		t.Errorf("schemas %q %v", schemas, err)
	}

	objects, err := db.s.ListObjects(bg, "main")
	if err != nil {
		t.Fatal(err)
	}
	// sqlite_sequence is internal and hidden.
	want := []model.DbObject{{Name: "another", Kind: "table"}, {Name: "person", Kind: "table"}, {Name: "people", Kind: "view"}}
	if !reflect.DeepEqual(objects, want) {
		t.Errorf("objects %+v", objects)
	}
	if ext, _ := db.s.ListObjects(bg, "extra"); len(ext) != 1 || ext[0].Name != "ext" {
		t.Errorf("extra %+v", ext)
	}
	if tmp, _ := db.s.ListObjects(bg, "temp"); len(tmp) == 0 || tmp[0].Name != "scratch" {
		t.Errorf("temp %+v", tmp)
	}

	cols, err := db.s.ListColumns(bg, "main", "person")
	if err != nil {
		t.Fatal(err)
	}
	type shape struct {
		name, typ   string
		nullable, k bool
	}
	var got []shape
	for _, c := range cols {
		got = append(got, shape{c.Name, c.TypeName, c.Nullable, c.PrimaryKey})
	}
	wantCols := []shape{
		{"id", "INTEGER", true, true},
		{"name", "TEXT", false, false},
		{"score", "NUMERIC(10,2)", true, false},
		{"full", "TEXT", true, false},
	}
	if !reflect.DeepEqual(got, wantCols) {
		t.Errorf("columns %+v", got)
	}
	cols, _ = db.s.ListColumns(bg, "extra", "ext")
	for _, c := range cols {
		if !c.PrimaryKey {
			t.Errorf("%s is part of the key", c.Name)
		}
	}
	if cols, _ := db.s.ListColumns(bg, "main", "ext"); len(cols) != 0 {
		t.Errorf("main.ext %+v", cols)
	}

	db.run("DETACH DATABASE extra")
}

func TestScriptsObjects(t *testing.T) {
	db := newTempDB(t, "ddl")
	db.run("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);")
	db.run("CREATE INDEX t_v ON t (v)")
	db.run("CREATE TRIGGER t_ins AFTER INSERT ON t BEGIN SELECT 1; END")
	ddl, err := db.s.ObjectDDL(bg, "main", "t", "table")
	if err != nil {
		t.Fatal(err)
	}
	want := "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);\n\n" +
		"CREATE INDEX t_v ON t (v);\n\n" +
		"CREATE TRIGGER t_ins AFTER INSERT ON t BEGIN SELECT 1; END;\n"
	if ddl != want {
		t.Errorf("ddl %q", ddl)
	}
	_, err = db.s.ObjectDDL(bg, "main", "t", "sequence")
	if e := asApp(t, err); e.Kind != apperr.Invalid || e.Message != "LowQuery cannot script a sequence on SQLite." {
		t.Errorf("%+v", e)
	}
}

func TestStreamsRows(t *testing.T) {
	db := newTempDB(t, "stream")
	db.run("CREATE TABLE t (id INTEGER PRIMARY KEY, b BLOB)")
	db.run("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 1201) " +
		"INSERT INTO t SELECT x, CASE x WHEN 1 THEN zeroblob(40000) END FROM c")
	sink := make(chan drivers.StreamEvent, 16)
	total, err := db.s.Stream(bg, "SELECT id, b, 1 + 1 FROM t ORDER BY id", sink)
	close(sink)
	if err != nil || total != 1201 {
		t.Fatalf("%d rows, %v", total, err)
	}
	var events []drivers.StreamEvent
	for ev := range sink {
		events = append(events, ev)
	}
	if len(events) != 4 {
		t.Fatalf("%d events", len(events))
	}
	cols := events[0].Columns
	if len(cols) != 3 || cols[0].TypeName != "INTEGER" || cols[1].Kind != model.KindBinary ||
		cols[2].TypeName != "" || cols[2].Kind != model.KindOther {
		t.Errorf("columns %+v", cols)
	}
	if n := []int{len(events[1].Rows), len(events[2].Rows), len(events[3].Rows)}; !reflect.DeepEqual(n, []int{500, 500, 201}) {
		t.Errorf("batches %v", n)
	}
	// Values in full.
	if got := len(deref(events[1].Rows[0][1])); got != 2+40000*2+1 {
		t.Errorf("blob length %d", got)
	}
	if events[1].Rows[1][1] != nil || deref(events[3].Rows[200][0]) != "1201" {
		t.Error("values")
	}

	_, err = db.s.Stream(bg, "CREATE TABLE x (y)", make(chan drivers.StreamEvent, 1))
	if e := asApp(t, err); e.Kind != apperr.Invalid || e.Message != "The statement returns no rows." {
		t.Errorf("%+v", e)
	}

	// A reader that stops reading cancels the stream.
	ctx, cancel := context.WithCancel(bg)
	stalled := make(chan drivers.StreamEvent)
	go func() {
		<-stalled
		cancel()
	}()
	_, err = db.s.Stream(ctx, "SELECT id FROM t", stalled)
	if e := asApp(t, err); e.Kind != apperr.Cancelled {
		t.Errorf("%+v", e)
	}
	if got := deref(db.scalar("SELECT count(*) FROM t")); got != "1201" {
		t.Errorf("after stream: %s", got)
	}
}

func TestClosedSession(t *testing.T) {
	db := newTempDB(t, "closed")
	if err := db.s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.s.Close(); err != nil {
		t.Fatal(err)
	}
	if e := asApp(t, func() error { _, err := db.tryRun("SELECT 1", 0); return err }()); e.Kind != apperr.Connection {
		t.Errorf("%+v", e)
	}
}

func TestResultViewSQL(t *testing.T) {
	db := newTempDB(t, "view")
	fixtures.CheckView(t, db.s, "sqlite")
}

func TestDDLSQL(t *testing.T) {
	db := newTempDB(t, "ddl-fixtures")
	fixtures.CheckDDL(t, db.s, "sqlite", "main")
}
