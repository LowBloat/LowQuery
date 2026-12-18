// Package clickhouse is the ClickHouse session, over ClickHouse's HTTP
// interface (port 8123, or 8443 with TLS, as ClickHouse Cloud uses).
//
//   - Every statement is one POST with the SQL as its body. Results come in
//     the JSONCompactStringsEachRowWithNamesAndTypes format: column names,
//     then types, then one row per line with every value as the text the
//     server prints (Decimal and Int128/256 keep every digit; arrays, maps and
//     tuples are ClickHouse literals), so nothing is converted on the way.
//   - A session_id keeps SET, temporary tables and the like across a tab's
//     statements. The current database is sent with every request (USE
//     changes it), so it survives the server ending an idle session.
//   - Row limits: SELECT-like statements run with max_result_rows and
//     result_overflow_mode = break, and reading stops at maxRows + 1; closing
//     the connection cancels the rest of a read-only query on the server.
//   - Cancel cancels the request and sends KILL QUERY for its query_id on a
//     separate request.
//   - There are no transactions: the session is always in autocommit mode.
//     Rows are not edited in the grid (ClickHouse changes rows with
//     mutations, ALTER TABLE ... UPDATE, which run in the background).
//   - The schema browser reads system.databases, system.tables and
//     system.columns; SHOW CREATE gives an object's DDL.
package clickhouse

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	defaultPort    = 8123
	defaultTLSPort = 8443
	connectTimeout = 15 * time.Second
	// probeTimeout bounds the TLS handshake of prefer.
	probeTimeout = 5 * time.Second
	// sessionTimeout asks the server to keep an idle session this long (in
	// seconds); servers cap it at max_session_timeout (3600 by default).
	sessionTimeout = "3600"
	format         = "JSONCompactStringsEachRowWithNamesAndTypes"
	// null is how the Strings formats write NULL.
	null = "ᴺᵁᴸᴸ"

	noTransactions = "ClickHouse has no transactions here: every statement is applied on its own."
	readOnly       = "ClickHouse rows are not edited in the grid: change them with ALTER TABLE ... UPDATE (a mutation) or lightweight DELETE."
)

// systemDatabases are listed after the user's.
var systemDatabases = map[string]bool{"system": true, "information_schema": true, "INFORMATION_SCHEMA": true}

// Session is one ClickHouse HTTP session.
type Session struct {
	// lock serializes calls: a session_id runs one query at a time.
	lock chan struct{}
	http *http.Client
	// base is scheme://host:port/.
	base      string
	user      string
	password  string
	sessionID string

	stopMu  sync.Mutex
	stop    context.CancelFunc
	queryID string

	dbMu sync.Mutex
	db   string

	serverVersion string
	currentUser   *string
}

var _ drivers.Session = (*Session)(nil)

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, p model.ConnectionProfile, password *string) (*Session, error) {
	host := strings.Trim(strings.TrimSpace(p.Host), "[]")
	if host == "" {
		return nil, apperr.New(apperr.Invalid, "Enter the server's host.")
	}
	useTLS := p.SslMode == model.SslRequire || p.SslMode == model.SslVerifyFull
	port := p.Port
	addr := func(tls bool) string {
		pt := port
		if pt == 0 {
			pt = defaultPort
			if tls {
				pt = defaultTLSPort
			}
		}
		return net.JoinHostPort(host, strconv.Itoa(int(pt)))
	}
	var tlsConfig *tls.Config
	switch p.SslMode {
	case model.SslVerifyFull:
		tlsConfig = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	case model.SslRequire, model.SslPrefer:
		tlsConfig = &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	}
	if p.SslMode == model.SslPrefer {
		// TLS when the server speaks it on that port, plain HTTP otherwise.
		useTLS = probeTLS(ctx, addr(true), tlsConfig) == nil
	}
	scheme := "http"
	if useTLS {
		scheme = "https"
	} else {
		tlsConfig = nil
	}
	user := strings.TrimSpace(p.User)
	if user == "" {
		user = "default"
	}
	s := &Session{
		lock:      make(chan struct{}, 1),
		http:      newClient(tlsConfig),
		base:      scheme + "://" + addr(useTLS) + "/",
		user:      user,
		sessionID: "lowquery-" + randomID(),
		db:        strings.TrimSpace(p.Database),
	}
	if password != nil {
		s.password = *password
	}
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	rows, err := s.catalog(cctx, "SELECT version(), currentUser(), currentDatabase()")
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, asConnection(err)
	}
	if len(rows) == 1 && len(rows[0]) == 3 {
		s.serverVersion = "ClickHouse " + text(rows[0][0])
		u := text(rows[0][1])
		s.currentUser = &u
		s.db = text(rows[0][2])
	}
	return s, nil
}

