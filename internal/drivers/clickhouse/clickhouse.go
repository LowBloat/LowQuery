// Package clickhouse is the ClickHouse session, over the server's HTTP
// interface (port 8123, or 8443 with TLS), which every server, ClickHouse
// Cloud and the usual proxies offer.
//
//   - The server formats every value (tsv.go), so numbers keep every digit
//     and compound values are ClickHouse literals. Types newer than this
//     client still show.
//   - Rows are limited by the server's `limit` setting (limit + 1). A user who
//     may not change settings gets the same result by closing the response
//     after the last row needed.
//   - A limited statement is answered only once it ends (wait_end_of_query),
//     so an error is an error and never half a result. Longer reads are
//     streamed, and an error the server writes after the first rows is
//     recognized.
//   - Requests are independent, so the session works behind a load balancer.
//     The current database travels with each one. The first SET or temporary
//     table opens a server session (session_id) that later requests share.
//   - Cancel closes the request and sends KILL QUERY for its query_id.
//   - There are no transactions, and no unique keys: results are read-only.
package clickhouse

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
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
	defaultPort        = 8123
	connectTimeout     = 10 * time.Second
	probeTimeout       = 20 * time.Second
	killTimeout        = 3 * time.Second
	lockedTimeout      = 5 * time.Second
	binaryPreviewBytes = 32 * 1024
	// sessionTimeout is the longest a server keeps an idle session by
	// default (max_session_timeout), in seconds.
	sessionTimeout = 3600
	// rawLimit bounds an answer in a format of the user's choice.
	rawLimit = 16 << 20
)

// Session is one ClickHouse user on one server.
type Session struct {
	// lock serializes every call except Cancel.
	lock   chan struct{}
	closed bool
	// stop interrupts the running call (Cancel).
	stopMu sync.Mutex
	stop   context.CancelFunc
	// kills are the KILL QUERY requests still on their way.
	kills sync.WaitGroup

	client         *http.Client
	base           string
	user, password string

	// limits says whether the user may set `limit`.
	limits bool
	// readOnly makes the server refuse writes (AI agents). ownReadOnly is
	// the user's own readonly setting, which cannot be set again.
	readOnly, ownReadOnly bool

	// The server session, opened by the first statement that needs one.
	sessionID   string
	sessionOpen bool

	serverVersion string
	currentUser   *string

	schemaMu sync.Mutex
	// database is sent with each request; empty is the user's default.
	database      string
	currentSchema *string
}

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, p model.ConnectionProfile, password *string) (*Session, error) {
	host, https := address(p.Host, p.Port)
	if host == "" {
		return nil, apperr.Invalidf("Enter the host.")
	}
	s := &Session{
		lock:     make(chan struct{}, 1),
		user:     strings.TrimSpace(p.User),
		database: strings.TrimSpace(p.Database),
		limits:   true,
	}
	if s.user == "" {
		s.user = "default"
	}
	if password != nil {
		s.password = *password
	}
	secure := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: p.SslMode != model.SslVerifyFull}
	s.client = &http.Client{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: connectTimeout, KeepAlive: 15 * time.Second}).DialContext,
			TLSClientConfig:     secure,
			TLSHandshakeTimeout: connectTimeout,
			// Servers close idle connections after 3 seconds (10 in newer
			// ones); a request on a closed one would fail.
			IdleConnTimeout:     2 * time.Second,
			MaxIdleConnsPerHost: 2,
		},
		// The password goes to the server in the profile, nowhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	schemes := []string{"https", "http"}
	switch {
	case p.SslMode == model.SslDisable && !https:
		schemes = []string{"http"}
	case p.SslMode == model.SslRequire, p.SslMode == model.SslVerifyFull, https:
		schemes = []string{"https"}
	}
	var err error
	for _, scheme := range schemes {
		s.base = scheme + "://" + host + "/"
		var refused *url.Error
		// Only a server that did not speak TLS is tried in plain text.
		if err = s.probe(ctx); err == nil || ctx.Err() != nil || !errors.As(err, &refused) {
			break
		}
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			break
		}
	}
	if err != nil {
		s.client.CloseIdleConnections()
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		e := &apperr.Error{}
		if errors.As(err, &e) {
			if numberOf(err) == codeUnknownDatabase {
				e.Kind = apperr.Connection
			}
			return nil, e
		}
		var refused *url.Error
		if errors.As(err, &refused) {
			err = refused.Err
		}
		return nil, apperr.New(apperr.Connection, err.Error())
	}
	return s, nil
}

