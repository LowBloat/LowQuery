package mcp

// The MCP server against real servers, one test per engine, through the
// in-memory client. They run only with the variables of the driver
// integration tests and skip without them:
//
//   - PostgreSQL: LQ_PG_HOST, LQ_PG_PORT, LQ_PG_USER, LQ_PG_PASSWORD, LQ_PG_DB
//   - Oracle: LQ_ORA_HOST, LQ_ORA_PORT, LQ_ORA_SERVICE, LQ_ORA_USER, LQ_ORA_PASSWORD
//   - MySQL and MariaDB: LQ_MYSQL_HOST, LQ_MYSQL_PORT, LQ_MYSQL_USER,
//     LQ_MYSQL_PASSWORD, LQ_MYSQL_DB, LQ_MYSQL_ENGINE
//   - SQL Server: LQ_MSSQL_HOST, LQ_MSSQL_PORT, LQ_MSSQL_USER, LQ_MSSQL_PASSWORD, LQ_MSSQL_DB
//   - Redis: LQ_REDIS_HOST, LQ_REDIS_PORT, LQ_REDIS_PASSWORD
//   - Cassandra: LQ_CASSANDRA_HOST, LQ_CASSANDRA_PORT (9042), LQ_CASSANDRA_USER,
//     LQ_CASSANDRA_PASSWORD, LQ_CASSANDRA_DC
//   - ClickHouse: LQ_CLICKHOUSE_HOST, LQ_CLICKHOUSE_PORT (8123), LQ_CLICKHOUSE_USER,
//     LQ_CLICKHOUSE_PASSWORD
//   - MongoDB: LQ_MONGODB_HOST, LQ_MONGODB_PORT (27017), LQ_MONGODB_USER,
//     LQ_MONGODB_PASSWORD
//
// Each test writes a connections.json with a read, an off and a write
// profile for the same server, creates objects named lq_mcp_e2e_<run>_*
// through the write connection and drops them at the end, also when a check
// fails (Cassandra: the keyspace lq_mcp_e2e_<run>; MongoDB: collections in the
// database lq_mcp_e2e). The SQL below is written
// with the bare lq_mcp_e2e prefix; the harness adds the run tag.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/engines"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	// normalLimit is the time limit of the main client.
	normalLimit = 30 * time.Second
	// shortLimit is the time limit of the second client, for slow calls.
	shortLimit  = 3 * time.Second
	readOnlyMsg = "read-only for AI agents"
	e2eParent   = "lq_mcp_e2e_parent"
	// e2eChild is the child table's name, mixed case with a space.
	e2eChild  = "lq_mcp_e2e Child"
	e2eUpdate = "UPDATE lq_mcp_e2e_parent SET name = 'uno' WHERE id = 1"
)

// e2e is two clients on one connections.json: c with the normal time
// limit, short with shortLimit.
type e2e struct {
	t                       *testing.T
	dir                     string
	c, short                *testClient
	server                  *server
	prefix                  string
	ro, rw                  string
	roName, rwName, offName string
}

// startE2e connects to the engine's test server (or skips), drops leftovers
// of cleanup now and again when the test ends, and starts the clients.
func startE2e(t *testing.T, engine, tag string, cleanup []string) *e2e {
	t.Helper()
	target, pw := targetOf(t, engine)
	e := &e2e{t: t, prefix: "lq_mcp_e2e_" + runTag()}
	runAll := func() {
		ctx := context.Background()
		s, err := engines.Open(ctx, target, pw)
		if err != nil {
			t.Errorf("connect for cleanup: %v", err)
			return
		}
		defer s.Close()
		for _, sql := range cleanup {
			_, _ = execOn(ctx, s, e.n(sql))
		}
	}
	runAll()
	// Registered first, so it runs after the servers have stopped.
	t.Cleanup(runAll)

	e.dir = t.TempDir()
	run := runTag()
	profile := func(suffix string, access model.AiAccess) model.ConnectionProfile {
		p := target
		p.ID = fmt.Sprintf("e2e-%s-%s-%s", tag, suffix, run)
		p.Name = fmt.Sprintf("E2E %s %s", tag, suffix)
		p.AiAccess = access
		return p
	}
	ro, off, rw := profile("read", accessRead), profile("off", "off"), profile("write", accessWrite)
	for _, p := range []model.ConnectionProfile{ro, off, rw} {
		setTestPassword(p.ID, pw)
	}
	writeProfiles(t, e.dir, ro, off, rw)
	e.c, e.server = startClient(t, e.dir, normalLimit)
	e.short, _ = startClient(t, e.dir, shortLimit)
	e.c.initialize("2025-11-25")
	e.short.initialize("2025-11-25")
	e.ro, e.rw = ro.ID, rw.ID
	e.roName, e.rwName, e.offName = ro.Name, rw.Name, off.Name
	return e
}

// n adds the run tag to the object names in s.
func (e *e2e) n(s string) string { return strings.ReplaceAll(s, "lq_mcp_e2e", e.prefix) }

func (e *e2e) named(args map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range args {
		if s, ok := v.(string); ok {
			v = e.n(s)
		}
		out[k] = v
	}
	return out
}

func (e *e2e) ok(tool string, args map[string]any) map[string]any {
	e.t.Helper()
	args = e.named(args)
	r := e.c.call(tool, args)
	if isErr(r) {
		e.t.Fatalf("%s %s: %s", tool, jsonText(args), textOf(r))
	}
	return r
}

// refused returns the text of a refused call.
func (e *e2e) refused(tool string, args map[string]any) string {
	e.t.Helper()
	args = e.named(args)
	r := e.c.call(tool, args)
	if !isErr(r) {
		e.t.Fatalf("%s %s was not refused: %s", tool, jsonText(args), textOf(r))
	}
	return textOf(r)
}

func (e *e2e) query(connection, sql string) [][]*string {
	e.t.Helper()
	return rowsOf(e.ok("query", map[string]any{"connection": connection, "sql": sql}))
}

func (e *e2e) read(sql string) [][]*string {
	e.t.Helper()
	return e.query(e.ro, sql)
}

// write runs execute on the write connection; the structured result.
func (e *e2e) write(sql string) map[string]any {
	e.t.Helper()
	return structuredOf(e.ok("execute", map[string]any{"connection": e.rw, "sql": sql}))
}

// value is one value read through the write connection.
func (e *e2e) value(sql string) *string {
	e.t.Helper()
	rows := e.query(e.rw, sql)
	if len(rows) == 0 || len(rows[0]) == 0 {
		return nil
	}
	return rows[0][0]
}

// onRead runs op on the agent's session of the read connection, as tools do.
func (e *e2e) onRead(kind callKind, op func(ctx context.Context, s drivers.Session) error) error {
	e.t.Helper()
	all, err := e.server.agentProfiles()
	if err != nil {
		e.t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(p model.ConnectionProfile) bool { return p.ID == e.ro })
	return e.server.run(all[i], kind, newCancel(), func(ctx context.Context, s drivers.Session) error {
		return op(ctx, s)
	})
}

// checkConnections: read and write are listed, off is not and cannot be
// used.
func (e *e2e) checkConnections() {
	e.t.Helper()
	list := e.ok("list_connections", map[string]any{})
	conns := arr(structuredOf(list)["connections"])
	names := []string{}
	for _, c := range conns {
		names = append(names, mapOf(c)["name"].(string))
	}
	if !slices.Equal(names, []string{e.roName, e.rwName}) {
		e.t.Fatal(names)
	}
	if mapOf(conns[0])["access"] != "read" || mapOf(conns[1])["access"] != "write" {
		e.t.Fatal(conns)
	}
	if strings.Contains(textOf(list), e.offName) {
		e.t.Fatal(textOf(list))
	}
	if m := e.refused("list_schemas", map[string]any{"connection": e.offName}); !strings.Contains(m, "Unknown connection") {
		e.t.Fatal(m)
	}
}

