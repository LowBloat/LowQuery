package transfer

// ClickHouse: a stand-in server for what the script and the import send, and
// the round trip against a real one (LQ_CLICKHOUSE_HOST, LQ_CLICKHOUSE_PORT,
// LQ_CLICKHOUSE_USER, LQ_CLICKHOUSE_PASSWORD), in a database of its own that
// is dropped at the end.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/model"
)

func TestClickHouseNamesAndLiterals(t *testing.T) {
	e := model.ClickHouse
	if got := qualified(e, "we`b", `a\b`); got != "`we\\`b`.`a\\\\b`" {
		t.Error(got)
	}
	if got := text(e, `it's \ here`); got != `'it\'s \\ here'` {
		t.Error(got)
	}
	for _, c := range []struct {
		typeName string
		value    *string
		want     string
	}{
		{"Nullable(String)", nil, "NULL"},
		{"String", sp(`a'b\c`), `'a\'b\\c'`},
		{"UInt256", sp("115792089237316195423570985008687907853269984665640564039457584007913129639935"),
			"115792089237316195423570985008687907853269984665640564039457584007913129639935"},
		{"Bool", sp("sim"), "true"},
		{"Array(Nullable(String))", sp(`['it\'s',NULL]`), `['it\'s',NULL]`},
		{"DateTime64(3, 'UTC')", sp("2024-02-29 13:45:10.250"), "'2024-02-29 13:45:10.250'"},
		{"FixedString(2)", sp("\xff\x00"), "unhex('ff00')"},
	} {
		if got := literalTyped(e, columnKind(e, c.typeName), c.typeName, c.value); !strings.EqualFold(got, c.want) {
			t.Errorf("%s: %s, want %s", c.typeName, got, c.want)
		}
	}
	if got := literal(e, model.KindBinary, sp("0xDEAD")); got != "unhex('DEAD')" {
		t.Error(got)
	}
}

func TestClickHouseInsertsHoldManyRows(t *testing.T) {
	tg := &insertTarget{engine: model.ClickHouse, table: "`d`.`t`", columns: []string{"`n`"},
		kinds: []model.ValueKind{model.KindNumber}, types: []string{"UInt8"}, settings: "a = 1"}
	rows := make([]model.Row, 20_001)
	for i := range rows {
		rows[i] = model.Row{sp("1")}
	}
	got := insertStatements(tg, rows)
	if len(got) != 3 || strings.Count(got[0], "\n") != 10_000 || !strings.HasPrefix(got[0], "INSERT INTO `d`.`t` (`n`) SETTINGS a = 1 VALUES\n") {
		t.Fatalf("%d statements, the first: %.80s", len(got), got[0])
	}
	// Equal blocks of one script are told apart, always by the same token.
	if last := "INSERT INTO `d`.`t` (`n`) SETTINGS a = 1, insert_deduplication_token = 'bd8f907b497f3e81-3' VALUES (1)"; got[2] != last {
		t.Error(got[2])
	}
	if got[1] == got[0] || !strings.Contains(got[1], "-2' VALUES\n") {
		t.Errorf("%.160s", got[1])
	}
}

// fakeClickHouse answers each statement with the first answer whose prefix
// it has, and keeps every statement.
type fakeClickHouse struct {
	mu      sync.Mutex
	sent    []string
	answers [][2]string
}

func (f *fakeClickHouse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	sql := string(body)
	f.mu.Lock()
	f.sent = append(f.sent, sql)
	f.mu.Unlock()
	w.Header().Set("X-ClickHouse-Format", "TabSeparatedWithNamesAndTypes")
	if strings.HasPrefix(sql, "SELECT version()") {
		_, _ = io.WriteString(w, "a\tb\tc\td\nString\tString\tString\tString\n25.8.1.1\tana\tshop\t0\n")
		return
	}
	for _, a := range f.answers {
		if strings.HasPrefix(sql, a[0]) {
			_, _ = io.WriteString(w, a[1])
			return
		}
	}
}