func newClient(tlsConfig *tls.Config) *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   connectTimeout,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 0,
		ForceAttemptHTTP2:     false,
	}
	return &http.Client{Transport: tr}
}

func probeTLS(ctx context.Context, addr string, cfg *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	d := tls.Dialer{Config: cfg}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return conn.Close()
}

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func text(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (s *Session) Engine() model.Engine  { return model.ClickHouse }
func (s *Session) ServerVersion() string { return s.serverVersion }
func (s *Session) CurrentUser() *string  { return s.currentUser }

func (s *Session) CurrentSchema() *string {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.db == "" {
		return nil
	}
	return model.Str(s.db)
}

func (s *Session) database() string {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	return s.db
}

func (s *Session) TxState() model.TxState { return model.TxState{Autocommit: true} }

func (s *Session) SetAutocommit(_ context.Context, on bool) (model.TxState, error) {
	if on {
		return s.TxState(), nil
	}
	return s.TxState(), apperr.New(apperr.Invalid, noTransactions)
}

func (s *Session) EndTransaction(context.Context, bool) (model.TxState, error) {
	return s.TxState(), apperr.New(apperr.Invalid, noTransactions)
}

// acquire takes the session lock and returns the context of the call,
// which Cancel or ctx stop.
func (s *Session) acquire(ctx context.Context) (context.Context, string, func(), error) {
	if ctx.Err() != nil {
		return nil, "", nil, apperr.CancelledErr()
	}
	select {
	case s.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, "", nil, apperr.CancelledErr()
	}
	if s.http == nil {
		<-s.lock
		return nil, "", nil, apperr.Connectionf("The connection is closed.")
	}
	opCtx, cancel := context.WithCancel(ctx)
	id := randomID()
	s.stopMu.Lock()
	s.stop = cancel
	s.queryID = id
	s.stopMu.Unlock()
	return opCtx, id, func() {
		s.stopMu.Lock()
		s.stop = nil
		s.queryID = ""
		s.stopMu.Unlock()
		cancel()
		<-s.lock
	}, nil
}

// Cancel stops the running statement: KILL QUERY on the server, and the
// request on this side.
func (s *Session) Cancel(ctx context.Context) error {
	s.stopMu.Lock()
	stop, id := s.stop, s.queryID
	s.stopMu.Unlock()
	if stop == nil {
		return nil
	}
	kctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	resp, err := s.post(kctx, "KILL QUERY WHERE query_id = "+quote(id)+" ASYNC", url.Values{}, false)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	stop()
	return nil
}

// kill stops a query whose rows are no longer read, so the session is free
// for the next statement.
func (s *Session) kill(ctx context.Context, id string) {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout)
	defer cancel()
	resp, err := s.post(kctx, "KILL QUERY WHERE query_id = "+quote(id)+" SYNC", url.Values{}, false)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func (s *Session) Close() error {
	_ = s.Cancel(context.Background())
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	if s.http != nil {
		s.http.CloseIdleConnections()
		s.http = nil
	}
	return nil
}

// post sends one statement. inSession sends the session_id (and the
// current database); catalog queries go without, so they never wait for a
// tab's statement.
func (s *Session) post(ctx context.Context, sql string, params url.Values, inSession bool) (*http.Response, error) {
	// A query cut short (row limit, cancel) can hold the session for a
	// moment after its connection closed.
	for attempt := 0; ; attempt++ {
		resp, err := s.postOnce(ctx, sql, params, inSession)
		if e, ok := err.(*apperr.Error); ok && inSession && strings.HasPrefix(e.Code, "SESSION_IS_LOCKED") && attempt < 40 {
			select {
			case <-time.After(50 * time.Millisecond):
				continue
			case <-ctx.Done():
				return nil, apperr.CancelledErr()
			}
		}
		return resp, err
	}
}

func (s *Session) postOnce(ctx context.Context, sql string, params url.Values, inSession bool) (*http.Response, error) {
	if inSession {
		params.Set("session_id", s.sessionID)
		params.Set("session_timeout", sessionTimeout)
	}
	if db := s.database(); db != "" && params.Get("database") == "" {
		params.Set("database", db)
	}
	if params.Get("default_format") == "" {
		params.Set("default_format", format)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"?"+params.Encode(), strings.NewReader(sql))
	if err != nil {
		return nil, apperr.Internalf("Invalid request: %v", err)
	}
	req.Header.Set("X-ClickHouse-User", s.user)
	if s.password != "" {
		req.Header.Set("X-ClickHouse-Key", s.password)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := s.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, apperr.New(apperr.Connection, err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, serverError(resp.StatusCode, resp.Header.Get("X-ClickHouse-Exception-Code"), body, sql)
	}
	return resp, nil
}

// result reads a response in the Names-and-Types format.
type result struct {
	names []string
	types []string
	sc    *bufio.Scanner
	body  io.ReadCloser
	sql   string
	// A row read ahead (to tell an exception line from a last row).
	next []*string
	err  error
}

func newResult(resp *http.Response, sql string) (*result, error) {
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 1<<30)
	r := &result{sc: sc, body: resp.Body, sql: sql}
	var names, types []string
	for i, dst := range []*[]string{&names, &types} {
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return nil, apperr.New(apperr.Connection, err.Error())
			}
			if i == 0 {
				return nil, nil
			}
			return nil, apperr.Internalf("The server sent no column types.")
		}
		if err := json.Unmarshal(sc.Bytes(), dst); err != nil {
			return nil, apperr.Internalf("Unexpected reply from the server: %v", err)
		}
	}
	r.names, r.types = names, types
	r.next, r.err = r.read()
	return r, nil
}