// checkTimeLimit runs a call on the short client that goes past its limit,
// then a quick one on the same connection.
func (e *e2e) checkTimeLimit(connection, tool, slow, quick string) {
	e.t.Helper()
	started := time.Now()
	r := e.short.call(tool, e.named(map[string]any{"connection": connection, "sql": slow}))
	if !isErr(r) || !strings.Contains(textOf(r), "longer than 3 s") {
		e.t.Fatalf("%s: %s", slow, textOf(r))
	}
	if time.Since(started) >= 20*time.Second {
		e.t.Fatalf("%s took %s", slow, time.Since(started))
	}
	r = e.short.call("query", e.named(map[string]any{"connection": connection, "sql": quick}))
	if isErr(r) {
		e.t.Fatalf("after the time limit: %s", textOf(r))
	}
}

func (e *e2e) log() []AuditEntry {
	e.t.Helper()
	log, err := ReadRecent(e.dir, 10_000)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, entry := range log {
		if entry.Client != "test-client 1.0" {
			e.t.Fatalf("%+v", entry)
		}
	}
	return log
}

func is(p *string, s string) bool { return p != nil && *p == s }

func contains(p *string, s string) bool { return p != nil && strings.Contains(*p, s) }

// hasEntry fails the test when no entry of log matches.
func hasEntry(t *testing.T, log []AuditEntry, what string, match func(AuditEntry) bool) {
	t.Helper()
	if !slices.ContainsFunc(log, match) {
		t.Fatalf("no log entry for %s: %s", what, jsonText(log))
	}
}

// checkLog checks the entries every test leaves in the activity log.
func (e *e2e) checkLog(update string) {
	e.t.Helper()
	log := e.log()
	ro := func(a AuditEntry) bool { return is(a.ConnectionID, e.ro) && is(a.ConnectionName, e.roName) }
	rw := func(a AuditEntry) bool { return is(a.ConnectionID, e.rw) && is(a.ConnectionName, e.rwName) }
	hasEntry(e.t, log, "list_connections", func(a AuditEntry) bool {
		return a.Tool == "list_connections" && a.OK && a.ConnectionID == nil
	})
	hasEntry(e.t, log, "search_objects", func(a AuditEntry) bool { return a.Tool == "search_objects" && a.OK && ro(a) })
	hasEntry(e.t, log, "a read", func(a AuditEntry) bool { return a.Tool == "query" && a.OK && ro(a) && a.Rows != nil })
	hasEntry(e.t, log, "the update", func(a AuditEntry) bool {
		return a.Tool == "execute" && a.OK && rw(a) && a.Rows != nil && *a.Rows == 1 && is(a.Detail, e.n(update))
	})
	hasEntry(e.t, log, "a refused change", func(a AuditEntry) bool {
		return a.Tool == "query" && !a.OK && ro(a) && contains(a.Error, readOnlyMsg)
	})
	hasEntry(e.t, log, "execute on the read connection", func(a AuditEntry) bool { return a.Tool == "execute" && !a.OK && ro(a) })
	hasEntry(e.t, log, "the time limit", func(a AuditEntry) bool {
		return !a.OK && a.ConnectionID != nil && contains(a.Error, "longer than")
	})
	hasEntry(e.t, log, "the off connection", func(a AuditEntry) bool {
		return !a.OK && a.ConnectionID == nil && a.Tool == "list_schemas"
	})
}

func eqFold(v any, s string) bool {
	text, ok := v.(string)
	return ok && equalFoldASCII(text, s)
}

func args(kv ...any) map[string]any {
	out := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

// ---------------------------------------------------------------------------
// SQL engines

// sqlSpec is what differs between SQL engines in the shared checks.
type sqlSpec struct {
	tag string
	// child is the child table as written in SQL.
	child string
	// setup creates the parent and child tables and fills them: parents 1
	// one, 2 two, 3 three; children 10→1 'a', 11→1 NULL, 12→2 'c'.
	setup []string
	// cleanup drops everything the test may create.
	cleanup []string
	// refusedReads are refused by the read check on this engine only.
	refusedReads []string
	// txControl is transaction control, refused by execute.
	txControl []string
	// quick is a read that returns one row.
	quick string
	// deletePlan is part of the plan of DELETE FROM lq_mcp_e2e_parent WHERE
	// id = 3, if any.
	deletePlan string
}

// sqlCommon runs the checks from the connection list to the read check
// refusals, on fresh tables.
func sqlCommon(e *e2e, spec *sqlSpec) {
	t := e.t
	t.Helper()
	ro, rw := e.ro, e.rw
	parent, child := e.n(e2eParent), e.n(e2eChild)
	e.checkConnections()

	// Setup through the write connection.
	for _, stmt := range spec.setup {
		r := e.write(stmt)
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(stmt)), "insert") && r["rowsAffected"] != float64(3) {
			t.Fatalf("%s: %v", stmt, r)
		}
	}

	// Catalog.
	d := e.ok("describe_table", args("connection", ro, "table", e2eChild))
	s := structuredOf(d)
	if s["table"] != child {
		t.Fatal(jsonText(s))
	}
	cols := arr(s["columns"])
	names := []string{}
	for _, c := range cols {
		names = append(names, lowerASCII(mapOf(c)["name"].(string)))
	}
	if !slices.Equal(names, []string{"id", "parent_id", "note"}) ||
		mapOf(cols[0])["primaryKey"] != true || mapOf(cols[1])["primaryKey"] != false ||
		mapOf(cols[1])["nullable"] != false || mapOf(cols[2])["nullable"] != true {
		t.Fatal(jsonText(s))
	}
	fks := arr(s["foreignKeys"])
	if len(fks) != 1 {
		t.Fatal(jsonText(s))
	}
	fk := mapOf(fks[0])
	if !eqFold(fk["name"], e.n("lq_mcp_e2e_fk")) || !eqFold(fk["refTable"], parent) ||
		!eqFold(arr(fk["columns"])[0], "parent_id") || !eqFold(arr(fk["refColumns"])[0], "id") {
		t.Fatal(jsonText(s))
	}
	if !strings.Contains(textOf(d), "PK") {
		t.Fatal(textOf(d))
	}

	// Parent by its unquoted name in another case: the catalog finds it.
	d = e.ok("describe_table", args("connection", ro, "table", strings.ToUpper(parent)))
	s = structuredOf(d)
	if !eqFold(s["table"], parent) ||
		!slices.ContainsFunc(arr(s["referencedBy"]), func(f any) bool { return mapOf(f)["table"] == child }) {
		t.Fatal(jsonText(s))
	}
	if m := e.refused("describe_table", args("connection", ro, "table", "lq_mcp_e2e_missing")); !strings.Contains(m, "not found") {
		t.Fatal(m)
	}

	found := e.ok("search_objects", args("connection", ro, "pattern", "lq_mcp_e2e"))
	matches := arr(structuredOf(found)["matches"])
	for _, table := range []string{parent, child} {
		if !slices.ContainsFunc(matches, func(m any) bool {
			return eqFold(mapOf(m)["table"], table) && mapOf(m)["column"] == nil
		}) {
			t.Fatalf("%s: %s", table, jsonText(matches))
		}
	}
	found = e.ok("search_objects", args("connection", ro, "pattern", "parent_id", "limit", 200))
	matches = arr(structuredOf(found)["matches"])
	if !slices.ContainsFunc(matches, func(m any) bool {
		return mapOf(m)["table"] == child && eqFold(mapOf(m)["column"], "parent_id")
	}) {
		t.Fatal(jsonText(matches))
	}

	schemas := e.ok("list_schemas", args("connection", ro))
	current, ok := structuredOf(schemas)["current"].(string)
	if !ok || !slices.ContainsFunc(arr(structuredOf(schemas)["schemas"]), func(s any) bool { return eqFold(s, current) }) {
		t.Fatalf("%s: %s", current, textOf(schemas))
	}
	tables := e.ok("list_tables", args("connection", ro))
	s = structuredOf(tables)
	if s["schema"] != current {
		t.Fatal(jsonText(s))
	}
	for _, table := range []string{parent, child} {
		if !slices.ContainsFunc(arr(s["tables"]), func(o any) bool {
			return eqFold(mapOf(o)["name"], table) && mapOf(o)["kind"] == "table"
		}) {
			t.Fatalf("%s: %s", table, jsonText(s))
		}
	}
	tables = e.ok("list_tables", args("connection", ro, "schema", current))
	if len(arr(structuredOf(tables)["tables"])) < 2 {
		t.Fatal(textOf(tables))
	}

	// Plans, without running the statement.
	plan := e.ok("explain", args("connection", ro, "sql", "SELECT * FROM "+spec.child+" WHERE parent_id = 1"))
	if strings.TrimSpace(textOf(plan)) == "" {
		t.Fatal("empty plan")
	}
	plan = e.ok("explain", args("connection", ro, "sql", "DELETE FROM lq_mcp_e2e_parent WHERE id = 3"))
	if strings.TrimSpace(textOf(plan)) == "" {
		t.Fatal("empty plan")
	}
	if spec.deletePlan != "" && !strings.Contains(textOf(plan), e.n(spec.deletePlan)) {
		t.Fatal(textOf(plan))
	}
	if m := e.refused("explain", args("connection", ro, "sql", "EXPLAIN SELECT 1")); !strings.Contains(m, "Pass the statement itself") {
		t.Fatal(m)
	}

	// Queries on the read connection.
	const parents = "[1, one] [2, two] [3, three]"
	q := e.ok("query", args("connection", ro, "sql", "SELECT id, name FROM lq_mcp_e2e_parent ORDER BY id;"))
	if showRows(rowsOf(q)) != parents || structuredOf(q)["rowCount"] != float64(3) || structuredOf(q)["truncated"] != false {
		t.Fatal(jsonText(q))
	}
	if !strings.Contains(textOf(q), "| 2 | two |") {
		t.Fatal(textOf(q))
	}
	q = e.ok("query", args("connection", ro, "sql", "SELECT id, name FROM lq_mcp_e2e_parent ORDER BY id", "max_rows", 2))
	if showRows(rowsOf(q)) != "[1, one] [2, two]" || structuredOf(q)["rowCount"] != float64(2) || structuredOf(q)["truncated"] != true {
		t.Fatal(jsonText(q))
	}
	if !strings.Contains(textOf(q), "more rows exist") {
		t.Fatal(textOf(q))
	}
	joined := e.read("SELECT c.id, p.name, c.note FROM " + spec.child + " c JOIN lq_mcp_e2e_parent p ON p.id = c.parent_id ORDER BY c.id")
	if got := showRows(joined); got != "[10, one, a] [11, one, <nil>] [12, two, c]" {
		t.Fatal(got)
	}
	if m := e.refused("query", args("connection", ro, "sql", "SELECT nope FROM lq_mcp_e2e_parent")); !strings.Contains(strings.ToLower(m), "nope") {
		t.Fatal(m)
	}

	// Read-only, check level: refused before reaching the server.
	common := []string{
		"INSERT INTO lq_mcp_e2e_parent (id, name) VALUES (9, 'x')",
		"UPDATE lq_mcp_e2e_parent SET name = 'x'",
		"DELETE FROM lq_mcp_e2e_parent",
		"TRUNCATE TABLE lq_mcp_e2e_parent",
		"DROP TABLE lq_mcp_e2e_parent",
		"CREATE TABLE lq_mcp_e2e_x (id int)",
		"ALTER TABLE lq_mcp_e2e_parent ADD extra int",
		"WITH x AS (SELECT 1 AS n) DELETE FROM lq_mcp_e2e_parent",
	}
	for _, stmt := range append(common, spec.refusedReads...) {
		if m := e.refused("query", args("connection", ro, "sql", stmt)); !strings.Contains(m, readOnlyMsg) {
			t.Fatalf("%s: %s", stmt, m)
		}
	}
	if m := e.refused("query", args("connection", ro, "sql", "SELECT 1 FROM lq_mcp_e2e_parent; DELETE FROM lq_mcp_e2e_parent")); !strings.Contains(m, "one statement per call") {
		t.Fatal(m)
	}
	for _, stmt := range []string{
		"DELETE FROM lq_mcp_e2e_parent",
		"DROP TABLE lq_mcp_e2e_parent",
		"SELECT 1 FROM lq_mcp_e2e_parent",
	} {
		if m := e.refused("execute", args("connection", ro, "sql", stmt)); !strings.Contains(m, readOnlyMsg) {
			t.Fatalf("%s: %s", stmt, m)
		}
	}
	// query on the write connection is still read-only.
	if m := e.refused("query", args("connection", rw, "sql", "DELETE FROM lq_mcp_e2e_parent")); !strings.Contains(m, "use execute") {
		t.Fatal(m)
	}
	checkUnchanged(e, spec.child, "one", "two", "three")
}

