package cassandra

// Tests against a real server. They only run with LQ_CASSANDRA_HOST set
// (and optionally LQ_CASSANDRA_PORT, LQ_CASSANDRA_USER,
// LQ_CASSANDRA_PASSWORD, LQ_CASSANDRA_DC). Every test works in a keyspace
// of its own, named uniquely and dropped at the end.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/model"
)

func cassSession(t *testing.T) *Session {
	t.Helper()
	host := os.Getenv("LQ_CASSANDRA_HOST")
	if host == "" {
		t.Skip("LQ_CASSANDRA_HOST is not set")
	}
	profile := model.DefaultProfile()
	profile.Name = "test"
	profile.Engine = model.Cassandra
	profile.Host = host
	profile.Port = 9042
	if p, err := strconv.ParseUint(os.Getenv("LQ_CASSANDRA_PORT"), 10, 16); err == nil {
		profile.Port = uint16(p)
	}
	profile.User = os.Getenv("LQ_CASSANDRA_USER")
	profile.Datacenter = os.Getenv("LQ_CASSANDRA_DC")
	profile.SslMode = model.SslDisable
	var password *string
	if pw := os.Getenv("LQ_CASSANDRA_PASSWORD"); pw != "" {
		password = &pw
	}
	s, err := Connect(context.Background(), profile, password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

var keyspaceSeq atomic.Int64

// keyspace creates a keyspace named prefix plus a unique suffix, dropped
// when the test ends.
func keyspace(t *testing.T, s *Session, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("%s_%s%d", prefix, strconv.FormatInt(time.Now().UnixNano()%1e12, 36), keyspaceSeq.Add(1))
	run(t, s, "CREATE KEYSPACE "+name+" WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}", 0)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := s.Execute(ctx, model.ExecRequest{SQL: "DROP KEYSPACE IF EXISTS " + name}); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	return name
}

func run(t *testing.T, s *Session, sql string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func execErr(t *testing.T, s *Session, sql string) *apperr.Error {
	t.Helper()
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: 10})
	if err == nil {
		t.Fatalf("%s: no error", sql)
	}
	return apperr.From(err)
}

// texts shows rows with NULL as "<null>", for comparisons.
func texts(rows []model.Row) [][]string {
	out := make([][]string, len(rows))
	for i, row := range rows {
		out[i] = make([]string, len(row))
		for j, v := range row {
			if v == nil {
				out[i][j] = "<null>"
			} else {
				out[i][j] = *v
			}
		}
	}
	return out
}

func firstRow(t *testing.T, r *model.ExecResult) []string {
	t.Helper()
	if len(r.Rows) == 0 {
		t.Fatal("no rows")
	}
	return texts(r.Rows)[0]
}

func TestCassandraTypesLimitsAndErrors(t *testing.T) {
	s := cassSession(t)
	ctx := context.Background()
	if !strings.HasPrefix(s.ServerVersion(), "Apache Cassandra ") {
		t.Fatalf("version: %s", s.ServerVersion())
	}
	if st := s.TxState(); !st.Autocommit || st.InTransaction {
		t.Fatalf("tx state: %+v", st)
	}
	if _, err := s.SetAutocommit(ctx, false); err == nil {
		t.Fatal("autocommit off accepted")
	}
	if _, err := s.EndTransaction(ctx, true); err == nil {
		t.Fatal("commit accepted")
	}

	ks := keyspace(t, s, "lq_go_types")
	run(t, s, "CREATE TYPE "+ks+".addr (street text, zip int, tags set<text>)", 0)
	run(t, s, `CREATE TABLE `+ks+`.t (
            id int PRIMARY KEY, a ascii, b bigint, bl blob, bo boolean, d date, de decimal,
            du double, dur duration, f float, i inet, s smallint, t text, ti time,
            ts timestamp, tu timeuuid, ty tinyint, u uuid, v varint,
            l list<int>, st set<text>, m map<text, frozen<list<int>>>,
            tp tuple<int, text, boolean>, ad frozen<addr>, n int, ntp tuple<int, text>)`, 0)
	run(t, s, `INSERT INTO `+ks+`.t (id, a, b, bl, bo, d, de, du, dur, f, i, s, t, ti, ts, tu, ty, u, v,
            l, st, m, tp, ad) VALUES (
            1, 'ascii', 9223372036854775807, 0x00ff10, true, '2024-05-06',
            12345678901234567890.123456789, 0.1, 1y2mo3d4h5m6s7ms8us9ns, 1.5, '::1', -32768,
            'it''s é', '07:08:09.123456789', '2024-05-06 07:08:09.123+0000',
            50554d6e-29bb-11e5-b345-feff819cdc9f, -128, 123e4567-e89b-12d3-a456-426614174000,
            -123456789012345678901234567890,
            [1, 2, 3], {'b', 'a''x'}, {'k': [1, 2]}, (7, 'x', false),
            {street: 'Main', zip: 12345, tags: {'p', 'q'}})`, 0)
	r := run(t, s, "SELECT * FROM "+ks+".t", 100)
	by := func(name string) int {
		for i, c := range r.Columns {
			if c.Name == name {
				return i
			}
		}
		t.Fatalf("no column %s", name)
		return -1
	}
	cells := firstRow(t, r)
	want := map[string]string{
		"a":   "ascii",
		"b":   "9223372036854775807",
		"bl":  "0x00ff10",
		"bo":  "true",
		"d":   "2024-05-06",
		"de":  "12345678901234567890.123456789",
		"du":  "0.1",
		"dur": "1y2mo3d4h5m6s7ms8us9ns",
		"f":   "1.5",
		"i":   "::1",
		"s":   "-32768",
		"t":   "it's é",
		"ti":  "07:08:09.123456789",
		"ts":  "2024-05-06 07:08:09.123+0000",
		"tu":  "50554d6e-29bb-11e5-b345-feff819cdc9f",
		"ty":  "-128",
		"u":   "123e4567-e89b-12d3-a456-426614174000",
		"v":   "-123456789012345678901234567890",
		"l":   "[1, 2, 3]",
		"st":  "{'a''x', 'b'}",
		"m":   "{'k': [1, 2]}",
		"tp":  "(7, 'x', false)",
		"ad":  "{street: 'Main', zip: 12345, tags: {'p', 'q'}}",
		"n":   "<null>",
		"ntp": "<null>",
	}
	for name, v := range want {
		if got := cells[by(name)]; got != v {
			t.Errorf("%s: got %q, want %q", name, got, v)
		}
	}
	typeOfColumn := func(name string) string { return r.Columns[by(name)].TypeName }
	for name, typ := range map[string]string{
		"l": "list<int>",
		// Result metadata does not say which collections and UDTs are frozen.
		"m":  "map<text, list<int>>",
		"tp": "tuple<int, text, boolean>",
		"ad": "addr",
		"v":  "varint",
	} {
		if got := typeOfColumn(name); got != typ {
			t.Errorf("type of %s: got %q, want %q", name, got, typ)
		}
	}
	for name, kind := range map[string]model.ValueKind{
		"de": model.KindNumber, "bl": model.KindBinary, "ts": model.KindTemporal, "st": model.KindOther,
	} {
		if got := r.Columns[by(name)].Kind; got != kind {
			t.Errorf("kind of %s: got %q, want %q", name, got, kind)
		}
	}

	// Every composite cell is a literal the server reads back.
	cell := func(name string) string { return cells[by(name)] }
	run(t, s, fmt.Sprintf("INSERT INTO %s.t (id, l, st, m, tp, ad) VALUES (2, %s, %s, %s, %s, %s)",
		ks, cell("l"), cell("st"), cell("m"), cell("tp"), cell("ad")), 0)
	again := run(t, s, "SELECT l, st, m, tp, ad FROM "+ks+".t WHERE id = 2", 10)
	if got, want := firstRow(t, again), []string{cell("l"), cell("st"), cell("m"), cell("tp"), cell("ad")}; !reflect.DeepEqual(got, want) {
		t.Errorf("round trip: got %q, want %q", got, want)
	}

	// Counters are not editable.
	run(t, s, "CREATE TABLE "+ks+".c (id int PRIMARY KEY, n counter)", 0)
	run(t, s, "UPDATE "+ks+".c SET n = n + 5 WHERE id = 1", 0)
	c := run(t, s, "SELECT id, n FROM "+ks+".c", 10)
	if c.Columns[1].TypeName != "counter" {
		t.Errorf("counter type: %s", c.Columns[1].TypeName)
	}
	if got := firstRow(t, c); !reflect.DeepEqual(got, []string{"1", "5"}) {
		t.Errorf("counter: %q", got)
	}
	if c.ReadOnlyReason == nil || !strings.Contains(*c.ReadOnlyReason, "Counter") {
		t.Errorf("counter reason: %v", c.ReadOnlyReason)
	}

	// The row limit is applied by paging.
	run(t, s, "CREATE TABLE "+ks+".many (id int PRIMARY KEY, v int)", 0)
	for i := 0; i < 120; i++ {
		run(t, s, fmt.Sprintf("INSERT INTO %s.many (id, v) VALUES (%d, %d)", ks, i, i), 0)
	}
	for _, tc := range []struct {
		limit, rows int
		truncated   bool
	}{{10, 10, true}, {120, 120, false}, {0, 120, false}} {
		r := run(t, s, "SELECT id FROM "+ks+".many", tc.limit)
		if len(r.Rows) != tc.rows || r.Truncated != tc.truncated {
			t.Errorf("limit %d: %d rows, truncated %v", tc.limit, len(r.Rows), r.Truncated)
		}
	}

	// Statements without rows.
	r = run(t, s, "INSERT INTO "+ks+".many (id, v) VALUES (500, 1)", 10)
	if r.Columns != nil || len(r.Rows) != 0 {
		t.Errorf("insert: %+v", r)
	}
	// A conditional write answers with [applied].
	r = run(t, s, "INSERT INTO "+ks+".many (id, v) VALUES (500, 2) IF NOT EXISTS", 10)
	if r.Columns[0].Name != "[applied]" || *r.Rows[0][0] != "false" {
		t.Errorf("conditional: %+v %q", r.Columns, texts(r.Rows))
	}
	// A batch is one statement.
	run(t, s, `BEGIN BATCH
           INSERT INTO `+ks+`.many (id, v) VALUES (501, 1);
           INSERT INTO `+ks+`.many (id, v) VALUES (502, 1);
         APPLY BATCH`, 0)
	r = run(t, s, "SELECT count(*) FROM "+ks+".many WHERE id IN (501, 502)", 10)
	if got := firstRow(t, r); !reflect.DeepEqual(got, []string{"2"}) {
		t.Errorf("batch: %q", got)
	}

	// Errors carry the server's code; a syntax error has a position.
	err := execErr(t, s, "SELECT * FROM "+ks+".nope")
	if err.Kind != apperr.Database || err.Code != "Invalid" {
		t.Errorf("unknown table: %+v", err)
	}
	bad := "SELEC * FROM " + ks + ".t"
	err = execErr(t, s, bad)
	if err.Code != "SyntaxError" || err.Position == nil || *err.Position < 0 || *err.Position >= len(bad) {
		t.Errorf("syntax error: %+v", err)
	}

	// USE sticks to the session.
	run(t, s, "USE "+ks, 0)
	if cs := s.CurrentSchema(); cs == nil || *cs != ks {
		t.Errorf("current schema: %v", cs)
	}
	r = run(t, s, "SELECT count(*) FROM c", 10)
	if got := firstRow(t, r); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("after USE: %q", got)
	}
	if err := execErr(t, s, "USE lq_go_no_such_keyspace"); err.Code != "Invalid" {
		t.Errorf("USE of a missing keyspace: %+v", err)
	}

	// Warnings of the server come back as notices (Cassandra 4.0 and later
	// warn about aggregations without a partition key).
	r = run(t, s, "SELECT count(*) FROM "+ks+".many", 10)
	if got := firstRow(t, r); !reflect.DeepEqual(got, []string{"123"}) {
		t.Errorf("count: %q", got)
	}
	if !strings.Contains(s.ServerVersion(), "Cassandra 3.") {
		found := false
		for _, n := range r.Notices {
			if strings.HasPrefix(n, "WARNING: ") && strings.Contains(n, "partition key") {
				found = true
			}
		}
		if !found {
			t.Errorf("notices: %q", r.Notices)
		}
	}

	// A filtering scan works.
	r = run(t, s, "SELECT * FROM "+ks+".many WHERE v = 5 ALLOW FILTERING", 10)
	if len(r.Rows) != 1 {
		t.Errorf("filtering: %d rows", len(r.Rows))
	}

	if strings.Contains(s.ServerVersion(), "Cassandra 5") {
		run(t, s, "CREATE TABLE "+ks+".vec (id int PRIMARY KEY, e vector<float, 3>)", 0)
		run(t, s, "INSERT INTO "+ks+".vec (id, e) VALUES (1, [0.5, 1.5, -2])", 0)
		r := run(t, s, "SELECT e FROM "+ks+".vec", 10)
		if r.Columns[0].TypeName != "vector<float, 3>" {
			t.Errorf("vector type: %s", r.Columns[0].TypeName)
		}
		if got := firstRow(t, r); !reflect.DeepEqual(got, []string{"[0.5, 1.5, -2]"}) {
			t.Errorf("vector: %q", got)
		}
	}
}

