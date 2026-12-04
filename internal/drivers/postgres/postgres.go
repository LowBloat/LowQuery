// Package postgres is the PostgreSQL session, over the extended query
// protocol of pgconn.
//
//   - Each statement is prepared first, which gives the column types without
//     executing it. Queries that return rows run in a portal with a row limit
//     (Execute with max rows), so a SELECT on a huge table does not pull
//     everything over the network.
//   - Values arrive in binary format and are formatted as the server would
//     print them (value.go).
//   - Server NOTICE/WARNING messages (RAISE NOTICE) are collected and
//     returned along with the result.
//   - Cancellation uses the server's cancel protocol, on a separate
//     connection, without waiting for the running query.
//   - A SELECT is editable in the grid when the row description (table OID
//     and attribute number of each column) points to one table whose key is
//     in the result. Edits are sent as text-format parameters, so the server
//     parses them with each column's own input function.
package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

// Session is one PostgreSQL connection.
type Session struct {
	// mu serializes every call except Cancel.
	mu   sync.Mutex
	conn *pgconn.PgConn

	stateMu sync.Mutex
	state   model.TxState

	noticeMu sync.Mutex
	notices  []string

	// Catalog data of tables seen in results, by table OID.
	tables map[uint32]*tableMeta
	// Types read from the catalog, by OID.
	types   typeSet
	stmtSeq uint64

	serverVersion string
	currentUser   *string
	currentSchema *string
}

var _ drivers.Session = (*Session)(nil)

// formatBinary is the binary format code of the wire protocol.
const formatBinary int16 = 1

const closedMessage = "The connection to the server was closed."

// cancelGrace is how long a cancelled call waits for the server to stop
// before the connection is cut.
const cancelGrace = 15 * time.Second

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, profile model.ConnectionProfile, password *string) (*Session, error) {
	// Only the profile decides where and how to connect: the PG* environment
	// variables and pgpass are not read.
	cfg, err := pgconn.ParseConfig("sslmode=disable")
	if err != nil {
		return nil, apperr.Connectionf("%v", err)
	}
	host := strings.TrimSpace(profile.Host)
	port := profile.Port
	if port == 0 {
		port = 5432
	}
	cfg.Host = host
	cfg.Port = port
	cfg.Database = strings.TrimSpace(profile.Database)
	cfg.User = strings.TrimSpace(profile.User)
	cfg.Password = ""
	if password != nil {
		cfg.Password = *password
	}
	cfg.ConnectTimeout = 15 * time.Second
	dialer := &net.Dialer{KeepAlive: 60 * time.Second}
	cfg.DialFunc = dialer.DialContext
	cfg.RuntimeParams = map[string]string{
		"application_name": "LowQuery",
		"client_encoding":  "UTF8",
	}
	cfg.ValidateConnect = nil
	cfg.AfterConnect = nil
	cfg.SSLNegotiation = "postgres"
	cfg.MinProtocolVersion = "3.0"
	cfg.MaxProtocolVersion = "3.0"
	cfg.ChannelBinding = "prefer"
	cfg.RequireAuth = ""
	cfg.TLSConfig, cfg.Fallbacks = tlsConfigs(profile.SslMode, host, port)

	s := &Session{
		state:  model.TxState{Autocommit: true},
		tables: map[uint32]*tableMeta{},
		types:  typeSet{},
	}
	cfg.OnNotice = s.onNotice

	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, mapError(err)
	}
	s.conn = conn

	res, err := conn.Exec(context.Background(),
		"SELECT current_setting('server_version'), current_user::text, current_schema()::text").ReadAll()
	if err == nil && (len(res) == 0 || len(res[0].Rows) == 0) {
		err = errors.New("the server did not report its version")
	}
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = conn.Close(closeCtx)
		cancel()
		return nil, mapError(err)
	}
	row := res[0].Rows[0]
	text := func(i int) *string {
		if i < len(row) && row[i] != nil {
			v := string(row[i])
			return &v
		}
		return nil
	}
	if v := text(0); v != nil {
		s.serverVersion = "PostgreSQL " + *v
	} else {
		s.serverVersion = "PostgreSQL"
	}
	s.currentUser = text(1)
	s.currentSchema = text(2)
	return s, nil
}