// checkUnchanged: the tables hold what setup wrote, with these parent
// names, as the write connection sees them.
func checkUnchanged(e *e2e, child string, names ...string) {
	e.t.Helper()
	parents := e.query(e.rw, "SELECT id, name FROM lq_mcp_e2e_parent ORDER BY id")
	want := []string{}
	for i, n := range names {
		want = append(want, "["+strconv.Itoa(i+1)+", "+n+"]")
	}
	if got := showRows(parents); got != strings.Join(want, " ") {
		e.t.Fatal(got)
	}
	if n := e.value("SELECT count(*) FROM " + child); !is(n, "3") {
		e.t.Fatal(n)
	}
}

// sqlWrites: the update commits and the read connection sees it;
// transaction control is refused.
func sqlWrites(e *e2e, spec *sqlSpec) {
	t := e.t
	t.Helper()
	if r := e.write(e2eUpdate); r["rowsAffected"] != float64(1) {
		t.Fatal(jsonText(r))
	}
	if got := showRows(e.read("SELECT name FROM lq_mcp_e2e_parent WHERE id = 1")); got != "[uno]" {
		t.Fatal(got)
	}
	for _, stmt := range spec.txControl {
		if m := e.refused("execute", args("connection", e.rw, "sql", stmt)); !strings.Contains(m, "Transaction control") {
			t.Fatalf("%s: %s", stmt, m)
		}
	}
	m := e.refused("execute", args("connection", e.rw, "sql",
		"UPDATE lq_mcp_e2e_parent SET name = 'a' WHERE id = 2; UPDATE lq_mcp_e2e_parent SET name = 'b' WHERE id = 3"))
	if !strings.Contains(m, "one statement per call") {
		t.Fatal(m)
	}
	checkUnchanged(e, spec.child, "uno", "two", "three")
}

// sqlEngine runs the checks of one SQL engine: engine holds the
// engine-level read-only checks, tail the transaction and time-limit checks.
func sqlEngine(t *testing.T, target string, spec *sqlSpec, engine, tail func(e *e2e)) {
	e := startE2e(t, target, spec.tag, spec.cleanup)
	sqlCommon(e, spec)
	engine(e)
	checkUnchanged(e, spec.child, "one", "two", "three")
	sqlWrites(e, spec)
	tail(e)
	checkUnchanged(e, spec.child, "uno", "two", "three")
	e.checkLog(e2eUpdate)
}

// ---------------------------------------------------------------------------
// PostgreSQL