func TestCassandraSchemaDDLAndStream(t *testing.T) {
	s := cassSession(t)
	ctx := context.Background()
	ks := keyspace(t, s, "lq_go_schema")
	run(t, s, "CREATE TYPE "+ks+".addr (street text, zip int)", 0)
	run(t, s, `CREATE TABLE `+ks+`."Items" (
            tenant text, day date, seq int, "Name" text, tags set<text>, home frozen<addr>,
            total decimal static,
            PRIMARY KEY ((tenant, day), seq)
        ) WITH CLUSTERING ORDER BY (seq DESC) AND comment = 'it''s here'
          AND gc_grace_seconds = 3600`, 0)
	run(t, s, `CREATE INDEX lq_items_name ON `+ks+`."Items" ("Name")`, 0)
	// User-defined functions are off unless cassandra.yaml enables them.
	_, ferr := s.Execute(ctx, model.ExecRequest{SQL: "CREATE FUNCTION " + ks + ".plus (a int, b int) " +
		"CALLED ON NULL INPUT RETURNS int LANGUAGE java AS 'return a + b;'"})
	functions := ferr == nil

	schemas, err := s.ListSchemas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	user, system := -1, -1
	for i, n := range schemas {
		switch n {
		case ks:
			user = i
		case "system":
			system = i
		}
	}
	if user < 0 || system < 0 || user > system {
		t.Errorf("user keyspaces come first: %q", schemas)
	}

	objects, err := s.ListObjects(ctx, ks)
	if err != nil {
		t.Fatal(err)
	}
	has := func(kind, name string) bool {
		for _, o := range objects {
			if o.Kind == kind && o.Name == name {
				return true
			}
		}
		return false
	}
	if !has("table", "Items") || !has("type", "addr") || !has("index", "lq_items_name") {
		t.Errorf("objects: %+v", objects)
	}
	if functions && !has("function", "plus(int, int)") {
		t.Errorf("objects: %+v", objects)
	}

	columns, err := s.ListColumns(ctx, ks, "Items")
	if err != nil {
		t.Fatal(err)
	}
	var shape [][3]string
	for _, c := range columns {
		shape = append(shape, [3]string{c.Name, *c.KeyRole, strconv.FormatBool(c.PrimaryKey)})
	}
	wantShape := [][3]string{
		{"tenant", "partition", "true"},
		{"day", "partition", "true"},
		{"seq", "clustering", "true"},
		{"total", "static", "false"},
		{"Name", "regular", "false"},
		{"home", "regular", "false"},
		{"tags", "regular", "false"},
	}
	if !reflect.DeepEqual(shape, wantShape) {
		t.Fatalf("columns: %v", shape)
	}
	if columns[5].TypeName != "frozen<addr>" || columns[6].TypeName != "set<text>" {
		t.Errorf("types: %s, %s", columns[5].TypeName, columns[6].TypeName)
	}

	// The table's DDL recreates it, indexes included.
	ddl, err := s.ObjectDDL(ctx, ks, "Items", "table")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"CREATE TABLE " + ks + `."Items" (`,
		"total decimal static",
		"PRIMARY KEY ((tenant, day), seq)",
		"CLUSTERING ORDER BY (seq DESC)",
		"comment = 'it''s here'",
		"CREATE INDEX lq_items_name ON",
	} {
		if !strings.Contains(ddl, part) {
			t.Errorf("%q not in\n%s", part, ddl)
		}
	}
	run(t, s, "DROP TABLE "+ks+`."Items"`, 0)
	for _, statement := range fixtures.Statements(ddl, "cassandra") {
		run(t, s, statement, 0)
	}
	again, err := s.ListColumns(ctx, ks, "Items")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(again)
	b, _ := json.Marshal(columns)
	if string(a) != string(b) {
		t.Errorf("recreated columns:\n%s\n%s", a, b)
	}

	ddl, err = s.ObjectDDL(ctx, ks, "addr", "type")
	if err != nil || !strings.Contains(ddl, "CREATE TYPE "+ks+".addr (") {
		t.Errorf("type DDL: %v\n%s", err, ddl)
	}
	ddl, err = s.ObjectDDL(ctx, ks, "lq_items_name", "index")
	if err != nil || !strings.HasPrefix(ddl, "CREATE INDEX lq_items_name ON "+ks+`."Items"`) {
		t.Errorf("index DDL: %v\n%s", err, ddl)
	}
	if functions {
		ddl, err := s.ObjectDDL(ctx, ks, "plus(int, int)", "function")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ddl, "CREATE OR REPLACE FUNCTION "+ks+".plus (a int, b int)") ||
			!strings.Contains(ddl, "$$return a + b;$$") {
			t.Errorf("function DDL:\n%s", ddl)
		}
		run(t, s, "DROP FUNCTION "+ks+".plus(int, int)", 0)
		run(t, s, ddl, 0)
	}
	ddl, err = s.ObjectDDL(ctx, ks, ks, "keyspace")
	if err != nil || !strings.HasPrefix(ddl, "CREATE KEYSPACE "+ks+" WITH replication = {") {
		t.Errorf("keyspace DDL: %v\n%s", err, ddl)
	}
	if _, err := s.ObjectDDL(ctx, ks, "x", "sequence"); err == nil {
		t.Error("sequence DDL accepted")
	}

	// Materialized views exist only where the server enables them.
	run(t, s, "CREATE TABLE "+ks+".base (id int, day int, v text, PRIMARY KEY (id, day))", 0)
	_, verr := s.Execute(ctx, model.ExecRequest{SQL: "CREATE MATERIALIZED VIEW " + ks + ".by_day AS SELECT * FROM " +
		ks + ".base WHERE day IS NOT NULL AND id IS NOT NULL PRIMARY KEY (day, id)"})
	if verr == nil {
		objects, err := s.ListObjects(ctx, ks)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, o := range objects {
			found = found || (o.Kind == "matview" && o.Name == "by_day")
		}
		if !found {
			t.Errorf("objects: %+v", objects)
		}
		ddl, err := s.ObjectDDL(ctx, ks, "by_day", "matview")
		if err != nil || !strings.Contains(ddl, "CREATE MATERIALIZED VIEW "+ks+".by_day AS") ||
			!strings.Contains(ddl, "PRIMARY KEY (day, id)") {
			t.Errorf("view DDL: %v\n%s", err, ddl)
		}
		run(t, s, "INSERT INTO "+ks+".base (id, day, v) VALUES (1, 2, 'x')", 0)
		r := run(t, s, "SELECT * FROM "+ks+".by_day", 10)
		if r.Editable != nil || r.ReadOnlyReason == nil {
			t.Errorf("view editable: %+v", r.Editable)
		}
	}

	// Streaming reads every row, a page at a time.
	for i := 0; i < 1200; i++ {
		run(t, s, fmt.Sprintf("INSERT INTO %s.base (id, day, v) VALUES (%d, 1, 'v%d')", ks, i, i), 0)
	}
	sink := make(chan drivers.StreamEvent, 4)
	counted := make(chan [2]int)
	go func() {
		columns, rows := 0, 0
		for ev := range sink {
			if ev.Columns != nil {
				columns = len(ev.Columns)
			}
			rows += len(ev.Rows)
		}
		counted <- [2]int{columns, rows}
	}()
	total, err := s.Stream(ctx, "SELECT id, day, v FROM "+ks+".base", sink)
	close(sink)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-counted; total != 1200 || got != [2]int{3, 1200} {
		t.Errorf("stream: total %d, got %v", total, got)
	}
	// A reader that goes away stops the stream.
	stopCtx, stop := context.WithCancel(ctx)
	sink = make(chan drivers.StreamEvent)
	go func() {
		<-sink
		stop()
	}()
	_, err = s.Stream(stopCtx, "SELECT id FROM "+ks+".base", sink)
	if apperr.From(err).Kind != apperr.Cancelled {
		t.Errorf("stopped stream: %v", err)
	}
	if _, err := s.Stream(ctx, "INSERT INTO "+ks+".base (id, day, v) VALUES (0, 0, 'x')", make(chan drivers.StreamEvent, 1)); err == nil {
		t.Error("a statement without rows streamed")
	}
}

