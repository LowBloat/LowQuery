package clickhouse

// Unit tests, then tests against a real server that run only with
// LQ_CLICKHOUSE_HOST set (and optionally LQ_CLICKHOUSE_PORT, default 8123,
// LQ_CLICKHOUSE_USER and LQ_CLICKHOUSE_PASSWORD). They work in a database
// lq_test_<time> that they drop at the end.

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func TestTypes(t *testing.T) {
	for typ, kind := range map[string]model.ValueKind{
		"UInt64": model.KindNumber, "Nullable(Decimal(18, 5))": model.KindNumber, "LowCardinality(Nullable(String))": model.KindText,
		"DateTime64(3, 'UTC')": model.KindTemporal, "Date32": model.KindTemporal, "Bool": model.KindBool,
		"Array(UInt8)": model.KindJSON, "Map(String, UInt8)": model.KindJSON, "UUID": model.KindText, "Point": model.KindOther,
	} {
		if got := kindOf(typ); got != kind {
			t.Errorf("%s: %s, want %s", typ, got, kind)
		}
	}
	if !nullable("LowCardinality(Nullable(String))") || nullable("String") || !nullable("Nothing") {
		t.Error("nullable")
	}
}

func TestErrors(t *testing.T) {
	sql := "SELECT 1 FROMM t"
	body := []byte("[]\n[]\n[\"Code: 62. DB::Exception: Syntax error: failed at position 10 (FROMM): FROMM t. Expected one of: token, Comma. (SYNTAX_ERROR) (version 25.8.33.6 (official build))\"]\n")
	e := apperr.From(serverError(400, "62", body, sql))
	if e.Code != "SYNTAX_ERROR (62)" || e.Message != "Syntax error: failed at position 10 (FROMM): FROMM t." || e.Position == nil || *e.Position != 9 {
		t.Fatalf("%+v", e)
	}
	if !strings.HasPrefix(e.Detail, "Expected one of") {
		t.Errorf("detail %q", e.Detail)
	}
	e = apperr.From(serverError(516, "516", []byte("Code: 516. DB::Exception: default: Authentication failed. (AUTHENTICATION_FAILED) (version 25.8)"), "SELECT 1"))
	if e.Kind != apperr.Connection || !strings.Contains(e.Message, "Invalid username or password") {
		t.Errorf("%+v", e)
	}
}