var pgSpec = sqlSpec{
	tag:   "pg",
	child: `"lq_mcp_e2e Child"`,
	setup: []string{
		"CREATE TABLE lq_mcp_e2e_parent (id int PRIMARY KEY, name text NOT NULL)",
		`CREATE TABLE "lq_mcp_e2e Child" (id int PRIMARY KEY, ` +
			"parent_id int NOT NULL CONSTRAINT lq_mcp_e2e_fk REFERENCES lq_mcp_e2e_parent (id), note text)",
		"INSERT INTO lq_mcp_e2e_parent VALUES (1, 'one'), (2, 'two'), (3, 'three')",
		`INSERT INTO "lq_mcp_e2e Child" VALUES (10, 1, 'a'), (11, 1, NULL), (12, 2, 'c')`,
		// Writes, but reads like a plain function call.
		"CREATE FUNCTION lq_mcp_e2e_touch() RETURNS int LANGUAGE plpgsql AS $$ " +
			"BEGIN UPDATE lq_mcp_e2e_parent SET name = 'touched' WHERE id = 1; RETURN 1; END $$",
	},
	cleanup: []string{
		"DROP FUNCTION IF EXISTS lq_mcp_e2e_touch()",
		`DROP TABLE IF EXISTS "lq_mcp_e2e Child"`,
		"DROP TABLE IF EXISTS lq_mcp_e2e_parent",
	},
	refusedReads: []string{
		"SELECT setval('lq_mcp_e2e_seq', 5)",
		"SELECT nextval('lq_mcp_e2e_seq')",
		"SELECT set_config('default_transaction_read_only', 'off', false)",
		"EXPLAIN ANALYZE DELETE FROM lq_mcp_e2e_parent",
		"SELECT * INTO lq_mcp_e2e_copy FROM lq_mcp_e2e_parent",
		"COPY lq_mcp_e2e_parent TO STDOUT",
		"CALL lq_mcp_e2e_proc()",
	},
	txControl:  []string{"BEGIN", "START TRANSACTION", "COMMIT", "ROLLBACK", "SAVEPOINT x", "END"},
	quick:      "SELECT 1",
	deletePlan: "Delete on lq_mcp_e2e_parent",
}

func TestMCPPostgresServer(t *testing.T) {
	sqlEngine(t, "postgres", &pgSpec, func(e *e2e) {
		ro := e.ro
		const objects = "SELECT count(*) FROM pg_largeobject_metadata"
		largeObjects := e.value(objects)
		// The read check lets a user function through; the read-only
		// transaction refuses the write inside it.
		if m := e.refused("query", args("connection", ro, "sql", "SELECT lq_mcp_e2e_touch()")); !strings.Contains(m, "read-only transaction") {
			t.Fatal(m)
		}
		// Large objects are refused before they reach the server.
		if m := e.refused("query", args("connection", ro, "sql", "SELECT lo_creat(-1)")); !strings.Contains(m, "not allowed") {
			t.Fatal(m)
		}
		if got := e.value(objects); jsonText(got) != jsonText(largeObjects) {
			t.Fatal(got)
		}

		// The agent's session itself refuses writes.
		err := e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			_, err := execOn(ctx, s, e.n("UPDATE lq_mcp_e2e_parent SET name = 'x' WHERE id = 1"))
			return err
		})
		if err == nil || !strings.Contains(apperr.From(err).Message, "read-only transaction") {
			t.Fatal(err)
		}
		// A call that turns its own transaction read-write (SET is not a
		// read, so agents cannot) still has its work rolled back.
		var affected *uint64
		err = e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			if _, err := execOn(ctx, s, "SET TRANSACTION READ WRITE"); err != nil {
				return err
			}
			r, err := execOn(ctx, s, e.n("UPDATE lq_mcp_e2e_parent SET name = 'x' WHERE id = 3"))
			if r != nil {
				affected = r.RowsAffected
			}
			return err
		})
		if err != nil || affected == nil || *affected != 1 {
			t.Fatal(affected, err)
		}
	}, func(e *e2e) {
		e.checkTimeLimit(e.ro, "query", "SELECT pg_sleep(30)", pgSpec.quick)
	})
}

// ---------------------------------------------------------------------------
// MySQL and MariaDB

var mysqlSpec = sqlSpec{
	tag:   "mysql",
	child: "`lq_mcp_e2e Child`",
	setup: []string{
		"CREATE TABLE lq_mcp_e2e_parent (id int PRIMARY KEY, name varchar(50) NOT NULL) ENGINE=InnoDB",
		"CREATE TABLE `lq_mcp_e2e Child` (id int PRIMARY KEY, parent_id int NOT NULL, note varchar(50), " +
			"CONSTRAINT lq_mcp_e2e_fk FOREIGN KEY (parent_id) REFERENCES lq_mcp_e2e_parent (id)) ENGINE=InnoDB",
		"INSERT INTO lq_mcp_e2e_parent VALUES (1, 'one'), (2, 'two'), (3, 'three')",
		"INSERT INTO `lq_mcp_e2e Child` VALUES (10, 1, 'a'), (11, 1, NULL), (12, 2, 'c')",
		// Writes, but reads like a plain function call.
		"CREATE FUNCTION lq_mcp_e2e_touch() RETURNS int DETERMINISTIC MODIFIES SQL DATA " +
			"BEGIN UPDATE lq_mcp_e2e_parent SET name = 'touched' WHERE id = 1; RETURN 1; END",
		// Leaves a transaction open when called.
		"CREATE PROCEDURE lq_mcp_e2e_open() " +
			"BEGIN START TRANSACTION; UPDATE lq_mcp_e2e_parent SET name = 'open' WHERE id = 2; END",
	},
	cleanup: []string{
		"DROP FUNCTION IF EXISTS lq_mcp_e2e_touch",
		"DROP PROCEDURE IF EXISTS lq_mcp_e2e_open",
		"DROP TABLE IF EXISTS `lq_mcp_e2e Child`, lq_mcp_e2e_parent",
	},
	refusedReads: []string{
		"REPLACE INTO lq_mcp_e2e_parent VALUES (9, 'x')",
		"SELECT * FROM lq_mcp_e2e_parent INTO OUTFILE '/tmp/lq_mcp_e2e'",
		"SELECT name INTO @x FROM lq_mcp_e2e_parent LIMIT 1",
		"SET @x = 1",
		"CALL lq_mcp_e2e_open()",
		"DO SLEEP(1)",
		"EXPLAIN ANALYZE SELECT * FROM lq_mcp_e2e_parent",
		"LOCK TABLES lq_mcp_e2e_parent READ",
	},
	txControl: []string{
		"START TRANSACTION",
		"BEGIN",
		"BEGIN WORK",
		"COMMIT",
		"ROLLBACK",
		"SAVEPOINT x",
		"SET autocommit = 0",
		"SET @@session.autocommit = 0",
		"LOCK TABLES lq_mcp_e2e_parent WRITE",
		"XA START 'lq_mcp_e2e'",
	},
	quick: "SELECT 1",
	// Older MySQL trees do not show single-table DELETE.
}

func TestMCPMySQLServer(t *testing.T) {
	sqlEngine(t, "mysql", &mysqlSpec, func(e *e2e) {
		readOnlyTx := func(m string) bool { return strings.Contains(strings.ToLower(m), "read only transaction") }
		// The read check lets the call through; the READ ONLY transaction
		// refuses the UPDATE inside.
		touch := args("connection", e.ro, "sql", "SELECT lq_mcp_e2e_touch()")
		if m := e.refused("query", touch); !readOnlyTx(m) {
			t.Fatal(m)
		}
		// The agent's session itself refuses writes.
		insert := e.n("INSERT INTO lq_mcp_e2e_parent VALUES (99, 'x')")
		err := e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			_, err := execOn(ctx, s, insert)
			return err
		})
		if err == nil || !readOnlyTx(apperr.From(err).Message) {
			t.Fatal(err)
		}
		// A read-write session default does not reach the transaction each
		// call starts.
		err = e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			if _, err := execOn(ctx, s, "SET SESSION TRANSACTION READ WRITE"); err != nil {
				return err
			}
			_, err := execOn(ctx, s, insert)
			return err
		})
		if err == nil {
			t.Fatal("the insert ran")
		}
		if m := e.refused("query", touch); !readOnlyTx(m) {
			t.Fatal(m)
		}
		_ = e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			_, err := execOn(ctx, s, "SET SESSION TRANSACTION READ ONLY")
			return err
		})
	}, func(e *e2e) {
		// A procedure that opens a transaction: rolled back and refused.
		if m := e.refused("execute", args("connection", e.rw, "sql", "CALL lq_mcp_e2e_open()")); !strings.Contains(m, "left a transaction open") {
			t.Fatal(m)
		}
		e.checkTimeLimit(e.ro, "query", "SELECT SLEEP(30)", mysqlSpec.quick)
	})
}

// ---------------------------------------------------------------------------
// SQL Server

