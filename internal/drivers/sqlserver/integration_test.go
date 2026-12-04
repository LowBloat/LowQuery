package sqlserver

// Tests against a real server. They only run with LQ_MSSQL_HOST set (and
// optionally LQ_MSSQL_PORT, LQ_MSSQL_USER, LQ_MSSQL_PASSWORD, LQ_MSSQL_DB).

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

func testProfile(t *testing.T) (model.ConnectionProfile, string) {
	t.Helper()
	host := os.Getenv("LQ_MSSQL_HOST")
	if host == "" {
		t.Skip("LQ_MSSQL_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Name = "test"
	p.Engine = model.SQLServer
	p.Host = host
	p.Port = 1433
	if port, err := strconv.ParseUint(os.Getenv("LQ_MSSQL_PORT"), 10, 16); err == nil {
		p.Port = uint16(port)
	}
	p.User = env("LQ_MSSQL_USER", "sa")
	p.Database = env("LQ_MSSQL_DB", "master")
	p.SslMode = model.SslPrefer
	return p, os.Getenv("LQ_MSSQL_PASSWORD")
}

func mssqlSession(t *testing.T) *Session {
	t.Helper()
	p, password := testProfile(t)
	s, err := Connect(context.Background(), p, &password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func run(s *Session, sql string, maxRows int) (*model.ExecResult, error) {
	return s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: maxRows})
}

func exec(t *testing.T, s *Session, sql string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := run(s, sql, maxRows)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

// texts shows rows with NULL as "NULL", for comparisons.
func texts(rows []model.Row) [][]string {
	out := make([][]string, len(rows))
	for i, row := range rows {
		out[i] = make([]string, len(row))
		for j, v := range row {
			if v == nil {
				out[i][j] = "NULL"
			} else {
				out[i][j] = *v
			}
		}
	}
	return out
}

func scalar(t *testing.T, s *Session, sql string) string {
	t.Helper()
	return texts(exec(t, s, sql, 0).Rows)[0][0]
}

func reason(t *testing.T, r *model.ExecResult) string {
	t.Helper()
	if r.Editable != nil {
		t.Fatal("unexpectedly editable")
	}
	if r.ReadOnlyReason == nil {
		t.Fatal("no read-only reason")
	}
	return *r.ReadOnlyReason
}

func apply(s *Session, target *model.EditTarget, changes ...model.RowChange) (*model.ApplyResult, error) {
	return s.ApplyChanges(context.Background(), model.ApplyRequest{Target: *target, Changes: changes})
}

func update(key string, values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpUpdate, Key: []*string{str(key)}, Values: values}
}

func remove(key string) model.RowChange {
	return model.RowChange{Op: model.OpDelete, Key: []*string{str(key)}}
}

func insert(values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpInsert, Values: values}
}

func setAutocommit(t *testing.T, s *Session, on bool) model.TxState {
	t.Helper()
	st, err := s.SetAutocommit(context.Background(), on)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func endTransaction(t *testing.T, s *Session, commit bool) model.TxState {
	t.Helper()
	st, err := s.EndTransaction(context.Background(), commit)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestMssqlSessionInfo(t *testing.T) {
	s := mssqlSession(t)
	if !strings.HasPrefix(s.ServerVersion(), "SQL Server ") {
		t.Errorf("version %q", s.ServerVersion())
	}
	if s.CurrentUser() == nil || s.CurrentSchema() == nil || *s.CurrentSchema() != "dbo" {
		t.Errorf("user %v, schema %v", s.CurrentUser(), s.CurrentSchema())
	}
	p, _ := testProfile(t)
	wrong := "wrong-password"
	_, err := Connect(context.Background(), p, &wrong)
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Connection || e.Code != "Msg 18456, Level 14, State 1" {
		t.Errorf("wrong password: %+v", e)
	}
}

func TestMssqlFormatsValues(t *testing.T) {
	s := mssqlSession(t)
	r := exec(t, s, `SELECT CAST(12345.6789 AS decimal(18,4)), CAST(-0.5 AS numeric(5,2)),
                CAST(123456789.1234 AS money), CAST(-12.5 AS smallmoney),
                CAST(1 AS bit), CAST(0 AS bit),
                CAST('2024-05-01 13:45:30.1234567' AS datetime2(7)),
                CAST('2024-05-01 13:45:30.12' AS datetime2(2)),
                CAST('2024-05-01T13:45:30.123+03:00' AS datetimeoffset(3)),
                CAST('2024-05-01 13:45:30.997' AS datetime),
                CAST('2024-05-01 13:45' AS smalldatetime),
                CAST('2024-05-01' AS date), CAST('13:45:30.5' AS time(1)),
                CAST('6f9619ff-8b86-d011-b42d-00c04fc964ff' AS uniqueidentifier),
                0x0A0BFF, CAST('<a>1</a>' AS xml), N'ação', CAST(NULL AS int),
                CAST(1.5 AS float), CAST(9223372036854775807 AS bigint),
                CAST(255 AS tinyint), CAST(-32768 AS smallint), CAST('x ' AS char(3)),
                CAST(0.1 AS real), CAST(1e20 AS float)`, 0)
	want := []string{
		"12345.6789", "-0.50", "123456789.1234", "-12.5000", "true", "false",
		"2024-05-01 13:45:30.1234567", "2024-05-01 13:45:30.12", "2024-05-01 13:45:30.123 +03:00",
		"2024-05-01 13:45:30.997", "2024-05-01 13:45:00", "2024-05-01", "13:45:30.5",
		"6F9619FF-8B86-D011-B42D-00C04FC964FF", "0x0A0BFF", "<a>1</a>", "ação", "NULL",
		"1.5", "9223372036854775807", "255", "-32768", "x  ", "0.1", "1E+20",
	}
	if got := texts(r.Rows); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("values:\n got %q\nwant %q", got, want)
	}
	kinds := map[int]model.ValueKind{
		0: model.KindNumber, 2: model.KindNumber, 4: model.KindBool, 6: model.KindTemporal,
		8: model.KindTemporal, 13: model.KindText, 14: model.KindBinary, 16: model.KindText,
	}
	for i, k := range kinds {
		if r.Columns[i].Kind != k {
			t.Errorf("column %d kind %q", i, r.Columns[i].Kind)
		}
	}
	if r.Columns[0].TypeName != "decimal" || r.Columns[6].TypeName != "datetime2" {
		t.Errorf("type names %q %q", r.Columns[0].TypeName, r.Columns[6].TypeName)
	}
}

func TestMssqlRowLimit(t *testing.T) {
	s := mssqlSession(t)
	exec(t, s, "CREATE TABLE #lq_limit (id int)", 0)
	r := exec(t, s, "INSERT INTO #lq_limit SELECT TOP (30) 1 FROM sys.all_objects", 0)
	if r.RowsAffected == nil || *r.RowsAffected != 30 {
		t.Errorf("insert: %v", r.RowsAffected)
	}
	if r = exec(t, s, "SELECT * FROM #lq_limit", 10); len(r.Rows) != 10 || !r.Truncated {
		t.Errorf("limited: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	if r = exec(t, s, "SELECT TOP (10) * FROM #lq_limit", 10); len(r.Rows) != 10 || r.Truncated {
		t.Errorf("exactly the limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	// ROWCOUNT was reset: the UPDATE touches every row.
	if r = exec(t, s, "UPDATE #lq_limit SET id = 2", 10); r.RowsAffected == nil || *r.RowsAffected != 30 {
		t.Errorf("update: %v", r.RowsAffected)
	}
	// Not a plain SELECT: limited on the client, rows still all inserted.
	if r = exec(t, s, "SELECT * INTO #lq_copy FROM #lq_limit", 10); r.RowsAffected == nil || *r.RowsAffected != 30 {
		t.Errorf("select into: %v", r.RowsAffected)
	}
	if r = exec(t, s, "EXEC('SELECT * FROM #lq_copy')", 5); len(r.Rows) != 5 || !r.Truncated {
		t.Errorf("exec: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
}

func TestMssqlErrorsAndNotices(t *testing.T) {
	s := mssqlSession(t)
	_, err := run(s, "SELECT 1;\nSELECT * FROM dbo.lq_missing_table", 0)
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Database || e.Code != "Msg 208, Level 16, State 1" ||
		e.Position == nil || *e.Position != 10 {
		t.Errorf("error: %+v", e)
	}
	// The session keeps working.
	if got := scalar(t, s, "SELECT 1"); got != "1" {
		t.Errorf("after error: %s", got)
	}

	// An error before any result set does not hang the session.
	_, err = run(s, "RAISERROR('boom', 16, 1);\nSELECT 1", 0)
	if e := apperr.From(err); e == nil || e.Code != "Msg 50000, Level 16, State 1" || e.Message != "boom" {
		t.Errorf("raiserror: %+v", e)
	}
	if got := scalar(t, s, "SELECT 2"); got != "2" {
		t.Errorf("after raiserror: %s", got)
	}

	// PRINT and low-severity RAISERROR are notices.
	r := exec(t, s, "PRINT 'hello'; RAISERROR('warn %d', 0, 1, 42) WITH NOWAIT; SELECT 3", 0)
	if !reflect.DeepEqual(r.Notices, []string{"hello", "warn 42"}) || !reflect.DeepEqual(texts(r.Rows), [][]string{{"3"}}) {
		t.Errorf("notices %q, rows %q", r.Notices, texts(r.Rows))
	}
	// Many messages do not block the reader.
	r = exec(t, s, "DECLARE @i int = 0; WHILE @i < 200 BEGIN PRINT @i; SET @i += 1 END; SELECT 4", 0)
	if len(r.Notices) != 200 || !reflect.DeepEqual(texts(r.Rows), [][]string{{"4"}}) {
		t.Errorf("%d notices, rows %q", len(r.Notices), texts(r.Rows))
	}
	// A database change is not a notice.
	if r = exec(t, s, "USE master", 0); len(r.Notices) != 0 {
		t.Errorf("notices %q", r.Notices)
	}
	// A single word runs as a batch, not as a procedure call.
	if r = exec(t, s, "sp_who", 0); len(r.Rows) == 0 {
		t.Error("sp_who returned nothing")
	}
}

func TestMssqlManualTransactions(t *testing.T) {
	s := mssqlSession(t)
	exec(t, s, "CREATE TABLE #lq_tx (id int)", 0)

	if st := setAutocommit(t, s, false); st.Autocommit || st.InTransaction {
		t.Errorf("manual: %+v", st)
	}
	if r := exec(t, s, "INSERT INTO #lq_tx VALUES (1)", 0); !r.InTransaction {
		t.Error("insert not in a transaction")
	}
	if st := endTransaction(t, s, false); st.InTransaction {
		t.Errorf("rollback: %+v", st)
	}
	if got := scalar(t, s, "SELECT COUNT(*) FROM #lq_tx"); got != "0" {
		t.Errorf("count after rollback %s", got)
	}

	exec(t, s, "INSERT INTO #lq_tx VALUES (2)", 0)
	if st := endTransaction(t, s, true); st.InTransaction {
		t.Errorf("commit: %+v", st)
	}

	exec(t, s, "INSERT INTO #lq_tx VALUES (3)", 0)
	if !s.TxState().InTransaction {
		t.Error("no transaction")
	}
	// Back to autocommit commits pending work.
	if st := setAutocommit(t, s, true); !st.Autocommit || st.InTransaction {
		t.Errorf("autocommit: %+v", st)
	}
	r := exec(t, s, "SELECT COUNT(*) FROM #lq_tx", 0)
	if texts(r.Rows)[0][0] != "2" || r.InTransaction {
		t.Errorf("count %q, in transaction %v", texts(r.Rows), r.InTransaction)
	}

	// Explicit BEGIN TRAN in autocommit mode is tracked too.
	if r := exec(t, s, "BEGIN TRAN", 0); !r.InTransaction {
		t.Error("BEGIN TRAN not tracked")
	}
	if r := exec(t, s, "ROLLBACK", 0); r.InTransaction {
		t.Error("ROLLBACK not tracked")
	}
}

func TestMssqlMetadata(t *testing.T) {
	s := mssqlSession(t)
	ctx := context.Background()
	exec(t, s, `DROP TABLE IF EXISTS dbo.lq_meta;
         CREATE TABLE dbo.lq_meta (id int NOT NULL PRIMARY KEY, name nvarchar(40) NULL,
                                   amount decimal(10,2), data varbinary(max),
                                   at datetime2(3))`, 0)
	t.Cleanup(func() { _, _ = run(s, "DROP TABLE IF EXISTS dbo.lq_meta", 0) })

	schemas, err := s.ListSchemas(ctx)
	if err != nil || len(schemas) == 0 || schemas[0] != "dbo" {
		t.Errorf("schemas %q %v", schemas, err)
	}
	for _, name := range schemas {
		if name == "db_owner" {
			t.Error("role schema listed")
		}
	}
	has := func(objects []model.DbObject, name, kind string) bool {
		for _, o := range objects {
			if o.Name == name && o.Kind == kind {
				return true
			}
		}
		return false
	}
	if objects, err := s.ListObjects(ctx, "dbo"); err != nil || !has(objects, "lq_meta", "table") {
		t.Errorf("dbo objects: %v", err)
	}
	if objects, err := s.ListObjects(ctx, "sys"); err != nil || !has(objects, "objects", "view") {
		t.Errorf("sys objects: %v", err)
	}
	cols, err := s.ListColumns(ctx, "dbo", "lq_meta")
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, c := range cols {
		types = append(types, c.TypeName)
	}
	if want := []string{"int", "nvarchar(40)", "decimal(10,2)", "varbinary(max)", "datetime2(3)"}; !reflect.DeepEqual(types, want) {
		t.Errorf("types %q", types)
	}
	if !cols[0].PrimaryKey || cols[0].Nullable || cols[1].PrimaryKey || !cols[1].Nullable {
		t.Errorf("columns %+v", cols[:2])
	}
}

func TestMssqlCancel(t *testing.T) {
	s := mssqlSession(t)
	done := make(chan error, 1)
	go func() {
		_, err := run(s, "WAITFOR DELAY '00:00:30'", 0)
		done <- err
	}()
	time.Sleep(time.Second)
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
			t.Errorf("error %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the query was not cancelled")
	}
	if got := scalar(t, s, "SELECT 2"); got != "2" {
		t.Errorf("after cancel: %s", got)
	}
}

func TestMssqlContextCancelsQuery(t *testing.T) {
	s := mssqlSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := s.Execute(ctx, model.ExecRequest{SQL: "WAITFOR DELAY '00:00:30'"})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
		t.Errorf("error %v", err)
	}
	if time.Since(started) > 20*time.Second {
		t.Errorf("took %v", time.Since(started))
	}
	if got := scalar(t, s, "SELECT 3"); got != "3" {
		t.Errorf("after cancel: %s", got)
	}
}

func TestMssqlStream(t *testing.T) {
	s := mssqlSession(t)
	sink := make(chan drivers.StreamEvent, 10)
	total, err := s.Stream(context.Background(), `SELECT g,
            CASE WHEN g = 1 THEN CAST(REPLICATE(CAST('a' AS varchar(max)), 40000) AS varbinary(max)) END
          FROM (SELECT TOP (1234) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) g
                FROM sys.all_objects a CROSS JOIN sys.all_objects b) x
          ORDER BY g`, sink)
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
	if s.TxState().InTransaction {
		t.Error("stream left a transaction open")
	}
}

func TestMssqlEditDetection(t *testing.T) {
	s := mssqlSession(t)
	exec(t, s, `DROP TABLE IF EXISTS dbo.lq_edit_items, dbo.lq_edit_owner, dbo.lq_edit_nokey;
         CREATE TABLE dbo.lq_edit_items (id int NOT NULL PRIMARY KEY, name nvarchar(40),
                                         qty int, total AS qty * 2, ver rowversion);
         CREATE TABLE dbo.lq_edit_owner (id int NOT NULL PRIMARY KEY, item_id int);
         CREATE TABLE dbo.lq_edit_nokey (a int, b int);
         INSERT INTO dbo.lq_edit_items (id, name, qty) VALUES (1, N'a', 1);
         INSERT INTO dbo.lq_edit_owner VALUES (1, 1);
         INSERT INTO dbo.lq_edit_nokey VALUES (1, 2);`, 0)
	t.Cleanup(func() {
		_, _ = run(s, "DROP TABLE IF EXISTS dbo.lq_edit_items, dbo.lq_edit_owner, dbo.lq_edit_nokey", 0)
	})

	r := exec(t, s, "SELECT name, id, qty + 1 AS next, total, ver FROM dbo.lq_edit_items", 0)
	tg := r.Editable
	if tg == nil || r.ReadOnlyReason != nil {
		t.Fatalf("not editable: %v", r.ReadOnlyReason)
	}
	if tg.Schema == nil || *tg.Schema != "dbo" || tg.Table != "lq_edit_items" || !reflect.DeepEqual(tg.Key, []int{1}) {
		t.Errorf("target %+v", tg)
	}
	if c := tg.Columns[0]; c == nil || c.Name != "name" || c.TypeName != "nvarchar(40)" {
		t.Errorf("name column %+v", c)
	}
	if c := tg.Columns[1]; c == nil || c.TypeName != "int" {
		t.Errorf("id column %+v", c)
	}
	if tg.Columns[2] != nil || tg.Columns[3] != nil || tg.Columns[4] != nil {
		t.Error("expression, computed and rowversion columns must be read-only")
	}

	r = exec(t, s, `SELECT i.id, i.name, o.id AS owner FROM dbo.lq_edit_items i
         JOIN dbo.lq_edit_owner o ON o.item_id = i.id`, 0)
	if got := reason(t, r); !strings.Contains(got, "several tables") {
		t.Errorf("join: %q", got)
	}
	// Only columns of one table from a join: editable.
	r = exec(t, s, `SELECT i.id, i.name FROM dbo.lq_edit_items i
         JOIN dbo.lq_edit_owner o ON o.item_id = i.id`, 0)
	if r.Editable == nil {
		t.Errorf("join of one table's columns: %v", r.ReadOnlyReason)
	}
	reason(t, exec(t, s, "SELECT a, b FROM dbo.lq_edit_nokey", 0))
	if got := reason(t, exec(t, s, "SELECT name, qty FROM dbo.lq_edit_items", 0)); !strings.Contains(got, "(id)") {
		t.Errorf("missing key: %q", got)
	}
	reason(t, exec(t, s, "SELECT 1 AS x", 0))
	if got := reason(t, exec(t, s, "EXEC('SELECT id FROM dbo.lq_edit_items')", 0)); got != onlyTableRows {
		t.Errorf("exec: %q", got)
	}
	// A limited query is still described.
	if r = exec(t, s, "SELECT id, name FROM dbo.lq_edit_items", 1); r.Editable == nil {
		t.Errorf("limited: %v", r.ReadOnlyReason)
	}

	// Manual commit: describing never leaves a transaction behind.
	setAutocommit(t, s, false)
	if r = exec(t, s, "SELECT 1 AS x", 0); r.InTransaction {
		t.Error("describing opened a transaction")
	}
	if got := scalar(t, s, "SELECT @@TRANCOUNT"); got != "0" {
		t.Errorf("trancount %s", got)
	}
	if r = exec(t, s, "SELECT id, name FROM dbo.lq_edit_items", 0); r.Editable == nil {
		t.Errorf("manual: %v", r.ReadOnlyReason)
	}
	endTransaction(t, s, false)
	setAutocommit(t, s, true)
}

func TestMssqlEditApply(t *testing.T) {
	s := mssqlSession(t)
	exec(t, s, `DROP TABLE IF EXISTS dbo.lq_edit_rows;
         CREATE TABLE dbo.lq_edit_rows (id int IDENTITY PRIMARY KEY,
                                        name nvarchar(40) NOT NULL, qty int NULL);
         INSERT INTO dbo.lq_edit_rows (name, qty) VALUES (N'a', 1), (N'b', 2), (N'c', 3);`, 0)
	t.Cleanup(func() { _, _ = run(s, "DROP TABLE IF EXISTS dbo.lq_edit_rows", 0) })

	tg := exec(t, s, "SELECT id, name, qty FROM dbo.lq_edit_rows ORDER BY id", 0).Editable
	if tg == nil {
		t.Fatal("not editable")
	}
	res, err := apply(s, tg, update("1", cv(1, str("a2")), cv(2, nil)), remove("2"), insert(cv(1, str("d")), cv(0, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 || res.Deleted != 1 || res.Inserted != 1 || res.InTransaction {
		t.Errorf("result %+v", res)
	}
	const all = `SELECT STRING_AGG(name + ':' + ISNULL(CAST(qty AS varchar(10)), 'null'), ',')
                 WITHIN GROUP (ORDER BY id) FROM dbo.lq_edit_rows`
	check := func(want string) {
		t.Helper()
		if got := scalar(t, s, all); got != want {
			t.Errorf("rows %q, want %q", got, want)
		}
	}
	check("a2:null,c:3,d:null")

	// An identity value on insert is refused before anything runs.
	_, err = apply(s, tg, insert(cv(0, str("50")), cv(1, str("x"))))
	if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid {
		t.Errorf("identity insert: %v", err)
	}
	if s.TxState().InTransaction {
		t.Error("transaction left open")
	}

	// A key that matches nothing rolls back the earlier changes.
	_, err = apply(s, tg, update("1", cv(1, str("changed"))), update("999", cv(1, str("ghost"))))
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Database ||
		e.Message != "Row 2 was not saved: 0 rows matched its key (changed or removed by someone else)." {
		t.Errorf("missing key: %+v", e)
	}
	if s.TxState().InTransaction {
		t.Error("transaction left open")
	}
	check("a2:null,c:3,d:null")

	// A server error (NOT NULL) maps like execute and rolls back.
	_, err = apply(s, tg, remove("3"), update("1", cv(1, nil)))
	if e := apperr.From(err); e == nil || e.Code != "Msg 515, Level 16, State 2" || e.Detail != "Row 2 was not saved." {
		t.Errorf("not null: %+v", e)
	}
	check("a2:null,c:3,d:null")

	// Manual commit: the changes stay in the open transaction.
	setAutocommit(t, s, false)
	if res, err = apply(s, tg, update("1", cv(1, str("m1")))); err != nil || !res.InTransaction || !s.TxState().InTransaction {
		t.Errorf("manual: %+v %v", res, err)
	}
	endTransaction(t, s, false)
	check("a2:null,c:3,d:null")
	endTransaction(t, s, true)
	if _, err = apply(s, tg, update("1", cv(1, str("m2")))); err != nil {
		t.Fatal(err)
	}
	// A failure inside the transaction undoes only this call.
	if _, err = apply(s, tg, update("1", cv(1, str("m3"))), remove("999")); err == nil {
		t.Error("missing key accepted")
	}
	if !s.TxState().InTransaction {
		t.Error("transaction ended")
	}
	endTransaction(t, s, true)
	setAutocommit(t, s, true)
	check("m2:null,c:3,d:null")

	// An explicit transaction in autocommit mode is joined, not committed.
	exec(t, s, "BEGIN TRAN", 0)
	if res, err = apply(s, tg, update("1", cv(1, str("x1")))); err != nil || !res.InTransaction {
		t.Errorf("joined: %+v %v", res, err)
	}
	exec(t, s, "ROLLBACK", 0)
	check("m2:null,c:3,d:null")
}

func TestMssqlEditRoundTrip(t *testing.T) {
	s := mssqlSession(t)
	exec(t, s, `DROP TABLE IF EXISTS dbo.lq_edit_types;
         CREATE TABLE dbo.lq_edit_types (
           id int NOT NULL PRIMARY KEY, dec decimal(18,4), num numeric(5,2), mon money,
           smon smallmoney, ti tinyint, si smallint, i int, bi bigint, fl float, re real,
           b bit, d date, dt datetime, sdt smalldatetime, dt2 datetime2(7),
           dto datetimeoffset(3), tm time(3), g uniqueidentifier, s nvarchar(100),
           vs varchar(100), ch char(5), bin varbinary(20), fbin binary(4), x xml,
           n int NULL);
         INSERT INTO dbo.lq_edit_types VALUES (
           1, 12345.6789, -0.5, 123456789.1234, -12.5, 255, -32768, -7,
           9223372036854775807, 0.1, 1.5, 1, '2024-05-21', '2024-05-21T13:45:30.997',
           '2024-05-21T13:45:00', '2024-05-21T13:45:30.1234567',
           '2024-05-21T13:45:30.123+05:30', '13:45:30.5',
           '6f9619ff-8b86-d011-b42d-00c04fc964ff', N'it''s "q"' + CHAR(10) + N'ação',
           'plain', 'ab', 0x0A0BFF, 0x00000001, N'<a>1</a>', NULL)`, 0)
	t.Cleanup(func() {
		_, _ = run(s, "SET DATEFORMAT mdy; SET LANGUAGE us_english; DROP TABLE IF EXISTS dbo.lq_edit_types", 0)
	})
	// Settings that would change implicit conversions must not matter.
	exec(t, s, "SET DATEFORMAT ydm; SET LANGUAGE Deutsch", 0)

	const sel = "SELECT * FROM dbo.lq_edit_types"
	before := exec(t, s, sel, 0)
	tg := before.Editable
	if tg == nil {
		t.Fatalf("not editable: %v", before.ReadOnlyReason)
	}
	row := before.Rows[0]
	var values []model.CellValue
	for i := 1; i < len(row); i++ {
		values = append(values, cv(i, row[i]))
	}
	res, err := apply(s, tg, model.RowChange{Op: model.OpUpdate, Key: []*string{row[0]}, Values: values})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 {
		t.Errorf("updated %d", res.Updated)
	}
	after := exec(t, s, sel, 0)
	names := make([]string, len(before.Columns))
	for i, c := range before.Columns {
		names[i] = c.Name
	}
	b, a := texts(before.Rows)[0], texts(after.Rows)[0]
	for i, name := range names {
		if a[i] != b[i] {
			t.Errorf("column %s: %q became %q", name, b[i], a[i])
		}
	}

	// New values typed in the displayed format.
	typed := [][2]string{
		{"dt2", "2023-12-31 23:59:59.0000001"},
		{"dto", "2023-01-02 03:04:05.678 -03:00"},
		{"dt", "2023-01-13 00:00:00.003"},
		{"d", "2023-01-13"},
		{"b", "false"},
		{"bin", "0x"},
		{"dec", "-0.0001"},
	}
	index := func(name string) int {
		for i, n := range names {
			if n == name {
				return i
			}
		}
		t.Fatalf("no column %s", name)
		return -1
	}
	values = nil
	for _, tv := range typed {
		values = append(values, cv(index(tv[0]), str(tv[1])))
	}
	if _, err := apply(s, tg, update("1", values...)); err != nil {
		t.Fatal(err)
	}
	a = texts(exec(t, s, sel, 0).Rows)[0]
	for _, tv := range typed {
		if got := a[index(tv[0])]; got != tv[1] {
			t.Errorf("column %s: %q, want %q", tv[0], got, tv[1])
		}
	}
}

func TestMssqlEditQuotedNames(t *testing.T) {
	s := mssqlSession(t)
	exec(t, s, `DROP TABLE IF EXISTS dbo.[lq_edit_Mixed Case];
         CREATE TABLE dbo.[lq_edit_Mixed Case] ([Item Id] int NOT NULL PRIMARY KEY,
                                               [Some]]Name] nvarchar(20));
         INSERT INTO dbo.[lq_edit_Mixed Case] VALUES (1, N'one');`, 0)
	t.Cleanup(func() { _, _ = run(s, "DROP TABLE IF EXISTS dbo.[lq_edit_Mixed Case]", 0) })

	tg := exec(t, s, "SELECT [Some]]Name], [Item Id] FROM dbo.[lq_edit_Mixed Case]", 0).Editable
	if tg == nil || tg.Table != "lq_edit_Mixed Case" || !reflect.DeepEqual(tg.Key, []int{1}) ||
		tg.Columns[0] == nil || tg.Columns[0].Name != "Some]Name" {
		t.Fatalf("target %+v", tg)
	}
	res, err := apply(s, tg,
		update("1", cv(0, str("uno"))),
		insert(cv(1, str("2")), cv(0, str("dos"))),
		insert(cv(1, str("3"))),
		remove("3"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 || res.Deleted != 1 || res.Inserted != 2 {
		t.Errorf("result %+v", res)
	}
	got := scalar(t, s, `SELECT STRING_AGG([Some]]Name], ',') WITHIN GROUP (ORDER BY [Item Id])
         FROM dbo.[lq_edit_Mixed Case]`)
	if got != "uno,dos" {
		t.Errorf("rows %q", got)
	}
}

func TestMssqlResultViewSQL(t *testing.T) {
	fixtures.CheckView(t, mssqlSession(t), "sqlserver")
}

func TestMssqlDDLSQL(t *testing.T) {
	fixtures.CheckDDL(t, mssqlSession(t), "sqlserver", "dbo")
}
