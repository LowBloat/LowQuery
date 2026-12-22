package mcp

// MCP over stdio: JSON-RPC 2.0, one message per line. Tool calls run
// concurrently, serialized per connection, each on the connection's own
// agent session (separate from the app's) under a time limit.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/clickhouse"
	"github.com/LowBloat/LowQuery/internal/engines"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/profiles"
)

// protocolVersions are the supported revisions, newest first.
var protocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const (
	defaultTimeout = 30 * time.Second
	// grace is the time a cancelled call gets to stop before its session is
	// dropped.
	grace = 5 * time.Second
	// cancelRetry is the wait before a cancel request is sent again; it
	// doubles each time.
	cancelRetry = 100 * time.Millisecond
)

const (
	accessRead  model.AiAccess = "read"
	accessWrite model.AiAccess = "write"
)

const instructions = "LowQuery gives you the database connections the user opened to AI agents. " +
	"Start with list_connections to see each connection's engine, access (read or write) and SQL dialect. " +
	"Find tables with search_objects (or list_schemas and list_tables), and read describe_table before " +
	"writing SQL so you use the real column names, keys and foreign keys. Write SQL in the connection's own " +
	"dialect (FETCH FIRST n ROWS ONLY on Oracle, TOP (n) on SQL Server, LIMIT n elsewhere) and send one " +
	"statement per call. Keep result sets small: select only the columns you need and filter or aggregate in " +
	"SQL. Use explain to check the plan of a heavy query before running it. Use execute only when the user " +
	"asked for a change; read-only connections refuse changes."

// Run is the entry point of `lowquery mcp`: serves stdin/stdout until stdin
// closes. configDir holds connections.json and the activity log; version is
// the app version reported in serverInfo.
func Run(configDir, version string) {
	Serve(context.Background(), configDir, version, os.Stdin, os.Stdout)
}

// Serve serves JSON-RPC lines from r, answering on w, until r closes or ctx
// is done, then waits for the calls still running (a done ctx cancels them)
// and closes the agent sessions. The time limit of each call comes from
// LOWQUERY_MCP_TIMEOUT (seconds, default 30).
func Serve(ctx context.Context, configDir, version string, r io.Reader, w io.Writer) {
	s := newServer(configDir, timeoutFromEnv())
	s.appVersion = version
	s.serve(ctx, r, w)
}

func timeoutFromEnv() time.Duration {
	v, err := strconv.ParseUint(strings.TrimSpace(os.Getenv("LOWQUERY_MCP_TIMEOUT")), 10, 64)
	if err != nil || v == 0 {
		return defaultTimeout
	}
	return time.Duration(v) * time.Second
}

// callCancel is a cancel request for one tool call (notifications/cancelled).
type callCancel struct {
	flag atomic.Bool
	once sync.Once
	done chan struct{}
}

func newCancel() *callCancel { return &callCancel{done: make(chan struct{})} }

func (c *callCancel) cancel() {
	c.flag.Store(true)
	c.once.Do(func() { close(c.done) })
}

func (c *callCancel) isCancelled() bool { return c.flag.Load() }

// callKind is how a call uses the session.
type callKind int

const (
	// kindRead: reads, inside a read-only transaction rolled back afterwards
	// on read-only connections.
	kindRead callKind = iota
	// kindExplain is like kindRead, but Oracle skips SET TRANSACTION READ
	// ONLY: EXPLAIN PLAN writes PLAN_TABLE (and is rolled back).
	kindExplain
	// kindWrite is execute on a write connection: autocommit, no transaction
	// left open.
	kindWrite
)

// slot holds the agent session of one connection.
type slot struct {
	mu      sync.Mutex
	session drivers.Session
	// The profile the session was opened with.
	fingerprint string
}

// reply is what a tool returns.
type reply struct {
	text       string
	structured any
	isError    bool
	// Rows returned or affected, for the activity log.
	rows *uint64
}

func okReply(text string, structured any) *reply {
	return &reply{text: text, structured: structured}
}

func errReply(text string) *reply {
	return &reply{text: text, isError: true}
}

func (r *reply) withRows(n int) *reply {
	v := uint64(n)
	r.rows = &v
	return r
}

func (r *reply) result(structured bool) obj {
	out := obj{{"content", []obj{{{"type", "text"}, {"text", r.text}}}}}
	if structured && r.structured != nil {
		out.set("structuredContent", r.structured)
	}
	if r.isError {
		out.set("isError", true)
	}
	return out
}