var exceptionLine = regexp.MustCompile(`^Code: \d+\. DB::Exception: `)

// read reads the next row; nil at the end.
func (r *result) read() ([]*string, error) {
	if !r.sc.Scan() {
		if err := r.sc.Err(); err != nil {
			return nil, apperr.New(apperr.Connection, err.Error())
		}
		return nil, nil
	}
	var cells []json.RawMessage
	if err := json.Unmarshal(r.sc.Bytes(), &cells); err != nil {
		return nil, apperr.Internalf("Unexpected reply from the server: %v", err)
	}
	row := make([]*string, len(cells))
	for i, c := range cells {
		var v string
		if err := json.Unmarshal(c, &v); err != nil {
			return nil, apperr.Internalf("Unexpected value from the server: %v", err)
		}
		if v == null && i < len(r.types) && nullable(r.types[i]) {
			continue
		}
		row[i] = &v
	}
	return row, nil
}

// Next returns the next row, nil at the end. An error the server hit after
// sending some rows arrives as a last line holding its message.
func (r *result) Next() ([]*string, error) {
	row, err := r.next, r.err
	if err != nil || row == nil {
		return nil, err
	}
	r.next, r.err = r.read()
	if r.next == nil && r.err == nil && len(row) == 1 && row[0] != nil && exceptionLine.MatchString(*row[0]) {
		return nil, parseException(0, *row[0], r.sql)
	}
	return row, nil
}

func (r *result) Close() { _ = r.body.Close() }

// nullable reports whether a column type can hold NULL.
func nullable(t string) bool {
	t = strings.TrimPrefix(t, "LowCardinality(")
	return strings.HasPrefix(t, "Nullable(") || t == "Nothing" || strings.HasPrefix(t, "Dynamic") || strings.HasPrefix(t, "Variant(")
}

// baseType strips Nullable and LowCardinality.
func baseType(t string) string {
	for {
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = t[len("Nullable(") : len(t)-1]
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = t[len("LowCardinality(") : len(t)-1]
		default:
			return t
		}
	}
}

// kindOf is the grid's column kind for a ClickHouse type.
func kindOf(t string) model.ValueKind {
	b := baseType(t)
	name, _, _ := strings.Cut(b, "(")
	switch {
	case strings.HasPrefix(name, "Int"), strings.HasPrefix(name, "UInt"), strings.HasPrefix(name, "Float"),
		strings.HasPrefix(name, "Decimal"), name == "BFloat16":
		return model.KindNumber
	case name == "Bool":
		return model.KindBool
	case strings.HasPrefix(name, "Date"), strings.HasPrefix(name, "Time"):
		return model.KindTemporal
	case name == "String", name == "FixedString", strings.HasPrefix(name, "Enum"), name == "UUID",
		name == "IPv4", name == "IPv6":
		return model.KindText
	case name == "Array", name == "Map", name == "Tuple", name == "Nested", name == "JSON", name == "Object":
		return model.KindJSON
	}
	return model.KindOther
}

