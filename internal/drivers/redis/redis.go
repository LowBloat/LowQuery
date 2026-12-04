// Package redis is the Redis (and Valkey) session, over go-redis.
//
//   - Each Execute call is one command written like redis-cli input, split
//     with redis-cli's rules (sdssplitargs) and sent as raw arguments.
//   - The connection speaks RESP3 so maps, sets, doubles and booleans keep
//     their types; servers without HELLO (Redis < 6) fall back to RESP2.
//     Replies are read as raw RESP and parsed here (reply.go), which keeps
//     map order and binary strings.
//   - Replies become a table: scalars one value cell, maps field/value,
//     arrays #/value (or one column per element of uniform tuples), INFO
//     section/key/value. Nested values are compact JSON-like text and binary
//     strings use redis-cli escapes ("\xff"), so nothing is lossy.
//   - Redis has no autocommit mode: the transaction state is MULTI, tracked
//     by command name.
//   - Cancel runs CLIENT UNBLOCK <id> ERROR over a short-lived second
//     connection, which only interrupts blocking commands.
package redis

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	defaultPort    = 6379
	connectTimeout = 15 * time.Second
	// preferTLSTimeout bounds the TLS attempt of prefer: a plain server may
	// wait for a line that never comes, so the attempt gives up early and
	// falls back to plain TCP.
	preferTLSTimeout = 5 * time.Second
	writeTimeout     = 30 * time.Second
	// MaxKeys is the number of keys listed per database in the tree.
	MaxKeys   = 1000
	scanCount = 500
)

const (
	notBlocking   = "Redis can only interrupt blocking commands such as BLPOP or XREAD."
	closedMessage = "The connection to the server was closed."
)

// unsupported lists commands that would leave the connection in a mode
// where replies no longer match requests.
var unsupported = map[string]bool{
	"SUBSCRIBE":  true,
	"PSUBSCRIBE": true,
	"SSUBSCRIBE": true,
	"MONITOR":    true,
	"SYNC":       true,
	"PSYNC":      true,
}

// state is what the server keeps per connection that the session tracks.
type state struct {
	// Between MULTI and EXEC/DISCARD.
	inMulti bool
	// Logical database selected on the connection.
	db int64
	// SELECT queued inside MULTI, applied when EXEC runs.
	queuedSelect *int64
}

// Session is one Redis connection.
type Session struct {
	// mu serializes every call except Cancel.
	mu     sync.Mutex
	client *goredis.Client
	conn   *goredis.Conn
	// Where and how the session connected, reused by Cancel.
	target target
	tls    *tls.Config

	clientID *int64
	busy     atomic.Bool

	stateMu sync.Mutex
	state   state

	serverVersion string
	currentUser   *string
	currentSchema *string
}

var _ drivers.Session = (*Session)(nil)

type target struct {
	addr     string
	user     string
	password string
}

