// Package cassandra is the Apache Cassandra session, over the native CQL
// protocol through gocql (Apache Cassandra 3.x, 4.x and 5.x).
//
//   - Every statement is sent unprepared as text, like cqlsh does. Rows are
//     read with paging: the page size comes from the row limit and reading
//     stops at maxRows + 1, so a SELECT on a big table never streams
//     everything to show a few rows.
//   - Values keep their exact CQL text (varint and decimal keep every digit,
//     floats are shortest round-trip, blobs are 0x...). Collections, tuples,
//     UDTs and vectors are written as valid CQL literals, so a cell can be
//     pasted into an INSERT or UPDATE as it is (values.go).
//   - There are no transactions: the session is always in autocommit mode
//     and BEGIN BATCH ... APPLY BATCH is just one statement. Saving edits from
//     the grid sends one logged batch.
//   - CQL has no server-side cancel. Cancel stops waiting, so the interface
//     gets its answer at once, but the coordinator keeps working until its
//     own request timeout.
//   - Server warnings (tombstone thresholds, large batches, aggregations
//     without a partition key) arrive as messages, like PostgreSQL notices.
//   - Requests run at consistency LOCAL_ONE, the cqlsh default. With the
//     local datacenter set, only its nodes get requests.
//   - USE cannot run on a pool of connections, so the session reconnects
//     with the new keyspace instead.
//   - The schema comes from system_schema (and system_virtual_schema for the
//     virtual keyspaces of 4.0+), which every 3.0+ server has. DESCRIBE is a
//     cqlsh command, not part of the protocol, so the CREATE statements are
//     built from the catalog (ddl.go).
package cassandra

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	defaultPort    = 9042
	connectTimeout = 10 * time.Second
	// preferTLSTimeout bounds the TLS attempt of prefer: a server without
	// TLS gives up early and the session falls back to plain TCP.
	preferTLSTimeout = 8 * time.Second
	// pageCap is the largest page asked for in one request.
	pageCap = 5000
	// catalogPage is the page size of the catalog queries.
	catalogPage        = 1000
	binaryPreviewBytes = 32 * 1024
)

// unprepared goes in front of every statement: gocql prepares SELECT,
// INSERT, UPDATE, DELETE and BATCH statements, judging by their first word,
// and a comment there makes it send them as text instead. Syntax error
// columns are moved back over it (errors.go).
const unprepared = "/**/"

// Keyspaces that belong to the server, listed after the user's.
var systemKeyspaces = []string{
	"system",
	"system_schema",
	"system_auth",
	"system_distributed",
	"system_traces",
	"system_views",
	"system_virtual_schema",
}

var virtualKeyspaces = []string{"system_views", "system_virtual_schema"}

const noTransactions = "Cassandra has no transactions: every statement commits on its own."

// Session is one Cassandra cluster connection (gocql keeps a pool per node).
type Session struct {
	// lock serializes every call except Cancel.
	lock chan struct{}
	// stop interrupts the running call (Cancel).
	stopMu sync.Mutex
	stop   context.CancelFunc

	opts options
	cql  *gocql.Session
	// Key information per table, for result editing. Cleared by any
	// statement that is not a SELECT.
	tables map[[2]string]*tableMeta

	serverVersion string
	currentUser   *string

	schemaMu      sync.Mutex
	currentSchema *string
}

var _ drivers.Session = (*Session)(nil)

