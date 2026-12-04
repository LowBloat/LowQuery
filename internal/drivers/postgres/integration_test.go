package postgres

// Tests against a real server. They only run with LQ_PG_HOST set (and
// optionally LQ_PG_PORT, LQ_PG_USER, LQ_PG_PASSWORD, LQ_PG_DB).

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

func pgSession(t *testing.T) *Session {
	t.Helper()
	host := os.Getenv("LQ_PG_HOST")
	if host == "" {
		t.Skip("LQ_PG_HOST is not set")
	}
	profile := model.DefaultProfile()
	profile.Name = "test"
	profile.Host = host
	profile.Port = 5432
	if p, err := strconv.ParseUint(os.Getenv("LQ_PG_PORT"), 10, 16); err == nil {
		profile.Port = uint16(p)
	}
	profile.User = env("LQ_PG_USER", "postgres")
	profile.Database = env("LQ_PG_DB", "postgres")
	profile.SslMode = model.SslPrefer
	var password *string
	if pw := os.Getenv("LQ_PG_PASSWORD"); pw != "" {
		password = &pw
	}
	s, err := Connect(context.Background(), profile, password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func execSQL(t *testing.T, s *Session, sql string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func exec(t *testing.T, s *Session, sql string) *model.ExecResult {
	t.Helper()
	return execSQL(t, s, sql, 1000)
}

func rowsOf(t *testing.T, s *Session, sql string) [][]string {
	t.Helper()
	return texts(exec(t, s, sql).Rows)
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

func reason(t *testing.T, s *Session, sql string) string {
	t.Helper()
	r := exec(t, s, sql)
	if r.Editable != nil {
		t.Fatalf("%s should be read-only", sql)
	}
	if r.ReadOnlyReason == nil {
		t.Fatalf("%s: no reason", sql)
	}
	return *r.ReadOnlyReason
}

func TestPostgresTypesLimitsAndTransactions(t *testing.T) {
	s := pgSession(t)
	ctx := context.Background()

	r := execSQL(t, s, `SELECT 1::int2, 2::int4, 3::int8, 1.50::numeric(10,2), 'NaN'::numeric,
                12345678901234567890.123456789::numeric, 1.5::float4, 'Infinity'::float8,
                true, 'texto'::text, NULL::text, '2024-02-29'::date, 'infinity'::date,
                '2024-02-29 13:45:10.25'::timestamp, '1 year 2 mons 3 days 04:05:06'::interval,
                '{"a": [1, 2]}'::jsonb, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid,
                '\xdeadbeef'::bytea, ARRAY[1, NULL, 3], ARRAY['a b', 'c'],
                '[1,10)'::int4range, '192.168.0.1/24'::inet, '13:00:01'::time,
                ROW(1, 'x'), 12.34::money`, 10)
	want := []string{
		"1", "2", "3", "1.50", "NaN", "12345678901234567890.123456789", "1.5", "Infinity", "true",
		"texto", "NULL", "2024-02-29", "infinity", "2024-02-29 13:45:10.25",
		"1 year 2 mons 3 days 04:05:06", `{"a": [1, 2]}`, "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11",
		`\xdeadbeef`, "{1,NULL,3}", `{"a b",c}`, "[1,10)", "192.168.0.1/24", "13:00:01", "(1,x)",
		"12.34",
	}
	if got := texts(r.Rows); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("values:\n got %q\nwant %q", got, want)
	}
	kinds := []model.ValueKind{model.KindNumber, model.KindNumber, model.KindNumber, model.KindNumber}
	for i, k := range kinds {
		if r.Columns[i].Kind != k {
			t.Errorf("column %d kind %q", i, r.Columns[i].Kind)
		}
	}
	if r.Columns[18].TypeName != "int4[]" || r.Columns[2].TypeName != "int8" {
		t.Errorf("type names %q %q", r.Columns[18].TypeName, r.Columns[2].TypeName)
	}

	// Row limit via portal.
	r = execSQL(t, s, "SELECT g FROM generate_series(1, 1000) g", 100)
	if len(r.Rows) != 100 || !r.Truncated {
		t.Errorf("limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = execSQL(t, s, "SELECT g FROM generate_series(1, 100) g", 100)
	if r.Truncated {
		t.Error("100 rows of 100 truncated")
	}

	// Error position.
	_, err := s.Execute(ctx, model.ExecRequest{SQL: "SELECT * FROM missing_table", MaxRows: 10})
	e := apperr.From(err)
	if e == nil || e.Code != "42P01" || e.Position == nil || *e.Position != 14 {
		t.Errorf("error: %+v", e)
	}

	// Server NOTICE.
	r = execSQL(t, s, "DO $$ BEGIN RAISE NOTICE 'olá %', 42; END $$", 0)
	found := false
	for _, n := range r.Notices {
		found = found || strings.Contains(n, "olá 42")
	}
	if !found {
		t.Errorf("notices %q", r.Notices)
	}

	// Manual transaction: rollback undoes, commit persists.
	execSQL(t, s, "CREATE TEMP TABLE lq_t (id int)", 0)
	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	r = execSQL(t, s, "INSERT INTO lq_t VALUES (1), (2)", 0)
	if r.RowsAffected == nil || *r.RowsAffected != 2 || !r.InTransaction {
		t.Errorf("insert: %+v", r)
	}
	count := func() string {
		t.Helper()
		return texts(execSQL(t, s, "SELECT count(*) FROM lq_t", 0).Rows)[0][0]
	}
	if c := count(); c != "2" {
		t.Errorf("count %s", c)
	}
	if st, err := s.EndTransaction(ctx, false); err != nil || st.InTransaction {
		t.Errorf("rollback: %+v %v", st, err)
	}
	if c := count(); c != "0" {
		t.Errorf("count after rollback %s", c)
	}
	execSQL(t, s, "INSERT INTO lq_t VALUES (3)", 0)
	if _, err := s.EndTransaction(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(ctx, true); err != nil {
		t.Fatal(err)
	}
	if c := count(); c != "1" {
		t.Errorf("count after commit %s", c)
	}

	// An error inside a manual transaction rolls back and frees the session.
	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	execSQL(t, s, "INSERT INTO lq_t VALUES (4)", 0)
	if _, err := s.Execute(ctx, model.ExecRequest{SQL: "SELECT 1/0"}); err == nil {
		t.Error("division by zero succeeded")
	}
	if s.TxState().InTransaction {
		t.Error("still in a transaction after the error")
	}
	if c := count(); c != "1" {
		t.Errorf("count after error %s", c)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}

	// Metadata.
	schemas, err := s.ListSchemas(ctx)
	if err != nil || !contains(schemas, "pg_catalog") {
		t.Errorf("schemas %q %v", schemas, err)
	}
	objects, err := s.ListObjects(ctx, "pg_catalog")
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, o := range objects {
		found = found || (o.Name == "pg_class" && o.Kind == "table")
	}
	if !found {
		t.Error("pg_class not listed")
	}
	cols, err := s.ListColumns(ctx, "pg_catalog", "pg_class")
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, c := range cols {
		found = found || c.Name == "oid"
	}
	if !found {
		t.Error("pg_class.oid not listed")
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func TestPostgresCancelInterruptsQuery(t *testing.T) {
	s := pgSession(t)
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT pg_sleep(30)"})
		done <- err
	}()
	time.Sleep(500 * time.Millisecond)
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
}

func TestPostgresContextCancelsQuery(t *testing.T) {
	s := pgSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := s.Execute(ctx, model.ExecRequest{SQL: "SELECT pg_sleep(30)"})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
		t.Errorf("error %v", err)
	}
	if got := rowsOf(t, s, "SELECT 1"); !reflect.DeepEqual(got, [][]string{{"1"}}) {
		t.Errorf("after cancel: %q", got)
	}
}

func TestPostgresStream(t *testing.T) {
	s := pgSession(t)
	sink := make(chan drivers.StreamEvent, 10)
	total, err := s.Stream(context.Background(),
		"SELECT g, CASE WHEN g = 1 THEN decode(repeat('ab', 40000), 'hex') END FROM generate_series(1, 1234) g", sink)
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

func TestPostgresResultViewSQL(t *testing.T) {
	fixtures.CheckView(t, pgSession(t), "postgres")
}

func TestPostgresDDLSQL(t *testing.T) {
	fixtures.CheckDDL(t, pgSession(t), "postgres", "public")
}

func TestPostgresEditDetection(t *testing.T) {
	s := pgSession(t)
	ctx := context.Background()
	for _, sql := range []string{
		"DROP VIEW IF EXISTS lq_edit_view",
		"DROP TABLE IF EXISTS lq_edit_det, lq_edit_det2, lq_edit_nokey, lq_edit_uniq",
		"CREATE TABLE lq_edit_det (id int PRIMARY KEY, name text, qty numeric(10,2))",
		"CREATE TABLE lq_edit_det2 (id int PRIMARY KEY, det_id int)",
		"CREATE TABLE lq_edit_nokey (a int, b text)",
		"CREATE TABLE lq_edit_uniq (a int NOT NULL, b int NOT NULL, c text, UNIQUE (a, b))",
		"CREATE VIEW lq_edit_view AS SELECT * FROM lq_edit_det",
		"INSERT INTO lq_edit_det VALUES (1, 'x', 1.5)",
	} {
		exec(t, s, sql)
	}

	r := exec(t, s, "SELECT name, upper(name) AS u, id, qty FROM lq_edit_det")
	if r.ReadOnlyReason != nil || r.Editable == nil {
		t.Fatalf("not editable: %v", r.ReadOnlyReason)
	}
	target := r.Editable
	if target.Table != "lq_edit_det" || !reflect.DeepEqual(target.Schema, s.CurrentSchema()) ||
		!reflect.DeepEqual(target.Key, []int{2}) || target.Columns[1] != nil ||
		target.Columns[0].Name != "name" || target.Columns[3].TypeName != "numeric(10,2)" {
		t.Errorf("target %+v", target)
	}

	if target := exec(t, s, "SELECT c, b, a FROM lq_edit_uniq").Editable; target == nil ||
		!reflect.DeepEqual(target.Key, []int{2, 1}) {
		t.Errorf("unique key: %+v", target)
	}

	if got := reason(t, s, "SELECT d.id, d.name, e.id FROM lq_edit_det d JOIN lq_edit_det2 e ON e.det_id = d.id"); !strings.Contains(got, "several tables") {
		t.Errorf("join: %q", got)
	}
	// Self-joins report one table OID for both aliases.
	if got := reason(t, s, "SELECT a.id, a.name, b.qty FROM lq_edit_det a JOIN lq_edit_det b ON b.id = a.id"); got != joinsTables {
		t.Errorf("self-join: %q", got)
	}
	if got := reason(t, s, "SELECT a.id, b.name FROM lq_edit_det a, lq_edit_det b"); got != joinsTables {
		t.Errorf("comma join: %q", got)
	}
	if got := reason(t, s, "SELECT * FROM lq_edit_nokey"); got != "Read-only: table lq_edit_nokey has no primary key." {
		t.Errorf("no key: %q", got)
	}
	if got := reason(t, s, "SELECT name FROM lq_edit_det"); got != "Read-only: add the primary key columns (id) to the query to edit rows." {
		t.Errorf("missing key: %q", got)
	}
	if got := reason(t, s, "SELECT * FROM lq_edit_view"); got != notATable {
		t.Errorf("view: %q", got)
	}
	if got := reason(t, s, "SELECT 1"); got != notATable {
		t.Errorf("expression: %q", got)
	}
	// The server reports no source table for UNION columns; the scan
	// covers servers that report the first branch's table.
	if got := reason(t, s, "SELECT id, name FROM lq_edit_det UNION ALL SELECT id, name FROM lq_edit_det"); got != notATable && !strings.Contains(got, "several queries") {
		t.Errorf("union: %q", got)
	}

	// Detection inside a manual transaction (cache miss) keeps it usable.
	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	r = exec(t, s, "SELECT id, det_id FROM lq_edit_det2")
	if !r.InTransaction || r.Editable == nil || !reflect.DeepEqual(r.Editable.Key, []int{0}) {
		t.Errorf("manual: %+v", r)
	}
	if got := rowsOf(t, s, "SELECT 1"); !reflect.DeepEqual(got, [][]string{{"1"}}) {
		t.Errorf("after detection: %q", got)
	}
	if !s.TxState().InTransaction {
		t.Error("transaction ended")
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(ctx, true); err != nil {
		t.Fatal(err)
	}

	// DDL clears the cache: a key added later is seen.
	exec(t, s, "ALTER TABLE lq_edit_nokey ADD PRIMARY KEY (a)")
	if target := exec(t, s, "SELECT b, a FROM lq_edit_nokey").Editable; target == nil ||
		!reflect.DeepEqual(target.Key, []int{1}) {
		t.Errorf("after DDL: %+v", target)
	}

	exec(t, s, "DROP VIEW lq_edit_view")
	exec(t, s, "DROP TABLE lq_edit_det, lq_edit_det2, lq_edit_nokey, lq_edit_uniq")
}

func update(key string, values ...model.CellValue) model.RowChange {
	return model.RowChange{Op: model.OpUpdate, Key: []*string{str(key)}, Values: values}
}

func insert(key string, value *string) model.RowChange {
	values := []model.CellValue{cellValue(0, str(key))}
	if value != nil {
		values = append(values, cellValue(1, value))
	}
	return model.RowChange{Op: model.OpInsert, Values: values}
}

func apply(s *Session, target *model.EditTarget, changes ...model.RowChange) (*model.ApplyResult, error) {
	return s.ApplyChanges(context.Background(), model.ApplyRequest{Target: *target, Changes: changes})
}

func TestPostgresEditRoundTripsTypes(t *testing.T) {
	s := pgSession(t)
	exec(t, s, "DROP TABLE IF EXISTS lq_edit_types")
	exec(t, s, `CREATE TABLE lq_edit_types (id serial PRIMARY KEY, n numeric(12,3), nn numeric,
                i2 smallint, i4 integer, i8 bigint, f4 real, f8 double precision, b boolean,
                d date, ts timestamp(6), tstz timestamptz, tm time, ttz timetz, iv interval,
                t text, vc varchar(20), ch char(5), by bytea, arr int[], tarr text[], j jsonb,
                u uuid, m money, ip inet, tsarr timestamptz[])`)
	exec(t, s, `INSERT INTO lq_edit_types (n, nn, i2, i4, i8, f4, f8, b, d, ts, tstz, tm, ttz, iv,
                t, vc, ch, by, arr, tarr, j, u, m, ip, tsarr)
             VALUES (12345.678, 'NaN', -32768, 2147483647, -9223372036854775808, 1.1, 0.1, true,
                '2024-02-29', '2024-02-29 13:45:10.123456', '2024-02-29 13:45:10.25+00',
                '23:59:59.999999', '13:00:01+05:30', '1 year 2 mons -3 days 04:05:06.5',
                E'it''s\n"quoted" \\ end', 'abc', 'ab', '\xdeadbeef00', '{1,NULL,3}',
                '{"a b","c,d","","NULL",NULL}', '{"a": [1, 2]}',
                'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 12.34::numeric::money,
                '192.168.0.1/24', '{"2024-01-01 00:00:00+00","1999-12-31 23:59:59.5-03"}')`)
	exec(t, s, "INSERT INTO lq_edit_types DEFAULT VALUES")

	const sql = "SELECT * FROM lq_edit_types ORDER BY id"
	before := exec(t, s, sql)
	target := before.Editable
	if target == nil || !reflect.DeepEqual(target.Key, []int{0}) {
		t.Fatalf("target %+v", target)
	}
	var changes []model.RowChange
	for _, row := range before.Rows {
		var values []model.CellValue
		for i := 1; i < len(row); i++ {
			values = append(values, cellValue(i, row[i]))
		}
		changes = append(changes, update(*row[0], values...))
	}
	r, err := apply(s, target, changes...)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if r.Updated != 2 || r.InTransaction {
		t.Errorf("result %+v", r)
	}
	if after := exec(t, s, sql); !reflect.DeepEqual(texts(after.Rows), texts(before.Rows)) {
		t.Errorf("values changed:\n%q\n%q", texts(before.Rows), texts(after.Rows))
	}

	// The stored values themselves did not move.
	check := rowsOf(t, s, `SELECT count(*) FROM lq_edit_types WHERE n = 12345.678 AND nn = 'NaN'
                AND f4 = 1.1::real AND f8 = 0.1::float8
                AND tstz = '2024-02-29 13:45:10.25+00' AND ttz = '13:00:01+05:30'
                AND iv = '1 year 2 mons -3 days 04:05:06.5'::interval
                AND t = E'it''s\n"quoted" \\ end' AND by = '\xdeadbeef00'::bytea
                AND m = 12.34::numeric::money AND ch = 'ab'
                AND tarr = '{"a b","c,d","","NULL",NULL}'::text[]
                AND tsarr[2] = '1999-12-31 23:59:59.5-03'`)
	if !reflect.DeepEqual(check, [][]string{{"1"}}) {
		t.Errorf("check %q", check)
	}

	// NULL in one row, a value in the row of NULLs.
	id := *before.Rows[0][0]
	if _, err := apply(s, target, update(id, cellValue(15, nil), cellValue(8, str("false")))); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, s, "SELECT t, b FROM lq_edit_types WHERE id = "+id); !reflect.DeepEqual(got, [][]string{{"NULL", "false"}}) {
		t.Errorf("null: %q", got)
	}
	id2 := *before.Rows[1][0]
	if _, err := apply(s, target, update(id2, cellValue(18, str(`\x00ff`)))); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, s, "SELECT by FROM lq_edit_types WHERE id = "+id2); !reflect.DeepEqual(got, [][]string{{`\x00ff`}}) {
		t.Errorf("bytea: %q", got)
	}

	// Too long for varchar(20) fails instead of being cut.
	_, err = apply(s, target, update(id, cellValue(16, str(strings.Repeat("x", 21)))))
	if e := apperr.From(err); e == nil || e.Code != "22001" {
		t.Errorf("long value: %v", err)
	}

	exec(t, s, "DROP TABLE lq_edit_types")
}

func TestPostgresEditChangesAndTransactions(t *testing.T) {
	s := pgSession(t)
	ctx := context.Background()
	exec(t, s, `DROP TABLE IF EXISTS "lq_edit_Mixed Case", lq_edit_defaults`)
	exec(t, s, `CREATE TABLE "lq_edit_Mixed Case" ("Key Col" int PRIMARY KEY,
                "Value ""Q""" text, created int DEFAULT 7)`)
	exec(t, s, "CREATE TABLE lq_edit_defaults (id serial PRIMARY KEY, v int DEFAULT 5)")

	const sel = `SELECT "Key Col", "Value ""Q""" FROM "lq_edit_Mixed Case" ORDER BY 1`
	target := exec(t, s, sel).Editable
	if target == nil || target.Table != "lq_edit_Mixed Case" || target.Columns[1].Name != `Value "Q"` {
		t.Fatalf("target %+v", target)
	}

	r, err := apply(s, target, insert("1", str("one")), insert("2", str("two")), insert("3", nil))
	if err != nil || r.Inserted != 3 {
		t.Fatalf("insert: %+v %v", r, err)
	}
	if got := rowsOf(t, s, `SELECT created FROM "lq_edit_Mixed Case" WHERE "Key Col" = 3`); !reflect.DeepEqual(got, [][]string{{"7"}}) {
		t.Errorf("default: %q", got)
	}

	r, err = apply(s, target, update("1", cellValue(1, str("uno"))),
		model.RowChange{Op: model.OpDelete, Key: []*string{str("2")}})
	if err != nil || r.Updated != 1 || r.Deleted != 1 {
		t.Fatalf("update and delete: %+v %v", r, err)
	}
	expected := [][]string{{"1", "uno"}, {"3", "NULL"}}
	if got := rowsOf(t, s, sel); !reflect.DeepEqual(got, expected) {
		t.Errorf("rows %q", got)
	}

	// A key that matches nothing undoes the whole batch.
	_, err = apply(s, target, update("1", cellValue(1, str("changed"))), update("99", cellValue(1, str("x"))))
	if e := apperr.From(err); e == nil || e.Kind != apperr.Database ||
		!strings.HasPrefix(e.Message, "Row 2 was not saved: 0 rows matched") {
		t.Errorf("missing key: %v", err)
	}
	if got := rowsOf(t, s, sel); !reflect.DeepEqual(got, expected) {
		t.Errorf("rows after failed batch %q", got)
	}

	// Server errors keep their code.
	_, err = apply(s, target, insert("1", str("dup")))
	if e := apperr.From(err); e == nil || e.Code != "23505" || !strings.HasPrefix(e.Message, "Row 1 was not saved") {
		t.Errorf("duplicate: %v", err)
	}
	if got := rowsOf(t, s, sel); !reflect.DeepEqual(got, expected) {
		t.Errorf("rows after duplicate %q", got)
	}

	// Manual commit: the edits open a transaction and stay in it.
	if _, err := s.SetAutocommit(ctx, false); err != nil {
		t.Fatal(err)
	}
	r, err = apply(s, target, update("1", cellValue(1, str("manual"))))
	if err != nil || !r.InTransaction || !s.TxState().InTransaction {
		t.Fatalf("manual: %+v %v", r, err)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, s, sel); !reflect.DeepEqual(got, expected) {
		t.Errorf("rows after rollback %q", got)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		t.Fatal(err)
	}

	// A failed batch inside an open transaction keeps the transaction and
	// its earlier work.
	exec(t, s, `UPDATE "lq_edit_Mixed Case" SET created = 8 WHERE "Key Col" = 3`)
	if !s.TxState().InTransaction {
		t.Fatal("no transaction")
	}
	_, err = apply(s, target, update("3", cellValue(1, str("three"))), update("99", cellValue(1, str("x"))))
	if e := apperr.From(err); e == nil || e.Kind != apperr.Database {
		t.Errorf("failed batch: %v", err)
	}
	if !s.TxState().InTransaction {
		t.Error("transaction lost")
	}
	if _, err := s.EndTransaction(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(ctx, true); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, s, `SELECT created, "Value ""Q""" FROM "lq_edit_Mixed Case" WHERE "Key Col" = 3`); !reflect.DeepEqual(got, [][]string{{"8", "NULL"}}) {
		t.Errorf("after commit: %q", got)
	}

	// No values: all defaults.
	target = exec(t, s, "SELECT id, v FROM lq_edit_defaults").Editable
	if target == nil {
		t.Fatal("not editable")
	}
	r, err = apply(s, target, model.RowChange{Op: model.OpInsert})
	if err != nil || r.Inserted != 1 {
		t.Fatalf("defaults: %+v %v", r, err)
	}
	if got := rowsOf(t, s, "SELECT v FROM lq_edit_defaults"); !reflect.DeepEqual(got, [][]string{{"5"}}) {
		t.Errorf("defaults: %q", got)
	}

	exec(t, s, `DROP TABLE "lq_edit_Mixed Case", lq_edit_defaults`)
}