var mssqlSpec = sqlSpec{
	tag:   "mssql",
	child: "[lq_mcp_e2e Child]",
	setup: []string{
		"CREATE TABLE lq_mcp_e2e_parent (id int PRIMARY KEY, name nvarchar(50) NOT NULL)",
		"CREATE TABLE [lq_mcp_e2e Child] (id int PRIMARY KEY, parent_id int NOT NULL " +
			"CONSTRAINT lq_mcp_e2e_fk REFERENCES lq_mcp_e2e_parent (id), note nvarchar(50) NULL)",
		"INSERT INTO lq_mcp_e2e_parent VALUES (1, N'one'), (2, N'two'), (3, N'three')",
		"INSERT INTO [lq_mcp_e2e Child] VALUES (10, 1, N'a'), (11, 1, NULL), (12, 2, N'c')",
	},
	cleanup: []string{
		"DROP TABLE IF EXISTS [lq_mcp_e2e Child]",
		"DROP TABLE IF EXISTS lq_mcp_e2e_parent",
		"DROP TABLE IF EXISTS lq_mcp_e2e_tmp",
	},
	refusedReads: []string{
		"SELECT 1 DELETE FROM lq_mcp_e2e_parent",
		"SELECT 1 WAITFOR DELAY '00:00:01'",
		"EXEC sp_who",
		"SELECT * INTO lq_mcp_e2e_copy FROM lq_mcp_e2e_parent",
		"DECLARE @x int",
		"SET NOCOUNT ON",
		"SELECT * FROM OPENROWSET('SQLNCLI', 'x', 'SELECT 1')",
		"MERGE lq_mcp_e2e_parent AS t USING (SELECT 1 AS id) AS s ON t.id = s.id WHEN MATCHED THEN DELETE;",
	},
	txControl: []string{
		"BEGIN TRAN",
		"BEGIN TRANSACTION",
		"COMMIT",
		"ROLLBACK",
		"SAVE TRAN x",
		"SET IMPLICIT_TRANSACTIONS ON",
	},
	quick:      "SELECT 1",
	deletePlan: "Delete",
}

func TestMCPSQLServerServer(t *testing.T) {
	sqlEngine(t, "sqlserver", &mssqlSpec, func(e *e2e) {
		// No read the check accepts writes here, so check the session:
		// every call of a read connection runs in a transaction that is
		// rolled back, DDL included.
		inTx := false
		err := e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			if _, err := execOn(ctx, s, e.n("INSERT INTO lq_mcp_e2e_parent VALUES (99, N'x')")); err != nil {
				return err
			}
			if _, err := execOn(ctx, s, e.n("CREATE TABLE lq_mcp_e2e_tmp (id int)")); err != nil {
				return err
			}
			inTx = s.TxState().InTransaction
			return nil
		})
		if err != nil || !inTx {
			t.Fatal(inTx, err)
		}
		if n := e.value("SELECT count(*) FROM lq_mcp_e2e_parent WHERE id = 99"); !is(n, "0") {
			t.Fatal(n)
		}
		if n := e.value("SELECT count(*) FROM sys.tables WHERE name = 'lq_mcp_e2e_tmp'"); !is(n, "0") {
			t.Fatal(n)
		}
		// The read connection keeps working after that.
		if got := showRows(e.read("SELECT count(*) FROM lq_mcp_e2e_parent")); got != "[3]" {
			t.Fatal(got)
		}
	}, func(e *e2e) {
		// A batch that opens a transaction without BEGIN TRAN first: rolled
		// back and refused.
		m := e.refused("execute", args("connection", e.rw, "sql",
			"BEGIN TRY BEGIN TRANSACTION UPDATE lq_mcp_e2e_parent SET name = N'open' WHERE id = 2 END TRY BEGIN CATCH END CATCH"))
		if !strings.Contains(m, "left a transaction open") {
			t.Fatal(m)
		}
		// WAITFOR is not a read: the write connection waits.
		e.checkTimeLimit(e.rw, "execute", "WAITFOR DELAY '00:00:20'", mssqlSpec.quick)
	})
}

// ---------------------------------------------------------------------------
// Oracle

var oracleSpec = sqlSpec{
	tag:   "ora",
	child: `"lq_mcp_e2e Child"`,
	setup: []string{
		"create table lq_mcp_e2e_parent (id number primary key, name varchar2(50) not null)",
		`create table "lq_mcp_e2e Child" (id number primary key, parent_id number not null ` +
			"constraint lq_mcp_e2e_fk references lq_mcp_e2e_parent (id), note varchar2(50))",
		"insert into lq_mcp_e2e_parent select 1, 'one' from dual union all " +
			"select 2, 'two' from dual union all select 3, 'three' from dual",
		`insert into "lq_mcp_e2e Child" select 10, 1, 'a' from dual union all ` +
			"select 11, 1, null from dual union all select 12, 2, 'c' from dual",
	},
	cleanup: []string{
		`drop table "lq_mcp_e2e Child" purge`,
		"drop table lq_mcp_e2e_parent purge",
	},
	refusedReads: []string{
		"BEGIN NULL; END;",
		"MERGE INTO lq_mcp_e2e_parent t USING dual ON (t.id = 1) WHEN MATCHED THEN UPDATE SET t.name = 'x'",
		"SELECT lq_mcp_e2e_seq.nextval FROM dual",
		"LOCK TABLE lq_mcp_e2e_parent IN EXCLUSIVE MODE",
		"CALL dbms_session.sleep(1)",
		"ALTER SESSION SET current_schema = sys",
	},
	txControl:  []string{"COMMIT", "ROLLBACK", "SAVEPOINT x", "ROLLBACK TO SAVEPOINT x"},
	quick:      "SELECT 1 FROM dual",
	deletePlan: "DELETE",
}

func TestMCPOracleServer(t *testing.T) {
	sqlEngine(t, "oracle", &oracleSpec, func(e *e2e) {
		// FOR UPDATE passes the read check (it only locks); a READ ONLY
		// transaction refuses it.
		m := e.refused("query", args("connection", e.ro, "sql", "SELECT id FROM lq_mcp_e2e_parent WHERE id = 1 FOR UPDATE"))
		if !strings.Contains(m, "ORA-") {
			t.Fatal(m)
		}
		// The agent's session itself refuses writes.
		insert := e.n("INSERT INTO lq_mcp_e2e_parent VALUES (99, 'x')")
		err := e.onRead(kindRead, func(ctx context.Context, s drivers.Session) error {
			_, err := execOn(ctx, s, insert)
			return err
		})
		if err == nil || apperr.From(err).Code != "ORA-01456" {
			t.Fatal(err)
		}
		// explain skips SET TRANSACTION READ ONLY (EXPLAIN PLAN writes
		// PLAN_TABLE): what such a call writes is rolled back.
		inTx := false
		err = e.onRead(kindExplain, func(ctx context.Context, s drivers.Session) error {
			if _, err := execOn(ctx, s, insert); err != nil {
				return err
			}
			inTx = s.TxState().InTransaction
			return nil
		})
		if err != nil || !inTx {
			t.Fatal(inTx, err)
		}
		if n := e.value("SELECT count(*) FROM lq_mcp_e2e_parent WHERE id = 99"); !is(n, "0") {
			t.Fatal(n)
		}
	}, func(e *e2e) {
		// No sleep can be called from a read, and the driver may not
		// interrupt a call: the session is dropped and the next call opens
		// another.
		e.checkTimeLimit(e.rw, "execute", "BEGIN DBMS_SESSION.SLEEP(8); END;", oracleSpec.quick)
	})
}

// ---------------------------------------------------------------------------
// Redis

// cells returns the values of a Redis reply, row by row.
func cells(result map[string]any) []string {
	out := []string{}
	for _, row := range rowsOf(result) {
		for _, v := range row {
			if v != nil {
				out = append(out, *v)
			}
		}
	}
	return out
}

