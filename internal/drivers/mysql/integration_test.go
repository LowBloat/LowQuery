package mysql

// Tests against a real server. They only run with LQ_MYSQL_HOST set (and
// optionally LQ_MYSQL_PORT, LQ_MYSQL_USER, LQ_MYSQL_PASSWORD, LQ_MYSQL_DB and
// LQ_MYSQL_ENGINE, "mysql" or "mariadb").

import (
	"context"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/model"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func myProfile(t *testing.T) (model.ConnectionProfile, *string) {
	t.Helper()
	host := os.Getenv("LQ_MYSQL_HOST")
	if host == "" {
		t.Skip("LQ_MYSQL_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Name = "test"
	p.Engine = model.MySQL
	if os.Getenv("LQ_MYSQL_ENGINE") == "mariadb" {
		p.Engine = model.MariaDB
	}
	p.Host = host
	p.Port = 3306
	if port, err := strconv.ParseUint(os.Getenv("LQ_MYSQL_PORT"), 10, 16); err == nil {
		p.Port = uint16(port)
	}
	p.User = env("LQ_MYSQL_USER", "root")
	p.Database = env("LQ_MYSQL_DB", "lowquery")
	p.SslMode = model.SslPrefer
	var password *string
	if pw := os.Getenv("LQ_MYSQL_PASSWORD"); pw != "" {
		password = &pw
	}
	return p, password
}

func mySession(t *testing.T) *Session {
	t.Helper()
	p, password := myProfile(t)
	s, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func execMax(t *testing.T, s *Session, sql string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func run(t *testing.T, s *Session, sql string) *model.ExecResult {
	t.Helper()
	return execMax(t, s, sql, 100)
}

// texts shows rows with NULL as "NULL", for comparisons.
func texts(t *testing.T, s *Session, sql string) [][]string {
	t.Helper()
	rows := run(t, s, sql).Rows
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = cells(r)
	}
	return out
}

func first(t *testing.T, s *Session, sql string) string {
	t.Helper()
	rows := texts(t, s, sql)
	if len(rows) == 0 || len(rows[0]) == 0 {
		t.Fatalf("%s: no rows", sql)
	}
	return rows[0][0]
}

func editable(t *testing.T, s *Session, sql string) *model.EditTarget {
	t.Helper()
	r := run(t, s, sql)
	if r.ReadOnlyReason != nil {
		t.Fatalf("%s: %s", sql, *r.ReadOnlyReason)
	}
	if r.Editable == nil {
		t.Fatalf("%s: not editable, no reason", sql)
	}
	return r.Editable
}

func readOnly(t *testing.T, s *Session, sql string) string {
	t.Helper()
	r := run(t, s, sql)
	if r.Editable != nil {
		t.Fatalf("%s: editable", sql)
	}
	if r.ReadOnlyReason == nil {
		t.Fatalf("%s: no reason", sql)
	}
	return *r.ReadOnlyReason
}

func keyOf(values ...string) []*string {
	out := make([]*string, len(values))
	for i, v := range values {
		out[i] = sp(v)
	}
	return out
}

func insertOf(values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpInsert, Values: values}
}

func updateOf(key []*string, values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpUpdate, Key: key, Values: values}
}

func deleteOf(key ...string) model.RowChange {
	return model.RowChange{Op: model.OpDelete, Key: keyOf(key...)}
}

func apply(s *Session, target *model.EditTarget, changes ...model.RowChange) (*model.ApplyResult, error) {
	return s.ApplyChanges(context.Background(), model.ApplyRequest{Target: *target, Changes: changes})
}

func TestMySQLConnectsAndReportsVersion(t *testing.T) {
	s := mySession(t)
	product := "MySQL "
	if s.Engine() == model.MariaDB {
		product = "MariaDB "
	}
	if !strings.HasPrefix(s.ServerVersion(), product) {
		t.Errorf("version %q", s.ServerVersion())
	}
	if s.CurrentUser() == nil {
		t.Error("no current user")
	}
	p, _ := myProfile(t)
	if s.CurrentSchema() == nil || *s.CurrentSchema() != p.Database {
		t.Errorf("schema %v", strOrNil(s.CurrentSchema()))
	}
	if st := s.TxState(); !st.Autocommit || st.InTransaction {
		t.Errorf("state %+v", st)
	}

	p.SslMode = model.SslRequire
	_, err := Connect(context.Background(), p, model.Str("wrong password"))
	if e := apperr.From(err); e == nil || e.Kind != apperr.Connection || e.Code != "1045 (28000)" {
		t.Errorf("wrong password: %+v", e)
	}
}

func TestMySQLFormatsValuesExactly(t *testing.T) {
	s := mySession(t)
	run(t, s, "SET SESSION sql_mode = ''")
	run(t, s, `CREATE TEMPORARY TABLE lq_types (d DECIMAL(30,9), u BIGINT UNSIGNED, dt DATETIME(6),
             j JSON, b BLOB, vb VARBINARY(4), n INT, bt BIT(5), e ENUM('x','y'), f DOUBLE,
             z DATETIME, t VARCHAR(10))`)
	r := run(t, s, `INSERT INTO lq_types VALUES (12345678901234567890.123456789, 18446744073709551615,
             '2024-05-01 13:45:00.123456', '{"a": 1}', x'00FF10', x'CAFE', NULL, b'10101', 'y',
             1.5, '0000-00-00 00:00:00', 'ação')`)
	if r.RowsAffected == nil || *r.RowsAffected != 1 {
		t.Errorf("affected %v", r.RowsAffected)
	}
	r = run(t, s, "SELECT * FROM lq_types")
	want := []string{"12345678901234567890.123456789", "18446744073709551615", "2024-05-01 13:45:00.123456",
		`{"a": 1}`, "0x00FF10", "0xCAFE", "NULL", "21", "y", "1.5", "0000-00-00 00:00:00", "ação"}
	if got := cells(r.Rows[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("row:\n got %q\nwant %q", got, want)
	}
	cols := r.Columns
	if cols[0].Kind != model.KindNumber || cols[1].TypeName != "BIGINT UNSIGNED" ||
		cols[2].Kind != model.KindTemporal || cols[4].Kind != model.KindBinary || cols[11].Kind != model.KindText {
		t.Errorf("columns: %+v", cols)
	}
	if s.Engine() == model.MySQL && cols[3].Kind != model.KindJSON {
		t.Errorf("json kind %q", cols[3].Kind)
	}
}

func TestMySQLLimitsRowsOnTheServer(t *testing.T) {
	s := mySession(t)
	run(t, s, "CREATE TEMPORARY TABLE lq_limit (n INT)")
	values := make([]string, 50)
	for i := range values {
		values[i] = "(" + strconv.Itoa(i+1) + ")"
	}
	run(t, s, "INSERT INTO lq_limit VALUES "+strings.Join(values, ","))

	r := execMax(t, s, "SELECT n FROM lq_limit ORDER BY n", 10)
	if len(r.Rows) != 10 || !r.Truncated {
		t.Errorf("limit 10: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = execMax(t, s, "SELECT n FROM lq_limit", 50)
	if len(r.Rows) != 50 || r.Truncated {
		t.Errorf("limit 50: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}

	// The limit does not leak into the next statements.
	r = execMax(t, s, "UPDATE lq_limit SET n = n + 1", 10)
	if r.RowsAffected == nil || *r.RowsAffected != 50 {
		t.Errorf("update: %v", r.RowsAffected)
	}
	if r := execMax(t, s, "SELECT n FROM lq_limit", 0); len(r.Rows) != 50 {
		t.Errorf("no limit: %d rows", len(r.Rows))
	}
	if got := texts(t, s, "SHOW VARIABLES LIKE 'sql_select_limit'"); got[0][1] != "18446744073709551615" {
		t.Errorf("sql_select_limit %q", got)
	}
}

func TestMySQLReportsErrorsWithPosition(t *testing.T) {
	s := mySession(t)
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT *\nFROMM lq_x", MaxRows: 10})
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Database || e.Code != "1064 (42000)" || e.Position == nil || *e.Position != 9 {
		t.Errorf("syntax error: %+v", e)
	}
	_, err = s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT * FROM lq_no_such_table", MaxRows: 10})
	if e := apperr.From(err); e == nil || e.Code != "1146 (42S02)" {
		t.Errorf("missing table: %+v", e)
	}
	// The session still works.
	if got := first(t, s, "SELECT 1"); got != "1" {
		t.Errorf("after errors: %q", got)
	}
}

func TestMySQLCollectsWarnings(t *testing.T) {
	s := mySession(t)
	r := run(t, s, "SELECT CAST('abc' AS SIGNED)")
	found := false
	for _, n := range r.Notices {
		found = found || strings.HasPrefix(n, "Warning 1292:")
	}
	if !found {
		t.Errorf("notices %q", r.Notices)
	}
	if r := run(t, s, "SELECT 1"); len(r.Notices) != 0 {
		t.Errorf("notices after SELECT 1: %q", r.Notices)
	}
}

func TestMySQLManualTransactions(t *testing.T) {
	s := mySession(t)
	ctx := context.Background()
	run(t, s, "DROP TABLE IF EXISTS lq_tx")
	run(t, s, "CREATE TABLE lq_tx (n INT) ENGINE = InnoDB")

	st, err := s.SetAutocommit(ctx, false)
	if err != nil || st.Autocommit {
		t.Fatalf("autocommit off: %+v %v", st, err)
	}
	if r := run(t, s, "INSERT INTO lq_tx VALUES (1)"); !r.InTransaction {
		t.Error("insert outside a transaction")
	}
	if st, err := s.EndTransaction(ctx, false); err != nil || st.InTransaction {
		t.Fatalf("rollback: %+v %v", st, err)
	}
	if got := first(t, s, "SELECT COUNT(*) FROM lq_tx"); got != "0" {
		t.Errorf("after rollback: %s", got)
	}
	run(t, s, "INSERT INTO lq_tx VALUES (2)")
	if st, err := s.EndTransaction(ctx, true); err != nil || st.InTransaction {
		t.Fatalf("commit: %+v %v", st, err)
	}
	run(t, s, "INSERT INTO lq_tx VALUES (3)")
	// Turning autocommit back on commits pending work.
	if st, err := s.SetAutocommit(ctx, true); err != nil || !st.Autocommit || st.InTransaction {
		t.Fatalf("autocommit on: %+v %v", st, err)
	}
	if got := first(t, s, "SELECT COUNT(*) FROM lq_tx"); got != "2" {
		t.Errorf("after autocommit: %s", got)
	}

	// Explicit transaction in autocommit mode.
	if !run(t, s, "START TRANSACTION").InTransaction || !run(t, s, "DELETE FROM lq_tx").InTransaction ||
		run(t, s, "ROLLBACK").InTransaction {
		t.Error("explicit transaction state")
	}
	if got := first(t, s, "SELECT COUNT(*) FROM lq_tx"); got != "2" {
		t.Errorf("after explicit rollback: %s", got)
	}
	run(t, s, "DROP TABLE lq_tx")
}

func checkCancelled(t *testing.T, s *Session, err error, started time.Time) {
	t.Helper()
	if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
		t.Errorf("error %+v", e)
	}
	if time.Since(started) > 15*time.Second {
		t.Error("cancel took too long")
	}
	if got := first(t, s, "SELECT 2"); got != "2" {
		t.Errorf("after cancel: %q", got)
	}
}

func TestMySQLCancelsARunningQuery(t *testing.T) {
	s := mySession(t)
	started := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT SLEEP(30)", MaxRows: 10})
		done <- err
	}()
	time.Sleep(time.Second)
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		checkCancelled(t, s, err, started)
	case <-time.After(20 * time.Second):
		t.Fatal("the query was not cancelled")
	}
}

func TestMySQLContextCancelsQuery(t *testing.T) {
	s := mySession(t)
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := s.Execute(ctx, model.ExecRequest{SQL: "SELECT SLEEP(30)", MaxRows: 10})
	checkCancelled(t, s, err, started)
}

func TestMySQLStream(t *testing.T) {
	s := mySession(t)
	sink := make(chan drivers.StreamEvent, 10)
	// MySQL stops recursive CTEs at 1000 rows by default: digits instead.
	total, err := s.Stream(context.Background(), `WITH d (n) AS (SELECT 0 UNION ALL SELECT 1 UNION ALL SELECT 2
		UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7
		UNION ALL SELECT 8 UNION ALL SELECT 9)
		SELECT n, CASE WHEN n = 1 THEN UNHEX(REPEAT('AB', 40000)) END
		FROM (SELECT a.n + 10 * b.n + 100 * c.n + 1000 * e.n + 1 AS n FROM d a, d b, d c, d e) x
		WHERE n <= 1234 ORDER BY n`, sink)
	close(sink)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1234 {
		t.Errorf("total %d", total)
	}
	var events []drivers.StreamEvent
	for ev := range sink {
		events = append(events, ev)
	}
	if len(events) != 4 || len(events[0].Columns) != 2 || len(events[1].Rows) != drivers.StreamBatch ||
		len(events[3].Rows) != 234 {
		t.Fatalf("events: %d", len(events))
	}
	if v := *events[1].Rows[0][1]; len(v) != 2+80000 || strings.Contains(v, "…") {
		t.Errorf("binary value not in full: %d characters", len(v))
	}
	if _, err := s.Stream(context.Background(), "DO 1", make(chan drivers.StreamEvent, 1)); kindOf(err) != apperr.Invalid {
		t.Errorf("statement without rows: %v", err)
	}
}

func isSystem(names []string) bool {
	for _, n := range names {
		if !isSystemSchema(n) {
			return false
		}
	}
	return true
}

func TestMySQLListsMetadata(t *testing.T) {
	s := mySession(t)
	ctx := context.Background()
	db := *s.CurrentSchema()
	for _, sql := range []string{
		"DROP VIEW IF EXISTS lq_meta_v",
		"DROP TABLE IF EXISTS lq_meta_t",
		"DROP PROCEDURE IF EXISTS lq_meta_p",
		"DROP FUNCTION IF EXISTS lq_meta_f",
		"CREATE TABLE lq_meta_t (id INT NOT NULL PRIMARY KEY, name VARCHAR(20) NULL)",
		"CREATE VIEW lq_meta_v AS SELECT id FROM lq_meta_t",
		"CREATE PROCEDURE lq_meta_p() SELECT 1",
		"CREATE FUNCTION lq_meta_f() RETURNS INT DETERMINISTIC RETURN 1",
	} {
		run(t, s, sql)
	}
	mariadb := s.Engine() == model.MariaDB
	if mariadb {
		run(t, s, "CREATE OR REPLACE SEQUENCE lq_meta_s")
	}

	schemas, err := s.ListSchemas(ctx)
	if err != nil || len(schemas) == 0 || schemas[0] != db {
		t.Fatalf("schemas: %q %v", schemas, err)
	}
	firstSystem := -1
	for i, n := range schemas {
		if isSystemSchema(n) {
			firstSystem = i
			break
		}
	}
	if firstSystem < 0 || !isSystem(schemas[firstSystem:]) {
		t.Errorf("system schemas not last: %q", schemas)
	}

	objects, err := s.ListObjects(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	kind := func(name string) string {
		for _, o := range objects {
			if o.Name == name {
				return o.Kind
			}
		}
		return ""
	}
	for name, want := range map[string]string{
		"lq_meta_t": "table", "lq_meta_v": "view", "lq_meta_p": "procedure", "lq_meta_f": "function",
	} {
		if got := kind(name); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if mariadb && kind("lq_meta_s") != "sequence" {
		t.Errorf("sequence: %q", kind("lq_meta_s"))
	}

	cols, err := s.ListColumns(ctx, db, "lq_meta_t")
	if err != nil || len(cols) != 2 {
		t.Fatalf("columns: %+v %v", cols, err)
	}
	// MariaDB keeps the display width: int(11).
	if cols[0].Name != "id" || !strings.HasPrefix(cols[0].TypeName, "int") || !cols[0].PrimaryKey || cols[0].Nullable {
		t.Errorf("id: %+v", cols[0])
	}
	if cols[1].TypeName != "varchar(20)" || cols[1].PrimaryKey || !cols[1].Nullable {
		t.Errorf("name: %+v", cols[1])
	}

	// CALL: rows of the first result set plus the affected rows.
	r := run(t, s, "CALL lq_meta_p()")
	if len(r.Rows) == 0 || *r.Rows[0][0] != "1" || r.RowsAffected == nil {
		t.Errorf("call: %+v", r)
	}
}

func TestMySQLDetectsEditableResults(t *testing.T) {
	s := mySession(t)
	db := *s.CurrentSchema()
	for _, sql := range []string{
		"DROP VIEW IF EXISTS lq_edit_v",
		"DROP TABLE IF EXISTS lq_edit_a, lq_edit_b, lq_edit_nokey, lq_edit_uk",
		"CREATE TABLE lq_edit_a (id INT NOT NULL PRIMARY KEY, name VARCHAR(20), b_id INT)",
		"CREATE TABLE lq_edit_b (id INT NOT NULL PRIMARY KEY, label VARCHAR(20))",
		"CREATE TABLE lq_edit_nokey (n INT, m INT)",
		"CREATE TABLE lq_edit_uk (a INT NOT NULL, b INT NOT NULL, c INT, UNIQUE KEY uk (b, a))",
		"CREATE VIEW lq_edit_v AS SELECT id, name FROM lq_edit_a",
	} {
		run(t, s, sql)
	}

	target := editable(t, s, "SELECT id, name, id * 2 AS dbl FROM lq_edit_a")
	if *target.Schema != db || target.Table != "lq_edit_a" || !reflect.DeepEqual(target.Key, []int{0}) {
		t.Errorf("target: %+v", target)
	}
	if c := target.Columns[1]; c == nil || c.Name != "name" || c.TypeName != "varchar(20)" || target.Columns[2] != nil {
		t.Errorf("columns: %+v", target.Columns)
	}
	target = editable(t, s, "SELECT name AS n, x.id FROM lq_edit_a x WHERE 1 = 0")
	if !reflect.DeepEqual(target.Key, []int{1}) || target.Columns[0].Name != "name" {
		t.Errorf("alias: %+v", target)
	}
	if target := editable(t, s, "SELECT c, a, b FROM lq_edit_uk"); !reflect.DeepEqual(target.Key, []int{2, 1}) {
		t.Errorf("unique key: %v", target.Key)
	}

	for sql, want := range map[string]string{
		"SELECT a.id, b.label FROM lq_edit_a a JOIN lq_edit_b b ON b.id = a.b_id": severalTabs,
		"SELECT a.id, b.id FROM lq_edit_a a JOIN lq_edit_a b ON a.id = b.id":      severalTabs,
		"SELECT * FROM lq_edit_nokey":                                             "Read-only: table lq_edit_nokey has no primary key.",
		"SELECT name FROM lq_edit_a":                                              "Read-only: add the primary key columns (id) to the query to edit rows.",
		"SELECT COUNT(*) FROM lq_edit_a":                                          notATable,
		"SELECT id FROM lq_edit_a UNION SELECT id FROM lq_edit_b":                 notATable,
	} {
		if got := readOnly(t, s, sql); got != want {
			t.Errorf("%s: %q", sql, got)
		}
	}
	readOnly(t, s, "SHOW TABLES")
	// A view is read-only, unless the server names its base table.
	r := run(t, s, "SELECT * FROM lq_edit_v")
	if r.Editable != nil {
		if r.Editable.Table != "lq_edit_a" {
			t.Errorf("view target: %+v", r.Editable)
		}
	} else if strOrNil(r.ReadOnlyReason) != notATable {
		t.Errorf("view: %s", strOrNil(r.ReadOnlyReason))
	}
	if r := run(t, s, "UPDATE lq_edit_a SET name = name"); r.Editable != nil || r.ReadOnlyReason != nil {
		t.Errorf("update: %+v", r)
	}

	// DDL clears the cached catalog.
	run(t, s, "ALTER TABLE lq_edit_nokey ADD PRIMARY KEY (n)")
	if target := editable(t, s, "SELECT m, n FROM lq_edit_nokey"); !reflect.DeepEqual(target.Key, []int{1}) {
		t.Errorf("after ALTER: %v", target.Key)
	}

	run(t, s, "DROP VIEW lq_edit_v")
	run(t, s, "DROP TABLE lq_edit_a, lq_edit_b, lq_edit_nokey, lq_edit_uk")
}

func TestMySQLRoundTripsEveryType(t *testing.T) {
	s := mySession(t)
	run(t, s, "DROP TABLE IF EXISTS lq_edit_types")
	run(t, s, `CREATE TABLE lq_edit_types (id INT AUTO_INCREMENT PRIMARY KEY, d DECIMAL(30,9),
             i BIGINT, u BIGINT UNSIGNED, f DOUBLE, fl FLOAT, b BOOLEAN, dt DATE,
             ts DATETIME(6), tz TIMESTAMP(3) NULL, tm TIME(6), y YEAR, txt TEXT,
             vc VARCHAR(100), bin VARBINARY(16), bl BLOB, bt BIT(5), j JSON,
             e ENUM('x','y'), n VARCHAR(5) NULL) DEFAULT CHARSET = utf8mb4`)
	target := editable(t, s, "SELECT * FROM lq_edit_types")
	if c := target.Columns[14]; c == nil || c.TypeName != "varbinary(16)" {
		t.Errorf("bin column: %+v", c)
	}

	expected := []*string{
		sp("12345678901234567890.123456789"),
		sp("-9223372036854775808"),
		sp("18446744073709551615"),
		sp("-1234.5678"),
		sp("1.5"),
		sp("1"),
		sp("2024-02-29"),
		sp("2024-05-01 13:45:00.123456"),
		sp("2024-05-01 13:45:00.120"),
		sp("-12:34:56.789000"),
		sp("2024"),
		sp("it's \"quoted\"\nline 2 \\ back"),
		sp("ação 😀"),
		sp("0x00FF10CA"),
		sp("0xDEADBEEF"),
		sp("21"),
		sp(`{"a": 1, "b": [true, null]}`),
		sp("y"),
		nil,
	}
	values := make([]model.CellValue, len(expected))
	for i, v := range expected {
		values[i] = cv(i+1, v)
	}
	r, err := apply(s, target, insertOf(values...))
	if err != nil || r.Inserted != 1 || r.InTransaction {
		t.Fatalf("insert: %+v %v", r, err)
	}

	rows := run(t, s, "SELECT * FROM lq_edit_types").Rows
	if got, want := cells(rows[0][1:]), cells(expected); !reflect.DeepEqual(got, want) {
		t.Errorf("values:\n got %q\nwant %q", got, want)
	}

	// Every column saved with its own displayed text stays identical
	// (nothing changes, so the server reports 0 affected rows).
	id := *rows[0][0]
	same := make([]model.CellValue, 0, len(rows[0])-1)
	for i := 1; i < len(rows[0]); i++ {
		same = append(same, cv(i, rows[0][i]))
	}
	r, err = apply(s, target, updateOf(keyOf(id), same...))
	if err != nil || r.Updated != 1 {
		t.Fatalf("same values: %+v %v", r, err)
	}
	before := make([][]string, len(rows))
	for i, row := range rows {
		before[i] = cells(row)
	}
	if got := texts(t, s, "SELECT * FROM lq_edit_types"); !reflect.DeepEqual(got, before) {
		t.Errorf("after saving the same values:\n got %q\nwant %q", got, before)
	}

	// Changed values, committed for other sessions too.
	r, err = apply(s, target, updateOf(keyOf(id), cv(15, sp("0x")), cv(16, sp("2")), cv(19, sp("ok")), cv(6, nil)))
	if err != nil || r.Updated != 1 || r.InTransaction {
		t.Fatalf("changes: %+v %v", r, err)
	}
	other := mySession(t)
	if got := texts(t, other, "SELECT bl, bt, n, b FROM lq_edit_types"); !reflect.DeepEqual(got[0],
		[]string{"0x", "2", "ok", "NULL"}) {
		t.Errorf("seen from another session: %q", got)
	}

	r, err = apply(s, target, insertOf(), deleteOf(id))
	if err != nil || r.Inserted != 1 || r.Deleted != 1 {
		t.Fatalf("insert and delete: %+v %v", r, err)
	}
	got := texts(t, other, "SELECT id, e, n FROM lq_edit_types")
	if len(got) != 1 || got[0][0] == id {
		t.Errorf("rows: %q", got)
	}
	run(t, s, "DROP TABLE lq_edit_types")
}

func TestMySQLFailedChangesRollBack(t *testing.T) {
	s := mySession(t)
	run(t, s, "DROP TABLE IF EXISTS lq_edit_rb")
	run(t, s, "CREATE TABLE lq_edit_rb (id INT PRIMARY KEY, v VARCHAR(10), bl BLOB) ENGINE = InnoDB")
	run(t, s, "INSERT INTO lq_edit_rb VALUES (1, 'a', NULL), (2, 'b', NULL)")
	target := editable(t, s, "SELECT id, v, bl FROM lq_edit_rb")
	before := texts(t, s, "SELECT * FROM lq_edit_rb ORDER BY id")

	_, err := apply(s, target,
		updateOf(keyOf("1"), cv(1, sp("changed"))),
		deleteOf("2"),
		updateOf(keyOf("999"), cv(1, sp("x"))))
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Database ||
		e.Message != "Row 3 was not saved: 0 rows matched its key (changed or removed by someone else)." {
		t.Fatalf("no match: %+v", e)
	}
	if got := texts(t, s, "SELECT * FROM lq_edit_rb ORDER BY id"); !reflect.DeepEqual(got, before) {
		t.Errorf("not rolled back: %q", got)
	}
	if s.TxState().InTransaction {
		t.Error("transaction left open")
	}

	// Server errors keep their code.
	_, err = apply(s, target, deleteOf("1"), insertOf(cv(0, sp("2"))))
	if e := apperr.From(err); e == nil || e.Code != "1062 (23000)" || e.Detail != "Row 2 was not saved." {
		t.Errorf("duplicate: %+v", e)
	}
	if got := texts(t, s, "SELECT * FROM lq_edit_rb ORDER BY id"); !reflect.DeepEqual(got, before) {
		t.Errorf("not rolled back after duplicate: %q", got)
	}

	// Previews never reach the server.
	_, err = apply(s, target, updateOf(keyOf("1"), cv(2, sp("0x0000… (40000 bytes)"))))
	if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid || e.Message != previewMsg {
		t.Errorf("preview: %+v", e)
	}
	if got := first(t, s, "SELECT 1"); got != "1" {
		t.Errorf("after: %q", got)
	}
	run(t, s, "DROP TABLE lq_edit_rb")
}

func TestMySQLJoinsTheManualTransaction(t *testing.T) {
	s := mySession(t)
	ctx := context.Background()
	run(t, s, "DROP TABLE IF EXISTS lq_edit_tx")
	run(t, s, "CREATE TABLE lq_edit_tx (id INT PRIMARY KEY) ENGINE = InnoDB")
	target := editable(t, s, "SELECT id FROM lq_edit_tx")
	insert := func(id string) model.RowChange { return insertOf(cv(0, sp(id))) }
	ids := func(sql string) []string {
		var out []string
		for _, r := range texts(t, s, sql) {
			out = append(out, r[0])
		}
		return out
	}

	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	run(t, s, "INSERT INTO lq_edit_tx VALUES (10)")
	if r, err := apply(s, target, insert("11")); err != nil || !r.InTransaction {
		t.Fatalf("apply: %+v %v", r, err)
	}
	// A failure undoes only this batch; the transaction stays open.
	_, err := apply(s, target, insert("12"), deleteOf("999"))
	if kindOf(err) != apperr.Database || !s.TxState().InTransaction {
		t.Fatalf("failed batch: %v, %+v", err, s.TxState())
	}
	if got := ids("SELECT id FROM lq_edit_tx ORDER BY id"); !reflect.DeepEqual(got, []string{"10", "11"}) {
		t.Errorf("ids %q", got)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := ids("SELECT id FROM lq_edit_tx"); len(got) != 0 {
		t.Errorf("after rollback: %q", got)
	}

	// First statement of a manual transaction.
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}
	if r, err := apply(s, target, insert("13")); err != nil || !r.InTransaction {
		t.Fatalf("first statement: %+v %v", r, err)
	}
	if _, err := s.EndTransaction(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(ctx, true); err != nil {
		t.Fatal(err)
	}

	// An explicit transaction in autocommit mode is joined, not committed.
	run(t, s, "START TRANSACTION")
	if r, err := apply(s, target, insert("14")); err != nil || !r.InTransaction {
		t.Fatalf("explicit transaction: %+v %v", r, err)
	}
	run(t, s, "ROLLBACK")
	if got := ids("SELECT id FROM lq_edit_tx"); !reflect.DeepEqual(got, []string{"13"}) {
		t.Errorf("ids %q", got)
	}
	run(t, s, "DROP TABLE lq_edit_tx")
}

func TestMySQLEditsNamesThatNeedQuoting(t *testing.T) {
	s := mySession(t)
	run(t, s, "DROP TABLE IF EXISTS `lq_edit_Mixed Case`")
	run(t, s, "CREATE TABLE `lq_edit_Mixed Case` (`Order Id` INT NOT NULL PRIMARY KEY, `Some Name` VARCHAR(20))")
	run(t, s, "INSERT INTO `lq_edit_Mixed Case` VALUES (1, 'one')")
	target := editable(t, s, "SELECT `Some Name` AS label, `Order Id` FROM `lq_edit_Mixed Case`")
	if !strings.EqualFold(target.Table, "lq_edit_Mixed Case") || !reflect.DeepEqual(target.Key, []int{1}) ||
		target.Columns[0].Name != "Some Name" {
		t.Errorf("target: %+v", target)
	}

	r, err := apply(s, target,
		updateOf(keyOf("1"), cv(0, sp("uno")), cv(1, sp("5"))),
		insertOf(cv(1, sp("2")), cv(0, sp("two"))))
	if err != nil || r.Updated != 1 || r.Inserted != 1 {
		t.Fatalf("apply: %+v %v", r, err)
	}
	if got := texts(t, s, "SELECT * FROM `lq_edit_Mixed Case` ORDER BY 1"); !reflect.DeepEqual(got,
		[][]string{{"2", "two"}, {"5", "uno"}}) {
		t.Errorf("rows %q", got)
	}
	if r, err := apply(s, target, deleteOf("5")); err != nil || r.Deleted != 1 {
		t.Fatalf("delete: %+v %v", r, err)
	}
	run(t, s, "DROP TABLE `lq_edit_Mixed Case`")
}

func TestMySQLResultViewSQL(t *testing.T) {
	fixtures.CheckView(t, mySession(t), "mysql")
}

func TestMySQLDDLSQL(t *testing.T) {
	s := mySession(t)
	p, _ := myProfile(t)
	fixtures.CheckDDL(t, s, "mysql", p.Database)
}