func TestUseTarget(t *testing.T) {
	for in, want := range map[string]string{"USE shop": "shop", "use `my db`": "my db", `USE "a""b"`: `a"b`} {
		if got, ok := useTarget(in); !ok || got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
	if Ident("a`b") != "`a\\`b`" || quote(`it's \x`) != `'it\'s \\x'` {
		t.Error("quoting")
	}
}

func chSession(t *testing.T) *Session {
	t.Helper()
	host := os.Getenv("LQ_CLICKHOUSE_HOST")
	if host == "" {
		t.Skip("LQ_CLICKHOUSE_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Engine = model.ClickHouse
	p.Host = host
	p.Port = defaultPort
	if n, err := strconv.ParseUint(os.Getenv("LQ_CLICKHOUSE_PORT"), 10, 16); err == nil {
		p.Port = uint16(n)
	}
	p.SslMode = model.SslDisable
	p.User = os.Getenv("LQ_CLICKHOUSE_USER")
	var pw *string
	if v := os.Getenv("LQ_CLICKHOUSE_PASSWORD"); v != "" {
		pw = &v
	}
	s, err := Connect(context.Background(), p, pw)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	db := "lq_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	run(t, s, "CREATE DATABASE "+db, 0)
	run(t, s, "USE "+db, 0)
	t.Cleanup(func() {
		_, _ = s.Execute(context.Background(), model.ExecRequest{SQL: "DROP DATABASE IF EXISTS " + db})
		_ = s.Close()
	})
	return s
}

func run(t *testing.T, s *Session, sql string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func cells(row model.Row) string {
	out := make([]string, len(row))
	for i, v := range row {
		if v == nil {
			out[i] = "NULL"
		} else {
			out[i] = *v
		}
	}
	return strings.Join(out, "|")
}

func TestIntegration(t *testing.T) {
	s := chSession(t)
	db := *s.CurrentSchema()
	if !strings.HasPrefix(s.ServerVersion(), "ClickHouse ") {
		t.Errorf("version %q", s.ServerVersion())
	}
	run(t, s, `CREATE TABLE events (
		id UInt64,
		amount Decimal(38, 10),
		big Int256,
		name Nullable(String),
		tags Array(String),
		attrs Map(String, UInt32),
		at DateTime64(3, 'UTC'),
		total UInt64 MATERIALIZED id * 2
	) ENGINE = MergeTree ORDER BY id`, 0)
	r := run(t, s, `INSERT INTO events (id, amount, big, name, tags, attrs, at) VALUES
		(1, 12345678901234567890.0123456789, -57896044618658097711785492504343953926634992332820282019728792003956564819968, 'it''s', ['a', 'b'], {'k': 1}, '2026-12-18 10:00:00.123'),
		(2, 0.5, 0, NULL, [], {}, '2026-01-01 00:00:00')`, 0)
	if r.RowsAffected == nil || *r.RowsAffected != 2 {
		t.Errorf("rows affected %v", r.RowsAffected)
	}

	r = run(t, s, "SELECT id, amount, big, name, tags, attrs, at FROM events ORDER BY id", 0)
	if got := cells(r.Rows[0]); got != `1|12345678901234567890.0123456789|-57896044618658097711785492504343953926634992332820282019728792003956564819968|it's|['a','b']|{'k':1}|2026-12-18 10:00:00.123` {
		t.Errorf("row 1: %s", got)
	}
	if got := cells(r.Rows[1]); got != "2|0.5|0|NULL|[]|{}|2026-01-01 00:00:00.000" {
		t.Errorf("row 2: %s", got)
	}
	if r.Columns[1].Kind != model.KindNumber || r.Columns[3].TypeName != "Nullable(String)" || r.Editable != nil || r.ReadOnlyReason == nil {
		t.Errorf("columns %+v", r.Columns)
	}

	// The row limit.
	r = run(t, s, "SELECT number FROM numbers(100000)", 10)
	if len(r.Rows) != 10 || !r.Truncated {
		t.Errorf("limit: %d %v", len(r.Rows), r.Truncated)
	}
	r = run(t, s, "SELECT number FROM numbers(5)", 10)
	if len(r.Rows) != 5 || r.Truncated {
		t.Errorf("small: %d %v", len(r.Rows), r.Truncated)
	}
	// INSERT ... SELECT is not cut by the limit.
	run(t, s, "CREATE TABLE copy (n UInt64) ENGINE = Memory", 0)
	r = run(t, s, "INSERT INTO copy SELECT number FROM numbers(5000)", 10)
	if c := run(t, s, "SELECT count() FROM copy", 0); *c.Rows[0][0] != "5000" {
		t.Errorf("insert select copied %s", *c.Rows[0][0])
	}

	// Session state: SET and temporary tables last across statements.
	run(t, s, "SET max_threads = 3", 0)
	if r := run(t, s, "SELECT getSetting('max_threads')", 0); *r.Rows[0][0] != "3" {
		t.Errorf("SET was lost: %s", *r.Rows[0][0])
	}
	run(t, s, "CREATE TEMPORARY TABLE tmp (a UInt8)", 0)
	run(t, s, "INSERT INTO tmp VALUES (7)", 0)
	if r := run(t, s, "SELECT a FROM tmp", 0); *r.Rows[0][0] != "7" {
		t.Error("temporary table lost")
	}

	// Errors carry the code and the position.
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT 1 FROMM events"})
	if e := apperr.From(err); e.Code != "SYNTAX_ERROR (62)" || e.Position == nil {
		t.Errorf("syntax error %+v", e)
	}
	_, err = s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT throwIf(number = 3) FROM numbers(10) SETTINGS max_block_size = 1"})
	if e := apperr.From(err); !strings.Contains(e.Code, "395") {
		t.Errorf("error after rows %+v", e)
	}

	// Catalog.
	schemas, err := s.ListSchemas(context.Background())
	if err != nil || !slices.Contains(schemas, db) || schemas[len(schemas)-1] != "system" && !strings.EqualFold(schemas[len(schemas)-1], "information_schema") {
		t.Errorf("schemas %v %v", schemas, err)
	}
	run(t, s, "CREATE VIEW v AS SELECT id FROM events", 0)
	objects, err := s.ListObjects(context.Background(), db)
	if err != nil || !slices.Contains(objects, model.DbObject{Name: "events", Kind: "table"}) || !slices.Contains(objects, model.DbObject{Name: "v", Kind: "view"}) {
		t.Errorf("objects %v %v", objects, err)
	}
	cols, err := s.ListColumns(context.Background(), db, "events")
	if err != nil || len(cols) != 8 || !cols[0].PrimaryKey || !cols[3].Nullable || cols[1].Nullable {
		t.Errorf("columns %+v %v", cols, err)
	}
	ddl, err := s.ObjectDDL(context.Background(), db, "events", "table")
	if err != nil || !strings.Contains(ddl, "ENGINE = MergeTree") || !strings.Contains(ddl, "MATERIALIZED id * 2") {
		t.Errorf("ddl %s %v", ddl, err)
	}

	// Stream sends every row.
	sink := make(chan drivers.StreamEvent, 10)
	var n uint64
	go func() { n, err = s.Stream(context.Background(), "SELECT number FROM numbers(1234)", sink); close(sink) }()
	rows := 0
	for ev := range sink {
		rows += len(ev.Rows)
	}
	if err != nil || n != 1234 || rows != 1234 {
		t.Errorf("stream %d %d %v", n, rows, err)
	}

	// Cancel stops a long query and the session stays usable.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(ctx, model.ExecRequest{SQL: "SELECT sleepEachRow(1) FROM numbers(60) SETTINGS function_sleep_max_microseconds_per_block = 0"})
		done <- err
	}()
	time.Sleep(500 * time.Millisecond)
	_ = s.Cancel(context.Background())
	select {
	case err := <-done:
		if apperr.From(err).Kind != apperr.Cancelled {
			t.Errorf("cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not stop the query")
	}
	cancel()
	run(t, s, "SELECT 1", 0)

	// USE switches the database the next statements run in.
	run(t, s, "USE system", 0)
	if r := run(t, s, "SELECT currentDatabase()", 0); *r.Rows[0][0] != "system" || *s.CurrentSchema() != "system" {
		t.Errorf("USE: %s", *r.Rows[0][0])
	}
	run(t, s, "USE "+db, 0)
}
