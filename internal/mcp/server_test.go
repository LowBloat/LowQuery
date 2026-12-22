package mcp

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func TestProtocolBasics(t *testing.T) {
	dir := t.TempDir()
	c, _ := startClient(t, dir, defaultTimeout)

	init := c.initialize("2025-06-18")
	result := mapOf(init["result"])
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("version: %v", init)
	}
	if mapOf(result["serverInfo"])["name"] != "lowquery" {
		t.Fatalf("serverInfo: %v", init)
	}
	if mapOf(mapOf(result["capabilities"])["tools"])["listChanged"] != false {
		t.Fatalf("capabilities: %v", init)
	}
	if !strings.Contains(result["instructions"].(string), "list_connections") {
		t.Fatalf("instructions: %v", init)
	}

	init = c.initialize("1999-01-01")
	if mapOf(init["result"])["protocolVersion"] != protocolVersions[0] {
		t.Fatalf("fallback version: %v", init)
	}

	missing := c.request("initialize", map[string]any{})
	if mapOf(missing["error"])["code"] != float64(-32602) {
		t.Fatalf("missing version: %v", missing)
	}

	// Notifications get no reply: the next line answers the ping.
	c.sendRaw(`{"jsonrpc":"2.0","method":"notifications/whatever"}`)
	pong := c.request("ping", map[string]any{})
	if jsonText(pong["result"]) != "{}" {
		t.Fatalf("ping: %v", pong)
	}

	unknown := c.request("resources/list", map[string]any{})
	if mapOf(unknown["error"])["code"] != float64(-32601) {
		t.Fatalf("unknown method: %v", unknown)
	}

	c.sendRaw("{not json")
	bad := c.recv()
	if mapOf(bad["error"])["code"] != float64(-32700) {
		t.Fatalf("parse error: %v", bad)
	}
	if v, ok := bad["id"]; !ok || v != nil {
		t.Fatalf("parse error id: %v", bad)
	}

	c.sendRaw(`[{"jsonrpc":"2.0","id":99,"method":"ping"}]`)
	if r := c.recv(); mapOf(r["error"])["code"] != float64(-32600) {
		t.Fatalf("batch: %v", r)
	}

	noTool := c.request("tools/call", map[string]any{"name": "drop_everything"})
	if mapOf(noTool["error"])["code"] != float64(-32602) {
		t.Fatalf("unknown tool: %v", noTool)
	}
	noName := c.request("tools/call", map[string]any{})
	if mapOf(noName["error"])["code"] != float64(-32602) {
		t.Fatalf("no name: %v", noName)
	}

	// String ids come back as strings; ids of other types are refused.
	c.sendRaw(`{"jsonrpc":"2.0","id":"a-1","method":"ping"}`)
	if r := c.recv(); r["id"] != "a-1" || r["result"] == nil {
		t.Fatalf("string id: %v", r)
	}
	c.sendRaw(`{"jsonrpc":"2.0","id":true,"method":"ping"}`)
	if r := c.recv(); mapOf(r["error"])["code"] != float64(-32600) || r["id"] != nil {
		t.Fatalf("bool id: %v", r)
	}
	c.sendRaw(`{"jsonrpc":"1.0","id":5,"method":"ping"}`)
	if r := c.recv(); mapOf(r["error"])["code"] != float64(-32600) || r["id"] != float64(5) {
		t.Fatalf("jsonrpc 1.0: %v", r)
	}
	c.sendRaw(`{"jsonrpc":"2.0","id":6,"method":"ping","params":[1]}`)
	if r := c.recv(); mapOf(r["error"])["code"] != float64(-32602) {
		t.Fatalf("array params: %v", r)
	}
	c.sendRaw("\xff\xfe")
	if r := c.recv(); mapOf(r["error"])["code"] != float64(-32700) {
		t.Fatalf("not UTF-8: %v", r)
	}
}