// address is host:port; the host may be pasted as a URL. https says the URL
// asked for TLS.
func address(host string, port uint16) (addr string, https bool) {
	host = strings.TrimSpace(host)
	if i := strings.Index(host, "://"); i >= 0 {
		https = strings.EqualFold(host[:i], "https")
		host = host[i+3:]
	}
	host, _, _ = strings.Cut(host, "/")
	if host == "" {
		return "", https
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host, https
	}
	if port == 0 {
		port = defaultPort
		if https {
			port = 8443
		}
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(int(port))), https
}

// probe signs in and learns what the user may do.
func (s *Session) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	const sql = "SELECT version(), currentUser(), currentDatabase(), toString(getSetting('readonly'))"
	rows, err := s.fetch(ctx, sql, request{database: true, limit: 1})
	switch numberOf(err) {
	case codeReadonly, codeConstraintViolation, codeUnknownSetting:
		s.limits = false
		rows, err = s.fetch(ctx, sql, request{database: true})
	}
	if err != nil {
		return err
	}
	if len(rows) != 1 || len(rows[0]) != 4 {
		return apperr.Connectionf("The server did not answer like ClickHouse. LowQuery uses its HTTP port (8123, or 8443 with TLS).")
	}
	text := func(i int) string {
		if rows[0][i] == nil {
			return ""
		}
		return *rows[0][i]
	}
	s.serverVersion = "ClickHouse " + text(0)
	s.currentUser = model.Str(text(1))
	s.currentSchema = model.Str(text(2))
	s.ownReadOnly = text(3) != "0"
	return nil
}

func (s *Session) Engine() model.Engine   { return model.ClickHouse }
func (s *Session) ServerVersion() string  { return s.serverVersion }
func (s *Session) CurrentUser() *string   { return s.currentUser }
func (s *Session) TxState() model.TxState { return autocommit }

func (s *Session) CurrentSchema() *string {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	return s.currentSchema
}

// SetReadOnly makes the server refuse, from now on, every statement that
// writes or changes settings.
func (s *Session) SetReadOnly() { s.readOnly = true }

func (s *Session) SetAutocommit(_ context.Context, on bool) (model.TxState, error) {
	if on {
		return autocommit, nil
	}
	return autocommit, apperr.Invalidf(noTransactions)
}

func (s *Session) EndTransaction(context.Context, bool) (model.TxState, error) {
	return autocommit, apperr.Invalidf(noTransactions)
}

func (s *Session) ApplyChanges(context.Context, model.ApplyRequest) (*model.ApplyResult, error) {
	return nil, notEditable()
}

// acquire takes the session lock and returns the context of the call,
// which Cancel or ctx stop. release clears both.
func (s *Session) acquire(ctx context.Context) (context.Context, func(), error) {
	if ctx.Err() != nil {
		return nil, nil, apperr.CancelledErr()
	}
	select {
	case s.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, apperr.CancelledErr()
	}
	if s.closed {
		<-s.lock
		return nil, nil, apperr.Connectionf("The connection is closed.")
	}
	opCtx, cancel := context.WithCancel(ctx)
	s.stopMu.Lock()
	s.stop = cancel
	s.stopMu.Unlock()
	return opCtx, func() {
		s.stopMu.Lock()
		s.stop = nil
		s.stopMu.Unlock()
		cancel()
		<-s.lock
	}, nil
}