// returnsRows reports whether a statement is a query whose rows the limit
// applies to.
func returnsRows(sql string) bool {
	kw := drivers.FirstKeywords(sql, 1)
	if len(kw) == 0 {
		return false
	}
	switch kw[0] {
	case "SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "EXISTS":
		return true
	}
	return false
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	sql := strings.TrimSpace(req.SQL)
	sql = strings.TrimSpace(strings.TrimSuffix(sql, ";"))
	if sql == "" {
		r := &model.ExecResult{}
		r.Normalize()
		return r, nil
	}
	opCtx, id, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	started := time.Now()
	params := url.Values{}
	params.Set("query_id", id)
	params.Set("cancel_http_readonly_queries_on_client_close", "1")
	limited := req.MaxRows > 0 && returnsRows(sql)
	if limited {
		params.Set("max_result_rows", strconv.Itoa(req.MaxRows+1))
		params.Set("result_overflow_mode", "break")
	}
	resp, err := s.post(opCtx, sql, params, true)
	if err != nil {
		return nil, s.fail(opCtx, err)
	}
	defer resp.Body.Close()
	out := &model.ExecResult{}
	if resp.Header.Get("X-ClickHouse-Format") != "" {
		res, err := newResult(resp, sql)
		if err != nil {
			return nil, s.fail(opCtx, err)
		}
		if res != nil {
			defer res.Close()
			out.Columns = columns(res)
			for {
				row, err := res.Next()
				if err != nil {
					return nil, s.fail(opCtx, err)
				}
				if row == nil {
					break
				}
				if req.MaxRows > 0 && len(out.Rows) >= req.MaxRows {
					out.Truncated = true
					s.kill(opCtx, id)
					break
				}
				out.Rows = append(out.Rows, row)
			}
			out.ReadOnlyReason = model.Str(readOnly)
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	if kw := drivers.FirstKeywords(sql, 1); len(kw) == 1 {
		switch kw[0] {
		case "INSERT":
			if n, ok := writtenRows(resp.Header.Get("X-ClickHouse-Summary")); ok {
				out.RowsAffected = &n
			}
		case "USE":
			if db, ok := useTarget(sql); ok {
				s.dbMu.Lock()
				s.db = db
				s.dbMu.Unlock()
			}
		}
	}
	out.ElapsedMs = uint64(time.Since(started).Milliseconds())
	out.Normalize()
	return out, nil
}

func columns(r *result) []model.ColumnInfo {
	cols := make([]model.ColumnInfo, len(r.names))
	for i, n := range r.names {
		t := ""
		if i < len(r.types) {
			t = r.types[i]
		}
		cols[i] = model.ColumnInfo{Name: n, TypeName: t, Kind: kindOf(t)}
	}
	return cols
}

// writtenRows reads written_rows from the X-ClickHouse-Summary header.
func writtenRows(summary string) (uint64, bool) {
	var v struct {
		WrittenRows string `json:"written_rows"`
	}
	if summary == "" || json.Unmarshal([]byte(summary), &v) != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(v.WrittenRows, 10, 64)
	return n, err == nil
}

// useTarget reads the database of USE name, USE `name` or USE "name".
func useTarget(sql string) (string, bool) {
	rest := strings.TrimSpace(sql[strings.Index(strings.ToUpper(sql), "USE")+3:])
	if rest == "" {
		return "", false
	}
	if q := rest[0]; q == '`' || q == '"' {
		end := strings.LastIndexByte(rest, q)
		if end <= 0 {
			return "", false
		}
		return strings.NewReplacer(`\`+string(q), string(q), `\\`, `\`, string(q)+string(q), string(q)).Replace(rest[1:end]), true
	}
	name := strings.Fields(rest)[0]
	return name, name != ""
}

// fail maps an error of a call made with ctx; a stopped call is cancelled.
func (s *Session) fail(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return apperr.CancelledErr()
	}
	return err
}

// catalog runs a query outside the session and returns its rows.
func (s *Session) catalog(ctx context.Context, sql string) ([][]*string, error) {
	resp, err := s.post(ctx, sql, url.Values{}, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	res, err := newResult(resp, sql)
	if err != nil || res == nil {
		return nil, err
	}
	var rows [][]*string
	for {
		row, err := res.Next()
		if err != nil {
			return nil, err
		}
		if row == nil {
			return rows, nil
		}
		rows = append(rows, row)
	}
}

func (s *Session) locked(ctx context.Context, sql string) ([][]*string, error) {
	opCtx, _, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := s.catalog(opCtx, sql)
	if err != nil {
		return nil, s.fail(opCtx, err)
	}
	return rows, nil
}

// quote is a string literal (ClickHouse reads backslash escapes).
func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// Ident quotes a name with backticks.
func Ident(name string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

// Quote is a string literal, for transfer and MCP.
func Quote(s string) string { return quote(s) }

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	rows, err := s.locked(ctx, "SELECT name FROM system.databases ORDER BY name IN ('system', 'information_schema', 'INFORMATION_SCHEMA'), name")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, text(r[0]))
	}
	return out, nil
}

// kindOfEngine is the tree kind of a table engine.
func kindOfEngine(engine string) string {
	switch engine {
	case "View", "LiveView", "WindowView":
		return "view"
	case "MaterializedView":
		return "matview"
	case "Dictionary":
		return "dictionary"
	}
	return "table"
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	rows, err := s.locked(ctx, "SELECT name, engine FROM system.tables WHERE database = "+quote(schema)+
		" AND NOT is_temporary AND name NOT LIKE '.inner%' ORDER BY name")
	if err != nil {
		return nil, err
	}
	out := []model.DbObject{}
	for _, r := range rows {
		out = append(out, model.DbObject{Name: text(r[0]), Kind: kindOfEngine(text(r[1]))})
	}
	return out, nil
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	rows, err := s.locked(ctx, "SELECT name, type, default_kind, default_expression, is_in_primary_key FROM system.columns WHERE database = "+
		quote(schema)+" AND table = "+quote(table)+" ORDER BY position")
	if err != nil {
		return nil, err
	}
	out := []model.DbColumn{}
	for _, r := range rows {
		c := model.DbColumn{
			Name:       text(r[0]),
			TypeName:   text(r[1]),
			Nullable:   nullable(text(r[1])),
			PrimaryKey: text(r[4]) == "1",
		}
		if text(r[2]) == "DEFAULT" && text(r[3]) != "" {
			c.DefaultValue = r[3]
		}
		out = append(out, c)
	}
	return out, nil
}

// ObjectDDL returns SHOW CREATE of a table, view or dictionary, and the
// CREATE DATABASE of a database.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	var sql string
	switch kind {
	case "dictionary":
		sql = "SHOW CREATE DICTIONARY " + Ident(schema) + "." + Ident(name)
	case "database", "schema":
		sql = "SHOW CREATE DATABASE " + Ident(name)
	default:
		sql = "SHOW CREATE TABLE " + Ident(schema) + "." + Ident(name)
	}
	rows, err := s.locked(ctx, sql)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "", apperr.NotFoundf("%s.%s was not found.", schema, name)
	}
	return strings.TrimRight(text(rows[0][0]), "\n;") + ";\n", nil
}

func (s *Session) ApplyChanges(context.Context, model.ApplyRequest) (*model.ApplyResult, error) {
	return nil, apperr.New(apperr.Invalid, readOnly)
}

// Stream runs a query and sends every row, values in full.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	sql = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sql), ";"))
	opCtx, id, release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	params := url.Values{}
	params.Set("query_id", id)
	params.Set("cancel_http_readonly_queries_on_client_close", "1")
	resp, err := s.post(opCtx, sql, params, true)
	if err != nil {
		return 0, s.fail(opCtx, err)
	}
	defer resp.Body.Close()
	res, err := newResult(resp, sql)
	if err != nil {
		return 0, s.fail(opCtx, err)
	}
	if res == nil {
		return 0, apperr.New(apperr.Invalid, "The statement returned no rows.")
	}
	defer res.Close()
	send := func(ev drivers.StreamEvent) bool {
		select {
		case sink <- ev:
			return true
		case <-opCtx.Done():
			return false
		}
	}
	if !send(drivers.StreamEvent{Columns: columns(res)}) {
		return 0, apperr.CancelledErr()
	}
	var n uint64
	batch := make([]model.Row, 0, drivers.StreamBatch)
	for {
		row, err := res.Next()
		if err != nil {
			return n, s.fail(opCtx, err)
		}
		if row != nil {
			batch = append(batch, row)
		}
		if len(batch) == drivers.StreamBatch || (row == nil && len(batch) > 0) {
			if !send(drivers.StreamEvent{Rows: batch}) {
				return n, apperr.CancelledErr()
			}
			n += uint64(len(batch))
			batch = make([]model.Row, 0, drivers.StreamBatch)
		}
		if row == nil {
			return n, nil
		}
	}
}

// Errors

var (
	exceptionPattern = regexp.MustCompile(`(?s)Code: (\d+)\. DB::Exception: (.*?)(?: \(([A-Z0-9_]+)\))?(?: \(version .*\))?\s*$`)
	positionPattern  = regexp.MustCompile(`failed at position (\d+)`)
)

// serverError reads an error reply. The body is the exception text, or the
// result format with the text as its last value.
func serverError(status int, code string, body []byte, sql string) error {
	msg := strings.TrimSpace(string(body))
	// In the JSON formats the message is the string of the last line.
	if lines := strings.Split(msg, "\n"); len(lines) > 0 {
		var cells []string
		if json.Unmarshal([]byte(lines[len(lines)-1]), &cells) == nil && len(cells) == 1 {
			msg = cells[0]
		}
	}
	n, _ := strconv.Atoi(code)
	e := parseException(n, msg, sql)
	if status == http.StatusUnauthorized || status == http.StatusForbidden || n == 516 || n == 192 {
		e.Kind = apperr.Connection
	}
	return e
}

func parseException(code int, msg, sql string) *apperr.Error {
	e := &apperr.Error{Kind: apperr.Database, Message: msg}
	if m := exceptionPattern.FindStringSubmatch(msg); m != nil {
		if code == 0 {
			code, _ = strconv.Atoi(m[1])
		}
		e.Message = strings.TrimSpace(m[2])
		if m[3] != "" {
			e.Code = fmt.Sprintf("%s (%d)", m[3], code)
		}
	}
	if e.Code == "" && code != 0 {
		e.Code = strconv.Itoa(code)
	}
	// Syntax errors list everything the parser expected: keep it as detail.
	if i := strings.Index(e.Message, ". Expected one of:"); i > 0 {
		e.Detail = strings.TrimSpace(e.Message[i+1:])
		if len(e.Detail) > 600 {
			e.Detail = e.Detail[:600] + "…"
		}
		e.Message = e.Message[:i+1]
	}
	if m := positionPattern.FindStringSubmatch(e.Message); m != nil {
		if p, err := strconv.Atoi(m[1]); err == nil && p >= 1 && p-1 <= len(sql) {
			pos := utf8.RuneCountInString(sql[:p-1])
			e.Position = &pos
		}
	}
	if code == 516 {
		e.Message = "Invalid username or password. " + e.Message
	}
	return e
}

// asConnection makes an error from opening a session a connection error.
func asConnection(err error) error {
	var ae *apperr.Error
	if !errors.As(err, &ae) {
		return apperr.New(apperr.Connection, err.Error())
	}
	out := *ae
	out.Kind = apperr.Connection
	return &out
}

// KindOf is the grid's kind for a ClickHouse type name.
func KindOf(typeName string) model.ValueKind { return kindOf(typeName) }

// Literal writes cell text back as a literal for a column of typeName, as
// the grid and exports show it: numbers and booleans bare, arrays, maps and
// tuples as they are (they already are ClickHouse literals), everything
// else quoted.
func Literal(typeName string, value *string) string {
	if value == nil {
		return "NULL"
	}
	v := *value
	b := baseType(typeName)
	name, _, _ := strings.Cut(b, "(")
	switch name {
	case "Array", "Map", "Tuple", "Nested":
		if strings.TrimSpace(v) != "" {
			return v
		}
	case "Bool":
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1":
			return "true"
		case "false", "0":
			return "false"
		}
	}
	if kindOf(typeName) == model.KindNumber && numberText.MatchString(strings.TrimSpace(v)) {
		return strings.TrimSpace(v)
	}
	return quote(v)
}

var numberText = regexp.MustCompile(`^-?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$|^-?(inf|nan)$`)