// callInfo says what a call is about, for the activity log.
type callInfo struct {
	connectionID   *string
	connectionName *string
	detail         *string
}

// server is one MCP session over one pair of streams.
type server struct {
	configDir  string
	appVersion string
	timeout    time.Duration

	mu sync.Mutex
	// clientInfo of initialize, as "name version".
	client   string
	version  string
	slots    map[string]*slot
	inflight map[string]*callCancel

	out   *outbox
	calls sync.WaitGroup
}

func newServer(configDir string, timeout time.Duration) *server {
	return &server{
		configDir:  configDir,
		appVersion: "dev",
		timeout:    timeout,
		client:     "unknown",
		version:    protocolVersions[0],
		slots:      map[string]*slot{},
		inflight:   map[string]*callCancel{},
	}
}

// outbox writes messages in order from a goroutine of its own, so a slow
// reader on the other side never blocks the reading of requests.
type outbox struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  [][]byte
	closed bool
	done   chan struct{}
}

func newOutbox(w io.Writer) *outbox {
	o := &outbox{done: make(chan struct{})}
	o.cond = sync.NewCond(&o.mu)
	go func() {
		defer close(o.done)
		failed := false
		for {
			o.mu.Lock()
			for len(o.queue) == 0 && !o.closed {
				o.cond.Wait()
			}
			if len(o.queue) == 0 {
				o.mu.Unlock()
				return
			}
			line := o.queue[0]
			o.queue = o.queue[1:]
			o.mu.Unlock()
			if failed {
				continue
			}
			if _, err := w.Write(line); err != nil {
				fmt.Fprintln(os.Stderr, "lowquery mcp: stdout closed")
				failed = true
			}
		}
	}()
	return o
}

func (o *outbox) send(message any) {
	line, err := marshal(message)
	if err != nil {
		return
	}
	line = append(line, '\n')
	o.mu.Lock()
	if !o.closed {
		o.queue = append(o.queue, line)
		o.cond.Signal()
	}
	o.mu.Unlock()
}

// close lets the writer finish the queue and waits for it.
func (o *outbox) close() {
	o.mu.Lock()
	o.closed = true
	o.cond.Signal()
	o.mu.Unlock()
	<-o.done
}

func response(id any, result any) obj {
	return obj{{"jsonrpc", "2.0"}, {"id", id}, {"result", result}}
}

func errorResponse(id any, code int, message string) obj {
	return obj{{"jsonrpc", "2.0"}, {"id", id}, {"error", obj{{"code", code}, {"message", message}}}}
}

// serve reads lines from r until it closes or ctx is done, then waits for
// the calls still running.
func (s *server) serve(ctx context.Context, r io.Reader, w io.Writer) {
	s.out = newOutbox(w)
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(r)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					fmt.Fprintf(os.Stderr, "lowquery mcp: reading stdin failed: %v\n", err)
				}
				return
			}
		}
	}()
read:
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				break read
			}
			// Windows PowerShell starts what it pipes with a UTF-8 byte order
			// mark.
			text := strings.TrimSpace(strings.TrimPrefix(string(line), "\xef\xbb\xbf"))
			switch {
			case !utf8.Valid(line):
				s.out.send(errorResponse(nil, -32700, "Parse error: the message is not UTF-8."))
			case text == "":
			default:
				s.handle(ctx, text)
			}
		case <-ctx.Done():
			s.mu.Lock()
			for _, c := range s.inflight {
				c.cancel()
			}
			s.mu.Unlock()
			break read
		}
	}
	s.calls.Wait()
	s.out.close()
	s.closeSessions()
}

// closeSessions closes every agent session.
func (s *server) closeSessions() {
	s.mu.Lock()
	slots := s.slots
	s.slots = map[string]*slot{}
	s.mu.Unlock()
	for _, sl := range slots {
		sl.mu.Lock()
		if sl.session != nil {
			_ = sl.session.Close()
			sl.session = nil
		}
		sl.mu.Unlock()
	}
}