func TestMCPRedisServer(t *testing.T) {
	e := startE2e(t, "redis", "redis", []string{"DEL lq_mcp_e2e:str lq_mcp_e2e:hash lq_mcp_e2e:list lq_mcp_e2e:none"})
	ro, rw := e.ro, e.rw
	e.checkConnections()

	e.write("SET lq_mcp_e2e:str hello")
	e.write("HSET lq_mcp_e2e:hash f1 v1 f2 v2")
	e.write("RPUSH lq_mcp_e2e:list a b c")

	// Keys and databases.
	found := e.ok("search_objects", args("connection", ro, "pattern", "lq_mcp_e2e:"))
	matches := arr(structuredOf(found)["matches"])
	for _, key := range []string{"lq_mcp_e2e:str", "lq_mcp_e2e:hash", "lq_mcp_e2e:list"} {
		if !slices.ContainsFunc(matches, func(m any) bool { return mapOf(m)["table"] == e.n(key) && mapOf(m)["kind"] == "key" }) {
			t.Fatalf("%s: %s", key, jsonText(matches))
		}
	}
	schemas := e.ok("list_schemas", args("connection", ro))
	if structuredOf(schemas)["current"] != "db0" {
		t.Fatal(textOf(schemas))
	}
	tables := e.ok("list_tables", args("connection", ro))
	objects := arr(structuredOf(tables)["tables"])
	for _, k := range [][2]string{{"lq_mcp_e2e:str", "string"}, {"lq_mcp_e2e:hash", "hash"}, {"lq_mcp_e2e:list", "list"}} {
		if !slices.ContainsFunc(objects, func(o any) bool { return mapOf(o)["name"] == e.n(k[0]) && mapOf(o)["kind"] == k[1] }) {
			t.Fatalf("%s: %s", k[0], jsonText(objects))
		}
	}
	if m := e.refused("describe_table", args("connection", ro, "table", "lq_mcp_e2e:str")); !strings.Contains(m, "no columns") {
		t.Fatal(m)
	}
	if m := e.refused("explain", args("connection", ro, "sql", "GET lq_mcp_e2e:str")); !strings.Contains(m, "no execution plans") {
		t.Fatal(m)
	}

	// Reads.
	get := func(key string) map[string]any { return args("connection", ro, "sql", "GET "+key) }
	if c := cells(e.ok("query", get("lq_mcp_e2e:str"))); !slices.Equal(c, []string{"hello"}) {
		t.Fatal(c)
	}
	c := cells(e.ok("query", args("connection", ro, "sql", "HGETALL lq_mcp_e2e:hash")))
	if !slices.Contains(c, "f1") || !slices.Contains(c, "v2") {
		t.Fatal(c)
	}
	r := e.ok("query", args("connection", ro, "sql", "LRANGE lq_mcp_e2e:list 0 -1", "max_rows", 2))
	// Lists come with their index.
	if c := cells(r); !slices.Equal(c, []string{"1", "a", "2", "b"}) || structuredOf(r)["truncated"] != true {
		t.Fatal(c, jsonText(r))
	}
	if c := cells(e.ok("query", args("connection", ro, "sql", "SCAN 0 MATCH lq_mcp_e2e:* COUNT 1000"))); len(c) == 0 {
		t.Fatal("empty scan")
	}

	// Read-only: the read connection only takes read commands.
	for _, cmd := range []string{
		"SET lq_mcp_e2e:str x",
		"DEL lq_mcp_e2e:str",
		"HSET lq_mcp_e2e:hash f1 x",
		"EXPIRE lq_mcp_e2e:str 1",
		"RPOP lq_mcp_e2e:list",
		"FLUSHDB",
		`EVAL "return 1" 0`,
		"CONFIG SET maxmemory 1",
		"BLPOP lq_mcp_e2e:list 1",
		"MULTI",
	} {
		if m := e.refused("query", args("connection", ro, "sql", cmd)); !strings.Contains(m, readOnlyMsg) {
			t.Fatalf("%s: %s", cmd, m)
		}
	}
	if m := e.refused("execute", args("connection", ro, "sql", "SET lq_mcp_e2e:str x")); !strings.Contains(m, readOnlyMsg) {
		t.Fatal(m)
	}
	if m := e.refused("query", args("connection", ro, "sql", "KEYS lq_mcp_e2e:*")); !strings.Contains(m, "SCAN 0 MATCH") {
		t.Fatal(m)
	}
	if c := cells(e.ok("query", get("lq_mcp_e2e:str"))); !slices.Equal(c, []string{"hello"}) {
		t.Fatal(c)
	}
	if c := cells(e.ok("query", args("connection", ro, "sql", "TTL lq_mcp_e2e:str"))); !slices.Equal(c, []string{"-1"}) {
		t.Fatal(c)
	}
	if c := cells(e.ok("query", args("connection", ro, "sql", "LLEN lq_mcp_e2e:list"))); !slices.Equal(c, []string{"3"}) {
		t.Fatal(c)
	}

	// Writes on the write connection; session commands stay refused.
	e.write("SET lq_mcp_e2e:str world")
	if c := cells(e.ok("query", get("lq_mcp_e2e:str"))); !slices.Equal(c, []string{"world"}) {
		t.Fatal(c)
	}
	for _, cmd := range []string{"MULTI", "SELECT 1", "CLIENT KILL TYPE normal"} {
		if m := e.refused("execute", args("connection", rw, "sql", cmd)); !strings.Contains(m, "not available to agents") {
			t.Fatalf("%s: %s", cmd, m)
		}
	}
	if m := e.refused("query", args("connection", rw, "sql", "DEL lq_mcp_e2e:str")); !strings.Contains(m, "use execute") {
		t.Fatal(m)
	}

	// A blocking command past the time limit is unblocked.
	e.checkTimeLimit(rw, "execute", "BLPOP lq_mcp_e2e:none 20", "GET lq_mcp_e2e:str")
	if c := cells(e.ok("query", get("lq_mcp_e2e:str"))); !slices.Equal(c, []string{"world"}) {
		t.Fatal(c)
	}

	// Activity log.
	log := e.log()
	on := func(a AuditEntry, id string) bool { return is(a.ConnectionID, id) }
	hasEntry(t, log, "list_connections", func(a AuditEntry) bool { return a.Tool == "list_connections" && a.OK })
	hasEntry(t, log, "search_objects", func(a AuditEntry) bool {
		return a.Tool == "search_objects" && a.OK && on(a, ro) && a.Rows != nil && *a.Rows >= 3
	})
	hasEntry(t, log, "the write", func(a AuditEntry) bool {
		return a.Tool == "execute" && a.OK && on(a, rw) && is(a.Detail, e.n("SET lq_mcp_e2e:str world"))
	})
	hasEntry(t, log, "KEYS", func(a AuditEntry) bool {
		return a.Tool == "query" && !a.OK && on(a, ro) && is(a.Detail, e.n("KEYS lq_mcp_e2e:*")) && contains(a.Error, "SCAN")
	})
	hasEntry(t, log, "the time limit", func(a AuditEntry) bool {
		return a.Tool == "execute" && !a.OK && on(a, rw) && contains(a.Error, "longer than")
	})
	hasEntry(t, log, "the off connection", func(a AuditEntry) bool {
		return !a.OK && a.Tool == "list_schemas" && a.ConnectionID == nil
	})
}

// ---------------------------------------------------------------------------
// Cassandra