// options builds the client options: RESP3, one connection, no read
// timeout (blocking commands may wait as long as they ask) and no retries.
func (t target) options(tlsConfig *tls.Config, dialTimeout time.Duration) *goredis.Options {
	opt := &goredis.Options{
		Addr:                  t.addr,
		Username:              t.user,
		Password:              t.password,
		Protocol:              3,
		DialTimeout:           dialTimeout,
		DialerRetries:         1,
		ReadTimeout:           -1,
		WriteTimeout:          writeTimeout,
		ContextTimeoutEnabled: true,
		PoolSize:              1,
		MaxRetries:            -1,
		ConnMaxIdleTime:       -1,
		ConnMaxLifetime:       -1,
		DisableIdentity:       true,
		MaintNotificationsConfig: &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		},
	}
	if tlsConfig != nil {
		opt.TLSConfig = tlsConfig.Clone()
	}
	return opt
}

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, profile model.ConnectionProfile, password *string) (*Session, error) {
	db, ok := parseDB(profile.Database)
	if !ok {
		return nil, apperr.New(apperr.Invalid, "The database must be a number (0, 1, 2...).")
	}
	host := strings.TrimSpace(profile.Host)
	port := profile.Port
	if port == 0 {
		port = defaultPort
	}
	t := target{
		addr: net.JoinHostPort(host, strconv.Itoa(int(port))),
		user: strings.TrimSpace(profile.User),
	}
	if password != nil {
		t.password = *password
	}

	lenient := &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	var (
		s   *Session
		err error
	)
	switch profile.SslMode {
	case model.SslDisable:
		s, err = open(ctx, t, nil, connectTimeout)
	case model.SslRequire:
		s, err = open(ctx, t, lenient, connectTimeout)
	case model.SslVerifyFull:
		s, err = open(ctx, t, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}, connectTimeout)
	default:
		s, err = open(ctx, t, lenient, preferTLSTimeout)
		if err != nil && !isServerReply(err) && ctx.Err() == nil {
			s, err = open(ctx, t, nil, connectTimeout)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, connectError(err)
	}
	if err := s.setup(ctx, db); err != nil {
		_ = s.close()
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, err
	}
	return s, nil
}