// Cancel stops the running call, if any: the caller gets its answer at once
// and the server is told to stop the query (see send).
func (s *Session) Cancel(context.Context) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	return nil
}

// Close stops the running call, if any, and lets go of the server session.
func (s *Session) Close() error {
	_ = s.Cancel(context.Background())
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.sessionOpen {
		// Its temporary tables would hold memory for an hour.
		ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
		defer cancel()
		_, _ = s.fetch(ctx, "SELECT 1", request{session: true, timeout: 1})
	}
	s.kills.Wait()
	s.client.CloseIdleConnections()
	return nil
}

// request is how a statement is sent.
type request struct {
	// Runs in the current database.
	database bool
	// Runs in the server session, when there is one.
	session bool
	// Seconds the server keeps the session after this request.
	timeout int
	// Rows the server returns at most; 0 is no limit.
	limit int
	// Answer only when the statement ends, so errors come as errors.
	wait bool
	// Enforce readOnly.
	guarded bool
}

// send posts a statement. The response is 200: any other is returned as the
// server's error. When ctx ends before the body is closed, the query is
// killed.
func (s *Session) send(ctx context.Context, sql string, r request) (*http.Response, error) {
	id := newID()
	q := url.Values{"default_format": {resultFormat}, "query_id": {id}}
	if r.database && s.database != "" {
		q.Set("database", s.database)
	}
	if r.session && s.sessionID != "" {
		timeout := r.timeout
		if timeout == 0 {
			timeout = sessionTimeout
		}
		q.Set("session_id", s.sessionID)
		q.Set("session_timeout", strconv.Itoa(timeout))
		if s.sessionOpen {
			q.Set("session_check", "1")
		}
	}
	if r.limit > 0 && s.limits {
		q.Set("limit", strconv.Itoa(r.limit))
	}
	if r.wait {
		q.Set("wait_end_of_query", "1")
	}
	if r.guarded && s.readOnly && !s.ownReadOnly {
		q.Set("readonly", "1")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"?"+q.Encode(), strings.NewReader(sql))
	if err != nil {
		return nil, apperr.Invalidf("The address of the server is not valid.")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("User-Agent", "LowQuery")
	req.Header.Set("X-ClickHouse-User", s.user)
	if s.password != "" {
		req.Header.Set("X-ClickHouse-Key", s.password)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			s.kill(id)
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-ClickHouse-Exception-Code") != "" {
		defer func() { _ = resp.Body.Close() }()
		text := readTail(resp.Body, 1<<20)
		if ctx.Err() != nil {
			s.kill(id)
			return nil, ctx.Err()
		}
		if len(strings.TrimSpace(string(text))) == 0 {
			return nil, apperr.Connectionf("The server answered %s.", resp.Status)
		}
		return nil, answerError(string(text), resp.Header.Get("X-ClickHouse-Exception-Tag"), sql)
	}
	resp.Body = &body{ReadCloser: resp.Body, kill: func() { s.kill(id) }}
	return resp, nil
}

// readTail reads r to its end and returns the last bytes, at most twice n: an
// error may come after any number of rows the server had ready.
func readTail(r io.Reader, n int) []byte {
	var tail []byte
	for {
		chunk, err := io.ReadAll(io.LimitReader(r, int64(n)))
		if len(tail) > n {
			tail = tail[len(tail)-n:]
		}
		tail = append(tail, chunk...)
		if err != nil || len(chunk) < n {
			return tail
		}
	}
}

// body kills the query when it is closed before its end.
type body struct {
	io.ReadCloser
	kill func()
	done bool
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.done = true
	}
	return n, err
}

func (b *body) Close() error {
	if !b.done {
		b.done = true
		b.kill()
	}
	return b.ReadCloser.Close()
}