func TestCassandraResultEditing(t *testing.T) {
	s := cassSession(t)
	ctx := context.Background()
	ks := keyspace(t, s, "lq_go_edit")
	run(t, s, `CREATE TABLE `+ks+`.items (tenant text, day date, seq int, name text, tags set<text>,
            PRIMARY KEY (tenant, day, seq))`, 0)
	run(t, s, `INSERT INTO `+ks+`.items (tenant, day, seq, name, tags)
         VALUES ('a', '2024-05-06', 1, 'one', {'x'})`, 0)
	run(t, s, `INSERT INTO `+ks+`.items (tenant, day, seq, name, tags)
         VALUES ('a', '2024-05-06', 2, 'two', null)`, 0)

	r := run(t, s, "SELECT tenant, day, seq, name, tags FROM "+ks+".items", 100)
	if r.ReadOnlyReason != nil {
		t.Fatalf("read-only: %s", *r.ReadOnlyReason)
	}
	target := r.Editable
	if target == nil {
		t.Fatal("not editable")
	}
	if *target.Schema != ks || target.Table != "items" || !reflect.DeepEqual(target.Key, []int{0, 1, 2}) ||
		target.Columns[4].TypeName != "set<text>" {
		t.Fatalf("target: %+v", target)
	}

	// Without the whole key, with an alias, or from system tables: read-only.
	r = run(t, s, "SELECT tenant, name FROM "+ks+".items", 100)
	if r.Editable != nil || r.ReadOnlyReason == nil || !strings.Contains(*r.ReadOnlyReason, "primary key") {
		t.Errorf("partial key: %v", r.ReadOnlyReason)
	}
	r = run(t, s, "SELECT tenant, day, seq, name AS n FROM "+ks+".items", 100)
	if r.Editable != nil {
		t.Error("alias editable")
	}
	r = run(t, s, "SELECT keyspace_name FROM system_schema.keyspaces", 100)
	if r.Editable != nil || r.ReadOnlyReason == nil {
		t.Error("system table editable")
	}

	key := func(seq string) []*string {
		return []*string{model.Str("a"), model.Str("2024-05-06"), model.Str(seq)}
	}
	value := func(column int, v string) model.CellValue {
		return model.CellValue{Column: column, Value: model.Str(v)}
	}
	saved, err := s.ApplyChanges(ctx, model.ApplyRequest{Target: *target, Changes: []model.RowChange{
		{Op: model.OpUpdate, Key: key("1"), Values: []model.CellValue{value(3, "it's one"), value(4, "{'x', 'y'}")}},
		{Op: model.OpDelete, Key: key("2")},
		{Op: model.OpInsert, Values: []model.CellValue{value(0, "b"), value(1, "2024-05-07"), value(2, "3"), value(3, "three")}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Updated != 1 || saved.Deleted != 1 || saved.Inserted != 1 || saved.InTransaction {
		t.Errorf("saved: %+v", saved)
	}
	rows := texts(run(t, s, "SELECT seq, name, tags FROM "+ks+".items", 100).Rows)
	sort.Slice(rows, func(i, j int) bool { return rows[i][0] < rows[j][0] })
	if want := [][]string{{"1", "it's one", "{'x', 'y'}"}, {"3", "three", "<null>"}}; !reflect.DeepEqual(rows, want) {
		t.Errorf("rows: %q", rows)
	}

	// A batch the server refuses changes nothing.
	_, err = s.ApplyChanges(ctx, model.ApplyRequest{Target: *target, Changes: []model.RowChange{
		{Op: model.OpDelete, Key: key("1")},
		{Op: model.OpDelete, Key: []*string{model.Str("a"), model.Str("not a date"), model.Str("1")}},
	}})
	if err == nil {
		t.Error("bad batch accepted")
	}
	r = run(t, s, "SELECT count(*) FROM "+ks+".items", 10)
	if got := firstRow(t, r); !reflect.DeepEqual(got, []string{"2"}) {
		t.Errorf("count after a refused batch: %q", got)
	}
}

func TestCassandraDDLFixtures(t *testing.T) {
	s := cassSession(t)
	ks := keyspace(t, s, "lq_go_cql")
	fixtures.CheckDDL(t, s, "cassandra", ks)
}

func TestCassandraCancelStopsWaiting(t *testing.T) {
	s := cassSession(t)
	ctx := context.Background()
	// Nothing runs: cancel is harmless.
	if err := s.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	ks := keyspace(t, s, "lq_go_cancel")
	run(t, s, "CREATE TABLE "+ks+".t (id int PRIMARY KEY, v int)", 0)
	done := make(chan error, 1)
	go func() {
		// Statements in a row, so one is in flight when the cancel comes.
		for i := 0; i < 100_000; i++ {
			sql := fmt.Sprintf("INSERT INTO %s.t (id, v) VALUES (%d, 1)", ks, i)
			if _, err := s.Execute(ctx, model.ExecRequest{SQL: sql}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	// Cancel only acts on a request in flight: keep asking until one stops.
	var err error
wait:
	for {
		select {
		case err = <-done:
			break wait
		case <-time.After(50 * time.Millisecond):
			_ = s.Cancel(ctx)
		}
	}
	if err == nil || apperr.From(err).Kind != apperr.Cancelled {
		t.Fatalf("not cancelled: %v", err)
	}
	// The session still works.
	run(t, s, "SELECT count(*) FROM "+ks+".t", 10)
}