func TestMCPCassandraServer(t *testing.T) {
	const ks = "lq_mcp_e2e"
	e := startE2e(t, "cassandra", "cassandra", []string{"DROP KEYSPACE IF EXISTS " + ks})
	ro, rw := e.ro, e.rw
	keyspace := e.n(ks)
	e.checkConnections()
	list := e.ok("list_connections", args())
	conns := arr(structuredOf(list)["connections"])
	if mapOf(conns[0])["engine"] != "Cassandra" || !strings.Contains(mapOf(conns[0])["dialect"].(string), "ALLOW FILTERING") {
		t.Fatal(jsonText(conns))
	}

	// The write connection creates a keyspace, a type and a table. Names are
	// keyspace-qualified: no call may change the session keyspace.
	e.write("CREATE KEYSPACE " + ks + " WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}")
	e.write("CREATE TYPE " + ks + ".addr (street text, zip int)")
	e.write("CREATE TABLE " + ks + ".items (id int, seq int, name text, tags set<text>, " +
		"home frozen<addr>, PRIMARY KEY (id, seq))")
	insert := "INSERT INTO " + ks + ".items (id, seq, name, tags) VALUES (1, 1, 'uno', {'a', 'b'})"
	e.write(insert)
	// A batch is one statement, semicolons and all.
	e.write("BEGIN BATCH " +
		"INSERT INTO " + ks + ".items (id, seq, name) VALUES (1, 2, 'it''s; two'); " +
		"INSERT INTO " + ks + ".items (id, seq, name) VALUES (2, 1, 'tres'); " +
		"APPLY BATCH;")
	e.write("UPDATE " + ks + ".items SET home = {street: 'Main', zip: 12345} WHERE id = 1 AND seq = 1")

	// Reads on the read connection.
	if got := showRows(e.read("SELECT seq, name, tags FROM " + ks + ".items WHERE id = 1")); got != "[1, uno, {'a', 'b'}] [2, it's; two, <nil>]" {
		t.Fatal(got)
	}
	if got := showRows(e.read("SELECT home FROM " + ks + ".items WHERE id = 1 AND seq = 1;")); got != "[{street: 'Main', zip: 12345}]" {
		t.Fatal(got)
	}
	if got := showRows(e.read("SELECT name FROM " + ks + ".items WHERE name = 'tres' ALLOW FILTERING")); got != "[tres]" {
		t.Fatal(got)
	}
	r := e.ok("query", args("connection", ro, "max_rows", 1, "sql", "SELECT seq FROM "+ks+".items WHERE id = 1 -- ; INSERT\n"))
	if len(rowsOf(r)) != 1 || structuredOf(r)["truncated"] != true {
		t.Fatal(jsonText(r))
	}

	// Read-only: SELECT and LIST only, whatever the statement hides.
	for _, sql := range []string{
		"INSERT INTO " + ks + ".items (id, seq) VALUES (9, 9)",
		"UPDATE " + ks + ".items SET name = 'x' WHERE id = 1 AND seq = 1",
		"DELETE FROM " + ks + ".items WHERE id = 1",
		"TRUNCATE " + ks + ".items",
		"DROP TABLE " + ks + ".items",
		"ALTER TABLE " + ks + ".items ADD extra int",
		"CREATE TABLE " + ks + ".other (k int PRIMARY KEY)",
		"BEGIN BATCH INSERT INTO " + ks + ".items (id, seq) VALUES (9, 9); APPLY BATCH",
		"USE " + ks,
		"GRANT SELECT ON ALL KEYSPACES TO nobody",
		"SELECT * FROM " + ks + ".items; DELETE FROM " + ks + ".items WHERE id = 1",
		"SELECT * FROM " + ks + ".items WHERE id = 1 /* ; */ ; TRUNCATE x",
	} {
		if m := e.refused("query", args("connection", ro, "sql", sql)); !strings.Contains(m, readOnlyMsg) && !strings.Contains(m, "one statement") {
			t.Fatalf("%s: %s", sql, m)
		}
	}
	if m := e.refused("query", args("connection", ro, "sql", "DESCRIBE KEYSPACES")); !strings.Contains(m, "cqlsh") {
		t.Fatal(m)
	}
	if m := e.refused("execute", args("connection", ro, "sql", insert)); !strings.Contains(m, readOnlyMsg) {
		t.Fatal(m)
	}
	// None of it changed anything.
	if n := e.value("SELECT count(*) FROM " + ks + ".items"); !is(n, "3") {
		t.Fatal(n)
	}

	// The write connection refuses transaction control and USE, and sends
	// reads to query.
	for _, sql := range []string{"BEGIN TRANSACTION", "COMMIT TRANSACTION", "COMMIT", "USE " + ks, insert + "; " + insert} {
		e.refused("execute", args("connection", rw, "sql", sql))
	}
	if m := e.refused("query", args("connection", rw, "sql", "DELETE FROM "+ks+".items WHERE id = 2")); !strings.Contains(m, "use execute") {
		t.Fatal(m)
	}

	// Schema tools.
	schemas := e.ok("list_schemas", args("connection", ro))
	if names := arr(structuredOf(schemas)["schemas"]); !slices.Contains(names, any(keyspace)) {
		t.Fatal(jsonText(names))
	}
	tables := e.ok("list_tables", args("connection", ro, "schema", ks))
	objects := arr(structuredOf(tables)["tables"])
	for _, k := range [][2]string{{"items", "table"}, {"addr", "type"}} {
		if !slices.ContainsFunc(objects, func(o any) bool { return mapOf(o)["name"] == k[0] && mapOf(o)["kind"] == k[1] }) {
			t.Fatalf("%s: %s", k[0], jsonText(objects))
		}
	}
	d := e.ok("describe_table", args("connection", ro, "table", "items", "schema", ks))
	cols := arr(structuredOf(d)["columns"])
	role := func(name string) string {
		i := slices.IndexFunc(cols, func(c any) bool { return mapOf(c)["name"] == name })
		if i < 0 {
			return "missing"
		}
		c := mapOf(cols[i])
		return fmt.Sprintf("%v %v %v", c["keyRole"], c["primaryKey"], c["type"])
	}
	for name, want := range map[string]string{
		"id":   "partition true int",
		"seq":  "clustering true int",
		"name": "regular false text",
	} {
		if got := role(name); got != want {
			t.Fatalf("%s: %s: %s", name, got, jsonText(cols))
		}
	}
	if !strings.HasSuffix(role("tags"), " set<text>") {
		t.Fatal(jsonText(cols))
	}
	if fks, ok := structuredOf(d)["foreignKeys"].([]any); !ok || len(fks) != 0 {
		t.Fatal(jsonText(structuredOf(d)))
	}
	// keyspace.table works as the table argument.
	e.ok("describe_table", args("connection", ro, "table", ks+".items"))
	if m := e.refused("describe_table", args("connection", ro, "table", "nope", "schema", ks)); !strings.Contains(m, "not found") {
		t.Fatal(m)
	}

	search := func(pattern string) []any {
		return arr(structuredOf(e.ok("search_objects", args("connection", ro, "pattern", pattern)))["matches"])
	}
	if matches := search("ITEM"); !slices.ContainsFunc(matches, func(m any) bool {
		x := mapOf(m)
		return x["table"] == "items" && x["schema"] == keyspace && x["kind"] == "table" && x["column"] == nil
	}) {
		t.Fatal(jsonText(matches))
	}
	if matches := search("tags"); !slices.ContainsFunc(matches, func(m any) bool {
		x := mapOf(m)
		return x["table"] == "items" && x["column"] == "tags" && x["columnType"] == "set<text>"
	}) {
		t.Fatal(jsonText(matches))
	}
	if matches := search("addr"); !slices.ContainsFunc(matches, func(m any) bool {
		return mapOf(m)["table"] == "addr" && mapOf(m)["kind"] == "type"
	}) {
		t.Fatal(jsonText(matches))
	}
	if m := e.refused("explain", args("connection", ro, "sql", "SELECT * FROM "+ks+".items")); !strings.Contains(m, "no EXPLAIN") {
		t.Fatal(m)
	}

	// Writes through the write connection are visible to reads.
	e.write("DELETE FROM " + ks + ".items WHERE id = 2 AND seq = 1")
	if n := e.value("SELECT count(*) FROM " + ks + ".items"); !is(n, "2") {
		t.Fatal(n)
	}

	// Activity log.
	log := e.log()
	on := func(a AuditEntry, id string) bool { return is(a.ConnectionID, id) }
	hasEntry(t, log, "list_connections", func(a AuditEntry) bool { return a.Tool == "list_connections" && a.OK })
	hasEntry(t, log, "search_objects", func(a AuditEntry) bool { return a.Tool == "search_objects" && a.OK && on(a, ro) })
	hasEntry(t, log, "the insert", func(a AuditEntry) bool {
		return a.Tool == "execute" && a.OK && on(a, rw) && is(a.Detail, e.n(insert))
	})
	hasEntry(t, log, "a refused change", func(a AuditEntry) bool {
		return a.Tool == "query" && !a.OK && on(a, ro) && contains(a.Error, readOnlyMsg)
	})
	hasEntry(t, log, "execute on the read connection", func(a AuditEntry) bool { return a.Tool == "execute" && !a.OK && on(a, ro) })
	hasEntry(t, log, "the off connection", func(a AuditEntry) bool {
		return !a.OK && a.Tool == "list_schemas" && a.ConnectionID == nil
	})
}