func (f *fakeClickHouse) statements(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.sent {
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakeClickHouse) open(t *testing.T) drivers.Session {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	n, _ := strconv.Atoi(u.Port())
	return openSession(t, model.ConnectionProfile{
		Engine: model.ClickHouse, Host: u.Hostname(), Port: uint16(n), User: "ana", SslMode: model.SslDisable,
	}, nil)
}

const columnTypes = "name\ttype\tdefault_kind\tdefault_expression\tis_in_primary_key\nString\tString\tString\tString\tUInt8\n"

func TestClickHouseSchemaExport(t *testing.T) {
	names := func(rows string) string { return "name\nString\n" + rows }
	f := &fakeClickHouse{answers: [][2]string{
		{"SELECT name, engine FROM system.tables", "name\tengine\nString\tString\n" +
			"hits\tMergeTree\nall_hits\tDistributed\nper_day\tSummingMergeTree\nto_day\tMaterializedView\nown\tMaterializedView\ncities\tDictionary\n"},
		{"SELECT name FROM system.tables", names("hits\nper_day\n")},
		{"SELECT name FROM system.columns", names("day\n")},
		{"SELECT name, type, default_kind", columnTypes + "id\tUInt64\t\t\t1\nday\tDate\tMATERIALIZED\ttoday()\t0\n"},
		{"SHOW CREATE DICTIONARY", names("CREATE DICTIONARY shop.cities (id UInt64) PRIMARY KEY id\n")},
		{"SHOW CREATE TABLE `shop`.`to_day`", names("CREATE MATERIALIZED VIEW shop.to_day TO shop.per_day (`id` UInt64) AS SELECT id FROM shop.hits\n")},
		{"SHOW CREATE TABLE `shop`.`own`", names("CREATE MATERIALIZED VIEW shop.own (`id` UInt64) ENGINE = Log AS SELECT id FROM shop.hits\n")},
		{"SHOW CREATE", names("CREATE TABLE shop.x (`id` UInt64) ENGINE = Log\n")},
		{"SELECT `id` FROM", "id\nUInt64\n1\n2\n"},
	}}
	s := f.open(t)
	path := filepath.Join(t.TempDir(), "shop.sql")
	summary, err := Export(bg, s, ExportRequest{JobID: "test", Schema: "shop", Format: FormatSQL, Content: ContentAll, Path: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	script := string(raw)
	last := -1
	for _, part := range []string{
		"-- table hits", "-- dictionary cities", "-- matview own", "-- Data for hits",
		"INSERT INTO `shop`.`hits` (`id`) VALUES\n(1),\n(2);", "-- Data for per_day", "-- matview to_day",
	} {
		at := strings.Index(script, part)
		if at <= last {
			t.Fatalf("%q at %d, after %d:\n%s", part, at, last, script)
		}
		last = at
	}
	if strings.Contains(script, "Data for all_hits") || summary.Rows != 4 {
		t.Errorf("%d rows\n%s", summary.Rows, script)
	}
	if len(summary.Warnings) != 1 || !strings.Contains(summary.Warnings[0], "all_hits") {
		t.Errorf("%q", summary.Warnings)
	}
}

func TestClickHouseImport(t *testing.T) {
	f := &fakeClickHouse{answers: [][2]string{
		{"SELECT name FROM system.columns", "name\nString\nday\n"},
		{"SELECT name, type, default_kind", columnTypes + "id\tUInt64\t\t\t1\nseen\tDateTime\t\t\t0\nday\tDate\tMATERIALIZED\ttoday()\t0\n"},
	}}
	s := f.open(t)
	path := filepath.Join(t.TempDir(), "rows.csv")
	if err := os.WriteFile(path, []byte("id,seen,day\n1.234,31/12/2024 23:59,2024-12-31\n2,2024-12-31T10:00:00.5+03:00,\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := Import(bg, s, ImportRequest{JobID: "test", Path: path, Schema: "shop", Table: "hits", Replace: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Rows != 2 || !reflect.DeepEqual(summary.SkippedColumns, []string{"day"}) {
		t.Errorf("%+v", summary)
	}
	if got := f.statements("TRUNCATE"); !reflect.DeepEqual(got, []string{"TRUNCATE TABLE `shop`.`hits`"}) {
		t.Errorf("%q", got)
	}
	want := "INSERT INTO `shop`.`hits` (`id`, `seen`) SETTINGS date_time_input_format = 'best_effort', insert_deduplication_token = '*-1' VALUES\n" +
		"(1.234, '2024-12-31 23:59:00'),\n(2, '2024-12-31 10:00:00.5+03:00')"
	got := f.statements("INSERT")
	if len(got) != 1 || regexp.MustCompile(`'[A-Z2-7]{26}-`).ReplaceAllString(got[0], "'*-") != want {
		t.Errorf("%q", got)
	}
}

// ---------------------------------------------------------------------------
// A real server

func clickhouseSession(t *testing.T) drivers.Session {
	t.Helper()
	p := serverProfile(t, model.ClickHouse, "LQ_CLICKHOUSE_HOST")
	p.Port = port("LQ_CLICKHOUSE_PORT", 8123)
	p.User = env("LQ_CLICKHOUSE_USER", "default")
	p.SslMode = model.SslDisable
	return openSession(t, p, password("LQ_CLICKHOUSE_PASSWORD"))
}

func clickhouseDatabase(t *testing.T, s drivers.Session) string {
	t.Helper()
	database := uniqueName("lq_xfer_db_")
	mustRun(t, s, "CREATE DATABASE "+database)
	t.Cleanup(func() { _, _ = s.Execute(bg, model.ExecRequest{SQL: "DROP DATABASE IF EXISTS " + database}) })
	return database
}

func TestClickHouseExportImportRoundTrip(t *testing.T) {
	s := clickhouseSession(t)
	checkRoundTrip(t, s, clickhouseDatabase(t, s))
}

// The script of a database builds the same database again: views, the rows of
// a materialized view once, a dictionary, and bytes that are not text.
func TestClickHouseSchemaRoundTrip(t *testing.T) {
	s := clickhouseSession(t)
	db := clickhouseDatabase(t, s)
	for _, sql := range []string{
		"CREATE TABLE lq.hits (id UInt64, city String, raw String, n UInt32) ENGINE = MergeTree ORDER BY id",
		"CREATE TABLE lq.per_city (city String, n UInt64) ENGINE = SummingMergeTree ORDER BY city",
		"CREATE MATERIALIZED VIEW lq.to_city TO lq.per_city AS SELECT city, sum(n) AS n FROM lq.hits GROUP BY city",
		"CREATE MATERIALIZED VIEW lq.kept ENGINE = SummingMergeTree ORDER BY city AS SELECT city, count() AS c FROM lq.hits GROUP BY city",
		"CREATE VIEW lq.big AS SELECT * FROM lq.hits WHERE n > 1",
		"CREATE TABLE lq.memo (a Int8) ENGINE = Memory",
		"CREATE TABLE lq.nowhere (a Int8) ENGINE = Null",
		"CREATE DICTIONARY lq.cities (city String, n UInt64) PRIMARY KEY city SOURCE(CLICKHOUSE(DB 'lq' TABLE 'per_city')) LIFETIME(0) LAYOUT(COMPLEX_KEY_HASHED())",
		"INSERT INTO lq.hits VALUES (1, 'Vitória', unhex('00FF80'), 2), (2, 'it''s \\\\ ;', 'x', 1)",
		"INSERT INTO lq.memo VALUES (7)",
	} {
		mustRun(t, s, strings.ReplaceAll(sql, "lq", db))
	}
	read := func() [][]string {
		var out [][]string
		for _, sql := range []string{
			"SELECT id, city, hex(raw), n FROM lq.hits ORDER BY id",
			"SELECT city, sum(n) FROM lq.per_city GROUP BY city ORDER BY city",
			"SELECT city, sum(c) FROM lq.kept GROUP BY city ORDER BY city",
			"SELECT id FROM lq.big ORDER BY id",
			"SELECT a FROM lq.memo",
		} {
			out = append(out, texts(mustRun(t, s, strings.ReplaceAll(sql, "lq", db)))...)
		}
		return out
	}
	original := read()
	path := filepath.Join(t.TempDir(), "db.sql")
	summary, err := Export(bg, s, ExportRequest{JobID: "test", Schema: db, Format: FormatSQL, Content: ContentAll, Path: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Warnings) != 1 || !strings.Contains(summary.Warnings[0], "nowhere") {
		t.Errorf("%q", summary.Warnings)
	}
	raw, _ := os.ReadFile(path)
	mustRun(t, s, "DROP DATABASE "+db+" SYNC")
	mustRun(t, s, "CREATE DATABASE "+db)
	for _, stmt := range fixtures.Statements(string(raw), "clickhouse") {
		if _, err := s.Execute(bg, model.ExecRequest{SQL: stmt}); err != nil {
			t.Fatalf("%v\n%s\n\nscript:\n%s", err, stmt, raw)
		}
	}
	if got := read(); !reflect.DeepEqual(got, original) {
		t.Fatalf("\n got %q\nwant %q\n%s", got, original, raw)
	}
	objects, err := s.ListObjects(bg, db)
	if err != nil || len(objects) != 8 {
		t.Errorf("%v %v", objects, err)
	}
}

// A script brings back every row of a table that drops repeated blocks, as
// replicated ones do, even when its blocks are all the same.
func TestClickHouseScriptKeepsEqualBlocks(t *testing.T) {
	s := clickhouseSession(t)
	db := clickhouseDatabase(t, s)
	mustRun(t, s, "CREATE TABLE "+db+".t (event LowCardinality(String)) ENGINE = MergeTree ORDER BY tuple()"+
		" SETTINGS non_replicated_deduplication_window = 100")
	mustRun(t, s, "INSERT INTO "+db+".t SELECT 'click' FROM numbers(30000)")
	path := filepath.Join(t.TempDir(), "t.sql")
	if _, err := Export(bg, s, ExportRequest{JobID: "test", Schema: db, Format: FormatSQL, Content: ContentAll, Path: path}, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	mustRun(t, s, "DROP TABLE "+db+".t SYNC")
	for _, stmt := range fixtures.Statements(string(raw), "clickhouse") {
		mustRun(t, s, stmt)
	}
	if got := texts(mustRun(t, s, "SELECT count() FROM "+db+".t")); got[0][0] != "30000" {
		t.Errorf("%q", got)
	}
}

// Importing the same rows twice keeps both, and dates in ISO 8601 go in.
func TestClickHouseImportsTwice(t *testing.T) {
	s := clickhouseSession(t)
	db := clickhouseDatabase(t, s)
	mustRun(t, s, "CREATE TABLE "+db+".t (id UInt32, seen DateTime('UTC'), fine DateTime64(3, 'UTC')) ENGINE = MergeTree ORDER BY id"+
		" SETTINGS non_replicated_deduplication_window = 100")
	path := filepath.Join(t.TempDir(), "rows.json")
	var rows []string
	for i := range 12_000 {
		rows = append(rows, fmt.Sprintf(`{"id": %d, "seen": "2024-12-31T23:59:59.5Z", "fine": "2024-12-31T23:59:59.5Z"}`, i))
	}
	if err := os.WriteFile(path, []byte("["+strings.Join(rows, ",")+"]"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := Import(bg, s, ImportRequest{JobID: "test", Path: path, Schema: db, Table: "t"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	got := texts(mustRun(t, s, "SELECT count(), uniqExact(id), toString(any(seen)), toString(any(fine)) FROM "+db+".t"))
	if want := [][]string{{"24000", "12000", "2024-12-31 23:59:59", "2024-12-31 23:59:59.500"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
}