// What Windows PowerShell pipes starts with a byte order mark.
func TestByteOrderMarkBeforeTheFirstMessage(t *testing.T) {
	in := "\xef\xbb\xbf" + `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}` + "\n"
	var out bytes.Buffer
	Serve(context.Background(), t.TempDir(), "0", strings.NewReader(in), &out)
	if !strings.Contains(out.String(), `"serverInfo"`) || strings.Contains(out.String(), "-32700") {
		t.Fatalf("reply: %s", out.String())
	}
}

func TestToolsListShape(t *testing.T) {
	dir := t.TempDir()
	c, _ := startClient(t, dir, defaultTimeout)
	c.initialize("2025-11-25")
	list := c.request("tools/list", map[string]any{})
	tools := arr(mapOf(list["result"])["tools"])
	names := []string{}
	for _, tool := range tools {
		names = append(names, mapOf(tool)["name"].(string))
	}
	if !slices.Equal(names, toolNames) {
		t.Fatalf("names: %v", names)
	}
	for _, v := range tools {
		tool := mapOf(v)
		if mapOf(tool["inputSchema"])["type"] != "object" {
			t.Fatalf("inputSchema: %v", tool)
		}
		if len(tool["description"].(string)) <= 20 {
			t.Fatalf("description: %v", tool)
		}
		if mapOf(tool["outputSchema"])["type"] != "object" {
			t.Fatalf("outputSchema: %v", tool)
		}
		ann := mapOf(tool["annotations"])
		if ann["openWorldHint"] != false {
			t.Fatalf("annotations: %v", tool)
		}
		write := tool["name"] == "execute"
		if ann["readOnlyHint"] != !write {
			t.Fatalf("readOnlyHint: %v", tool)
		}
		if write && (ann["destructiveHint"] != true || ann["idempotentHint"] != false) {
			t.Fatalf("execute hints: %v", tool)
		}
	}

	// Older clients get the fields their revision defines.
	c.initialize("2024-11-05")
	list = c.request("tools/list", map[string]any{})
	first := mapOf(arr(mapOf(list["result"])["tools"])[0])
	if _, ok := first["outputSchema"]; ok {
		t.Fatalf("outputSchema on 2024-11-05: %v", first)
	}
	if _, ok := first["annotations"]; ok {
		t.Fatalf("annotations on 2024-11-05: %v", first)
	}
	c.initialize("2025-03-26")
	list = c.request("tools/list", map[string]any{})
	first = mapOf(arr(mapOf(list["result"])["tools"])[0])
	if _, ok := first["annotations"]; !ok {
		t.Fatalf("annotations on 2025-03-26: %v", first)
	}
	if _, ok := first["title"]; ok {
		t.Fatalf("title on 2025-03-26: %v", first)
	}
}