// options is what a cluster connection is built from, kept for USE.
type options struct {
	hosts      []string
	user       string
	password   string
	datacenter string
	tls        *tls.Config
}

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, p model.ConnectionProfile, password *string) (*Session, error) {
	port := p.Port
	if port == 0 {
		port = defaultPort
	}
	var hosts []string
	for _, h := range strings.Split(p.Host, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, contactPoint(h, port))
		}
	}
	if len(hosts) == 0 {
		return nil, apperr.Invalidf("Enter at least one contact point.")
	}
	opts := options{
		hosts:      hosts,
		user:       strings.TrimSpace(p.User),
		datacenter: strings.TrimSpace(p.Datacenter),
	}
	if password != nil {
		opts.password = *password
	}
	keyspace := strings.TrimSpace(p.Database)

	var cql *gocql.Session
	var err error
	switch p.SslMode {
	case model.SslDisable:
		cql, err = open(ctx, opts, keyspace, 0)
	case model.SslRequire, model.SslVerifyFull:
		opts.tls = tlsConfig(p.SslMode)
		cql, err = open(ctx, opts, keyspace, 0)
	default:
		withTLS := opts
		withTLS.tls = tlsConfig(model.SslPrefer)
		cql, err = open(ctx, withTLS, keyspace, preferTLSTimeout)
		switch {
		case err == nil:
			opts = withTLS
		case ctx.Err() != nil || isAuthText(err.Error()):
		default:
			cql, err = open(ctx, opts, keyspace, 0)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		var e *apperr.Error
		if errors.As(err, &e) {
			return nil, e
		}
		return nil, connectError(err)
	}

	s := &Session{
		lock:          make(chan struct{}, 1),
		opts:          opts,
		cql:           cql,
		tables:        map[[2]string]*tableMeta{},
		serverVersion: "Apache Cassandra",
	}
	if keyspace != "" {
		s.currentSchema = &keyspace
	}
	if opts.user != "" {
		s.currentUser = model.Str(opts.user)
	}
	if f, err := s.fetch(ctx, "SELECT release_version FROM system.local"); err == nil && len(f.rows) > 0 {
		if v, ok := f.text(f.rows[0], "release_version"); ok {
			s.serverVersion = "Apache Cassandra " + v
		}
	}
	return s, nil
}

// contactPoint is host or host:port as the driver wants it; a bare IPv6
// address is bracketed.
func contactPoint(host string, defaultPort uint16) string {
	port := fmt.Sprint(defaultPort)
	if strings.HasPrefix(host, "[") {
		if strings.Contains(host, "]:") {
			return host
		}
		return host + ":" + port
	}
	switch strings.Count(host, ":") {
	case 0:
		return host + ":" + port
	case 1:
		return host
	}
	return "[" + host + "]:" + port
}

// cluster builds the driver configuration. Each session needs its own: a
// host selection policy cannot be shared.
func (o options) cluster(keyspace string) *gocql.ClusterConfig {
	c := gocql.NewCluster(o.hosts...)
	c.Keyspace = keyspace
	c.Consistency = gocql.LocalOne
	c.ConnectTimeout = connectTimeout
	// The server's own timeouts apply; Cancel stops waiting.
	c.Timeout = 0
	c.WriteTimeout = connectTimeout
	c.Metadata.CacheMode = gocql.Disabled
	if o.datacenter != "" {
		// Requests go to the local datacenter only.
		c.PoolConfig.HostSelectionPolicy = gocql.DCAwareRoundRobinPolicy(o.datacenter)
		c.HostFilter = gocql.DataCenterHostFilter(o.datacenter)
	} else {
		c.PoolConfig.HostSelectionPolicy = gocql.RoundRobinHostPolicy()
	}
	if o.user != "" {
		c.Authenticator = gocql.PasswordAuthenticator{Username: o.user, Password: o.password}
	}
	if o.tls != nil {
		c.SslOpts = &gocql.SslOptions{Config: o.tls}
	}
	return c
}

var errTLSTimeout = errors.New("the TLS connection did not answer in time")

// open creates a driver session; limit > 0 bounds the wait. A session that
// arrives after the caller gave up is closed.
func open(ctx context.Context, o options, keyspace string, limit time.Duration) (*gocql.Session, error) {
	type outcome struct {
		s   *gocql.Session
		err error
	}
	cfg := o.cluster(keyspace)
	done := make(chan outcome, 1)
	go func() {
		s, err := cfg.CreateSession()
		done <- outcome{s, err}
	}()
	var timeout <-chan time.Time
	if limit > 0 {
		t := time.NewTimer(limit)
		defer t.Stop()
		timeout = t.C
	}
	abandon := func() {
		go func() {
			if out := <-done; out.s != nil {
				out.s.Close()
			}
		}()
	}
	select {
	case out := <-done:
		if out.err != nil && errors.Is(out.err, gocql.ErrNoConnectionsStarted) && o.datacenter != "" {
			return nil, apperr.New(apperr.Connection, noNodeMessage)
		}
		return out.s, out.err
	case <-ctx.Done():
		abandon()
		return nil, apperr.CancelledErr()
	case <-timeout:
		abandon()
		return nil, errTLSTimeout
	}
}