// kill asks the server to stop a query, without waiting. A query whose
// request is still being read is not listed yet, so it is asked again.
func (s *Session) kill(id string) {
	s.kills.Add(1)
	go func() {
		defer s.kills.Done()
		ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
		defer cancel()
		for range 3 {
			rows, err := s.fetch(ctx, "KILL QUERY WHERE query_id = "+QuoteText(id)+" ASYNC", request{wait: true})
			if err != nil || len(rows) > 0 {
				return
			}
			select {
			case <-time.After(150 * time.Millisecond):
			case <-ctx.Done():
				return
			}
		}
	}()
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "lowquery-" + hex.EncodeToString(b[:])
}

// fetch runs a statement of the session itself and reads every row.
func (s *Session) fetch(ctx context.Context, sql string, r request) ([]model.Row, error) {
	resp, err := s.send(ctx, sql, r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	t, err := openTable(resp.Body, resp.Header.Get("X-ClickHouse-Exception-Tag"), binaryPreviewBytes)
	if errors.Is(err, errEmpty) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rows []model.Row
	for {
		row, err := t.next()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
}

// catalog is fetch for the schema browser: one call of the session.
func (s *Session) catalog(ctx context.Context, sql string) ([]model.Row, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := s.fetch(opCtx, sql, request{})
	return rows, fail(opCtx, err)
}

// submit sends a statement of the user, in the server session when it needs
// one.
func (s *Session) submit(ctx context.Context, sql string, st statement, r request) (*http.Response, error) {
	r.database = !st.database
	r.session = true
	r.guarded = true
	if st.stateful && s.sessionID == "" {
		s.sessionID = newID()
	}
	started := time.Now()
	for {
		resp, err := s.send(ctx, sql, r)
		switch numberOf(err) {
		case codeSessionNotFound:
			s.sessionID, s.sessionOpen = "", false
			return nil, apperr.New(apperr.Database,
				"The server closed the session after a long time idle: its SET values and temporary tables are gone. Create them again, then run the statement.")
		case codeSessionLocked:
			// A cancelled query holds the session until it stops.
			if time.Since(started) < lockedTimeout {
				select {
				case <-time.After(100 * time.Millisecond):
					continue
				case <-ctx.Done():
				}
			}
		}
		if s.sessionID != "" && (err == nil || numberOf(err) != 0) {
			s.sessionOpen = true
		}
		return resp, err
	}
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	started := time.Now()
	result, err := s.run(opCtx, req.SQL, max(req.MaxRows, 0))
	if err != nil {
		return nil, fail(opCtx, err)
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.Normalize()
	return result, nil
}

func (s *Session) run(ctx context.Context, sql string, limit int) (*model.ExecResult, error) {
	if name, ok := useTarget(sql); ok {
		return &model.ExecResult{}, s.use(ctx, name)
	}
	st := inspect(sql)
	r := request{wait: true}
	if st.query {
		if limit > 0 {
			r.limit = limit + 1
		}
		// The server would keep the whole answer before sending it.
		r.wait = limit > 0 && s.limits
	}
	resp, err := s.submit(ctx, sql, st, r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	result := &model.ExecResult{}
	if st.mutation {
		result.Notices = append(result.Notices,
			"ALTER TABLE ... UPDATE and DELETE run in the background unless mutations_sync is set; system.mutations shows their progress.")
	}
	if format := resp.Header.Get("X-ClickHouse-Format"); format != "" && format != resultFormat {
		return result, readRaw(resp.Body, format, resp.Header.Get("X-ClickHouse-Exception-Tag"), limit, result)
	}
	t, err := openTable(resp.Body, resp.Header.Get("X-ClickHouse-Exception-Tag"), drivers.BinaryLimit(ctx, binaryPreviewBytes))
	if errors.Is(err, errEmpty) {
		if st.first == "INSERT" {
			result.RowsAffected = writtenRows(resp.Header)
		}
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	for limit == 0 || len(result.Rows) <= limit {
		row, err := t.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		result.Rows = append(result.Rows, row)
	}
	if limit > 0 && len(result.Rows) > limit {
		result.Rows = result.Rows[:limit]
		result.Truncated = true
		if r.wait {
			// The query ended; what is left of the answer is a few bytes.
			_, _ = io.Copy(io.Discard, resp.Body)
		}
	}
	result.Columns = t.columns
	result.ReadOnlyReason = model.Str(noKey)
	return result, nil
}

// readRaw shows an answer in the format the statement asked for (FORMAT
// JSON, Pretty, CSV...), a row per line.
func readRaw(r io.Reader, format, tag string, limit int, result *model.ExecResult) error {
	text, err := io.ReadAll(io.LimitReader(r, rawLimit+1))
	if err != nil {
		// The server drops the connection after an error it wrote midway.
		if legacyException.Match(text) {
			return answerError(string(text), tag, "")
		}
		return err
	}
	if len(text) == 0 {
		return nil
	}
	if !utf8.Valid(text) && len(text) <= rawLimit {
		return apperr.Invalidf("FORMAT %s is not text. Remove it to see the rows here.", format)
	}
	if len(text) > rawLimit {
		text = text[:rawLimit]
		result.Truncated = true
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(text), "\n"), "\n") {
		if limit > 0 && len(result.Rows) == limit {
			result.Truncated = true
			break
		}
		result.Rows = append(result.Rows, model.Row{model.Str(strings.ToValidUTF8(strings.TrimSuffix(line, "\r"), "\uFFFD"))})
	}
	result.Columns = []model.ColumnInfo{{Name: format, TypeName: "String", Kind: model.KindText}}
	result.ReadOnlyReason = model.Str("The statement chose its own output format.")
	return nil
}

// writtenRows reads the rows an INSERT wrote from the response summary.
func writtenRows(h http.Header) *uint64 {
	var summary struct {
		Written string `json:"written_rows"`
	}
	if json.Unmarshal([]byte(h.Get("X-ClickHouse-Summary")), &summary) != nil {
		return nil
	}
	n, err := strconv.ParseUint(summary.Written, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

// use changes the database sent with each request, once the server accepts
// it.
func (s *Session) use(ctx context.Context, name string) error {
	before := s.database
	s.database = name
	if _, err := s.fetch(ctx, "SELECT 1", request{database: true}); err != nil {
		s.database = before
		return err
	}
	s.schemaMu.Lock()
	s.currentSchema = &name
	s.schemaMu.Unlock()
	return nil
}

// Stream runs a query and sends its rows to sink in batches as they arrive.
// Bytes that are not text are kept as they are.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	resp, err := s.submit(opCtx, sql, inspect(sql), request{})
	if err != nil {
		return 0, fail(opCtx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if format := resp.Header.Get("X-ClickHouse-Format"); format != "" && format != resultFormat {
		return 0, apperr.Invalidf("Remove FORMAT %s from the statement to export its rows.", format)
	}
	t, err := openTable(resp.Body, resp.Header.Get("X-ClickHouse-Exception-Tag"), -1)
	if errors.Is(err, errEmpty) {
		return 0, apperr.Invalidf("The statement returns no rows.")
	}
	if err != nil {
		return 0, fail(opCtx, err)
	}
	send := func(ev drivers.StreamEvent) bool {
		select {
		case sink <- ev:
			return true
		case <-opCtx.Done():
			return false
		}
	}
	if !send(drivers.StreamEvent{Columns: t.columns}) {
		return 0, apperr.CancelledErr()
	}
	var total uint64
	batch := make([]model.Row, 0, drivers.StreamBatch)
	for {
		row, err := t.next()
		if err != nil && !errors.Is(err, io.EOF) {
			return total, fail(opCtx, err)
		}
		if err == nil {
			batch = append(batch, row)
			total++
		}
		if len(batch) > 0 && (err != nil || len(batch) == drivers.StreamBatch) {
			if !send(drivers.StreamEvent{Rows: batch}) {
				return total, apperr.CancelledErr()
			}
			batch = make([]model.Row, 0, drivers.StreamBatch)
		}
		if err != nil {
			return total, nil
		}
	}
}

func validText(v string) bool { return utf8.ValidString(v) }
