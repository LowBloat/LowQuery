package clickhouse

// Tests against a real server. They only run with LQ_CLICKHOUSE_HOST set
// (and optionally LQ_CLICKHOUSE_PORT, LQ_CLICKHOUSE_USER,
// LQ_CLICKHOUSE_PASSWORD). The user must be able to create databases: every
// test that writes works in one of its own, dropped at the end.

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/model"
)

func serverSession(t *testing.T) *Session {
	t.Helper()
	p := model.DefaultProfile()
	p.Engine = model.ClickHouse
	p.Host = os.Getenv("LQ_CLICKHOUSE_HOST")
	if p.Host == "" {
		t.Skip("LQ_CLICKHOUSE_HOST is not set")
	}
	p.Port = 8123
	if n, err := strconv.ParseUint(os.Getenv("LQ_CLICKHOUSE_PORT"), 10, 16); err == nil {
		p.Port = uint16(n)
	}
	p.User = os.Getenv("LQ_CLICKHOUSE_USER")
	p.SslMode = model.SslDisable
	var password *string
	if pw := os.Getenv("LQ_CLICKHOUSE_PASSWORD"); pw != "" {
		password = &pw
	}
	s, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testDatabase(t *testing.T, s *Session) string {
	t.Helper()
	name := fmt.Sprintf("lq_go_%s", strconv.FormatInt(time.Now().UnixNano()%1e12, 36))
	exec(t, s, "CREATE DATABASE "+name, 0)
	t.Cleanup(func() {
		if _, err := s.Execute(context.Background(), model.ExecRequest{SQL: "DROP DATABASE IF EXISTS " + name}); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	return name
}

func refusal(t *testing.T, s *Session, sql string) *apperr.Error {
	t.Helper()
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: 10})
	if err == nil {
		t.Fatalf("%s: no error", sql)
	}
	return apperr.From(err)
}

// plain is a value as the grid shows it.
func plain(v *string) string {
	if v == nil {
		return "NULL"
	}
	return *v
}

func cells(r *model.ExecResult) [][]string {
	out := make([][]string, len(r.Rows))
	for i, row := range r.Rows {
		for _, v := range row {
			out[i] = append(out[i], plain(v))
		}
	}
	return out
}

func TestServerViewFixtures(t *testing.T) {
	fixtures.CheckView(t, serverSession(t), "clickhouse")
}

func TestServerDDLFixtures(t *testing.T) {
	s := serverSession(t)
	fixtures.CheckDDL(t, s, "clickhouse", testDatabase(t, s))
}

func TestServerTypesAndErrors(t *testing.T) {
	s := serverSession(t)
	if !strings.HasPrefix(s.ServerVersion(), "ClickHouse ") {
		t.Fatal(s.ServerVersion())
	}
	db := testDatabase(t, s)
	exec(t, s, `CREATE TABLE `+db+`.t (
		id UInt64, i Int256, d Decimal(38, 10), f Float64, b Bool, s Nullable(String), bin String,
		dt DateTime64(6, 'UTC'), u UUID, e Enum8('a' = 1, 'b' = 2), arr Array(Nullable(String)), m Map(String, UInt8),
		tp Tuple(a Int8, b String), lc LowCardinality(Nullable(String)), ip IPv6
	) ENGINE = MergeTree ORDER BY id`, 0)
	r := exec(t, s, `INSERT INTO `+db+`.t VALUES
		(18446744073709551615, -57896044618658097711785492504343953926634992332820282019728792003956564819968, 1234567890.0987654321,
		 0.1, true, 'a\tb\nc\\d', unhex('00FF'), '2024-02-29 13:45:10.123456', '123e4567-e89b-12d3-a456-426614174000', 'b',
		 ['x', NULL, 'it''s'], {'k': 1}, (1, 'y'), NULL, '::1'), (2, 0, 0, inf, false, NULL, 'plain', 0, toUUID('00000000-0000-0000-0000-000000000000'), 'a', [], {}, (0, ''), 'z', '::')`, 0)
	if r.RowsAffected == nil || *r.RowsAffected != 2 {
		t.Errorf("rows written: %v", r.RowsAffected)
	}
	r = exec(t, s, "SELECT * FROM "+db+".t ORDER BY id DESC", 0)
	want := []string{
		"18446744073709551615", "-57896044618658097711785492504343953926634992332820282019728792003956564819968", "1234567890.0987654321",
		"0.1", "true", "a\tb\nc\\d", "0x00ff", "2024-02-29 13:45:10.123456", "123e4567-e89b-12d3-a456-426614174000", "b",
		`['x',NULL,'it\'s']`, "{'k':1}", "(1,'y')", "NULL", "::1",
	}
	if got := cells(r)[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	if r.Editable != nil || r.ReadOnlyReason == nil {
		t.Error("a ClickHouse result is never editable")
	}
	if r := exec(t, s, "SELECT number FROM system.numbers", 5); len(r.Rows) != 5 || !r.Truncated {
		t.Errorf("%d rows, truncated %v", len(r.Rows), r.Truncated)
	}

	e := refusal(t, s, "SELECT 1,\n  nope FROM system.one")
	if e.Code != "47 UNKNOWN_IDENTIFIER" {
		t.Errorf("%q: %s", e.Code, e.Message)
	}
	e = refusal(t, s, "SELECT 1 +\nFROM system.one WHERE ) 2")
	if e.Position == nil {
		t.Errorf("no position: %+v", e)
	}
	// An error after rows were already on their way.
	if _, _, err := stream(s, "SELECT throwIf(number = 3000000, 'half way') FROM system.numbers LIMIT 4000000"); err == nil || !strings.Contains(err.Error(), "half way") {
		t.Errorf("mid-stream: %v", err)
	}
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT throwIf(number = 3000000, 'half way') FROM system.numbers LIMIT 4000000 FORMAT CSV"})
	if err == nil || !strings.HasPrefix(apperr.From(err).Message, "half way") {
		t.Errorf("mid-answer: %.300v", err)
	}
}

func TestServerSessionState(t *testing.T) {
	s := serverSession(t)
	db := testDatabase(t, s)
	exec(t, s, "USE "+db, 0)
	if got := s.CurrentSchema(); got == nil || *got != db {
		t.Fatal(show(got))
	}
	exec(t, s, "CREATE TABLE t (a Int8) ENGINE = Memory", 0)
	exec(t, s, "CREATE TEMPORARY TABLE tmp (a Int8)", 0)
	exec(t, s, "INSERT INTO tmp VALUES (1), (2)", 0)
	exec(t, s, "INSERT INTO t SELECT a FROM tmp", 0)
	exec(t, s, "SET max_threads = 3", 0)
	if got := cells(exec(t, s, "SELECT count(), getSetting('max_threads') FROM t", 0)); !reflect.DeepEqual(got, [][]string{{"2", "3"}}) {
		t.Errorf("%q", got)
	}
	if err := refusal(t, s, "USE lq_no_such_database"); *s.CurrentSchema() != db {
		t.Errorf("%v, now in %s", err, *s.CurrentSchema())
	}

	s.SetReadOnly()
	for _, sql := range []string{"INSERT INTO t VALUES (1)", "DROP TABLE t", "SET max_threads = 1", "SELECT 1 SETTINGS readonly = 0"} {
		if e := refusal(t, s, sql); !strings.HasPrefix(e.Code, "164") {
			t.Errorf("%s: %s %s", sql, e.Code, e.Message)
		}
	}
	if got := cells(exec(t, s, "SELECT count() FROM t", 0)); got[0][0] != "2" {
		t.Errorf("%q", got)
	}
	s.readOnly = false
}

func TestServerCancel(t *testing.T) {
	s, other := serverSession(t), serverSession(t)
	const marker = "SELECT count() FROM system.numbers WHERE NOT ignore(sipHash64(number), 'lq-cancel')"
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: marker})
		done <- err
	}()
	running := func() string {
		return cells(exec(t, other, "SELECT count() FROM system.processes WHERE query LIKE '%lq-cancel%' AND query NOT LIKE '%system.processes%'", 0))[0][0]
	}
	wait := func(want string) bool {
		for range 100 {
			if running() == want {
				return true
			}
			time.Sleep(100 * time.Millisecond)
		}
		return false
	}
	if !wait("1") {
		t.Fatal("the query did not start")
	}
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if apperr.From(err).Kind != apperr.Cancelled {
			t.Errorf("%v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("still waiting for the cancelled query")
	}
	if !wait("0") {
		t.Error("the query still runs on the server")
	}
	if got := cells(exec(t, s, "SELECT 1", 0)); got[0][0] != "1" {
		t.Errorf("%q", got)
	}
}