// negotiated is the protocol revision in use.
func (s *server) negotiated() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *server) handle(ctx context.Context, text string) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var message any
	if err := dec.Decode(&message); err != nil {
		s.out.send(errorResponse(nil, -32700, "Parse error: "+err.Error()))
		return
	}
	if dec.More() {
		s.out.send(errorResponse(nil, -32700, "Parse error: trailing characters after the message."))
		return
	}
	m, isObject := message.(map[string]any)
	if !isObject {
		why := "Invalid request: expected a JSON object."
		if _, isArray := message.([]any); isArray {
			why = "Invalid request: batches are not supported; send one message per line."
		}
		s.out.send(errorResponse(nil, -32600, why))
		return
	}
	id, hasID := m["id"]
	if id == nil {
		hasID = false
	}
	method, hasMethod := m["method"].(string)
	if !hasMethod {
		// Responses to server requests: this server sends none.
		_, isResult := m["result"]
		_, isError := m["error"]
		if !isResult && !isError && hasID {
			s.out.send(errorResponse(id, -32600, "Invalid request: method is missing."))
		}
		return
	}
	params := m["params"]
	if !hasID {
		s.notification(method, params)
		return
	}
	switch id.(type) {
	case string, json.Number:
	default:
		s.out.send(errorResponse(nil, -32600, "Invalid request: id must be a string or a number."))
		return
	}
	if v, _ := m["jsonrpc"].(string); v != "2.0" {
		s.out.send(errorResponse(id, -32600, `Invalid request: jsonrpc must be "2.0".`))
		return
	}
	p, isParams := params.(map[string]any)
	if params != nil && !isParams {
		s.out.send(errorResponse(id, -32602, "Invalid params: params must be an object."))
		return
	}
	switch method {
	case "initialize":
		s.out.send(s.initialize(id, p))
	case "ping":
		s.out.send(response(id, obj{}))
	case "tools/list":
		s.out.send(response(id, toolList(s.negotiated())))
	case "tools/call":
		s.startCall(ctx, id, p)
	default:
		s.out.send(errorResponse(id, -32601, "Method not found: "+method))
	}
}

// requestKey is the key of a request id in the inflight table: its JSON
// text, so 7 and "7" stay apart.
func requestKey(id any) string {
	b, _ := marshal(id)
	return string(b)
}

func (s *server) notification(method string, params any) {
	if method == "notifications/cancelled" {
		p, _ := params.(map[string]any)
		if request, ok := p["requestId"]; ok && request != nil {
			s.mu.Lock()
			c := s.inflight[requestKey(request)]
			s.mu.Unlock()
			if c != nil {
				c.cancel()
			}
		}
	}
	// notifications/initialized and the rest need nothing.
}

func (s *server) initialize(id any, params map[string]any) obj {
	requested, ok := params["protocolVersion"].(string)
	if !ok {
		return errorResponse(id, -32602, "Invalid params: protocolVersion is required.")
	}
	version := protocolVersions[0]
	for _, v := range protocolVersions {
		if v == requested {
			version = v
		}
	}
	info, _ := params["clientInfo"].(map[string]any)
	fieldOf := func(k string) string {
		v, _ := info[k].(string)
		return strings.TrimSpace(v)
	}
	client := strings.TrimSpace(fieldOf("name") + " " + fieldOf("version"))
	s.mu.Lock()
	s.version = version
	if client != "" {
		s.client = client
	}
	s.mu.Unlock()
	return response(id, obj{
		{"protocolVersion", version},
		{"capabilities", obj{{"tools", obj{{"listChanged", false}}}}},
		{"serverInfo", obj{
			{"name", "lowquery"},
			{"title", "LowQuery"},
			{"version", s.appVersion},
		}},
		{"instructions", instructions},
	})
}

func (s *server) startCall(ctx context.Context, id any, params map[string]any) {
	name, ok := params["name"].(string)
	if !ok {
		s.out.send(errorResponse(id, -32602, "Invalid params: name is required."))
		return
	}
	args := map[string]any{}
	switch a := params["arguments"].(type) {
	case nil:
	case map[string]any:
		args = a
	default:
		s.out.send(errorResponse(id, -32602, "Invalid params: arguments must be an object."))
		return
	}
	if !toolExists(name) {
		s.log(name, &callInfo{}, errReply("Unknown tool."), 0)
		s.out.send(errorResponse(id, -32602, "Unknown tool: "+name))
		return
	}
	key := requestKey(id)
	c := newCancel()
	s.mu.Lock()
	s.inflight[key] = c
	s.mu.Unlock()
	if ctx.Err() != nil {
		c.cancel()
	}
	s.calls.Add(1)
	go func() {
		defer s.calls.Done()
		result := s.call(name, args, c)
		s.mu.Lock()
		if s.inflight[key] == c {
			delete(s.inflight, key)
		}
		s.mu.Unlock()
		// A cancelled request gets no response.
		if !c.isCancelled() {
			s.out.send(response(id, result))
		}
	}()
}