// open connects and runs the handshake (HELLO, or AUTH on RESP2 servers)
// along with CLIENT ID, whose reply is kept for Cancel.
func open(ctx context.Context, t target, tlsConfig *tls.Config, timeout time.Duration) (*Session, error) {
	client := goredis.NewClient(t.options(tlsConfig, timeout))
	conn := client.EphemeralConn()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The raw reply holds error replies to CLIENT ID itself (NOPERM,
	// NOAUTH), which setup reports; err is a failed connection or
	// handshake.
	raw, err := conn.DoRaw(cctx, "CLIENT", "ID").Result()
	if err != nil {
		_ = conn.Close()
		_ = client.Close()
		if isServerReply(err) {
			// Only the handshake can fail with a reply: HELLO, then AUTH.
			err = authFailed{err}
		}
		return nil, err
	}
	s := &Session{client: client, conn: conn, target: t, tls: tlsConfig}
	if v, perr := parseReply(raw); perr == nil && v.typ == vInt {
		id := v.i
		s.clientID = &id
	}
	return s, nil
}

// setup names the client, selects the database and reads the version and
// user. Errors here are connection errors; NOAUTH and WRONGPASS keep their
// code.
func (s *Session) setup(ctx context.Context, db int64) error {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	_, _ = s.call(ctx, "CLIENT", "SETNAME", "LowQuery")
	if db != 0 {
		if _, err := s.call(ctx, "SELECT", strconv.FormatInt(db, 10)); err != nil {
			return asConnection(err)
		}
	}
	info := ""
	v, err := s.call(ctx, "INFO", "server")
	if err != nil {
		if e := apperr.From(err); e.Kind == apperr.Connection || isAuthCode(e) {
			return asConnection(err)
		}
	} else {
		info, _ = textOf(v)
	}
	if v, err := s.call(ctx, "ACL", "WHOAMI"); err == nil {
		if user, ok := textOf(v); ok {
			s.currentUser = &user
		}
	}
	s.state = state{db: db}
	s.serverVersion = productVersion(info)
	s.currentSchema = model.Str("db" + strconv.FormatInt(db, 10))
	return nil
}

// parseDB reads a database index: "" is 0, "3" or "db3" is 3.
func parseDB(text string) (int64, bool) {
	t := strings.TrimSpace(text)
	if t == "" {
		return 0, true
	}
	digits := t
	if len(t) > 2 && strings.EqualFold(t[:2], "db") {
		digits = t[2:]
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// productVersion reads "Redis 7.4.1", "Valkey 8.1.0" or "Dragonfly 1.27.1"
// from INFO server.
func productVersion(info string) string {
	field := func(name string) (string, bool) {
		for _, l := range lines(info) {
			k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
			if ok && k == name {
				return strings.TrimSpace(v), true
			}
		}
		return "", false
	}
	redisVersion, _ := field("redis_version")
	valkey, isValkey := field("valkey_version")
	if name, _ := field("server_name"); isValkey || name == "valkey" {
		if !isValkey {
			valkey = redisVersion
		}
		return strings.TrimRight("Valkey "+valkey, " ")
	}
	if v, ok := field("dragonfly_version"); ok {
		return "Dragonfly " + strings.TrimPrefix(v, "df-v")
	}
	return strings.TrimRight("Redis "+redisVersion, " ")
}

func (s *Session) Engine() model.Engine   { return model.Redis }
func (s *Session) ServerVersion() string  { return s.serverVersion }
func (s *Session) CurrentUser() *string   { return s.currentUser }
func (s *Session) CurrentSchema() *string { return s.currentSchema }

func (s *Session) TxState() model.TxState {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return model.TxState{Autocommit: true, InTransaction: s.state.inMulti}
}

func (s *Session) db() int64 {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.state.db
}

// rawCall sends one command and parses its reply. Error replies are
// values here; err is a transport failure.
func rawCall(ctx context.Context, conn *goredis.Conn, args ...any) (value, error) {
	raw, err := conn.DoRaw(ctx, args...).Result()
	if err != nil {
		return value{}, err
	}
	v, err := parseReply(raw)
	if err != nil {
		return value{}, apperr.Connectionf("Invalid reply from the server: %v", err)
	}
	return v, nil
}

// call sends one command; an error reply becomes an error. The command is
// not cancelled with ctx (only its deadline applies), so a reply is never
// left unread on the connection.
func (s *Session) call(ctx context.Context, args ...any) (value, error) {
	v, err := rawCall(ctx, s.conn, args...)
	if err != nil {
		return value{}, mapError(err)
	}
	if v.typ == vError {
		return value{}, serverError(v)
	}
	return v, nil
}

// detached is ctx without its cancellation and deadline: a reply cut off
// halfway would leave the connection out of step, so cancellation goes
// through CLIENT UNBLOCK instead.
func detached(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

// watch interrupts a blocking command when ctx is done before the
// returned stop is called.
func (s *Session) watch(ctx context.Context) (stop func()) {
	if ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-done:
		case <-ctx.Done():
			_ = s.unblock(context.Background())
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	text := strings.TrimSpace(req.SQL)
	var args [][]byte
	if !strings.HasPrefix(text, "#") && !strings.HasPrefix(text, "//") {
		var err error
		if args, err = SplitArgs(req.SQL); err != nil {
			return nil, err
		}
	}
	if len(args) == 0 {
		r := &model.ExecResult{InTransaction: s.TxState().InTransaction}
		r.Normalize()
		return r, nil
	}
	name := commandName(args[0])
	replyOff := name == "CLIENT" && argIs(args, 1, "REPLY")
	if unsupported[name] || replyOff {
		if replyOff {
			name = "CLIENT REPLY"
		}
		return nil, apperr.Invalidf("%s is not supported in the query editor.", name)
	}
	cmd := make([]any, len(args))
	for i, a := range args {
		cmd[i] = a
	}

	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		return nil, apperr.CancelledErr()
	}
	s.busy.Store(true)
	stop := s.watch(ctx)
	started := time.Now()
	reply, err := rawCall(detached(ctx), s.conn, cmd...)
	elapsed := time.Since(started)
	s.busy.Store(false)
	stop()
	s.track(name, args, reply, err)
	s.mu.Unlock()

	if err != nil {
		return nil, mapError(err)
	}
	if reply.typ == vError {
		return nil, serverError(reply)
	}
	g := tabulate(name, args, reply, req.MaxRows)
	columns, rows := g.finish()
	r := &model.ExecResult{
		Columns:       columns,
		Rows:          rows,
		Truncated:     g.truncated,
		ElapsedMs:     uint64(elapsed.Milliseconds()),
		Notices:       g.notices,
		InTransaction: s.TxState().InTransaction,
	}
	r.Normalize()
	return r, nil
}

// commandName is the command, uppercased (ASCII only).
func commandName(arg []byte) string {
	b := []byte(lossy(arg))
	for i, c := range b {
		b[i] = upperASCII(c)
	}
	return string(b)
}

// track updates the MULTI state and the selected database after a command.
func (s *Session) track(name string, args [][]byte, reply value, err error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	trackState(&s.state, name, args, reply, err)
}

func trackState(st *state, name string, args [][]byte, reply value, err error) {
	if err != nil {
		// The connection is gone, and the transaction with it.
		st.inMulti = false
		st.queuedSelect = nil
		return
	}
	failed := reply.typ == vError
	switch name {
	case "EXEC":
		// EXEC and DISCARD end the transaction even when they fail
		// (EXECABORT, or no MULTI at all).
		if st.queuedSelect != nil && reply.typ == vArray {
			st.db = *st.queuedSelect
		}
		st.queuedSelect = nil
		st.inMulti = false
	case "DISCARD":
		st.inMulti = false
		st.queuedSelect = nil
	case "MULTI":
		if !failed {
			st.inMulti = true
		}
	case "RESET":
		if !failed {
			*st = state{}
		}
	case "SELECT":
		if failed || len(args) < 2 {
			return
		}
		db, perr := strconv.ParseInt(string(args[1]), 10, 64)
		if perr != nil {
			return
		}
		if st.inMulti {
			st.queuedSelect = &db
		} else {
			st.db = db
		}
	}
}

func (s *Session) Cancel(ctx context.Context) error {
	if !s.busy.Load() {
		return nil
	}
	return s.unblock(ctx)
}

// unblock sends CLIENT UNBLOCK for this session's connection over a
// short-lived second connection.
func (s *Session) unblock(ctx context.Context) error {
	if s.clientID == nil {
		return apperr.New(apperr.Invalid, notBlocking)
	}
	client := goredis.NewClient(s.target.options(s.tls, connectTimeout))
	defer client.Close()
	conn := client.EphemeralConn()
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	v, err := rawCall(ctx, conn, "CLIENT", "UNBLOCK", strconv.FormatInt(*s.clientID, 10), "ERROR")
	if err != nil {
		return connectError(err)
	}
	if v.typ == vError {
		return serverError(v)
	}
	if v.typ == vInt && v.i == 0 {
		return apperr.New(apperr.Invalid, notBlocking)
	}
	return nil
}

func (s *Session) SetAutocommit(ctx context.Context, on bool) (model.TxState, error) {
	if on {
		return s.TxState(), nil
	}
	return s.TxState(), apperr.New(apperr.Invalid, "Redis has no autocommit mode; use MULTI and EXEC.")
}

func (s *Session) EndTransaction(ctx context.Context, commit bool) (model.TxState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.TxState().InTransaction {
		return s.TxState(), nil
	}
	name := "DISCARD"
	if commit {
		name = "EXEC"
	}
	reply, err := rawCall(detached(ctx), s.conn, name)
	s.track(name, nil, reply, err)
	if err != nil {
		return s.TxState(), mapError(err)
	}
	if reply.typ == vError {
		return s.TxState(), serverError(reply)
	}
	return s.TxState(), nil
}

func (s *Session) checkNotInMulti() error {
	if s.TxState().InTransaction {
		return apperr.New(apperr.Invalid, "Finish the transaction with EXEC or DISCARD first.")
	}
	return nil
}

// ListSchemas returns the current database first, then those with keys,
// then the empty ones (when CONFIG GET databases is allowed).
func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkNotInMulti(); err != nil {
		return nil, err
	}
	ctx = detached(ctx)
	// A user without INFO or CONFIG rights still sees its database.
	keyspace := ""
	v, err := s.call(ctx, "INFO", "keyspace")
	if err != nil {
		if apperr.From(err).Kind == apperr.Connection {
			return nil, err
		}
	} else {
		keyspace, _ = textOf(v)
	}
	var used []int64
	for _, r := range infoRows(keyspace) {
		if n, ok := strings.CutPrefix(r[1], "db"); ok {
			if db, err := strconv.ParseInt(n, 10, 64); err == nil {
				used = append(used, db)
			}
		}
	}
	count := int64(0)
	if v, err := s.call(ctx, "CONFIG", "GET", "databases"); err == nil {
		if text, ok := configValue(v); ok {
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				count = n
			}
		}
	}

	current := s.db()
	slices.Sort(used)
	dbs := []int64{current}
	for _, n := range used {
		if n != current {
			dbs = append(dbs, n)
		}
	}
	for n := int64(0); n < count; n++ {
		if n != current && !slices.Contains(used, n) {
			dbs = append(dbs, n)
		}
	}
	out := make([]string, len(dbs))
	for i, n := range dbs {
		out[i] = "db" + strconv.FormatInt(n, 10)
	}
	return out, nil
}

// ListObjects returns up to MaxKeys keys of the database with their types,
// sorted by type then name.
func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	db, ok := parseDB(schema)
	if !ok {
		return nil, apperr.Invalidf("Unknown database: %s", schema)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkNotInMulti(); err != nil {
		return nil, err
	}
	ctx = detached(ctx)
	current := s.db()
	if db != current {
		if _, err := s.call(ctx, "SELECT", strconv.FormatInt(db, 10)); err != nil {
			return nil, err
		}
	}
	keys, err := s.keyTypes(ctx)
	if db != current {
		if _, back := s.call(ctx, "SELECT", strconv.FormatInt(current, 10)); back != nil {
			s.stateMu.Lock()
			s.state.db = db
			s.stateMu.Unlock()
		}
	}
	if err != nil {
		return nil, err
	}
	objects := []model.DbObject{}
	for _, k := range keys {
		if k.kind != "" {
			objects = append(objects, model.DbObject{Name: text(k.key), Kind: k.kind})
		}
	}
	slices.SortFunc(objects, func(a, b model.DbObject) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return objects, nil
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	return []model.DbColumn{}, nil
}

func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	return "", apperr.New(apperr.Invalid, "Redis keys have no DDL.")
}

func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	return nil, apperr.New(apperr.Invalid, "Redis replies cannot be edited in the grid.")
}