func TestServerCatalog(t *testing.T) {
	s := serverSession(t)
	ctx := context.Background()
	db := testDatabase(t, s)
	for _, sql := range []string{
		"CREATE TABLE lq.`od``d` (id UInt32, day Date DEFAULT today(), twice UInt64 MATERIALIZED id * 2, half Float64 ALIAS id / 2) ENGINE = MergeTree ORDER BY (day, id)",
		"CREATE VIEW lq.v AS SELECT id FROM lq.`od``d`",
		"CREATE MATERIALIZED VIEW lq.mv ENGINE = MergeTree ORDER BY id AS SELECT id FROM lq.`od``d`",
		"CREATE DICTIONARY lq.d (id UInt64, day Date) PRIMARY KEY id SOURCE(CLICKHOUSE(DB 'lq' TABLE 'od`d')) LIFETIME(0) LAYOUT(FLAT())",
	} {
		sql = strings.ReplaceAll(strings.ReplaceAll(sql, "lq", db), "``", "\\`")
		exec(t, s, sql, 0)
	}
	schemas, err := s.ListSchemas(ctx)
	if err != nil || len(schemas) < 2 || schemas[len(schemas)-1] == db {
		t.Errorf("%v %v", schemas, err)
	}
	objects, err := s.ListObjects(ctx, db)
	want := []model.DbObject{{Name: "od`d", Kind: "table"}, {Name: "v", Kind: "view"}, {Name: "mv", Kind: "matview"}, {Name: "d", Kind: "dictionary"}}
	if err != nil || !reflect.DeepEqual(objects, want) {
		t.Errorf("%+v %v", objects, err)
	}
	columns, err := s.ListColumns(ctx, db, "od`d")
	if err != nil || len(columns) != 4 {
		t.Fatalf("%+v %v", columns, err)
	}
	for i, d := range []string{"NULL", "today()", "MATERIALIZED id * 2", "ALIAS id / 2"} {
		if got := plain(columns[i].DefaultValue); got != d {
			t.Errorf("%s: %s", columns[i].Name, got)
		}
	}
	if !columns[0].PrimaryKey || !columns[1].PrimaryKey || columns[2].PrimaryKey {
		t.Errorf("%+v", columns)
	}
	for _, o := range append(objects, model.DbObject{Name: db, Kind: "database"}) {
		ddl, err := s.ObjectDDL(ctx, db, o.Name, o.Kind)
		if err != nil || !strings.HasPrefix(ddl, "CREATE ") || !strings.HasSuffix(ddl, ";\n") {
			t.Errorf("%s: %s %v", o.Name, ddl, err)
		}
	}
}