// tlsConfigs follows libpq: verify-full checks the chain and the host name;
// prefer and require encrypt without validating the certificate, and
// prefer falls back to a plain connection.
func tlsConfigs(mode model.SslMode, host string, port uint16) (*tls.Config, []*pgconn.FallbackConfig) {
	switch mode {
	case model.SslDisable:
		return nil, nil
	case model.SslVerifyFull:
		return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}, nil
	}
	insecure := &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	if mode == model.SslRequire {
		return insecure, nil
	}
	return insecure, []*pgconn.FallbackConfig{{Host: host, Port: port}}
}

func (s *Session) onNotice(_ *pgconn.PgConn, n *pgconn.Notice) {
	// 25001/25P01: redundant BEGIN/ROLLBACK warnings, produced by the
	// internal transaction handling.
	if n.Code == "25001" || n.Code == "25P01" {
		return
	}
	s.noticeMu.Lock()
	s.notices = append(s.notices, n.Severity+": "+n.Message)
	s.noticeMu.Unlock()
}

func (s *Session) pushNotice(text string) {
	s.noticeMu.Lock()
	s.notices = append(s.notices, text)
	s.noticeMu.Unlock()
}

func (s *Session) takeNotices() []string {
	s.noticeMu.Lock()
	defer s.noticeMu.Unlock()
	out := s.notices
	s.notices = nil
	if out == nil {
		out = []string{}
	}
	return out
}

func (s *Session) Engine() model.Engine   { return model.Postgres }
func (s *Session) ServerVersion() string  { return s.serverVersion }
func (s *Session) CurrentUser() *string   { return s.currentUser }
func (s *Session) CurrentSchema() *string { return s.currentSchema }
func (s *Session) isClosed() bool         { return s.conn.IsClosed() }
func closedErr() *apperr.Error            { return apperr.New(apperr.Connection, closedMessage) }
func (s *Session) setInTransaction(on bool) {
	s.stateMu.Lock()
	s.state.InTransaction = on
	s.stateMu.Unlock()
}

func (s *Session) TxState() model.TxState {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.state
}

// watch sends a cancel request to the server when ctx is done before the
// returned stop is called. If the server does not answer within
// cancelGrace, the connection is cut. Every call runs pgconn with a
// background context, so this is the only cancellation path.
func (s *Session) watch(ctx context.Context) (stop func()) {
	if ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	var cut atomic.Bool
	go func() {
		defer close(finished)
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		cancelCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.conn.CancelRequest(cancelCtx)
		cancel()
		select {
		case <-done:
		case <-time.After(cancelGrace):
			cut.Store(true)
			_ = s.conn.Conn().SetDeadline(time.Now())
		}
	}()
	return func() {
		close(done)
		<-finished
		if cut.Load() {
			_ = s.conn.Conn().SetDeadline(time.Time{})
		}
	}
}

// simple runs statements through the simple query protocol.
func (s *Session) simple(sql string) error {
	_, err := s.conn.Exec(context.Background(), sql).ReadAll()
	if err != nil {
		return s.mapErr(err)
	}
	return nil
}

// textRows runs a query with text parameters and returns its values as
// text; nil is NULL.
func (s *Session) textRows(sql string, params ...string) ([][]*string, error) {
	values := make([][]byte, len(params))
	for i, p := range params {
		values[i] = []byte(p)
	}
	res := s.conn.ExecParams(context.Background(), sql, values, nil, nil, nil).Read()
	if res.Err != nil {
		return nil, s.mapErr(res.Err)
	}
	return textValues(res.Rows), nil
}