func TestEndToEndSqlite(t *testing.T) {
	dir := t.TempDir()
	roDB := filepath.Join(dir, "ro.db")
	rwDB := filepath.Join(dir, "rw.db")
	makeDB(t, roDB)
	makeDB(t, rwDB)
	writeProfiles(t, dir,
		sqliteProfile("p-ro", "Local RO", roDB, accessRead),
		sqliteProfile("p-off", "Hidden", roDB, "off"),
		sqliteProfile("p-rw", "Local RW", rwDB, accessWrite),
	)

	c, srv := startClient(t, dir, 2*time.Second)
	c.initialize("2025-11-25")

	// Off connections do not exist for agents.
	list := c.call("list_connections", map[string]any{})
	conns := arr(structuredOf(list)["connections"])
	if len(conns) != 2 || mapOf(conns[0])["name"] != "Local RO" || mapOf(conns[1])["name"] != "Local RW" {
		t.Fatalf("connections: %v", conns)
	}
	if mapOf(conns[0])["access"] != "read" || mapOf(conns[1])["access"] != "write" {
		t.Fatalf("access: %v", conns)
	}
	if mapOf(conns[0])["where"] != "ro.db" {
		t.Fatalf("where: %v", conns)
	}
	if strings.Contains(textOf(list), "Hidden") {
		t.Fatalf("hidden listed: %s", textOf(list))
	}
	hidden := c.call("query", map[string]any{"connection": "Hidden", "sql": "select 1"})
	if !isErr(hidden) || !strings.Contains(textOf(hidden), "Unknown connection") {
		t.Fatalf("hidden by name: %v", hidden)
	}
	if r := c.call("query", map[string]any{"connection": "p-off", "sql": "select 1"}); !isErr(r) {
		t.Fatalf("hidden by id: %v", r)
	}

	// Query, by name in any case.
	q := c.call("query", map[string]any{"connection": "local ro", "sql": "SELECT id, name, bio FROM users ORDER BY id;"})
	if isErr(q) {
		t.Fatal(textOf(q))
	}
	s := structuredOf(q)
	if s["rowCount"] != float64(3) || s["truncated"] != false {
		t.Fatalf("structured: %v", s)
	}
	if mapOf(arr(s["columns"])[1])["name"] != "name" {
		t.Fatalf("columns: %v", s)
	}
	if got := jsonText(arr(s["rows"])[1]); got != `["2","Bob","line1\nline2"]` {
		t.Fatalf("row: %s", got)
	}
	if arr(arr(s["rows"])[0])[2] != nil {
		t.Fatalf("NULL: %v", s["rows"])
	}
	if !strings.Contains(textOf(q), `| 2 | Bob | line1\nline2 |`) {
		t.Fatalf("text: %s", textOf(q))
	}

	q = c.call("query", map[string]any{"connection": "p-ro", "sql": "select * from users", "max_rows": 1})
	if structuredOf(q)["rowCount"] != float64(1) || structuredOf(q)["truncated"] != true {
		t.Fatalf("max_rows: %v", q)
	}
	if !strings.Contains(textOf(q), "more rows exist") {
		t.Fatalf("max_rows text: %s", textOf(q))
	}

	q = c.call("query", map[string]any{"connection": "p-ro", "sql": "select nope from users"})
	if !isErr(q) || !strings.Contains(textOf(q), "nope") {
		t.Fatalf("bad column: %s", textOf(q))
	}

	// describe_table: columns always, foreign keys when the catalog has them.
	d := c.call("describe_table", map[string]any{"connection": "p-ro", "table": "main.users"})
	if isErr(d) {
		t.Fatal(textOf(d))
	}
	s = structuredOf(d)
	if s["table"] != "users" {
		t.Fatalf("table: %v", s)
	}
	if got := jsonText(arr(s["columns"])[0]); got != `{"name":"id","nullable":true,"primaryKey":true,"type":"INTEGER"}` {
		t.Fatalf("first column: %s", got)
	}
	if mapOf(arr(s["columns"])[1])["nullable"] != false {
		t.Fatalf("nullable: %v", s)
	}
	_, fkErr := s["foreignKeysError"].(string)
	if !fkErr && mapOf(arr(s["foreignKeys"])[0])["refTable"] != "teams" {
		t.Fatalf("foreign keys: %v", s)
	}
	if d := c.call("describe_table", map[string]any{"connection": "p-ro", "table": "missing"}); !isErr(d) {
		t.Fatalf("missing table: %v", d)
	}

	// Read-only, classifier level.
	for _, sql := range []string{
		"DELETE FROM users",
		"WITH x AS (SELECT 1) INSERT INTO teams SELECT 2, 'x' FROM x",
		"PRAGMA user_version = 7",
		"select 1; delete from users",
	} {
		if r := c.call("query", map[string]any{"connection": "p-ro", "sql": sql}); !isErr(r) {
			t.Fatalf("%s: %v", sql, r)
		}
	}
	r := c.call("query", map[string]any{"connection": "p-ro", "sql": "update users set name = 'x'"})
	if !strings.Contains(textOf(r), "This connection is read-only for AI agents.") {
		t.Fatalf("read-only text: %s", textOf(r))
	}
	r = c.call("execute", map[string]any{"connection": "p-ro", "sql": "delete from users"})
	if !isErr(r) || !strings.Contains(textOf(r), "read-only for AI agents") {
		t.Fatalf("execute on read: %s", textOf(r))
	}

	// Read-only, engine level: the agent session refuses writes that get
	// past the classifier.
	all, err := srv.agentProfiles()
	if err != nil {
		t.Fatal(err)
	}
	var profile model.ConnectionProfile
	for _, p := range all {
		if p.ID == "p-ro" {
			profile = p
		}
	}
	for _, sql := range []string{
		"DELETE FROM users",
		"WITH x AS (SELECT 1) INSERT INTO teams SELECT 2, 'x' FROM x",
		"PRAGMA user_version = 7",
		"PRAGMA query_only = OFF",
	} {
		err := srv.run(profile, kindRead, newCancel(), func(ctx context.Context, s drivers.Session) error {
			if _, err := execOn(ctx, s, sql); err != nil {
				return err
			}
			_, err := execOn(ctx, s, "DELETE FROM users")
			return err
		})
		if err == nil {
			t.Fatalf("%s: not refused", sql)
		}
	}
	got := [3]string{
		scalarOf(t, roDB, "select count(*) from users"),
		scalarOf(t, roDB, "select count(*) from teams"),
		scalarOf(t, roDB, "pragma user_version"),
	}
	if got != [3]string{"3", "1", "0"} {
		t.Fatalf("read-only file changed: %v", got)
	}

	// Time limit: the query is interrupted and the session keeps working.
	r = c.call("query", map[string]any{"connection": "p-ro", "sql": "with recursive c(x) as (select 1 union all select x + 1 from c) select count(*) from c"})
	if !isErr(r) || !strings.Contains(textOf(r), "longer than") {
		t.Fatalf("time limit: %s", textOf(r))
	}
	r = c.call("query", map[string]any{"connection": "p-ro", "sql": "select count(*) from users"})
	if showRows(rowsOf(r)) != "[3]" {
		t.Fatalf("after the time limit: %v", r)
	}

	// Write connection.
	w := c.call("execute", map[string]any{"connection": "Local RW", "sql": "INSERT INTO users (name) VALUES ('Zed')"})
	if isErr(w) {
		t.Fatal(textOf(w))
	}
	if structuredOf(w)["rowsAffected"] != float64(1) {
		t.Fatalf("rowsAffected: %v", w)
	}
	for _, sql := range []string{
		"BEGIN",
		"insert into teams values (5, 'a'); insert into teams values (6, 'b')",
	} {
		if r := c.call("execute", map[string]any{"connection": "p-rw", "sql": sql}); !isErr(r) {
			t.Fatalf("%s: %v", sql, r)
		}
	}
	r = c.call("query", map[string]any{"connection": "p-rw", "sql": "delete from users"})
	if !isErr(r) || !strings.Contains(textOf(r), "use execute") {
		t.Fatalf("query on write: %s", textOf(r))
	}
	if n := scalarOf(t, rwDB, "select count(*) from users") + "/" + scalarOf(t, rwDB, "select count(*) from teams"); n != "4/1" {
		t.Fatalf("write file: %s", n)
	}

	// Activity log.
	log, err := ReadRecent(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range log {
		if e.Client != "test-client 1.0" {
			t.Fatalf("client: %+v", e)
		}
	}
	if log[0].Tool != "query" {
		t.Fatalf("newest: %+v", log[0])
	}
	find := func(detail string) *AuditEntry {
		for i := range log {
			if log[i].Detail != nil && *log[i].Detail == detail {
				return &log[i]
			}
		}
		t.Fatalf("no entry for %s", detail)
		return nil
	}
	zed := find("INSERT INTO users (name) VALUES ('Zed')")
	if !zed.OK || zed.Tool != "execute" || zed.Rows == nil || *zed.Rows != 1 {
		t.Fatalf("zed: %+v", zed)
	}
	if zed.ConnectionName == nil || *zed.ConnectionName != "Local RW" {
		t.Fatalf("zed name: %+v", zed)
	}
	if first := log[len(log)-1]; first.Tool != "list_connections" {
		t.Fatalf("oldest: %+v", first)
	}
	if h := find("select 1"); h.OK || h.ConnectionID != nil {
		t.Fatalf("hidden entry: %+v", h)
	}
	if refused := find("DELETE FROM users"); refused.OK || refused.Error == nil || !strings.Contains(*refused.Error, "read-only") {
		t.Fatalf("refused entry: %+v", refused)
	}
}

// Calls on different connections run at the same time, and a cancelled
// call gets no response.
func TestConcurrentCallsAndCancel(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.db")
	b := filepath.Join(dir, "b.db")
	makeDB(t, a)
	makeDB(t, b)
	writeProfiles(t, dir,
		sqliteProfile("a", "A", a, accessRead),
		sqliteProfile("b", "B", b, accessRead),
	)
	c, _ := startClient(t, dir, 30*time.Second)
	c.initialize("2025-11-25")
	slow := `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"query","arguments":{"connection":"%s","sql":"with recursive c(x) as (select 1 union all select x + 1 from c) select count(*) from c"}}}`
	c.sendRaw(fmt.Sprintf(slow, 100, "a"))
	started := time.Now()
	r := c.call("query", map[string]any{"connection": "b", "sql": "select count(*) from users"})
	if showRows(rowsOf(r)) != "[3]" || time.Since(started) > 10*time.Second {
		t.Fatalf("second connection waited: %v", r)
	}
	c.sendRaw(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":100,"reason":"test"}}`)
	// The next reply is the ping's, not the cancelled call's.
	pong := c.request("ping", map[string]any{})
	if pong["result"] == nil {
		t.Fatalf("ping: %v", pong)
	}
	// The connection works again once the cancelled call has stopped.
	r = c.call("query", map[string]any{"connection": "a", "sql": "select count(*) from users"})
	if showRows(rowsOf(r)) != "[3]" {
		t.Fatalf("after cancel: %v", r)
	}
	// The cancelled call writes its entry after it frees the connection, so
	// the query above can finish first.
	var log []AuditEntry
	cancelled := false
	for deadline := time.Now().Add(5 * time.Second); !cancelled && time.Now().Before(deadline); {
		log, _ = ReadRecent(dir, 100)
		for _, e := range log {
			if e.Error != nil && strings.Contains(*e.Error, "The client cancelled the call.") {
				cancelled = true
			}
		}
		if !cancelled {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !cancelled {
		t.Fatalf("no log entry for the cancelled call: %+v", log)
	}
}

// endless is a query that only stops when it is interrupted.
const endless = "with recursive c(x) as (select 1 union all select x + 1 from c) select count(*) from c"

// closeSession closes the agent session of a connection, if open, so that
// Windows can delete its file.
func closeSession(s *server, id string) {
	if session := s.slot(id).session; session != nil {
		_ = session.Close()
	}
}

// A cancel request that arrives before the call has the session finds
// nothing running, so the call must not start at all.
func TestCancelBeforeTheCallStarts(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.db")
	makeDB(t, a)
	writeProfiles(t, dir, sqliteProfile("a", "A", a, accessWrite))
	s := newServer(dir, 30*time.Second)
	t.Cleanup(func() { closeSession(s, "a") })
	args := func(sql string) map[string]any { return map[string]any{"connection": "a", "sql": sql} }
	s.call("query", args("select 1"), newCancel())
	session := s.slot("a").session

	c := newCancel()
	c.cancel()
	started := time.Now()
	s.call("query", args(endless), c)
	if took := time.Since(started); took > grace/2 {
		t.Fatalf("the cancelled query ran for %v", took)
	}
	s.call("execute", args("DELETE FROM users"), c)
	if n := scalarOf(t, a, "select count(*) from users"); n != "3" {
		t.Fatalf("the cancelled DELETE ran: %s rows left", n)
	}
	if session == nil || s.slot("a").session != session {
		t.Fatal("the session was not kept")
	}
	log, err := ReadRecent(dir, 2)
	if err != nil || len(log) != 2 {
		t.Fatalf("log: %+v, %v", log, err)
	}
	for _, e := range log {
		if e.OK || e.Error == nil || !strings.Contains(*e.Error, "The client cancelled the call.") {
			t.Fatalf("log entry: %+v", e)
		}
	}
}

// A cancel request between two statements of a call finds nothing running
// either: the server asks again once the next statement runs.
func TestCancelBetweenStatements(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.db")
	makeDB(t, a)
	profile := sqliteProfile("a", "A", a, accessRead)
	s := newServer(dir, 30*time.Second)
	t.Cleanup(func() { closeSession(s, "a") })
	c := newCancel()
	started := time.Now()
	err := s.run(profile, kindRead, c, func(ctx context.Context, session drivers.Session) error {
		c.cancel()
		time.Sleep(50 * time.Millisecond) // the first cancel request goes by
		_, err := execOn(ctx, session, endless)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "The client cancelled the call.") {
		t.Fatalf("error: %v", err)
	}
	if took := time.Since(started); took > grace/2 {
		t.Fatalf("the cancelled query ran for %v", took)
	}
	if s.slot("a").session == nil {
		t.Fatal("the session was not kept")
	}
}

func TestReadOnlySqliteOpensTheFileReadOnly(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "my db.sqlite")
	makeDB(t, db)
	profile := sqliteProfile("p", "p", db, accessRead)
	ctx := context.Background()
	s, err := openSqlite(ctx, profile, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Even with query_only turned off, the file itself refuses writes.
	if _, err := execOn(ctx, s, "PRAGMA query_only = OFF"); err != nil {
		t.Fatal(err)
	}
	_, err = execOn(ctx, s, "DELETE FROM users")
	if err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("delete on a read-only file: %v", err)
	}
}

func TestSqliteURIs(t *testing.T) {
	cases := map[string]string{
		`C:\data\my db#1.sqlite`: "file:C:/data/my db%231.sqlite?mode=ro",
		"/tmp/a?b.db":            "file:///tmp/a%3fb.db?mode=ro",
		"rel/x.db":               "file:rel/x.db?mode=ro",
	}
	for in, want := range cases {
		if got, ok := readOnlyURI(in); !ok || got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	for _, in := range []string{":memory:", "file:x.db?mode=rw", `\\server\share\x.db`, " "} {
		if _, ok := readOnlyURI(in); ok {
			t.Errorf("%s: got a URI", in)
		}
	}
}

func TestTimeoutFromEnv(t *testing.T) {
	t.Setenv("LOWQUERY_MCP_TIMEOUT", " 7 ")
	if timeoutFromEnv() != 7*time.Second {
		t.Fatal(timeoutFromEnv())
	}
	for _, v := range []string{"", "0", "x", "-3"} {
		t.Setenv("LOWQUERY_MCP_TIMEOUT", v)
		if timeoutFromEnv() != defaultTimeout {
			t.Fatalf("%q: %v", v, timeoutFromEnv())
		}
	}
}

func TestAuthFailures(t *testing.T) {
	for _, code := range []string{"28P01", "ORA-01017", "1045 (28000)", "NOAUTH", "Msg 18456, Level 14, State 1"} {
		if !isAuthFailure(&apperrError{Code: code}) {
			t.Errorf("%s", code)
		}
	}
	if !isAuthFailure(&apperrError{Message: "Password authentication failed"}) {
		t.Error("message")
	}
	if isAuthFailure(&apperrError{Code: "42P01", Message: "relation does not exist"}) {
		t.Error("not an auth failure")
	}
}