func (s *server) call(name string, args map[string]any, c *callCancel) obj {
	started := time.Now()
	info := &callInfo{}
	r := runTool(s, name, args, c, info)
	s.log(name, info, r, uint64(time.Since(started).Milliseconds()))
	return r.result(s.negotiated() >= "2025-06-18")
}

// capChars cuts s to n characters, marking the cut with an ellipsis.
func capChars(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return firstChars(s, n) + "…"
}

func (s *server) log(tool string, info *callInfo, r *reply, elapsedMs uint64) {
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	entry := AuditEntry{
		At:             time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Client:         client,
		Tool:           tool,
		ConnectionID:   info.connectionID,
		ConnectionName: info.connectionName,
		OK:             !r.isError,
		Rows:           r.rows,
		ElapsedMs:      elapsedMs,
	}
	if info.detail != nil {
		entry.Detail = model.Str(capChars(*info.detail, 4000))
	}
	if r.isError {
		entry.Error = model.Str(capChars(r.text, 2000))
	}
	appendAudit(s.configDir, entry)
}

// agentProfiles returns the profiles open to agents, read again on every
// call.
func (s *server) agentProfiles() ([]model.ConnectionProfile, error) {
	fail := func(err error) error {
		return fmt.Errorf("Could not read the LowQuery connections: %s", apperr.From(err).Error())
	}
	store, err := profiles.NewStore(s.configDir)
	if err != nil {
		return nil, fail(err)
	}
	all, err := store.List()
	if err != nil {
		return nil, fail(err)
	}
	out := []model.ConnectionProfile{}
	for _, p := range all {
		if p.AiAccess == accessRead || p.AiAccess == accessWrite {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *server) slot(id string) *slot {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl, ok := s.slots[id]
	if !ok {
		sl = &slot{}
		s.slots[id] = sl
	}
	return sl
}

func (s *server) limitError(timedOut bool) error {
	if timedOut {
		return apperr.Newf(apperr.Cancelled,
			"The call took longer than %d s and was cancelled. Narrow the query, or ask the user to raise LOWQUERY_MCP_TIMEOUT.",
			int64(s.timeout/time.Second))
	}
	return apperr.New(apperr.Cancelled, "The client cancelled the call.")
}

// withGrace runs fn with grace to finish; an error when it fails or does not
// finish in time.
func withGrace(fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- fn(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(grace + 100*time.Millisecond):
		return apperr.New(apperr.Cancelled, "Timed out.")
	}
}

// bounded runs work until the time limit or a cancel request; then asks
// the session to cancel and gives it grace to stop. healthy says whether
// the session is still usable. A call cancelled before it gets here does not
// run.
func (s *server) bounded(session drivers.Session, c *callCancel, work func(ctx context.Context) error) (err error, healthy bool) {
	if c.isCancelled() {
		return s.limitError(false), true
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- work(ctx) }()
	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	timedOut := false
	select {
	case err := <-done:
		return err, true
	case <-timer.C:
		timedOut = true
	case <-c.done:
	}
	err = s.limitError(timedOut)
	if withGrace(session.Cancel) != nil {
		return err, false
	}
	// Between two statements of the call there is nothing to cancel, and the
	// request is lost: ask again until the work stops.
	giveUp := time.After(grace)
	for wait := cancelRetry; ; wait *= 2 {
		select {
		case <-done:
			return err, true
		case <-giveUp:
			return err, false
		case <-time.After(wait):
			_ = withGrace(session.Cancel)
		}
	}
}

// open opens the agent session of profile under the time limit.
func (s *server) open(p model.ConnectionProfile, c *callCancel) (drivers.Session, error) {
	type opened struct {
		session drivers.Session
		err     error
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	ch := make(chan opened, 1)
	go func() {
		session, err := openSession(ctx, p)
		ch <- opened{session, err}
	}()
	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	timedOut := false
	select {
	case o := <-ch:
		return o.session, o.err
	case <-timer.C:
		timedOut = true
	case <-c.done:
	}
	// A session that opens after all is closed.
	go func() {
		if o := <-ch; o.session != nil {
			_ = o.session.Close()
		}
	}()
	return nil, s.limitError(timedOut)
}

// drop closes a session that is no longer used, without waiting for it.
func drop(session drivers.Session) {
	if session != nil {
		go func() { _ = session.Close() }()
	}
}

// run runs op on the agent session of profile, opening it when needed.
// Calls on one connection wait for each other. On read-only connections
// every call runs in a read-only transaction (where the engine has one)
// that is always rolled back.
func (s *server) run(p model.ConnectionProfile, kind callKind, c *callCancel, op func(ctx context.Context, session drivers.Session) error) error {
	sl := s.slot(p.ID)
	sl.mu.Lock()
	defer sl.mu.Unlock()
	fp, _ := json.Marshal(p)
	if sl.fingerprint != string(fp) {
		drop(sl.session)
		sl.session = nil
		sl.fingerprint = string(fp)
	}
	readOnly := p.AiAccess == accessRead
	// A stale connection fails the first read; a write is never retried.
	attempts := 2
	if kind == kindWrite {
		attempts = 1
	}
	for attempt := 1; ; attempt++ {
		reused := sl.session != nil
		session := sl.session
		if session == nil {
			opened, err := s.open(p, c)
			if err != nil {
				return err
			}
			sl.session = opened
			session = opened
		}

		outcome, healthy := s.bounded(session, c, func(ctx context.Context) error {
			if readOnly {
				if err := beginRead(ctx, session, kind); err != nil {
					return err
				}
			}
			return op(ctx, session)
		})
		engine := session.Engine()
		if healthy && readOnly && hasTransactions(engine) {
			healthy = withGrace(func(ctx context.Context) error {
				_, err := session.EndTransaction(ctx, false)
				return err
			}) == nil
		}
		if healthy && kind == kindWrite && session.TxState().InTransaction {
			healthy = withGrace(func(ctx context.Context) error {
				_, err := session.EndTransaction(ctx, false)
				return err
			}) == nil
			outcome = apperr.New(apperr.Invalid, "The statement left a transaction open, so LowQuery rolled it back. Each execute call commits on its own; do not open transactions.")
		}
		// The Oracle driver does not report a transaction opened by a query
		// (SELECT ... FOR UPDATE), so its locks would outlive the call; DML
		// has already been committed by autocommit.
		if healthy && kind == kindWrite && engine == model.Oracle && outcome == nil {
			healthy = withGrace(func(ctx context.Context) error {
				_, err := session.EndTransaction(ctx, true)
				return err
			}) == nil
		}
		lost := outcome != nil && apperr.From(outcome).Kind == apperr.Connection
		// SQL Server explains between SET SHOWPLAN_ALL ON and OFF: a failure
		// may leave the session returning plans instead of rows.
		showplan := kind == kindExplain && engine == model.SQLServer && outcome != nil
		if !healthy || lost || showplan {
			drop(sl.session)
			sl.session = nil
		}
		if lost && reused && attempt < attempts {
			continue
		}
		return outcome
	}
}

// hasTransactions: Redis, Cassandra, MongoDB and ClickHouse have none to
// roll back.
func hasTransactions(engine model.Engine) bool {
	switch engine {
	case model.Redis, model.Cassandra, model.MongoDB, model.ClickHouse:
		return false
	}
	return true
}

func execSQL(ctx context.Context, session drivers.Session, sql string) error {
	_, err := session.Execute(ctx, model.ExecRequest{SQL: sql, MaxRows: 0})
	return err
}

// beginRead starts the read-only transaction of one call.
func beginRead(ctx context.Context, session drivers.Session, kind callKind) error {
	switch session.Engine() {
	case model.Postgres:
		return execSQL(ctx, session, "SET TRANSACTION READ ONLY")
	case model.MySQL, model.MariaDB:
		return execSQL(ctx, session, "START TRANSACTION READ ONLY")
	case model.Oracle:
		if kind != kindExplain {
			return execSQL(ctx, session, "SET TRANSACTION READ ONLY")
		}
	}
	// SQLite and ClickHouse are read-only by session setting; Redis,
	// Cassandra and MongoDB have no read-only transaction (the guard is the
	// protection).
	return nil
}

// makeReadOnly applies the session settings of read-only connections:
// read-only by default where the engine allows it, and manual commit so
// every call can be rolled back.
func makeReadOnly(ctx context.Context, session drivers.Session) error {
	var err error
	switch session.Engine() {
	case model.Postgres:
		err = execSQL(ctx, session, "SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY")
	case model.MySQL, model.MariaDB:
		err = execSQL(ctx, session, "SET SESSION TRANSACTION READ ONLY")
	case model.SQLite:
		err = execSQL(ctx, session, "PRAGMA query_only = ON")
	case model.ClickHouse:
		// Sent with every statement as readonly = 1, which a statement cannot
		// change.
		if s, ok := session.(*clickhouse.Session); ok {
			s.SetReadOnly()
			return nil
		}
		return apperr.Internalf("Not a ClickHouse session.")
	case model.Redis, model.Cassandra, model.MongoDB:
		return nil
	}
	if err != nil {
		return err
	}
	_, err = session.SetAutocommit(ctx, false)
	return err
}

// authFailureCodes are the engine codes of a rejected sign-in.
var authFailureCodes = map[string]bool{
	"28P01": true, "28000": true, "ORA-01017": true, "ORA-01005": true,
	"1045 (28000)": true, "1044 (42000)": true, "1698 (28000)": true,
	"NOAUTH": true, "WRONGPASS": true, "AuthenticationError": true,
}

func isAuthFailure(e *apperr.Error) bool {
	return authFailureCodes[e.Code] ||
		strings.HasPrefix(e.Code, "Msg 18456,") ||
		strings.Contains(strings.ToLower(e.Message), "password")
}

const noPassword = "Open this connection once in LowQuery and save its password so agents can use it."

// testPasswords holds passwords by profile id, used instead of the OS
// credential store in tests (CI has none). A nil value means the profile has
// no password.
var (
	testPasswordsMu sync.Mutex
	testPasswords   map[string]*string
)

// setTestPassword makes openSession use password for the profile id.
func setTestPassword(id string, password *string) {
	testPasswordsMu.Lock()
	defer testPasswordsMu.Unlock()
	if testPasswords == nil {
		testPasswords = map[string]*string{}
	}
	testPasswords[id] = password
}

func storedPassword(id string) (*string, error) {
	testPasswordsMu.Lock()
	pw, ok := testPasswords[id]
	testPasswordsMu.Unlock()
	if ok {
		return pw, nil
	}
	return profiles.StoredPassword(id)
}

func openSession(ctx context.Context, p model.ConnectionProfile) (drivers.Session, error) {
	readOnly := p.AiAccess == accessRead
	var session drivers.Session
	var err error
	switch {
	case p.Engine == model.SQLite:
		session, err = openSqlite(ctx, p, readOnly)
	case p.Engine == model.SQLServer && p.WindowsAuth:
		session, err = engines.Open(ctx, p, nil)
	default:
		var pw *string
		if pw, err = storedPassword(p.ID); err != nil {
			return nil, err
		}
		session, err = engines.Open(ctx, p, pw)
		// Servers with trust or no authentication need none.
		if err != nil && pw == nil {
			if e := apperr.From(err); isAuthFailure(e) {
				out := apperr.New(apperr.PasswordRequired, noPassword)
				out.Detail = e.Error()
				err = out
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if readOnly {
		if err := makeReadOnly(ctx, session); err != nil {
			_ = session.Close()
			out := apperr.New(apperr.Connection, "Could not make the agent session read-only.")
			out.Detail = apperr.From(err).Error()
			return nil, out
		}
	}
	return session, nil
}

// openSqlite opens SQLite files of read-only connections with mode=ro when
// the path can be written as a URI, so the file itself is read-only for the
// session.
func openSqlite(ctx context.Context, p model.ConnectionProfile, readOnly bool) (drivers.Session, error) {
	if readOnly {
		p.CreateFile = false
		if uri, ok := readOnlyURI(p.Database); ok {
			ro := p
			ro.Database = uri
			// A WAL database without its -shm file cannot open read-only;
			// query_only still applies to the normal open below.
			if s, err := engines.Open(ctx, ro, nil); err == nil {
				return s, nil
			}
		}
	}
	return engines.Open(ctx, p, nil)
}

func readOnlyURI(path string) (string, bool) {
	path = strings.TrimSpace(path)
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") || strings.HasPrefix(path, `\\`) {
		return "", false
	}
	path = strings.ReplaceAll(path, `\`, "/")
	encoded := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	// file:C:/... for drive paths: the SQLite VFS of the Go driver refuses
	// the file:///C:/... form.
	prefix := "file:"
	if strings.HasPrefix(path, "/") {
		prefix = "file://"
	}
	return prefix + encoded + "?mode=ro", true
}

// obj is what goes on the wire.
var _ json.Marshaler = obj{}