// tlsConfig: prefer and require encrypt without validating the certificate,
// as everywhere else in the app. verify-full validates the chain, expiry and
// signatures against the system roots but not the host name: the driver
// connects to the addresses the cluster reports (system.peers), which
// certificates rarely list.
func tlsConfig(mode model.SslMode) *tls.Config {
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	if mode == model.SslVerifyFull {
		cfg.VerifyPeerCertificate = verifyChain
	}
	return cfg
}

func verifyChain(raw [][]byte, _ [][]*x509.Certificate) error {
	if len(raw) == 0 {
		return errors.New("the server sent no certificate")
	}
	certs := make([]*x509.Certificate, len(raw))
	for i, r := range raw {
		c, err := x509.ParseCertificate(r)
		if err != nil {
			return err
		}
		certs[i] = c
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

func (s *Session) Engine() model.Engine  { return model.Cassandra }
func (s *Session) ServerVersion() string { return s.serverVersion }
func (s *Session) CurrentUser() *string  { return s.currentUser }

func (s *Session) CurrentSchema() *string {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	return s.currentSchema
}

func (s *Session) TxState() model.TxState {
	return model.TxState{Autocommit: true}
}

// legacy is Cassandra 3.x, whose table options differ from 4.0 and later.
func (s *Session) legacy() bool {
	return strings.HasPrefix(s.serverVersion, "Apache Cassandra 3.")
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
	if s.cql == nil {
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

// fail maps an error of a call made with ctx; a stopped call is cancelled.
func fail(ctx context.Context, err error, sql string) error {
	if ctx.Err() != nil {
		return apperr.CancelledErr()
	}
	return mapError(err, sql)
}

// Cancel stops waiting for the running call, if any. CQL cannot ask the
// server to stop a request: the coordinator finishes (or times out) on its
// own.
func (s *Session) Cancel(context.Context) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	return nil
}

// Close stops the running call, if any, and closes the connections.
func (s *Session) Close() error {
	_ = s.Cancel(context.Background())
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	if s.cql != nil {
		s.cql.Close()
		s.cql = nil
	}
	return nil
}

func (s *Session) SetAutocommit(_ context.Context, on bool) (model.TxState, error) {
	if on {
		return s.TxState(), nil
	}
	return s.TxState(), apperr.Invalidf(noTransactions)
}

func (s *Session) EndTransaction(context.Context, bool) (model.TxState, error) {
	return s.TxState(), apperr.Invalidf(noTransactions)
}

// query is a statement sent as text at LOCAL_ONE.
func (s *Session) query(sql string) *gocql.Query {
	return s.cql.Query(unprepared + sql).Consistency(gocql.LocalOne)
}

// fetched holds the rows of a catalog query, as raw values.
type fetched struct {
	names []string
	types []*ctype
	rows  [][][]byte
}

func (f *fetched) index(name string) int {
	return slices.Index(f.names, name)
}

// get returns a column's type and value; false when the column is missing
// or null.
func (f *fetched) get(row [][]byte, name string) (*ctype, []byte, bool) {
	i := f.index(name)
	if i < 0 || i >= len(row) || row[i] == nil {
		return nil, nil, false
	}
	return f.types[i], row[i], true
}

func (f *fetched) text(row [][]byte, name string) (string, bool) {
	t, v, ok := f.get(row, name)
	if !ok || !isText(t) {
		return "", false
	}
	return string(v), true
}

func (f *fetched) boolean(row [][]byte, name string) bool {
	t, v, ok := f.get(row, name)
	return ok && t.kind == gocql.TypeBoolean && len(v) == 1 && v[0] != 0
}

func (f *fetched) integer(row [][]byte, name string) int32 {
	t, v, ok := f.get(row, name)
	if !ok || t.kind != gocql.TypeInt || len(v) != 4 {
		return 0
	}
	return int32(uint32(v[0])<<24 | uint32(v[1])<<16 | uint32(v[2])<<8 | uint32(v[3]))
}

// textList reads a list or set of text; anything else is empty.
func (f *fetched) textList(row [][]byte, name string) []string {
	t, v, ok := f.get(row, name)
	if !ok || (t.kind != gocql.TypeList && t.kind != gocql.TypeSet) || !isText(t.elems[0]) {
		return nil
	}
	r := &reader{data: v}
	n := r.int32()
	var out []string
	for i := 0; i < int(n) && !r.bad; i++ {
		if item := r.bytes(); item != nil && !r.bad {
			out = append(out, string(item))
		}
	}
	return out
}

// textMap reads a map of text to text, in the server's order.
func (f *fetched) textMap(row [][]byte, name string) [][2]string {
	t, v, ok := f.get(row, name)
	if !ok || t.kind != gocql.TypeMap || !isText(t.elems[0]) || !isText(t.elems[1]) {
		return nil
	}
	r := &reader{data: v}
	n := r.int32()
	var out [][2]string
	for i := 0; i < int(n) && !r.bad; i++ {
		k, val := r.bytes(), r.bytes()
		if k != nil && val != nil && !r.bad {
			out = append(out, [2]string{string(k), string(val)})
		}
	}
	return out
}

// literalOf is a column's value as a CQL literal; false when missing or
// null.
func (f *fetched) literalOf(row [][]byte, name string) (string, bool) {
	t, v, ok := f.get(row, name)
	if !ok {
		return "", false
	}
	s, err := literal(t, v)
	return s, err == nil
}

// fetch runs a catalog statement and reads every page.
func (s *Session) fetch(ctx context.Context, sql string) (*fetched, error) {
	f := &fetched{}
	var state []byte
	for {
		iter := s.query(sql).PageSize(catalogPage).PageState(state).IterContext(ctx)
		cols := iter.Columns()
		if f.names == nil && len(cols) > 0 {
			for _, c := range cols {
				f.names = append(f.names, c.Name)
			}
		}
		if len(cols) > 0 {
			r := newRowReader(cols)
			f.types = r.types
			for iter.Scan(r.dest...) {
				f.rows = append(f.rows, r.values(true))
			}
		}
		next := iter.PageState()
		if err := iter.Close(); err != nil {
			return nil, fail(ctx, err, "")
		}
		if len(cols) == 0 {
			return nil, apperr.Internalf("The catalog statement returned no rows.")
		}
		if len(next) == 0 {
			return f, nil
		}
		state = next
	}
}

// lit is a name a catalog query matches on, as a CQL string literal.
func lit(s string) string { return quoteStr(s) }

func isVirtual(keyspace string) bool { return slices.Contains(virtualKeyspaces, keyspace) }

func isSystem(keyspace string) bool {
	return slices.Contains(systemKeyspaces, keyspace) || strings.HasPrefix(keyspace, "system_")
}

// resultColumn is one result column: what the editor needs to know about
// its origin.
type resultColumn struct {
	name, keyspace, table string
}

type tableMeta struct {
	columns []model.DbColumn
	view    bool
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.run(opCtx, req.SQL, req.MaxRows)
}

func (s *Session) run(ctx context.Context, sql string, limit int) (*model.ExecResult, error) {
	started := time.Now()
	limit = max(limit, 0)
	first := drivers.FirstKeywords(sql, 1)
	if len(first) == 1 && first[0] == "USE" {
		if keyspace, ok := useTarget(sql); ok {
			if err := s.use(ctx, keyspace); err != nil {
				return nil, err
			}
			result := &model.ExecResult{ElapsedMs: uint64(time.Since(started).Milliseconds())}
			result.Normalize()
			return result, nil
		}
	}

	result := &model.ExecResult{}
	var columns []model.ColumnInfo
	var origins []resultColumn
	var rows []model.Row
	var state []byte
	limitBytes := drivers.BinaryLimit(ctx, binaryPreviewBytes)
	for {
		size := pageCap
		if limit > 0 {
			size = min(max(limit+1-min(len(rows), limit+1), 1), pageCap)
		}
		iter := s.query(sql).PageSize(size).PageState(state).IterContext(ctx)
		cols := iter.Columns()
		var decodeErr error
		if len(cols) > 0 {
			r := newRowReader(cols)
			if columns == nil {
				for i, c := range cols {
					columns = append(columns, model.ColumnInfo{
						Name:     c.Name,
						TypeName: typeName(r.types[i]),
						Kind:     columnKind(r.types[i]),
					})
					origins = append(origins, resultColumn{name: c.Name, keyspace: c.Keyspace, table: c.Table})
				}
			}
			for decodeErr == nil && iter.Scan(r.dest...) {
				values := r.values(false)
				row := make(model.Row, len(values))
				for i, v := range values {
					if row[i], decodeErr = cellText(r.types[i], v, limitBytes); decodeErr != nil {
						break
					}
				}
				rows = append(rows, row)
			}
		}
		for _, w := range iter.Warnings() {
			result.Notices = append(result.Notices, "WARNING: "+w)
		}
		next := iter.PageState()
		if err := iter.Close(); err != nil {
			return nil, fail(ctx, err, sql)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		if len(cols) == 0 || (limit > 0 && len(rows) > limit) || len(next) == 0 {
			break
		}
		state = next
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
		result.Truncated = true
	}

	isSelect := len(first) == 1 && first[0] == "SELECT"
	if !isSelect {
		clear(s.tables)
	}
	if columns != nil {
		var reason string
		result.Editable, reason = s.editable(ctx, sql, isSelect, origins)
		if reason != "" {
			result.ReadOnlyReason = &reason
		}
		result.Columns = columns
		result.Rows = rows
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.Normalize()
	return result, nil
}

// useTarget reads the keyspace of USE ks / USE "Ks": unquoted names are
// lowercase.
func useTarget(sql string) (string, bool) {
	i := skipSpace(sql, 0)
	if i+3 > len(sql) || !strings.EqualFold(sql[i:i+3], "USE") {
		return "", false
	}
	i = skipSpace(sql, i+3)
	var name string
	switch {
	case i < len(sql) && sql[i] == '"':
		var b strings.Builder
		i++
		for {
			if i >= len(sql) {
				return "", false
			}
			if sql[i] == '"' {
				if i+1 < len(sql) && sql[i+1] == '"' {
					b.WriteByte('"')
					i += 2
					continue
				}
				i++
				break
			}
			b.WriteByte(sql[i])
			i++
		}
		name = b.String()
	default:
		start := i
		for i < len(sql) && (isWordByte(sql[i])) {
			i++
		}
		name = strings.ToLower(sql[start:i])
	}
	if name == "" {
		return "", false
	}
	for {
		i = skipSpace(sql, i)
		if i < len(sql) && sql[i] == ';' {
			i++
			continue
		}
		break
	}
	return name, i == len(sql)
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// skipSpace skips whitespace and comments from i.
func skipSpace(sql string, i int) int {
	for i < len(sql) {
		switch {
		case sql[i] == ' ' || sql[i] == '\t' || sql[i] == '\n' || sql[i] == '\r' || sql[i] == '\f':
			i++
		case strings.HasPrefix(sql[i:], "--") || strings.HasPrefix(sql[i:], "//"):
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case strings.HasPrefix(sql[i:], "/*"):
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				return len(sql)
			}
			i += 2 + end + 2
		default:
			return i
		}
	}
	return i
}

// use switches the session to another keyspace. A USE sent to the server
// would only change the one pooled connection that ran it, so the session
// reconnects with the keyspace instead.
func (s *Session) use(ctx context.Context, keyspace string) error {
	found := false
	for _, catalog := range []string{"system_schema", "system_virtual_schema"} {
		f, err := s.fetch(ctx, "SELECT keyspace_name FROM "+catalog+".keyspaces WHERE keyspace_name = "+lit(keyspace))
		if err != nil {
			if catalog == "system_schema" {
				return err
			}
			// Virtual keyspaces exist from Cassandra 4.0.
			continue
		}
		if len(f.rows) > 0 {
			found = true
			break
		}
	}
	if !found {
		e := apperr.Newf(apperr.Database, "Keyspace '%s' does not exist", keyspace)
		e.Code = "Invalid"
		return e
	}
	cql, err := open(ctx, s.opts, keyspace, 0)
	if err != nil {
		if ctx.Err() != nil {
			return apperr.CancelledErr()
		}
		var e *apperr.Error
		if errors.As(err, &e) {
			return e
		}
		return connectError(err)
	}
	s.cql.Close()
	s.cql = cql
	clear(s.tables)
	s.schemaMu.Lock()
	s.currentSchema = &keyspace
	s.schemaMu.Unlock()
	return nil
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	f, err := s.fetch(opCtx, "SELECT keyspace_name FROM system_schema.keyspaces")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, r := range f.rows {
		if n, ok := f.text(r, "keyspace_name"); ok {
			names = append(names, n)
		}
	}
	// Virtual keyspaces exist from Cassandra 4.0.
	if f, err := s.fetch(opCtx, "SELECT keyspace_name FROM system_virtual_schema.keyspaces"); err == nil {
		for _, r := range f.rows {
			if n, ok := f.text(r, "keyspace_name"); ok {
				names = append(names, n)
			}
		}
	} else if opCtx.Err() != nil {
		return nil, apperr.CancelledErr()
	}
	sort.Strings(names)
	names = slices.Compact(names)
	sort.SliceStable(names, func(i, j int) bool { return !isSystem(names[i]) && isSystem(names[j]) })
	if names == nil {
		names = []string{}
	}
	return names, nil
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	ks := lit(schema)
	out := []model.DbObject{}
	add := func(kind string, names []string) {
		sort.Strings(names)
		for _, n := range names {
			out = append(out, model.DbObject{Name: n, Kind: kind})
		}
	}
	namesOf := func(f *fetched, column string) []string {
		var names []string
		for _, r := range f.rows {
			if n, ok := f.text(r, column); ok {
				names = append(names, n)
			}
		}
		return names
	}
	if isVirtual(schema) {
		f, err := s.fetch(opCtx, "SELECT table_name FROM system_virtual_schema.tables WHERE keyspace_name = "+ks)
		if err != nil {
			return nil, err
		}
		add("table", namesOf(f, "table_name"))
		return out, nil
	}
	for _, q := range []struct{ kind, table, column string }{
		{"table", "tables", "table_name"},
		{"matview", "views", "view_name"},
		{"type", "types", "type_name"},
	} {
		f, err := s.fetch(opCtx, "SELECT "+q.column+" FROM system_schema."+q.table+" WHERE keyspace_name = "+ks)
		if err != nil {
			return nil, err
		}
		add(q.kind, namesOf(f, q.column))
	}
	for _, q := range []struct{ kind, table, column string }{
		{"function", "functions", "function_name"},
		{"aggregate", "aggregates", "aggregate_name"},
	} {
		f, err := s.fetch(opCtx, "SELECT "+q.column+", argument_types FROM system_schema."+q.table+
			" WHERE keyspace_name = "+ks)
		if err != nil {
			return nil, err
		}
		var names []string
		for _, r := range f.rows {
			if n, ok := f.text(r, q.column); ok {
				names = append(names, n+"("+strings.Join(f.textList(r, "argument_types"), ", ")+")")
			}
		}
		add(q.kind, names)
	}
	f, err := s.fetch(opCtx, "SELECT index_name FROM system_schema.indexes WHERE keyspace_name = "+ks)
	if err != nil {
		return nil, err
	}
	add("index", namesOf(f, "index_name"))
	return out, nil
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.listColumns(opCtx, schema, table)
}

func (s *Session) listColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	catalog := "system_schema"
	if isVirtual(schema) {
		catalog = "system_virtual_schema"
	}
	f, err := s.fetch(ctx, "SELECT column_name, type, kind, position FROM "+catalog+
		".columns WHERE keyspace_name = "+lit(schema)+" AND table_name = "+lit(table))
	if err != nil {
		return nil, err
	}
	type ranked struct {
		order    int
		position int32
		col      model.DbColumn
	}
	var cols []ranked
	for _, r := range f.rows {
		name, ok := f.text(r, "column_name")
		if !ok {
			continue
		}
		kind, _ := f.text(r, "kind")
		order, role := 3, "regular"
		switch asciiLower(kind) {
		case "partition_key":
			order, role = 0, "partition"
		case "clustering":
			order, role = 1, "clustering"
		case "static":
			order, role = 2, "static"
		}
		key := order < 2
		position := int32(0)
		if key {
			position = f.integer(r, "position")
		}
		typ, _ := f.text(r, "type")
		cols = append(cols, ranked{order, position, model.DbColumn{
			Name:       name,
			TypeName:   typ,
			Nullable:   !key,
			PrimaryKey: key,
			KeyRole:    model.Str(role),
		}})
	}
	sort.Slice(cols, func(i, j int) bool {
		a, b := cols[i], cols[j]
		if a.order != b.order {
			return a.order < b.order
		}
		if a.position != b.position {
			return a.position < b.position
		}
		return a.col.Name < b.col.Name
	})
	out := make([]model.DbColumn, len(cols))
	for i, c := range cols {
		out[i] = c.col
	}
	return out, nil
}

// Stream runs a query and sends its rows to sink in batches, one page at a
// time.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	iter := s.query(sql).PageSize(drivers.StreamBatch).IterContext(opCtx)
	cols := iter.Columns()
	if len(cols) == 0 {
		if err := iter.Close(); err != nil {
			return 0, fail(opCtx, err, sql)
		}
		return 0, apperr.Invalidf("The statement returns no rows.")
	}
	r := newRowReader(cols)
	info := make([]model.ColumnInfo, len(cols))
	for i, c := range cols {
		info[i] = model.ColumnInfo{Name: c.Name, TypeName: typeName(r.types[i]), Kind: columnKind(r.types[i])}
	}
	stop := func(err error) (uint64, error) {
		_ = iter.Close()
		return 0, err
	}
	if !send(opCtx, sink, drivers.StreamEvent{Columns: info}) {
		return stop(apperr.CancelledErr())
	}
	limit := drivers.BinaryLimit(drivers.WithFullValues(opCtx), binaryPreviewBytes)
	var total uint64
	batch := make([]model.Row, 0, drivers.StreamBatch)
	for iter.Scan(r.dest...) {
		values := r.values(false)
		row := make(model.Row, len(values))
		for i, v := range values {
			cell, err := cellText(r.types[i], v, limit)
			if err != nil {
				_, err = stop(err)
				return total, err
			}
			row[i] = cell
		}
		batch = append(batch, row)
		total++
		if len(batch) == drivers.StreamBatch {
			if !send(opCtx, sink, drivers.StreamEvent{Rows: batch}) {
				_, err := stop(apperr.CancelledErr())
				return total, err
			}
			batch = make([]model.Row, 0, drivers.StreamBatch)
		}
	}
	if err := iter.Close(); err != nil {
		return total, fail(opCtx, err, sql)
	}
	if len(batch) > 0 && !send(opCtx, sink, drivers.StreamEvent{Rows: batch}) {
		return total, apperr.CancelledErr()
	}
	return total, nil
}

func send(ctx context.Context, sink chan<- drivers.StreamEvent, ev drivers.StreamEvent) bool {
	select {
	case sink <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}