// ---------------------------------------------------------------------------
// MongoDB

func TestMCPMongoDBServer(t *testing.T) {
	e := startE2e(t, "mongodb", "mongodb", []string{"db.lq_mcp_e2e_items.drop()", "db.lq_mcp_e2e_copy.drop()"})
	ro, rw := e.ro, e.rw
	e.checkConnections()

	e.write(`db.lq_mcp_e2e_items.insertMany([{_id: 1, name: "pen", price: NumberDecimal("1.50")}, {_id: 2, name: "book", qty: 3}])`)

	found := e.ok("search_objects", args("connection", ro, "pattern", "lq_mcp_e2e_it"))
	matches := arr(structuredOf(found)["matches"])
	if len(matches) != 1 || mapOf(matches[0])["table"] != e.n("lq_mcp_e2e_items") || mapOf(matches[0])["kind"] != "collection" {
		t.Fatal(jsonText(matches))
	}
	schemas := e.ok("list_schemas", args("connection", ro))
	if structuredOf(schemas)["current"] != "lq_mcp_e2e" {
		t.Fatal(textOf(schemas))
	}
	described := e.ok("describe_table", args("connection", ro, "table", "lq_mcp_e2e_items"))
	for _, field := range []string{"_id", "name", "price", "qty"} {
		if !strings.Contains(textOf(described), field) {
			t.Fatalf("%s: %s", field, textOf(described))
		}
	}
	plan := e.ok("explain", args("connection", ro, "sql", "db.lq_mcp_e2e_items.find({name: \"pen\"});"))
	if !strings.Contains(textOf(plan), "queryPlanner") {
		t.Fatal(textOf(plan))
	}

	// Reads.
	r := e.ok("query", args("connection", ro, "sql", "db.lq_mcp_e2e_items.find({}, {name: 1}).sort({_id: 1})", "max_rows", 1))
	if c := cells(r); !slices.Equal(c, []string{"1", "pen"}) || structuredOf(r)["truncated"] != true {
		t.Fatal(c, jsonText(r))
	}
	if c := cells(e.ok("query", args("connection", ro, "sql", "db.lq_mcp_e2e_items.countDocuments({})"))); !slices.Equal(c, []string{"2"}) {
		t.Fatal(c)
	}
	if c := cells(e.ok("query", args("connection", ro, "sql", "db.lq_mcp_e2e_items.aggregate([{$group: {_id: \"all\", n: {$sum: 1}}}])"))); !slices.Equal(c, []string{"all", "2"}) {
		t.Fatal(c)
	}

	// Read-only: the read connection only takes commands that read.
	for _, cmd := range []string{
		`db.lq_mcp_e2e_items.insertOne({_id: 3})`,
		`db.lq_mcp_e2e_items.updateMany({}, {$set: {x: 1}})`,
		`db.lq_mcp_e2e_items.deleteMany({})`,
		`db.lq_mcp_e2e_items.drop()`,
		`db.lq_mcp_e2e_items.aggregate([{$match: {}}, {$out: "lq_mcp_e2e_copy"}])`,
		`db.runCommand({drop: "lq_mcp_e2e_items"})`,
		`db.dropDatabase()`,
	} {
		if m := e.refused("query", args("connection", ro, "sql", cmd)); !strings.Contains(m, readOnlyMsg) {
			t.Fatalf("%s: %s", cmd, m)
		}
	}
	if m := e.refused("query", args("connection", ro, "sql", "use admin")); !strings.Contains(m, "getSiblingDB") {
		t.Fatal(m)
	}
	if m := e.refused("query", args("connection", ro, "sql", "db.a.find(); db.b.find()")); !strings.Contains(m, "one command at a time") {
		t.Fatal(m)
	}

	// Writes on the write connection.
	w := e.write(`db.lq_mcp_e2e_items.updateOne({_id: 2}, {$inc: {qty: 1}})`)
	if w["rowCount"] == nil {
		t.Fatal(jsonText(w))
	}
	if c := cells(e.ok("query", args("connection", rw, "sql", "db.lq_mcp_e2e_items.findOne({_id: 2}, {qty: 1})"))); !slices.Equal(c, []string{"2", "4"}) {
		t.Fatal(c)
	}
	if m := e.refused("query", args("connection", rw, "sql", "db.lq_mcp_e2e_items.deleteOne({_id: 1})")); !strings.Contains(m, "use execute") {
		t.Fatal(m)
	}

	log := e.log()
	hasEntry(t, log, "the write", func(a AuditEntry) bool {
		return a.Tool == "execute" && a.OK && is(a.ConnectionID, rw)
	})
}

// ---------------------------------------------------------------------------
// ClickHouse

func TestMCPClickHouseServer(t *testing.T) {
	e := startE2e(t, "clickhouse", "clickhouse", []string{"DROP TABLE IF EXISTS default.lq_mcp_e2e_events"})
	ro, rw := e.ro, e.rw
	e.checkConnections()

	e.write("CREATE TABLE default.lq_mcp_e2e_events (id UInt64, kind String, amount Decimal(18, 4)) ENGINE = MergeTree ORDER BY id")
	e.write("INSERT INTO default.lq_mcp_e2e_events SELECT number, if(number % 2 = 0, 'even', 'odd'), number / 4 FROM numbers(1000)")

	found := e.ok("search_objects", args("connection", ro, "pattern", "lq_mcp_e2e_ev"))
	matches := arr(structuredOf(found)["matches"])
	if len(matches) == 0 || mapOf(matches[0])["table"] != e.n("lq_mcp_e2e_events") {
		t.Fatal(jsonText(matches))
	}
	described := e.ok("describe_table", args("connection", ro, "table", "default.lq_mcp_e2e_events"))
	if !strings.Contains(textOf(described), "Decimal(18, 4)") {
		t.Fatal(textOf(described))
	}
	if plan := e.ok("explain", args("connection", ro, "sql", "SELECT count() FROM default.lq_mcp_e2e_events WHERE id > 10")); !strings.Contains(textOf(plan), "Expression") {
		t.Fatal(textOf(plan))
	}
	r := e.ok("query", args("connection", ro, "sql", "SELECT kind, count(), sum(amount) FROM default.lq_mcp_e2e_events GROUP BY kind ORDER BY kind"))
	if c := cells(r); !slices.Equal(c, []string{"even", "500", "62375", "odd", "500", "62500"}) {
		t.Fatal(c)
	}
	r = e.ok("query", args("connection", ro, "sql", "SELECT id FROM default.lq_mcp_e2e_events ORDER BY id", "max_rows", 5))
	if structuredOf(r)["truncated"] != true || len(cells(r)) != 5 {
		t.Fatal(jsonText(r))
	}

	// Read-only: refused by the classifier, and by the server's readonly
	// setting for anything that slips through.
	for _, sql := range []string{
		"INSERT INTO default.lq_mcp_e2e_events VALUES (5000, 'x', 1)",
		"ALTER TABLE default.lq_mcp_e2e_events DELETE WHERE 1",
		"DROP TABLE default.lq_mcp_e2e_events",
		"TRUNCATE TABLE default.lq_mcp_e2e_events",
	} {
		if m := e.refused("query", args("connection", ro, "sql", sql)); !strings.Contains(m, readOnlyMsg) {
			t.Fatalf("%s: %s", sql, m)
		}
	}
	if m := e.refused("execute", args("connection", rw, "sql", "USE system")); !strings.Contains(m, "database.table") {
		t.Fatal(m)
	}
	e.write("INSERT INTO default.lq_mcp_e2e_events VALUES (5000, 'x', 1)")
	if c := cells(e.ok("query", args("connection", rw, "sql", "SELECT count() FROM default.lq_mcp_e2e_events"))); !slices.Equal(c, []string{"1001"}) {
		t.Fatal(c)
	}
}
