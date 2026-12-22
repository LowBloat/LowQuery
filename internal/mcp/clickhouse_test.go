package mcp

// ClickHouse: how statements are read and checked, the search SQL, and the
// server against a real one (LQ_CLICKHOUSE_*, see e2e_test.go).

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func TestClickHouseLexer(t *testing.T) {
	ch := func(sql string) (string, error) { return one(sql, model.ClickHouse) }
	if got, err := ch("select 1; "); err != nil || got != "select 1" {
		t.Errorf("%q %v", got, err)
	}
	for _, sql := range []string{
		`select 'a\'; b', "c\";d", ` + "`e\\`;f`",
		"select 'it''s; here' // ; drop table t\n",
		"select 1 # ; drop table t\n",
		"select 1 #! ; drop table t\n",
		"select 1 /* ; /* ; */ ; */",
		"select $$ a; ' $$, $x$ ; $$ ; $x$",
		"select ‘a; '’ as “b; \"”",
		"select 5 − 2",
		"create function f as (x) -> x + 1;",
	} {
		if _, err := ch(sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		"select 1; select 2",
		"create function f as (x) -> x + 1; drop table t",
		"select 1 #; drop table t",
		"select 1 /* /* */ ; drop table t",
		"select 'a''; drop table t",
		"select ‘a",
		"-- nothing",
	} {
		if _, err := ch(sql); err == nil {
			t.Errorf("%s", sql)
		}
	}
}

func TestClickHouseClassifier(t *testing.T) {
	for _, sql := range []string{
		"SELECT * FROM shop.hits LIMIT 10 BY city",
		"FROM shop.hits SELECT count()",
		"WITH x AS (SELECT 1) SELECT * FROM x",
		"(SELECT 1) UNION ALL (SELECT 2)",
		"SHOW CREATE TABLE shop.hits",
		"SHOW GRANTS",
		"DESCRIBE TABLE shop.hits",
		"EXISTS TABLE shop.hits",
		"EXPLAIN indexes = 1 SELECT 1",
		"SELECT truncate(1.5), `insert`, 'drop table t' FROM merge('shop', '^h')",
	} {
		if err := read(sql, model.ClickHouse); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		"INSERT INTO t VALUES (1)",
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x",
		"ALTER TABLE t DELETE WHERE 1",
		"DELETE FROM t WHERE 1",
		"CREATE TABLE t (a Int8) ENGINE = Memory",
		"DROP TABLE t",
		"TRUNCATE TABLE t",
		"OPTIMIZE TABLE t FINAL",
		"SYSTEM FLUSH LOGS",
		"KILL QUERY WHERE 1",
		"SET readonly = 0",
		"USE shop",
		"GRANT SELECT ON t TO bob",
		"SELECT 1 INTO OUTFILE 'x.csv'",
		"SHOW TABLES INTO OUTFILE 'x.csv'",
		"SELECT generateSerialID('s')",
		"EXPLAIN ANALYZE SELECT 1",
		"'x'",
	} {
		if err := read(sql, model.ClickHouse); err == nil {
			t.Errorf("%s", sql)
		}
	}
	write := func(sql string) error { return checkWrite(mustOne(t, sql, model.ClickHouse), model.ClickHouse) }
	for _, sql := range []string{"INSERT INTO t VALUES (1)", "ALTER TABLE t UPDATE a = 1 WHERE 1", "DROP TABLE t"} {
		if err := write(sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{"USE shop", "BEGIN TRANSACTION", "COMMIT", "ROLLBACK"} {
		if err := write(sql); err == nil {
			t.Errorf("%s", sql)
		}
	}
}

func TestClickHouseSearchSQL(t *testing.T) {
	tables, columns := clickhouseSearchSQL(`it's\`, ptr("shop"))
	for _, sql := range []string{tables, columns} {
		if !strings.Contains(sql, `lowerUTF8('it\'s\\')`) || !strings.Contains(sql, "t.database != 'shop'") ||
			!strings.Contains(sql, "t.database NOT IN ('system', 'information_schema', 'INFORMATION_SCHEMA')") {
			t.Error(sql)
		}
	}
	for _, sql := range []string{"UPDATE t SET a = 1", "INSERT INTO t VALUES (1)", ""} {
		if err := checkExplainable(model.ClickHouse, sql); err == nil {
			t.Error(sql)
		}
	}
	if err := checkExplainable(model.ClickHouse, "with 1 as x select x"); err != nil {
		t.Error(err)
	}
}

func TestClickHouseLabels(t *testing.T) {
	p := profileOf(model.ClickHouse)
	p.Port = 8123
	if got := location(p); got != "ann@db.local:8123/app" {
		t.Error(got)
	}
	p.Database = ""
	if got := location(p); got != "ann@db.local:8123" {
		t.Error(got)
	}
	if engineLabel(p.Engine) != "ClickHouse" || !strings.Contains(dialectNotes(p.Engine), "does not make rows unique") {
		t.Error(engineLabel(p.Engine), dialectNotes(p.Engine))
	}
	if hasTransactions(p.Engine) {
		t.Error("transactions")
	}
}

func TestMCPClickHouseServer(t *testing.T) {
	const db = "lq_mcp_e2e"
	e := startE2e(t, "clickhouse", "clickhouse", []string{"DROP DATABASE IF EXISTS " + db})
	ro, rw := e.ro, e.rw
	database := e.n(db)
	e.checkConnections()

	e.write("CREATE DATABASE " + db)
	e.write("CREATE TABLE " + db + ".items (id UInt32, city LowCardinality(String), tags Array(String), " +
		"paid Nullable(Decimal(10, 2))) ENGINE = MergeTree ORDER BY id")
	insert := "INSERT INTO " + db + ".items VALUES (1, 'Vitória', ['a', 'b'], 10.5), (2, 'it''s; two', [], NULL), (3, 'x', ['c'], 1)"
	e.write(insert)
	e.write("CREATE MATERIALIZED VIEW " + db + ".per_city ENGINE = SummingMergeTree ORDER BY city " +
		"AS SELECT city, count() AS n FROM " + db + ".items GROUP BY city")

	// Reads on the read connection.
	if got := showRows(e.read("SELECT id, city, tags, paid FROM " + db + ".items WHERE id < 3 ORDER BY id")); got != "[1, Vitória, ['a','b'], 10.5] [2, it's; two, [], <nil>]" {
		t.Fatal(got)
	}
	r := e.ok("query", args("connection", ro, "max_rows", 1, "sql", "SELECT id FROM "+db+".items -- ; INSERT\n"))
	if len(rowsOf(r)) != 1 || structuredOf(r)["truncated"] != true {
		t.Fatal(jsonText(r))
	}
	if got := showRows(e.read("SHOW CREATE TABLE " + db + ".items")); !strings.Contains(got, "ENGINE = MergeTree") {
		t.Fatal(got)
	}

	// The guard refuses changes on the read connection, and so does the
	// server when the guard is not in the way.
	for _, sql := range []string{
		insert, "ALTER TABLE " + db + ".items DELETE WHERE 1", "TRUNCATE TABLE " + db + ".items", "DROP TABLE " + db + ".items",
		"SELECT 1; DROP TABLE " + db + ".items", "SET readonly = 0", "USE " + db, "SYSTEM FLUSH LOGS",
	} {
		if m := e.refused("query", args("connection", ro, "sql", sql)); !strings.Contains(m, readOnlyMsg) && !strings.Contains(m, "one statement") {
			t.Fatalf("%s: %s", sql, m)
		}
		if strings.Contains(sql, ";") {
			continue
		}
		err := e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			_, err := execOn(ctx, s, e.n(sql))
			return err
		})
		if err == nil && !strings.HasPrefix(sql, "USE") {
			t.Fatalf("the server ran %s", sql)
		}
	}
	e.refused("query", args("connection", ro, "sql", "SELECT 1 SETTINGS readonly = 0"))
	e.refused("query", args("connection", ro, "sql", "SELECT * FROM url('http://127.0.0.1:1/', 'RawBLOB')"))
	if n := e.value("SELECT count() FROM " + db + ".items"); !is(n, "3") {
		t.Fatal(n)
	}
	for _, sql := range []string{"BEGIN TRANSACTION", "COMMIT", "USE " + db, insert + "; " + insert} {
		e.refused("execute", args("connection", rw, "sql", sql))
	}

	// Schema tools.
	if names := arr(structuredOf(e.ok("list_schemas", args("connection", ro)))["schemas"]); !slices.Contains(names, any(database)) {
		t.Fatal(jsonText(names))
	}
	objects := arr(structuredOf(e.ok("list_tables", args("connection", ro, "schema", db)))["tables"])
	kinds := []string{}
	for _, o := range objects {
		kinds = append(kinds, fmt.Sprintf("%v %v", mapOf(o)["name"], mapOf(o)["kind"]))
	}
	if !slices.Equal(kinds, []string{"items table", "per_city matview"}) {
		t.Fatal(kinds)
	}
	d := structuredOf(e.ok("describe_table", args("connection", ro, "table", db+".items")))
	cols := []string{}
	for _, c := range arr(d["columns"]) {
		m := mapOf(c)
		cols = append(cols, fmt.Sprintf("%v %v %v %v", m["name"], m["type"], m["nullable"], m["primaryKey"]))
	}
	if !slices.Equal(cols, []string{"id UInt32 false true", "city LowCardinality(String) false false",
		"tags Array(String) false false", "paid Nullable(Decimal(10, 2)) true false"}) {
		t.Fatal(cols)
	}
	if fks, ok := d["foreignKeys"].([]any); !ok || len(fks) != 0 {
		t.Fatal(jsonText(d))
	}
	search := func(pattern string) []string {
		out := []string{}
		for _, m := range arr(structuredOf(e.ok("search_objects", args("connection", ro, "pattern", pattern)))["matches"]) {
			if x := mapOf(m); x["schema"] == database {
				out = append(out, fmt.Sprintf("%v %v %v %v", x["table"], x["kind"], x["column"], x["columnType"]))
			}
		}
		return out
	}
	if got := search("CITY"); !slices.Equal(got, []string{"per_city materialized view <nil> <nil>",
		"items table city LowCardinality(String)", "per_city materialized view city LowCardinality(String)"}) {
		t.Fatal(got)
	}
	plan := textOf(e.ok("explain", args("connection", ro, "sql", "SELECT count() FROM "+db+".items WHERE id = 2")))
	if !strings.Contains(plan, "PrimaryKey") {
		t.Fatal(plan)
	}
	e.refused("explain", args("connection", ro, "sql", insert))

	// The time limit stops the query on the server too.
	e.checkTimeLimit(ro, "query", "SELECT count() FROM system.numbers WHERE NOT ignore(sipHash64(number))", "SELECT 1")

	// Changes through the write connection are visible to reads.
	update := "ALTER TABLE " + db + ".items DELETE WHERE id = 3 SETTINGS mutations_sync = 1"
	e.write(update)
	if n := e.value("SELECT count() FROM " + db + ".items"); !is(n, "2") {
		t.Fatal(n)
	}
	hasEntry(t, e.log(), "the change", func(a AuditEntry) bool {
		return a.Tool == "execute" && a.OK && is(a.ConnectionID, rw) && is(a.Detail, e.n(update))
	})
}