func textValues(rows [][][]byte) [][]*string {
	out := make([][]*string, len(rows))
	for i, row := range rows {
		cells := make([]*string, len(row))
		for j, v := range row {
			if v != nil {
				t := string(v)
				cells[j] = &t
			}
		}
		out[i] = cells
	}
	return out
}

func cellText(row []*string, i int) string {
	if v := cell(row, i); v != nil {
		return *v
	}
	return ""
}

// mustRunOutsideTransaction lists the statements the server rejects inside
// a transaction block.
func mustRunOutsideTransaction(sql string) bool {
	kw := drivers.FirstKeywords(sql, 2)
	first, second := "", ""
	if len(kw) > 0 {
		first = kw[0]
	}
	if len(kw) > 1 {
		second = kw[1]
	}
	switch {
	case first == "VACUUM":
		return true
	case (first == "CREATE" || first == "DROP") && (second == "DATABASE" || second == "TABLESPACE"):
		return true
	case first == "ALTER" && second == "SYSTEM":
		return true
	case first == "CREATE" || first == "DROP" || first == "REINDEX":
		return strings.Contains(asciiOnlyUpper(sql), "CONCURRENTLY")
	}
	return false
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed() {
		return nil, closedErr()
	}
	stop := s.watch(ctx)
	defer stop()

	s.takeNotices()
	started := time.Now()
	state := s.TxState()
	keywords := drivers.FirstKeywords(req.SQL, 2)
	first, second := "", ""
	if len(keywords) > 0 {
		first = keywords[0]
	}
	if len(keywords) > 1 {
		second = keywords[1]
	}

	result, err := s.run(ctx, req, state)

	// Updates the transaction state based on what was executed.
	inTransaction := s.TxState().InTransaction
	switch {
	case err == nil && (first == "BEGIN" || first == "START"):
		s.setInTransaction(true)
	case err == nil && (first == "COMMIT" || first == "ROLLBACK" || first == "END" || first == "ABORT"):
		// ROLLBACK TO SAVEPOINT keeps the transaction open.
		if second != "TO" {
			s.setInTransaction(false)
		}
	case err != nil && inTransaction:
		// An error inside the block invalidates the whole transaction: the
		// only option is to roll it back. Doing it here keeps the next
		// statement from failing with "current transaction is aborted".
		if !s.isClosed() {
			_ = s.simple("ROLLBACK")
		}
		s.setInTransaction(false)
		s.pushNotice("The transaction was rolled back because of the error.")
	}
	// DDL (or undoing it) may change keys and column types.
	switch first {
	case "CREATE", "ALTER", "DROP", "ROLLBACK", "ABORT", "DO", "CALL", "IMPORT":
		clear(s.tables)
	default:
		if err != nil && inTransaction {
			clear(s.tables)
		}
	}

	if err != nil {
		if ctx.Err() != nil && apperr.From(err).Kind == apperr.Connection {
			return nil, apperr.CancelledErr()
		}
		return nil, err
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.Notices = s.takeNotices()
	result.InTransaction = s.TxState().InTransaction
	result.Normalize()
	return result, nil
}

func isTxControl(word string) bool {
	switch word {
	case "BEGIN", "START", "COMMIT", "ROLLBACK", "END", "ABORT", "SAVEPOINT", "RELEASE":
		return true
	}
	return false
}

func (s *Session) run(ctx context.Context, req model.ExecRequest, state model.TxState) (*model.ExecResult, error) {
	stmt, err := s.prepare(req.SQL)
	if err != nil {
		return nil, err
	}
	manual := !state.Autocommit || state.InTransaction

	if len(stmt.Fields) == 0 {
		if !state.Autocommit && !state.InTransaction && !mustRunOutsideTransaction(req.SQL) {
			kw := drivers.FirstKeywords(req.SQL, 1)
			if len(kw) == 0 || !isTxControl(kw[0]) {
				if err := s.simple("BEGIN"); err != nil {
					s.closeStatement(stmt.Name)
					return nil, err
				}
				s.setInTransaction(true)
			}
		}
		out, err := s.execPortal(stmt.Name, 0, nil)
		if err != nil {
			return nil, err
		}
		affected := uint64(out.tag.RowsAffected())
		return &model.ExecResult{RowsAffected: &affected}, nil
	}

	columns := s.columns(stmt.Fields)
	if manual && !state.InTransaction {
		if err := s.simple("BEGIN"); err != nil {
			s.closeStatement(stmt.Name)
			return nil, err
		}
		s.setInTransaction(true)
	}

	// In autocommit the portal runs in the implicit transaction of its own
	// Sync, committed right after; in manual mode it runs inside the user's
	// transaction.
	var limit uint32
	if req.MaxRows > 0 {
		limit = uint32(min(int64(req.MaxRows)+1, math.MaxInt32))
	}
	dec := s.decoder(drivers.BinaryLimit(ctx, binaryPreviewBytes))
	oids := fieldOIDs(stmt.Fields)
	rows := make([]model.Row, 0)
	var decodeErr error
	_, err = s.execPortal(stmt.Name, limit, func(values [][]byte) {
		if decodeErr != nil {
			return
		}
		row, err := dec.row(oids, values)
		if err != nil {
			decodeErr = apperr.Internalf("%v", err)
			return
		}
		rows = append(rows, row)
	})
	if err != nil {
		return nil, err
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	truncated := req.MaxRows > 0 && len(rows) > req.MaxRows
	if truncated {
		rows = rows[:req.MaxRows]
	}
	origins := make([]origin, len(stmt.Fields))
	for i, f := range stmt.Fields {
		origins[i] = origin{table: f.TableOID, column: int16(f.TableAttributeNumber)}
	}
	result := &model.ExecResult{Columns: columns, Rows: rows, Truncated: truncated}
	if target, reason := s.editTarget(req.SQL, origins); target != nil {
		result.Editable = target
	} else {
		result.ReadOnlyReason = &reason
	}
	return result, nil
}

func fieldOIDs(fields []pgconn.FieldDescription) []uint32 {
	oids := make([]uint32, len(fields))
	for i, f := range fields {
		oids[i] = f.DataTypeOID
	}
	return oids
}

func (s *Session) columns(fields []pgconn.FieldDescription) []model.ColumnInfo {
	columns := make([]model.ColumnInfo, len(fields))
	for i, f := range fields {
		columns[i] = model.ColumnInfo{
			Name:     f.Name,
			TypeName: s.types.label(f.DataTypeOID),
			Kind:     s.types.valueKind(f.DataTypeOID),
		}
	}
	return columns
}

func (s *Session) decoder(limit int) *decoder {
	return &decoder{types: s.types, limit: limit}
}

// prepare parses and describes a statement under a new name, and reads
// the catalog for any result type the session does not know yet.
func (s *Session) prepare(sql string) (*pgconn.StatementDescription, error) {
	s.stmtSeq++
	name := "lq_" + strconv.FormatUint(s.stmtSeq, 10)
	desc, err := s.conn.Prepare(context.Background(), name, sql, nil)
	if err != nil {
		var pe *pgconn.PrepareError
		if errors.As(err, &pe) && pe.ParseComplete {
			s.closeStatement(name)
		}
		return nil, s.mapErr(err)
	}
	if err := s.resolveTypes(fieldOIDs(desc.Fields)); err != nil {
		s.closeStatement(name)
		return nil, err
	}
	return desc, nil
}

func (s *Session) closeStatement(name string) {
	if !s.isClosed() {
		_ = s.conn.Deallocate(context.Background(), name)
	}
}

type portalOutcome struct {
	tag       pgconn.CommandTag
	suspended bool
}

// execPortal binds the prepared statement to the unnamed portal, runs it
// up to maxRows rows (0 = all) and closes the statement. Rows go to onRow
// while they arrive; their values are only valid during the call.
func (s *Session) execPortal(stmtName string, maxRows uint32, onRow func([][]byte)) (portalOutcome, error) {
	fe := s.conn.Frontend()
	fe.SendBind(&pgproto3.Bind{PreparedStatement: stmtName, ResultFormatCodes: []int16{formatBinary}})
	fe.SendExecute(&pgproto3.Execute{MaxRows: maxRows})
	fe.SendSync(&pgproto3.Sync{})
	// The statement is closed after its own Sync, so it goes away even when
	// the execution fails.
	fe.SendClose(&pgproto3.Close{ObjectType: 'S', Name: stmtName})
	fe.SendSync(&pgproto3.Sync{})
	if err := fe.Flush(); err != nil {
		return portalOutcome{}, s.broken(err)
	}
	return s.readResults(2, onRow)
}

// readResults reads messages until the given number of ReadyForQuery and
// returns the first server error.
func (s *Session) readResults(syncs int, onRow func([][]byte)) (portalOutcome, error) {
	var out portalOutcome
	var serverErr *pgconn.PgError
	completed := false
	for ready := 0; ready < syncs; {
		msg, err := s.conn.ReceiveMessage(context.Background())
		if err != nil {
			return out, s.broken(err)
		}
		switch m := msg.(type) {
		case *pgproto3.DataRow:
			if onRow != nil {
				onRow(m.Values)
			}
		case *pgproto3.CommandComplete:
			if !completed {
				out.tag = pgconn.NewCommandTag(string(m.CommandTag))
				completed = true
			}
		case *pgproto3.PortalSuspended:
			out.suspended = true
			completed = true
		case *pgproto3.ErrorResponse:
			if serverErr == nil {
				serverErr = pgconn.ErrorResponseToPgError(m)
			}
		case *pgproto3.CopyInResponse:
			fe := s.conn.Frontend()
			fe.Send(&pgproto3.CopyFail{Message: "COPY FROM STDIN is not supported here."})
			if err := fe.Flush(); err != nil {
				return out, s.broken(err)
			}
		case *pgproto3.ReadyForQuery:
			ready++
		}
	}
	if serverErr != nil {
		return out, fromPgError(serverErr)
	}
	return out, nil
}

// broken closes a connection whose protocol state is lost after a network
// failure.
func (s *Session) broken(err error) error {
	if !s.isClosed() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = s.conn.Close(ctx)
		cancel()
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fromPgError(pgErr)
	}
	return closedErr()
}

// mapErr maps an error of a call on the open session.
func (s *Session) mapErr(err error) error {
	e := mapError(err)
	if e.Kind == apperr.Connection && e.Code == "" && s.isClosed() {
		return closedErr()
	}
	return e
}

// mapError turns pgconn errors into the app error: server errors keep their
// SQLSTATE, position, detail and hint.
func mapError(err error) *apperr.Error {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fromPgError(pgErr)
	}
	if errors.Is(err, pgconn.ErrConnClosed) {
		return closedErr()
	}
	return apperr.New(apperr.Connection, err.Error())
}

