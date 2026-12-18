package transfer

// Exports a table with awkward values (quotes, line breaks, backslashes,
// accents, binary, JSON, dates, identity and generated columns) and loads it
// back: from the SQL script after dropping the table, and from CSV and JSON
// after deleting its rows. The rows must come back the same.
//
// SQLite always runs. The server engines run when their variables are set
// (the same ones the driver tests read): LQ_PG_*, LQ_ORA_*, LQ_MYSQL_*,
// LQ_MSSQL_*, LQ_CASSANDRA_* and LQ_CLICKHOUSE_*. Each test works on a table (Cassandra: a
// keyspace) named uniquely, dropped at the end.
//
// Cassandra has no ORDER BY on this table, no identity or generated columns,
// and keeps its collections as CQL literals.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/engines"
	"github.com/LowBloat/LowQuery/internal/model"
)

var bg = context.Background()

type roundTripCase struct {
	create string
	fill   []string
	// Columns compared (rowversion and the like change on their own).
	compare string
}

func caseFor(e model.Engine) roundTripCase {
	switch e {
	case model.Postgres:
		return roundTripCase{
			create: `CREATE TABLE lq_schema.lq_xfer (
                id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text,
                amount numeric(12,2), born date, seen timestamp(3), flag boolean, data bytea,
                doc jsonb, total numeric GENERATED ALWAYS AS (amount * 2) STORED)`,
			fill: []string{`INSERT INTO lq_schema.lq_xfer (name, amount, born, seen, flag, data, doc) VALUES
                 ('it''s "quoted"' || chr(10) || 'line \ back', 1234.56, '2024-02-29',
                  '2024-02-29 13:45:10.25', true, '\xdeadbeef', '{"a": [1, 2]}'),
                 ('Ação ☃', -0.5, NULL, NULL, false, NULL, NULL),
                 (NULL, NULL, '1999-12-31', NULL, NULL, '\x', '[]')`},
			compare: "id, name, amount, born, seen, flag, data, doc, total",
		}
	case model.MySQL, model.MariaDB:
		return roundTripCase{
			create: `CREATE TABLE lq_schema.lq_xfer (
                id INT AUTO_INCREMENT PRIMARY KEY, name TEXT, amount DECIMAL(12,2), born DATE,
                seen DATETIME(3), flag TINYINT(1), data VARBINARY(64), doc TEXT,
                total DECIMAL(14,2) AS (amount * 2) STORED)`,
			fill: []string{`INSERT INTO lq_schema.lq_xfer (name, amount, born, seen, flag, data, doc) VALUES
                 ('it''s "quoted"\nline \\ back', 1234.56, '2024-02-29',
                  '2024-02-29 13:45:10.250', 1, X'DEADBEEF', '{"a": [1, 2]}'),
                 ('Ação ☃', -0.5, NULL, NULL, 0, NULL, NULL),
                 (NULL, NULL, '1999-12-31', NULL, NULL, X'', '[]')`},
			compare: "id, name, amount, born, seen, flag, data, doc, total",
		}
	case model.SQLServer:
		return roundTripCase{
			create: `CREATE TABLE lq_schema.lq_xfer (
                id int IDENTITY(1,1) PRIMARY KEY, name nvarchar(200), amount decimal(12,2),
                born date, seen datetime2(3), flag bit, data varbinary(64), doc nvarchar(max),
                total AS (amount * 2), rv rowversion)`,
			fill: []string{`INSERT INTO lq_schema.lq_xfer (name, amount, born, seen, flag, data, doc) VALUES
                 (N'it''s "quoted"' + CHAR(10) + N'line \ back', 1234.56, '2024-02-29',
                  '2024-02-29 13:45:10.250', 1, 0xDEADBEEF, N'{"a": [1, 2]}'),
                 (N'Ação ☃', -0.5, NULL, NULL, 0, NULL, NULL),
                 (NULL, NULL, '1999-12-31', NULL, NULL, 0x, N'[]')`},
			compare: "id, name, amount, born, seen, flag, data, doc, total",
		}
	case model.Oracle:
		return roundTripCase{
			create: `CREATE TABLE lq_schema.lq_xfer (
                id NUMBER(10) GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name VARCHAR2(200),
                amount NUMBER(12,2), born DATE, seen TIMESTAMP(3), flag NUMBER(1), data RAW(64),
                doc CLOB, total NUMBER GENERATED ALWAYS AS (amount * 2) VIRTUAL)`,
			fill: []string{
				`INSERT INTO lq_schema.lq_xfer (name, amount, born, seen, flag, data, doc) VALUES
                 ('it''s "quoted"' || chr(10) || 'line \ back', 1234.56, DATE '2024-02-29',
                  TIMESTAMP '2024-02-29 13:45:10.250', 1, HEXTORAW('DEADBEEF'), RPAD('x', 3000, 'y'))`,
				"INSERT INTO lq_schema.lq_xfer (name, amount, flag) VALUES ('Ação ☃', -0.5, 0)",
				"INSERT INTO lq_schema.lq_xfer (born, doc) VALUES (DATE '1999-12-31', '[]')",
			},
			compare: "id, name, amount, born, seen, flag, data, doc, total",
		}
	case model.Cassandra:
		return roundTripCase{
			create: `CREATE TABLE lq_schema.lq_xfer (
                id int PRIMARY KEY, name text, big varint, amount decimal, born date,
                seen timestamp, flag boolean, data blob, uid uuid, nums list<int>,
                tags set<text>, scores map<text, int>)`,
			fill: []string{
				`INSERT INTO lq_schema.lq_xfer (id, name, big, amount, born, seen, flag, data,
                 uid, nums, tags, scores) VALUES (1, 'it''s "quoted"
line \ back; -- x', 123456789012345678901234567890, 1234567890.0987654321, '2024-02-29',
                 '2024-02-29 13:45:10.250+0000', true, 0xdeadbeef,
                 123e4567-e89b-12d3-a456-426614174000, [3, 1, 2], {'a', 'it''s, {x}'},
                 {'k': 1, 'it''s': -2})`,
				`INSERT INTO lq_schema.lq_xfer (id, name, big, amount, flag, data)
                 VALUES (2, 'Ação ☃', -98765432109876543210, -0.5, false, 0x)`,
				`INSERT INTO lq_schema.lq_xfer (id, born, uid) VALUES
                 (3, '1999-12-31', 00000000-0000-1000-8000-000000000000)`,
			},
			compare: "id, name, big, amount, born, seen, flag, data, uid, nums, tags, scores",
		}
	case model.ClickHouse:
		return roundTripCase{
			create: `CREATE TABLE lq_schema.lq_xfer (
                id UInt32, name Nullable(String), amount Nullable(Decimal(12, 2)), born Nullable(Date),
                seen Nullable(DateTime64(3)), flag Nullable(Bool), big Int128, tags Array(String),
                attrs Map(String, Int32), total Nullable(Decimal(14, 2)) MATERIALIZED amount * 2)
                ENGINE = MergeTree ORDER BY id`,
			fill: []string{`INSERT INTO lq_schema.lq_xfer (id, name, amount, born, seen, flag, big, tags, attrs) VALUES
                 (1, 'it\'s "quoted"\nline \\ back', 1234.56, '2024-02-29', '2024-02-29 13:45:10.250', true,
                  -170141183460469231731687303715884105728, ['a', 'it\'s, [x]'], {'k': 1, 'it\'s': -2}),
                 (2, 'Ação ☃', -0.5, NULL, NULL, false, 0, [], {}),
                 (3, NULL, NULL, '1999-12-31', NULL, NULL, 170141183460469231731687303715884105727, ['z'], {'a': 0})`},
			compare: "id, name, amount, born, seen, flag, big, tags, attrs, total",
		}
	}
	return roundTripCase{
		create: `CREATE TABLE lq_schema.lq_xfer (
                id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, amount NUMERIC, born TEXT,
                seen TEXT, flag INTEGER, data BLOB, doc TEXT,
                total NUMERIC GENERATED ALWAYS AS (amount * 2) STORED)`,
		fill: []string{`INSERT INTO lq_schema.lq_xfer (name, amount, born, seen, flag, data, doc) VALUES
                 ('it''s "quoted"' || char(10) || 'line \ back', 1234.56, '2024-02-29',
                  '2024-02-29 13:45:10.250', 1, X'DEADBEEF', '{"a": [1, 2]}'),
                 ('Ação ☃', -0.5, NULL, NULL, 0, NULL, NULL),
                 (NULL, NULL, '1999-12-31', NULL, NULL, X'', '[]')`},
		compare: "id, name, amount, born, seen, flag, data, doc, total",
	}
}