func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	return 0, apperr.New(apperr.Invalid, "Redis keys cannot be exported yet.")
}

type keyType struct {
	key  []byte
	kind string
}

// keyTypes runs SCAN until MaxKeys keys or the end, then TYPE for each key
// in one pipeline. Keys removed meanwhile have no type.
func (s *Session) keyTypes(ctx context.Context) ([]keyType, error) {
	cursor := []byte("0")
	var keys [][]byte
	for {
		v, err := s.call(ctx, "SCAN", cursor, "COUNT", strconv.Itoa(scanCount))
		if err != nil {
			return nil, err
		}
		if v.typ != vArray || len(v.items) != 2 {
			return nil, apperr.Internalf("Unexpected SCAN reply.")
		}
		if found := v.items[1]; found.typ == vArray {
			for _, k := range found.items {
				if b, ok := bytesOf(k); ok {
					keys = append(keys, b)
				}
			}
		}
		cursor, _ = bytesOf(v.items[0])
		if string(cursor) == "0" || len(cursor) == 0 || len(keys) >= MaxKeys {
			break
		}
	}
	slices.SortFunc(keys, bytes.Compare)
	keys = slices.CompactFunc(keys, bytes.Equal)
	if len(keys) > MaxKeys {
		keys = keys[:MaxKeys]
	}
	if len(keys) == 0 {
		return nil, nil
	}

	cmds := make([]*goredis.RawCmd, len(keys))
	_, err := s.conn.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for i, k := range keys {
			cmds[i] = goredis.NewRawCmd(ctx, "TYPE", k)
			if err := p.Process(ctx, cmds[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && !isServerReply(err) {
		return nil, mapError(err)
	}
	out := make([]keyType, len(keys))
	for i, k := range keys {
		out[i] = keyType{key: k}
		raw, err := cmds[i].Result()
		if err != nil {
			continue
		}
		if v, err := parseReply(raw); err == nil {
			if t, ok := textOf(v); ok {
				out[i].kind = keyKind(t)
			}
		}
	}
	return out, nil
}

// keyKind is the tree kind of a TYPE reply: core types as they are, module
// types lowercased (ReJSON-RL is json). Empty for none.
func keyKind(typeName string) string {
	lower := strings.ToLower(strings.TrimSpace(typeName))
	switch lower {
	case "", "none":
		return ""
	case "rejson-rl":
		return "json"
	}
	return lower
}

// Close closes the connection; a running call is interrupted.
func (s *Session) Close() error {
	if !s.mu.TryLock() {
		// Closing the client closes its connections, including one in use.
		_ = s.client.Close()
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	return s.close()
}

func (s *Session) close() error {
	_ = s.conn.Close()
	err := s.client.Close()
	if errors.Is(err, goredis.ErrClosed) {
		return nil
	}
	return err
}

// Errors

// replyError maps an error reply: code is its first word (ERR, WRONGTYPE,
// NOAUTH...), detail the rest.
func replyError(code, detail string) *apperr.Error {
	detail = strings.TrimSpace(detail)
	kind := apperr.Database
	message := detail
	switch {
	case code == "MOVED" || code == "ASK":
		message = "The key is served by another node (" + detail + "). Redis Cluster is not supported yet."
	case code == "UNBLOCKED":
		// A blocking command interrupted by Cancel.
		kind = apperr.Cancelled
		message = "The command was interrupted."
	case detail == "":
		message = code
	}
	return &apperr.Error{Kind: kind, Message: message, Code: code}
}

func serverError(v value) *apperr.Error { return replyError(v.code, v.detail) }

// mapError maps go-redis errors: error replies keep their code, transport
// failures are connection errors.
func mapError(err error) *apperr.Error {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	var re goredis.Error
	if errors.As(err, &re) {
		code, detail, _ := strings.Cut(re.Error(), " ")
		return replyError(code, detail)
	}
	if errors.Is(err, goredis.ErrClosed) {
		return apperr.New(apperr.Connection, closedMessage)
	}
	return apperr.New(apperr.Connection, err.Error())
}

// isServerReply reports whether the server answered (an auth failure, for
// example): the connection itself worked.
func isServerReply(err error) bool {
	var re goredis.Error
	return errors.As(err, &re)
}

func isAuthCode(e *apperr.Error) bool { return e.Code == "NOAUTH" || e.Code == "WRONGPASS" }

// asConnection makes an error from opening a session a connection error;
// NOAUTH and WRONGPASS keep their code.
func asConnection(err error) *apperr.Error {
	e := *apperr.From(err)
	e.Kind = apperr.Connection
	return &e
}

func connectError(err error) *apperr.Error {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return apperr.New(apperr.Connection, "Timed out connecting to the server.")
	}
	e := asConnection(mapError(err))
	// AUTH on a RESP2 server (Redis < 6) answers ERR, not WRONGPASS.
	var af authFailed
	if errors.As(err, &af) && !isAuthCode(e) {
		return &apperr.Error{Kind: apperr.Connection, Message: "Invalid username or password.", Code: "WRONGPASS"}
	}
	return e
}

// authFailed is an error reply to the handshake.
type authFailed struct{ err error }

func (a authFailed) Error() string { return a.err.Error() }
func (a authFailed) Unwrap() error { return a.err }