func fromPgError(pgErr *pgconn.PgError) *apperr.Error {
	kind := apperr.Database
	if pgErr.Code == "57014" {
		kind = apperr.Cancelled
	}
	// Authentication (class 28) and connection (08) errors are not SQL
	// errors.
	if strings.HasPrefix(pgErr.Code, "28") || strings.HasPrefix(pgErr.Code, "08") {
		kind = apperr.Connection
	}
	e := &apperr.Error{
		Kind:    kind,
		Message: pgErr.Message,
		Code:    pgErr.Code,
		Detail:  pgErr.Detail,
		Hint:    pgErr.Hint,
	}
	if pgErr.Position > 0 {
		p := int(pgErr.Position) - 1
		e.Position = &p
	}
	return e
}

func (s *Session) Cancel(ctx context.Context) error {
	if err := s.conn.CancelRequest(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

func (s *Session) SetAutocommit(ctx context.Context, on bool) (model.TxState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on && s.TxState().InTransaction {
		// Switching back to autocommit commits pending work, as JDBC
		// clients do.
		stop := s.watch(ctx)
		err := s.endTransaction(true)
		stop()
		if err != nil {
			return s.TxState(), err
		}
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.Autocommit = on
	return s.state, nil
}

func (s *Session) EndTransaction(ctx context.Context, commit bool) (model.TxState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stop := s.watch(ctx)
	defer stop()
	if err := s.endTransaction(commit); err != nil {
		return s.TxState(), err
	}
	return s.TxState(), nil
}

func (s *Session) endTransaction(commit bool) error {
	if s.isClosed() {
		return closedErr()
	}
	sql := "ROLLBACK"
	if commit {
		sql = "COMMIT"
	}
	if err := s.simple(sql); err != nil {
		return err
	}
	if !commit {
		clear(s.tables)
	}
	s.setInTransaction(false)
	return nil
}

// begin locks the session for a metadata call and watches ctx.
func (s *Session) begin(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if s.isClosed() {
		s.mu.Unlock()
		return nil, closedErr()
	}
	stop := s.watch(ctx)
	return func() {
		stop()
		s.mu.Unlock()
	}, nil
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	rows, err := s.textRows(`SELECT nspname::text FROM pg_namespace
                 WHERE nspname NOT LIKE 'pg\_toast%' AND nspname NOT LIKE 'pg\_temp\_%'
                 ORDER BY nspname IN ('pg_catalog', 'information_schema'), nspname`)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = cellText(r, 0)
	}
	return out, nil
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	rows, err := s.textRows(`SELECT c.relname::text,
                        CASE c.relkind WHEN 'r' THEN 'table' WHEN 'p' THEN 'table'
                             WHEN 'v' THEN 'view' WHEN 'm' THEN 'matview'
                             WHEN 'f' THEN 'foreign' ELSE 'sequence' END
                 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
                 WHERE n.nspname = $1 AND c.relkind IN ('r','p','v','m','f','S')
                   AND NOT c.relispartition
                 UNION ALL
                 SELECT p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')',
                        CASE p.prokind WHEN 'p' THEN 'procedure' ELSE 'function' END
                 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
                 WHERE n.nspname = $1 AND p.prokind IN ('f','p')
                 ORDER BY 2, 1`, schema)
	if err != nil {
		return nil, err
	}
	out := make([]model.DbObject, len(rows))
	for i, r := range rows {
		out[i] = model.DbObject{Name: cellText(r, 0), Kind: cellText(r, 1)}
	}
	return out, nil
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	rows, err := s.textRows(`SELECT a.attname::text, format_type(a.atttypid, a.atttypmod),
                        NOT a.attnotnull,
                        COALESCE(a.attnum = ANY(i.indkey::int2[]), false),
                        pg_get_expr(d.adbin, d.adrelid)
                 FROM pg_attribute a
                 JOIN pg_class c ON c.oid = a.attrelid
                 JOIN pg_namespace n ON n.oid = c.relnamespace
                 LEFT JOIN pg_index i ON i.indrelid = c.oid AND i.indisprimary
                 LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
                 WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped
                 ORDER BY a.attnum`, schema, table)
	if err != nil {
		return nil, err
	}
	out := make([]model.DbColumn, len(rows))
	for i, r := range rows {
		out[i] = model.DbColumn{
			Name:         cellText(r, 0),
			TypeName:     cellText(r, 1),
			Nullable:     cellText(r, 2) == "t",
			PrimaryKey:   cellText(r, 3) == "t",
			DefaultValue: cell(r, 4),
		}
	}
	return out, nil
}

// Stream reads the rows through a portal in a read-only snapshot, one
// batch at a time.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer end()
	total, err := s.stream(ctx, sql, sink)
	if err != nil && ctx.Err() != nil && apperr.From(err).Kind == apperr.Connection {
		return total, apperr.CancelledErr()
	}
	return total, err
}

func send(ctx context.Context, sink chan<- drivers.StreamEvent, ev drivers.StreamEvent) bool {
	select {
	case sink <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Session) stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	stmt, err := s.prepare(sql)
	if err != nil {
		return 0, err
	}
	if !send(ctx, sink, drivers.StreamEvent{Columns: s.columns(stmt.Fields)}) {
		s.closeStatement(stmt.Name)
		return 0, apperr.CancelledErr()
	}
	if err := s.simple("BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		s.closeStatement(stmt.Name)
		return 0, err
	}
	fail := func(err error) error {
		if !s.isClosed() {
			_ = s.simple("ROLLBACK")
		}
		s.closeStatement(stmt.Name)
		return err
	}

	dec := s.decoder(drivers.BinaryLimit(drivers.WithFullValues(ctx), binaryPreviewBytes))
	oids := fieldOIDs(stmt.Fields)
	fe := s.conn.Frontend()
	fe.SendBind(&pgproto3.Bind{PreparedStatement: stmt.Name, ResultFormatCodes: []int16{formatBinary}})
	var total uint64
	for {
		fe.SendExecute(&pgproto3.Execute{MaxRows: drivers.StreamBatch})
		fe.SendSync(&pgproto3.Sync{})
		if err := fe.Flush(); err != nil {
			return total, s.broken(err)
		}
		batch := make([]model.Row, 0, drivers.StreamBatch)
		var decodeErr error
		out, err := s.readResults(1, func(values [][]byte) {
			if decodeErr != nil {
				return
			}
			row, err := dec.row(oids, values)
			if err != nil {
				decodeErr = apperr.Internalf("%v", err)
				return
			}
			batch = append(batch, row)
		})
		if err == nil {
			err = decodeErr
		}
		if err != nil {
			return total, fail(err)
		}
		total += uint64(len(batch))
		if len(batch) > 0 && !send(ctx, sink, drivers.StreamEvent{Rows: batch}) {
			return total, fail(apperr.CancelledErr())
		}
		if !out.suspended {
			break
		}
	}
	if err := s.simple("COMMIT"); err != nil {
		s.closeStatement(stmt.Name)
		return total, err
	}
	s.closeStatement(stmt.Name)
	return total, nil
}

// editTarget says whether the rows of a result can be edited, from the
// table OID and attribute number the server reports for each column. An
// empty reason comes with a target.
func (s *Session) editTarget(sql string, origins []origin) (*model.EditTarget, string) {
	first := drivers.FirstKeywords(sql, 1)
	if len(first) == 0 || (first[0] != "SELECT" && first[0] != "WITH" && first[0] != "TABLE") {
		return nil, notATable
	}
	oid, reason := singleTable(origins)
	if reason != "" {
		return nil, reason
	}
	tokens := sqlTokens(sql)
	// The row description of a UNION names the first branch's table, but
	// the rows may come from any branch.
	if hasUnion(tokens) {
		return nil, severalQs
	}
	if joinsTablesIn(tokens) {
		return nil, joinsTables
	}
	meta := s.tableMeta(oid)
	if meta == nil {
		return nil, keyUnreadMsg
	}
	return targetFor(meta, oid, origins)
}

// tableMeta returns the catalog data of one table, cached. One round trip
// on a miss; inside a transaction it runs under a savepoint so a failure
// cannot abort it.
func (s *Session) tableMeta(oid uint32) *tableMeta {
	if m := s.tables[oid]; m != nil {
		return m
	}
	query := tableMetaSQL(oid)
	inTx := s.TxState().InTransaction
	sql := query
	if inTx {
		sql = "SAVEPOINT lq_edit_meta; " + query + "; RELEASE SAVEPOINT lq_edit_meta"
	}
	results, err := s.conn.Exec(context.Background(), sql).ReadAll()
	if err != nil {
		if inTx && !s.isClosed() {
			_ = s.simple("ROLLBACK TO SAVEPOINT lq_edit_meta; RELEASE SAVEPOINT lq_edit_meta")
		}
		return nil
	}
	var rows [][]*string
	for _, r := range results {
		rows = append(rows, textValues(r.Rows)...)
	}
	meta := parseTableMeta(rows)
	if meta == nil {
		return nil
	}
	if len(s.tables) >= 256 {
		clear(s.tables)
	}
	s.tables[oid] = meta
	return meta
}

// ApplyChanges runs the grid edits as one unit. With autocommit they
// commit together or not at all. Inside an open transaction they run under
// a savepoint, so a failure undoes only this batch and the transaction
// stays usable. In manual mode without a transaction, one is opened and
// left open.
func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	changes := make([]*builtChange, len(req.Changes))
	for i, c := range req.Changes {
		built, err := buildChange(&req.Target, c)
		if err != nil {
			return nil, err
		}
		changes[i] = built
	}
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()

	started := time.Now()
	state := s.TxState()
	manual := !state.Autocommit || state.InTransaction
	opened := !state.InTransaction

	open := "SAVEPOINT lq_apply"
	if opened {
		open = "BEGIN"
	}
	if err := s.simple(open); err != nil {
		return nil, err
	}
	if manual && opened {
		s.setInTransaction(true)
	}

	result, err := s.runChanges(changes)
	if err == nil {
		end := ""
		switch {
		case !opened:
			end = "RELEASE SAVEPOINT lq_apply"
		case !manual:
			end = "COMMIT"
		}
		if end != "" {
			if e := s.simple(end); e != nil {
				if end == "COMMIT" {
					// A failed COMMIT ends the transaction anyway.
					return nil, e
				}
				err = e
			}
		}
	}
	if err != nil {
		// Undo only this batch inside an existing transaction; if that
		// fails too, end the transaction.
		kept := !opened && !s.isClosed() &&
			s.simple("ROLLBACK TO SAVEPOINT lq_apply; RELEASE SAVEPOINT lq_apply") == nil
		if !kept {
			if !s.isClosed() {
				_ = s.simple("ROLLBACK")
			}
			s.setInTransaction(false)
			clear(s.tables)
		}
		if ctx.Err() != nil && apperr.From(err).Kind == apperr.Connection {
			return nil, apperr.CancelledErr()
		}
		return nil, err
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.InTransaction = s.TxState().InTransaction
	return result, nil
}

// runChanges runs the statements in order, inside the caller's
// transaction. Parameters go in text format, so the server parses them
// with the input function of each column's type.
func (s *Session) runChanges(changes []*builtChange) (*model.ApplyResult, error) {
	result := &model.ApplyResult{}
	for i, change := range changes {
		if change == nil {
			continue
		}
		row := i + 1
		params := make([][]byte, len(change.params))
		for j, p := range change.params {
			if p != nil {
				params[j] = []byte(*p)
			}
		}
		res := s.conn.ExecParams(context.Background(), change.sql, params, nil, nil, nil).Read()
		if res.Err != nil {
			err := apperr.From(s.mapErr(res.Err))
			if err.Kind == apperr.Database {
				e := *err
				e.Message = "Row " + strconv.Itoa(row) + " was not saved: " + e.Message
				e.Position = nil
				return nil, &e
			}
			return nil, err
		}
		affected := res.CommandTag.RowsAffected()
		if change.kind == changeInsert {
			result.Inserted += uint64(affected)
			continue
		}
		if affected != 1 {
			msg := "Row " + strconv.Itoa(row) + " was not saved: " + strconv.FormatInt(affected, 10) +
				" rows matched its key"
			if affected == 0 {
				msg += " (changed or removed by someone else)."
			} else {
				msg += "."
			}
			return nil, apperr.New(apperr.Database, msg)
		}
		if change.kind == changeUpdate {
			result.Updated++
		} else {
			result.Deleted++
		}
	}
	return result, nil
}

// Close closes the connection; a running call is interrupted.
func (s *Session) Close() error {
	if !s.mu.TryLock() {
		_ = s.conn.Conn().Close()
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.conn.Close(ctx)
}