func dialect(e model.Engine) string {
	switch e {
	case model.Postgres:
		return "postgres"
	case model.Oracle:
		return "oracle"
	case model.MySQL, model.MariaDB, model.ClickHouse:
		return "mysql"
	case model.SQLServer:
		return "sqlserver"
	case model.Cassandra:
		return "cassandra"
	}
	return "sqlite"
}

func mustRun(t *testing.T, s drivers.Session, sql string) []model.Row {
	t.Helper()
	r, err := s.Execute(bg, model.ExecRequest{SQL: sql, MaxRows: 0})
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return r.Rows
}

// texts shows rows with NULL as "<NULL>", for comparisons.
func texts(rows []model.Row) [][]string {
	out := make([][]string, len(rows))
	for i, row := range rows {
		out[i] = make([]string, len(row))
		for j, v := range row {
			if v == nil {
				out[i][j] = "<NULL>"
			} else {
				out[i][j] = *v
			}
		}
	}
	return out
}

func uniqueName(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// checkRoundTrip runs the round trip on s; schema replaces lq_schema, and
// Oracle names fold to uppercase.
func checkRoundTrip(t *testing.T, s drivers.Session, schema string) {
	t.Helper()
	e := s.Engine()
	c := caseFor(e)
	up := func(v string) string {
		if e == model.Oracle {
			return strings.ToUpper(v)
		}
		return v
	}
	name := uniqueName("lq_xfer_")
	sql := func(v string) string {
		return strings.ReplaceAll(strings.ReplaceAll(v, "lq_xfer", name), "lq_schema", schema)
	}
	table := up(name)
	target := qualified(e, schema, table)
	_, _ = s.Execute(bg, model.ExecRequest{SQL: "DROP TABLE " + target})
	mustRun(t, s, sql(c.create))
	t.Cleanup(func() { _, _ = s.Execute(bg, model.ExecRequest{SQL: "DROP TABLE " + target}) })
	for _, f := range c.fill {
		mustRun(t, s, sql(f))
	}
	// CQL cannot ORDER BY a regular column: rows are sorted here instead (the
	// first column is the integer key).
	order := " ORDER BY 1"
	if e == model.Cassandra {
		order = ""
	}
	sel := "SELECT " + up(c.compare) + " FROM " + target + order
	fetch := func() [][]string {
		rows := texts(mustRun(t, s, sel))
		if e == model.Cassandra {
			sort.SliceStable(rows, func(i, j int) bool {
				a, _ := strconv.ParseInt(rows[i][0], 10, 64)
				b, _ := strconv.ParseInt(rows[j][0], 10, 64)
				return a < b
			})
		}
		return rows
	}
	original := fetch()
	if len(original) != 3 {
		t.Fatalf("%d rows", len(original))
	}

	dir := t.TempDir()
	request := func(format ExportFormat, path string) ExportRequest {
		objects := []model.DbObject{{Name: table, Kind: "table"}}
		return ExportRequest{
			JobID: "test", Schema: schema, Objects: &objects, Format: format,
			Content: ContentAll, Path: path, Source: "LowQuery test export",
		}
	}

	// SQL script: drop the table, run the script.
	path := filepath.Join(dir, "script.sql")
	if _, err := Export(bg, s, request(FormatSQL, path), nil); err != nil {
		t.Fatalf("SQL export: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	mustRun(t, s, "DROP TABLE "+target)
	for _, stmt := range fixtures.Statements(script, dialect(e)) {
		if _, err := s.Execute(bg, model.ExecRequest{SQL: stmt}); err != nil {
			t.Fatalf("%v\n%s\n\nscript:\n%s", err, stmt, script)
		}
	}
	if got := fetch(); !reflect.DeepEqual(got, original) {
		t.Fatalf("SQL round trip:\n got %q\nwant %q\n%s", got, original, script)
	}

	// CSV and JSON: delete the rows, import the file.
	for _, f := range []struct {
		format ExportFormat
		name   string
	}{{FormatCSV, "rows.csv"}, {FormatCSVExcel, "excel.csv"}, {FormatJSON, "rows.json"}} {
		path := filepath.Join(dir, f.name)
		if _, err := Export(bg, s, request(f.format, path), nil); err != nil {
			t.Fatalf("%s: %v", f.name, err)
		}
		summary, err := Import(bg, s, ImportRequest{
			JobID: "test", Path: path, Schema: schema, Table: table, Replace: true,
		}, nil)
		if err != nil {
			content, _ := os.ReadFile(path)
			t.Fatalf("%s: %v\n%s", f.name, err, content)
		}
		if summary.Rows != 3 {
			t.Errorf("%s: %d rows", f.name, summary.Rows)
		}
		if got := fetch(); !reflect.DeepEqual(got, original) {
			content, _ := os.ReadFile(path)
			t.Fatalf("%s round trip:\n got %q\nwant %q\n%s", f.name, got, original, content)
		}
	}

	// Identity generators moved past the imported values (CQL has none: its
	// keys are always given).
	if e != model.Cassandra {
		mustRun(t, s, fmt.Sprintf("INSERT INTO %s (%s) VALUES ('after')", target, ident(e, up("name"))))
	}
	mustRun(t, s, "DROP TABLE "+target)
}

func openSession(t *testing.T, p model.ConnectionProfile, password *string) drivers.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(bg, 60*time.Second)
	defer cancel()
	s, err := engines.Open(ctx, p, password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func port(name string, fallback uint16) uint16 {
	if p, err := strconv.ParseUint(os.Getenv(name), 10, 16); err == nil {
		return uint16(p)
	}
	return fallback
}

func password(name string) *string {
	if pw := os.Getenv(name); pw != "" {
		return &pw
	}
	return nil
}

func serverProfile(t *testing.T, engine model.Engine, hostVar string) model.ConnectionProfile {
	t.Helper()
	host := os.Getenv(hostVar)
	if host == "" {
		t.Skip(hostVar + " is not set")
	}
	p := model.DefaultProfile()
	p.Name = "test"
	p.Engine = engine
	p.Host = host
	return p
}

// sqliteSession opens a new database file in a test folder.
func sqliteSession(t *testing.T) drivers.Session {
	t.Helper()
	dir, err := os.MkdirTemp("", "lq-transfer-")
	if err != nil {
		t.Fatal(err)
	}
	// Registered before the session's Close, so it runs after it. On Windows
	// an antivirus may still hold the file for a moment.
	t.Cleanup(func() {
		for range 20 {
			if os.RemoveAll(dir) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	p := model.DefaultProfile()
	p.Engine = model.SQLite
	p.Database = filepath.Join(dir, "xfer.db")
	p.CreateFile = true
	return openSession(t, p, nil)
}

func TestSQLiteExportImportRoundTrip(t *testing.T) {
	checkRoundTrip(t, sqliteSession(t), "main")
}

func TestPostgresExportImportRoundTrip(t *testing.T) {
	checkRoundTrip(t, postgresSession(t), "public")
}

func TestOracleExportImportRoundTrip(t *testing.T) {
	p := serverProfile(t, model.Oracle, "LQ_ORA_HOST")
	p.Port = port("LQ_ORA_PORT", 1521)
	p.User = env("LQ_ORA_USER", "system")
	p.Database = env("LQ_ORA_SERVICE", "FREEPDB1")
	p.OracleConnectType = model.OracleService
	s := openSession(t, p, password("LQ_ORA_PASSWORD"))
	checkRoundTrip(t, s, strings.ToUpper(p.User))
}

func TestMySQLExportImportRoundTrip(t *testing.T) {
	p := serverProfile(t, model.MySQL, "LQ_MYSQL_HOST")
	if os.Getenv("LQ_MYSQL_ENGINE") == "mariadb" {
		p.Engine = model.MariaDB
	}
	p.Port = port("LQ_MYSQL_PORT", 3306)
	p.User = env("LQ_MYSQL_USER", "root")
	p.Database = env("LQ_MYSQL_DB", "lowquery")
	p.SslMode = model.SslPrefer
	s := openSession(t, p, password("LQ_MYSQL_PASSWORD"))
	checkRoundTrip(t, s, p.Database)
}

func TestSQLServerExportImportRoundTrip(t *testing.T) {
	p := serverProfile(t, model.SQLServer, "LQ_MSSQL_HOST")
	p.Port = port("LQ_MSSQL_PORT", 1433)
	p.User = env("LQ_MSSQL_USER", "sa")
	p.Database = env("LQ_MSSQL_DB", "master")
	p.SslMode = model.SslPrefer
	pw := os.Getenv("LQ_MSSQL_PASSWORD")
	s := openSession(t, p, &pw)
	checkRoundTrip(t, s, "dbo")
}

func TestClickHouseExportImportRoundTrip(t *testing.T) {
	p := serverProfile(t, model.ClickHouse, "LQ_CLICKHOUSE_HOST")
	p.Port = port("LQ_CLICKHOUSE_PORT", 8123)
	p.User = os.Getenv("LQ_CLICKHOUSE_USER")
	p.SslMode = model.SslDisable
	s := openSession(t, p, password("LQ_CLICKHOUSE_PASSWORD"))
	db := uniqueName("lq_xfer_db_")
	mustRun(t, s, "CREATE DATABASE "+db)
	t.Cleanup(func() { _, _ = s.Execute(bg, model.ExecRequest{SQL: "DROP DATABASE IF EXISTS " + db}) })
	checkRoundTrip(t, s, db)
}

func cassandraSession(t *testing.T) drivers.Session {
	t.Helper()
	p := serverProfile(t, model.Cassandra, "LQ_CASSANDRA_HOST")
	p.Port = port("LQ_CASSANDRA_PORT", 9042)
	p.User = os.Getenv("LQ_CASSANDRA_USER")
	p.Datacenter = os.Getenv("LQ_CASSANDRA_DC")
	p.SslMode = model.SslDisable
	return openSession(t, p, password("LQ_CASSANDRA_PASSWORD"))
}

// cassandraKeyspace creates a keyspace of its own, dropped when the test
// ends (also when a check fails).
func cassandraKeyspace(t *testing.T, s drivers.Session) string {
	t.Helper()
	keyspace := uniqueName("lq_xfer_ks_")
	mustRun(t, s, "CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}")
	t.Cleanup(func() {
		_, _ = s.Execute(bg, model.ExecRequest{SQL: "DROP KEYSPACE IF EXISTS " + keyspace})
	})
	return keyspace
}

func TestCassandraExportImportRoundTrip(t *testing.T) {
	s := cassandraSession(t)
	checkRoundTrip(t, s, cassandraKeyspace(t, s))
}

func postgresSession(t *testing.T) drivers.Session {
	t.Helper()
	p := serverProfile(t, model.Postgres, "LQ_PG_HOST")
	p.Port = port("LQ_PG_PORT", 5432)
	p.User = env("LQ_PG_USER", "postgres")
	p.Database = env("LQ_PG_DB", "postgres")
	p.SslMode = model.SslPrefer
	return openSession(t, p, password("LQ_PG_PASSWORD"))
}

// A cancelled import rolls back on a real server, and the session goes on.
func TestPostgresImportStopsWhenCancelled(t *testing.T) {
	s := postgresSession(t)
	table := uniqueName("lq_xfer_cancel_")
	target := qualified(s.Engine(), "public", table)
	mustRun(t, s, "CREATE TABLE "+target+" (id integer PRIMARY KEY)")
	t.Cleanup(func() { _, _ = s.Execute(bg, model.ExecRequest{SQL: "DROP TABLE " + target}) })
	var content strings.Builder
	content.WriteString("id\n")
	for i := range 1000 {
		content.WriteString(strconv.Itoa(i+1) + "\n")
	}
	path := filepath.Join(t.TempDir(), "ids.csv")
	if err := os.WriteFile(path, []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var jobs Jobs
	ctx := jobs.Start(bg, "job", s)
	defer jobs.Finish("job")
	_, err := Import(ctx, s, ImportRequest{JobID: "job", Path: path, Schema: "public", Table: table}, func(p Progress) {
		if p.Rows == 200 {
			jobs.Cancel("job")
		}
	})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
		t.Fatalf("%v", err)
	}
	if got := texts(mustRun(t, s, "SELECT count(*) FROM "+target)); got[0][0] != "0" {
		t.Errorf("%q rows after a cancelled import", got)
	}
	if st := s.TxState(); !st.Autocommit || st.InTransaction {
		t.Errorf("%+v", st)
	}
}
