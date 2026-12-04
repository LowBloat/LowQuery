// Package sqlserver is the SQL Server and Azure SQL session, over TDS with
// go-mssqldb.
//
//   - Each call is sent as one SQL batch on a single connection, so
//     temporary tables, USE and SET options persist across calls, as in
//     SSMS. The interface splits scripts on GO.
//   - Plain SELECT batches are limited by the server with SET ROWCOUNT;
//     everything else stops keeping rows at the limit.
//   - Manual commit uses SET IMPLICIT_TRANSACTIONS ON; @@TRANCOUNT is read
//     after every call, so the transaction flag is what the server reports.
//   - Cancel sends a TDS attention to the running batch (through the call's
//     context). When the server does not acknowledge it, the connection is
//     reopened.
//   - PRINT and low-severity RAISERROR messages are returned as notices.
//     rowsAffected is ROWCOUNT_BIG() of the batch's last statement.
//   - Grid editing: plain queries are described by the server
//     (sys.dm_exec_describe_first_result_set in browse mode) together with
//     the unique keys of the source table, in one extra call. Edits are
//     applied with sp_executesql and explicit, style-fixed conversions.
package sqlserver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/integratedauth"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

// connectTimeout bounds the TCP connection and the login handshake.
const connectTimeout = 15 * time.Second

const (
	// Login failed (bad user or password, or an account without access).
	loginFailed = 18456
	// Cannot open the database requested by the login.
	cannotOpenDatabase = 4060
)

const lostMessage = "The connection to the server was lost. Reconnect to continue."

// sqlLogin is the integrated authentication provider that declines, so the
// driver signs in with the user and password (go-mssqldb would otherwise
// try the Windows account when the user is empty or has a domain).
const sqlLogin = "lowquery-sql-login"

func init() {
	_ = integratedauth.SetIntegratedAuthenticationProvider(sqlLogin,
		integratedauth.ProviderFunc(func(msdsn.Config) (integratedauth.IntegratedAuthenticator, error) {
			return nil, nil
		}))
}

// Session is one SQL Server connection.
type Session struct {
	// lock serializes every call except Cancel.
	lock     chan struct{}
	conn     *mssql.Conn
	live     atomic.Pointer[mssql.Conn]
	endpoint *endpoint
	closed   bool
	broken   atomic.Bool

	stopMu sync.Mutex
	stop   context.CancelFunc

	stateMu sync.Mutex
	state   model.TxState

	serverVersion string
	currentUser   *string
	currentSchema *string
}

var _ drivers.Session = (*Session)(nil)

// Connect opens a session. password nil means none (Windows
// authentication).
func Connect(ctx context.Context, profile model.ConnectionProfile, password *string) (*Session, error) {
	ep, conn, err := connectEndpoint(ctx, profile, password)
	if err != nil {
		return nil, err
	}
	rows, err := fetch(ctx, conn,
		`SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(128)),
                CAST(SERVERPROPERTY('EngineEdition') AS int), SUSER_SNAME(), SCHEMA_NAME()`)
	if err != nil {
		_ = conn.Close()
		return nil, connectionError(ctx, err)
	}
	var row []*string
	if len(rows) > 0 {
		row = rows[0]
	}
	edition, _ := strconv.ParseInt(cellText(row, 1), 10, 64)
	s := &Session{
		lock:          make(chan struct{}, 1),
		conn:          conn,
		endpoint:      ep,
		state:         model.TxState{Autocommit: true},
		serverVersion: serverLabel(cellText(row, 0), edition),
		currentUser:   cell(row, 2),
		currentSchema: cell(row, 3),
	}
	s.live.Store(conn)
	return s, nil
}

func serverLabel(version string, engineEdition int64) string {
	switch engineEdition {
	// 5: Azure SQL Database, 8: Azure SQL Managed Instance.
	case 5, 8:
		return "Azure SQL " + version
	}
	return "SQL Server " + version
}

// endpoint opens connections with the settings of a profile; the session
// keeps it to reopen the connection when a cancel is not acknowledged.
type endpoint struct {
	connector *mssql.Connector
	dialer    *handshakeDialer
}

// connectEndpoint opens the first connection. With sslmode prefer, a server
// without encryption support is retried with only the login encrypted.
func connectEndpoint(ctx context.Context, profile model.ConnectionProfile, password *string) (*endpoint, *mssql.Conn, error) {
	mode := profile.SslMode
	for {
		ep, err := newEndpoint(profile, password, mode)
		if err != nil {
			return nil, nil, err
		}
		conn, err := ep.open(ctx)
		if err == nil {
			return ep, conn, nil
		}
		if (mode == model.SslPrefer || mode == "") && strings.Contains(err.Error(), "server does not support encryption") {
			mode = model.SslDisable
			continue
		}
		return nil, nil, connectionError(ctx, err)
	}
}

func newEndpoint(profile model.ConnectionProfile, password *string, mode model.SslMode) (*endpoint, error) {
	dsn, err := buildDSN(profile, password, mode)
	if err != nil {
		return nil, err
	}
	// A driver of our own, so the global one keeps its settings.
	connector, err := (&mssql.Driver{}).OpenConnector(dsn)
	if err != nil {
		return nil, apperr.Invalidf("%v", err)
	}
	c, ok := connector.(*mssql.Connector)
	if !ok {
		return nil, apperr.Internalf("unexpected connector type")
	}
	d := &handshakeDialer{}
	c.Dialer = d
	return &endpoint{connector: c, dialer: d}, nil
}

// buildDSN writes the connection URL of a profile.
func buildDSN(profile model.ConnectionProfile, password *string, mode model.SslMode) (string, error) {
	host := strings.TrimSpace(profile.Host)
	instance := strings.TrimSpace(profile.Instance)
	port := profile.Port
	if port == 0 {
		port = 1433
	}
	u := &url.URL{Scheme: "sqlserver"}
	// With a named instance, the default port means "ask SQL Browser".
	if instance != "" && (profile.Port == 0 || profile.Port == 1433) {
		u.Host = host
		if strings.Contains(host, ":") {
			u.Host = "[" + host + "]"
		}
	} else {
		u.Host = net.JoinHostPort(host, strconv.Itoa(int(port)))
	}
	if instance != "" {
		u.Path = "/" + instance
	}
	q := url.Values{}
	if profile.WindowsAuth {
		if runtime.GOOS != "windows" {
			return "", apperr.Invalidf("Windows authentication is only available when LowQuery runs on Windows.")
		}
		q.Set("authenticator", "winsspi")
	} else {
		pw := ""
		if password != nil {
			pw = *password
		}
		u.User = url.UserPassword(strings.TrimSpace(profile.User), pw)
		q.Set("authenticator", sqlLogin)
	}
	if db := strings.TrimSpace(profile.Database); db != "" {
		q.Set("database", db)
	}
	q.Set("app name", "LowQuery")
	q.Set("dial timeout", strconv.Itoa(int(connectTimeout/time.Second)))
	encrypt, trust := encryption(mode)
	q.Set("encrypt", encrypt)
	q.Set("TrustServerCertificate", trust)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// encryption maps sslmode to go-mssqldb's encrypt and
// TrustServerCertificate: disable encrypts only the login packet, as SSMS
// does with Encrypt=false; prefer and require encrypt everything without
// validating the certificate; verify-full validates it.
func encryption(mode model.SslMode) (encrypt, trust string) {
	switch mode {
	case model.SslDisable:
		return "false", "true"
	case model.SslVerifyFull:
		return "true", "false"
	}
	return "true", "true"
}

// handshakeDialer opens TCP connections with a deadline that bounds the
// login handshake; open clears it once the login is done.
type handshakeDialer struct {
	mu   sync.Mutex
	last net.Conn
}

func (d *handshakeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	nd := net.Dialer{KeepAlive: 30 * time.Second}
	c, err := nd.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(network, "tcp") {
		_ = c.SetDeadline(time.Now().Add(connectTimeout))
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		d.mu.Lock()
		d.last = c
		d.mu.Unlock()
	}
	return c, nil
}

func (d *handshakeDialer) clearDeadline() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.last != nil {
		_ = d.last.SetDeadline(time.Time{})
		d.last = nil
	}
}

// open connects and applies the session defaults.
func (e *endpoint) open(ctx context.Context) (*mssql.Conn, error) {
	dc, err := e.connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	conn, ok := dc.(*mssql.Conn)
	if !ok {
		_ = dc.Close()
		return nil, errors.New("unexpected connection type")
	}
	e.dialer.clearDeadline()
	if _, err := fetch(ctx, conn, "SET TEXTSIZE 2147483647; SET IMPLICIT_TRANSACTIONS OFF; SELECT 1"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (s *Session) Engine() model.Engine   { return model.SQLServer }
func (s *Session) ServerVersion() string  { return s.serverVersion }
func (s *Session) CurrentUser() *string   { return s.currentUser }
func (s *Session) CurrentSchema() *string { return s.currentSchema }

func (s *Session) TxState() model.TxState {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.state
}

func (s *Session) setInTransaction(on bool) {
	s.stateMu.Lock()
	s.state.InTransaction = on
	s.stateMu.Unlock()
}

// acquire takes the session lock and arms the context of the call, which
// Cancel or ctx stop. release clears both.
func (s *Session) acquire(ctx context.Context) (context.Context, func(), error) {
	if ctx.Err() != nil {
		return nil, nil, apperr.CancelledErr()
	}
	if s.broken.Load() {
		return nil, nil, apperr.New(apperr.Connection, lostMessage)
	}
	select {
	case s.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, apperr.CancelledErr()
	}
	if s.closed {
		<-s.lock
		return nil, nil, apperr.New(apperr.Connection, "The connection is closed.")
	}
	if s.broken.Load() {
		<-s.lock
		return nil, nil, apperr.New(apperr.Connection, lostMessage)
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

// Cancel interrupts the running call, if any: the driver sends a TDS
// attention. It may be called from any goroutine.
func (s *Session) Cancel(context.Context) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	return nil
}

// Close closes the connection; a running call is cancelled first.
func (s *Session) Close() error {
	_ = s.Cancel(context.Background())
	select {
	case s.lock <- struct{}{}:
	case <-time.After(5 * time.Second):
		// The call did not stop: closing the socket ends it.
		if c := s.live.Load(); c != nil {
			_ = c.Close()
		}
		s.lock <- struct{}{}
	}
	defer func() { <-s.lock }()
	if s.closed {
		return nil
	}
	s.closed = true
	_ = s.conn.Close()
	return nil
}

// fail maps the error of a call and marks the session unusable when the
// stream broke.
func (s *Session) fail(err error, sql string, withSQL bool) *apperr.Error {
	if !s.conn.IsValid() || (!isServerError(err) && !isCancel(err) && !errors.Is(err, errStopped)) {
		s.broken.Store(true)
	}
	return mapError(err, sql, withSQL)
}

// callErr maps the error of a call other than Execute: a cancelled call
// reports Cancelled.
func (s *Session) callErr(err error) *apperr.Error {
	if isCancel(err) || errors.Is(err, errStopped) {
		if !s.conn.IsValid() {
			s.broken.Store(true)
		}
		return apperr.CancelledErr()
	}
	return s.fail(err, "", false)
}

func doomed() *apperr.Error {
	return apperr.New(apperr.Database, "The transaction cannot be committed (an error doomed it). Roll it back.")
}

// batch is the first result set of a batch.
type batch struct {
	columns   []model.ColumnInfo
	rows      []model.Row
	truncated bool
	notices   []string
}

// readBatch runs the batch and keeps the first result set, up to maxRows
// rows. The rest of the response is read and discarded so the connection
// stays in sync.
func readBatch(ctx context.Context, conn *mssql.Conn, sql string, maxRows int) (*batch, error) {
	out := &batch{}
	var cols []column
	limit := drivers.BinaryLimit(ctx, binaryPreviewBytes)
	notices, err := query(ctx, conn, sql, nil, queryHandler{
		columns: func(set int, c []column) bool {
			if set == 0 {
				cols = c
				out.columns = make([]model.ColumnInfo, len(c))
				for i, col := range c {
					out.columns[i] = col.info()
				}
				out.rows = []model.Row{}
			}
			return true
		},
		row: func(set int, values []driver.Value) bool {
			if set != 0 {
				return true
			}
			if maxRows > 0 && len(out.rows) >= maxRows {
				out.truncated = true
				return true
			}
			row := make(model.Row, len(values))
			for i, v := range values {
				row[i] = formatValue(cols[i], v, limit)
			}
			out.rows = append(out.rows, row)
			return true
		},
	})
	out.notices = notices
	return out, err
}

// after is what the server reports after a batch.
type after struct {
	rowcount  uint64
	trancount int64
	xactState int64
	// Whether the values were read (false after a broken connection).
	collected bool
}

func parseAfter(rows [][]*string) after {
	n := intAt(rows, 0)
	if n < 0 {
		n = 0
	}
	return after{rowcount: uint64(n), trancount: intAt(rows, 1), xactState: intAt(rows, 2), collected: true}
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	limited := req.MaxRows > 0 && rowLimitApplies(req.SQL)
	text := req.SQL
	if limited {
		// Same line as the statement, so error line numbers do not shift.
		text = fmt.Sprintf("SET ROWCOUNT %d; %s", req.MaxRows+1, req.SQL)
	}

	started := time.Now()
	out, runErr := readBatch(opCtx, s.conn, text, req.MaxRows)
	elapsed := uint64(time.Since(started).Milliseconds())

	var outcome *apperr.Error
	if runErr != nil {
		if opCtx.Err() != nil && !isServerError(runErr) {
			outcome = s.cancelled(runErr)
		} else {
			outcome = s.fail(runErr, req.SQL, true)
		}
	}

	// Row count, transaction state, and the ROWCOUNT reset in one trip. The
	// rest of the call is not cancellable, as the batch already ended.
	var state after
	if !s.broken.Load() {
		sql := "SELECT ROWCOUNT_BIG(), @@TRANCOUNT, XACT_STATE();"
		if limited {
			sql += " SET ROWCOUNT 0;"
		}
		rows, err := fetch(context.Background(), s.conn, sql)
		if err != nil {
			e := s.fail(err, "", false)
			if outcome == nil {
				return nil, e
			}
			// Keep the original error, but say why the session broke.
			if s.broken.Load() && outcome.Detail == "" {
				o := *outcome
				o.Detail = e.Message
				return nil, &o
			}
		} else {
			state = parseAfter(rows)
		}
	}
	// Whether the grid may edit the rows, while the connection is held.
	var target *model.EditTarget
	var reason string
	detected := false
	if outcome == nil && out.columns != nil && state.collected {
		target, reason = s.detectEdit(req.SQL, len(out.columns), state)
		detected = true
	}

	if state.collected {
		s.setInTransaction(state.trancount > 0)
	}
	if outcome != nil {
		return nil, outcome
	}

	result := &model.ExecResult{
		Columns:       out.columns,
		Rows:          out.rows,
		Truncated:     out.truncated,
		ElapsedMs:     elapsed,
		Notices:       out.notices,
		InTransaction: s.TxState().InTransaction,
	}
	countsRows := false
	if first := drivers.FirstKeywords(req.SQL, 1); len(first) > 0 {
		switch first[0] {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "BULK":
			countsRows = true
		case "SELECT", "WITH":
			// SELECT ... INTO and WITH ... <DML> return no result set.
			countsRows = out.columns == nil
		}
	}
	if countsRows {
		n := state.rowcount
		result.RowsAffected = &n
	}
	if state.xactState == -1 {
		result.Notices = append(result.Notices, "The transaction can no longer be committed; roll it back.")
	}
	if detected {
		if target != nil {
			result.Editable = target
		} else {
			result.ReadOnlyReason = &reason
		}
	}
	result.Normalize()
	return result, nil
}

// cancelled is the error of a cancelled Execute. When the server did not
// acknowledge the attention, the connection is reopened: its responses
// could no longer be matched to the requests.
func (s *Session) cancelled(runErr error) *apperr.Error {
	if isCancel(runErr) && s.conn.IsValid() {
		return apperr.New(apperr.Cancelled, "The statement was cancelled.")
	}
	if err := s.reopen(); err != nil {
		s.broken.Store(true)
		e := apperr.New(apperr.Cancelled,
			"The statement was cancelled, but the connection could not be reopened. Reconnect to continue.")
		e.Detail = apperr.From(err).Message
		return e
	}
	e := apperr.New(apperr.Cancelled, "The statement was cancelled.")
	e.Detail = "LowQuery reopened the connection to finish the cancel: temporary tables, session settings and uncommitted work of this tab were discarded."
	return e
}

// reopen replaces the connection with a new one, keeping the autocommit
// mode.
func (s *Session) reopen() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*connectTimeout)
	defer cancel()
	fresh, err := s.endpoint.open(ctx)
	if err != nil {
		return connectionError(ctx, err)
	}
	if !s.TxState().Autocommit {
		if _, err := fetch(ctx, fresh, "SET IMPLICIT_TRANSACTIONS ON; SELECT 1"); err != nil {
			_ = fresh.Close()
			return connectionError(ctx, err)
		}
	}
	_ = s.conn.Close()
	s.conn = fresh
	s.live.Store(fresh)
	s.setInTransaction(false)
	return nil
}

func (s *Session) SetAutocommit(ctx context.Context, on bool) (model.TxState, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return s.TxState(), err
	}
	defer release()
	sql := "SET IMPLICIT_TRANSACTIONS ON; SELECT @@TRANCOUNT"
	if on {
		// Turning autocommit back on commits pending work, like JDBC.
		sql = `WHILE @@TRANCOUNT > 0 AND XACT_STATE() = 1 COMMIT TRAN;
             IF @@TRANCOUNT = 0 SET IMPLICIT_TRANSACTIONS OFF;
             SELECT @@TRANCOUNT`
	}
	rows, err := fetch(opCtx, s.conn, sql)
	if err != nil {
		return s.TxState(), s.callErr(err)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.InTransaction = intAt(rows, 0) > 0
	if on && s.state.InTransaction {
		return s.state, doomed()
	}
	s.state.Autocommit = on
	return s.state, nil
}

func (s *Session) EndTransaction(ctx context.Context, commit bool) (model.TxState, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return s.TxState(), err
	}
	defer release()
	sql := "IF @@TRANCOUNT > 0 ROLLBACK TRAN; SELECT @@TRANCOUNT"
	if commit {
		// Nested BEGIN TRAN needs one COMMIT per level. A doomed
		// transaction cannot commit, and COMMIT would fail in a loop.
		sql = "WHILE @@TRANCOUNT > 0 AND XACT_STATE() = 1 COMMIT TRAN; SELECT @@TRANCOUNT"
	}
	rows, err := fetch(opCtx, s.conn, sql)
	if err != nil {
		return s.TxState(), s.callErr(err)
	}
	s.setInTransaction(intAt(rows, 0) > 0)
	if s.TxState().InTransaction {
		return s.TxState(), doomed()
	}
	return s.TxState(), nil
}

// metadata runs a catalog query. In manual-commit mode a SELECT opens an
// implicit transaction, so one opened only by this query is ended right
// away.
func (s *Session) metadata(ctx context.Context, sql string) ([][]*string, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if st := s.TxState(); !st.Autocommit && !st.InTransaction {
		sql += ";\nIF @@TRANCOUNT > 0 COMMIT TRAN;"
	}
	rows, err := fetch(opCtx, s.conn, sql)
	if err != nil {
		return nil, s.callErr(err)
	}
	return rows, nil
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	// Fixed database-role schemas (db_owner...) only show up when they
	// hold objects; system schemas go last.
	rows, err := s.metadata(ctx, `SELECT s.name FROM sys.schemas s
                 WHERE s.schema_id NOT BETWEEN 16384 AND 16399
                    OR EXISTS (SELECT 1 FROM sys.objects o WHERE o.schema_id = s.schema_id)
                 ORDER BY CASE WHEN s.name = SCHEMA_NAME() THEN 0
                               WHEN s.name IN ('sys', 'INFORMATION_SCHEMA', 'guest')
                                 OR s.schema_id BETWEEN 16384 AND 16399 THEN 2
                               ELSE 1 END, s.name`)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if v := cell(r, 0); v != nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	sch := nstr(schema)
	rows, err := s.metadata(ctx, `SELECT name, kind FROM (
                   SELECT o.name,
                          CASE o.type WHEN 'U' THEN 'table' WHEN 'V' THEN 'view'
                               WHEN 'SO' THEN 'sequence' WHEN 'SN' THEN 'synonym'
                               WHEN 'P' THEN 'procedure' WHEN 'PC' THEN 'procedure'
                               WHEN 'X' THEN 'procedure' ELSE 'function' END AS kind
                   FROM sys.all_objects o
                   WHERE o.schema_id = SCHEMA_ID(`+sch+`)
                     AND o.type IN ('U','V','SO','SN','P','PC','X','FN','IF','TF','FS','FT')
                     AND (o.is_ms_shipped = 0 OR `+sch+` IN (N'sys', N'INFORMATION_SCHEMA'))
                   UNION ALL
                   SELECT t.name, 'type' FROM sys.types t
                   WHERE t.is_user_defined = 1 AND t.schema_id = SCHEMA_ID(`+sch+`)
                 ) x
                 ORDER BY kind, name`)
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
	rows, err := s.metadata(ctx, `SELECT c.name, `+columnType+`,
                        c.is_nullable,
                        CAST(CASE WHEN EXISTS (
                          SELECT 1 FROM sys.indexes i
                          JOIN sys.index_columns ic ON ic.object_id = i.object_id
                           AND ic.index_id = i.index_id
                          WHERE i.object_id = c.object_id AND i.is_primary_key = 1
                            AND ic.column_id = c.column_id) THEN 1 ELSE 0 END AS bit),
                        OBJECT_DEFINITION(c.default_object_id)
                 FROM sys.all_columns c
                 JOIN sys.types t ON t.user_type_id = c.user_type_id
                 WHERE c.object_id = `+objectID(schema, table)+`
                 ORDER BY c.column_id`)
	if err != nil {
		return nil, err
	}
	out := make([]model.DbColumn, len(rows))
	for i, r := range rows {
		out[i] = model.DbColumn{
			Name:         cellText(r, 0),
			TypeName:     cellText(r, 1),
			Nullable:     cellText(r, 2) == "true",
			PrimaryKey:   cellText(r, 3) == "true",
			DefaultValue: cell(r, 4),
		}
	}
	return out, nil
}

// Stream reads the first result set of a batch as the server sends it.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	limit := drivers.BinaryLimit(drivers.WithFullValues(opCtx), binaryPreviewBytes)
	send := func(ev drivers.StreamEvent) bool {
		select {
		case sink <- ev:
			return true
		case <-opCtx.Done():
			return false
		}
	}
	var total uint64
	var cols []column
	rows := make([]model.Row, 0, drivers.StreamBatch)
	_, err = query(opCtx, s.conn, sql, nil, queryHandler{
		columns: func(set int, c []column) bool {
			if set != 0 {
				return true
			}
			cols = c
			infos := make([]model.ColumnInfo, len(c))
			for i, col := range c {
				infos[i] = col.info()
			}
			return send(drivers.StreamEvent{Columns: infos})
		},
		row: func(set int, values []driver.Value) bool {
			if set != 0 {
				return true
			}
			row := make(model.Row, len(values))
			for i, v := range values {
				row[i] = formatValue(cols[i], v, limit)
			}
			rows = append(rows, row)
			total++
			if len(rows) == drivers.StreamBatch {
				full := rows
				rows = make([]model.Row, 0, drivers.StreamBatch)
				return send(drivers.StreamEvent{Rows: full})
			}
			return true
		},
	})
	if err != nil {
		if isCancel(err) || errors.Is(err, errStopped) {
			return total, s.callErr(err)
		}
		return total, s.fail(err, sql, true)
	}
	if len(rows) > 0 && !send(drivers.StreamEvent{Rows: rows}) {
		return total, apperr.CancelledErr()
	}
	return total, nil
}

func connectionError(ctx context.Context, err error) *apperr.Error {
	if ctx.Err() != nil && !isServerError(err) {
		return apperr.CancelledErr()
	}
	e := mapError(err, "", false)
	if e.Kind != apperr.Invalid {
		e.Kind = apperr.Connection
	}
	return e
}

// mapError turns driver errors into the app error: server errors keep the
// SSMS-style code and the line.
func mapError(err error, sql string, withSQL bool) *apperr.Error {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	var e mssql.Error
	if errors.As(err, &e) {
		first := e
		if len(e.All) > 0 {
			first = e.All[0]
		}
		message := strings.TrimPrefix(first.Message, "login error: ")
		return serverError(first.Number, first.Class, first.State, message, first.ProcName, first.LineNo, sql, withSQL)
	}
	if isCancel(err) {
		return apperr.CancelledErr()
	}
	var se mssql.StreamError
	if errors.As(err, &se) {
		return apperr.Connectionf("Protocol error: %v", se.InnerError)
	}
	if closedConnection(err) {
		return apperr.New(apperr.Connection, "The connection to the server was closed.")
	}
	return apperr.New(apperr.Connection, err.Error())
}

// closedConnection says whether err means the server closed the connection.
func closedConnection(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// WSAECONNABORTED and WSAECONNRESET.
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == 10053 || errno == 10054)
}

// serverError builds the error with the SSMS-style code
// (Msg 208, Level 16, State 1) and the start of the reported line as
// position.
func serverError(number int32, class, state uint8, message, procedure string, line int32, sql string, withSQL bool) *apperr.Error {
	e := &apperr.Error{
		Kind:    apperr.Database,
		Message: strings.TrimRightFunc(message, unicode.IsSpace),
		Code:    fmt.Sprintf("Msg %d, Level %d, State %d", number, class, state),
	}
	if procedure == "" {
		if line > 0 {
			e.Detail = fmt.Sprintf("Line %d", line)
		}
		if withSQL {
			if pos, ok := lineStart(sql, int(line)); ok {
				e.Position = &pos
			}
		}
	} else {
		e.Detail = fmt.Sprintf("Procedure %s, Line %d", procedure, line)
	}
	if number == loginFailed || number == cannotOpenDatabase || class >= 20 {
		e.Kind = apperr.Connection
	}
	return e
}

// lineStart is the 0-based character offset where the given 1-based line
// starts.
func lineStart(sql string, line int) (int, bool) {
	if line <= 0 {
		return 0, false
	}
	if line == 1 {
		return 0, true
	}
	current := 1
	pos := 0
	for _, c := range sql {
		if c == '\n' {
			current++
			if current == line {
				return pos + 1, true
			}
		}
		pos++
	}
	return 0, false
}

// rowLimitApplies: SET ROWCOUNT also limits INSERT/UPDATE/DELETE and
// SELECT ... INTO, so it is only used when the batch is made of plain
// queries: it starts with SELECT (or a CTE) and no reserved word that
// writes or controls flow appears outside literals and comments.
func rowLimitApplies(sql string) bool {
	first := drivers.FirstKeywords(sql, 1)
	if len(first) == 0 || (first[0] != "SELECT" && first[0] != "WITH") {
		return false
	}
	for _, w := range sqlWords(sql) {
		switch w {
		case "INTO", "INSERT", "UPDATE", "DELETE", "MERGE", "EXEC", "EXECUTE", "SET", "DECLARE",
			"CREATE", "ALTER", "DROP", "TRUNCATE", "BEGIN", "COMMIT", "ROLLBACK", "SAVE", "USE", "IF",
			"WHILE", "BULK", "DBCC", "OPEN", "CLOSE", "DEALLOCATE", "GRANT", "REVOKE", "DENY",
			"BACKUP", "RESTORE":
			return false
		}
	}
	return true
}

// sqlWords returns the uppercased words of a T-SQL text, skipping string
// literals, quoted identifiers ("x", [x]) and comments (--, nested /* */).
func sqlWords(sql string) []string {
	chars := []rune(sql)
	var words []string
	at := func(i int) rune {
		if i < len(chars) {
			return chars[i]
		}
		return 0
	}
	// closing skips to after the closing char; a doubled one is an escape.
	closing := func(i int, end rune) int {
		for i < len(chars) {
			if chars[i] == end {
				if at(i+1) == end {
					i += 2
					continue
				}
				return i + 1
			}
			i++
		}
		return i
	}
	isWordStart := func(c rune) bool { return unicode.IsLetter(c) || c == '_' || c == '@' || c == '#' }
	isWordPart := func(c rune) bool {
		return unicode.IsLetter(c) || unicode.IsNumber(c) || c == '_' || c == '@' || c == '#' || c == '$'
	}
	i := 0
	for i < len(chars) {
		c := chars[i]
		switch {
		case c == '\'':
			i = closing(i+1, '\'')
		case c == '"':
			i = closing(i+1, '"')
		case c == '[':
			i = closing(i+1, ']')
		case c == '-' && at(i+1) == '-':
			for i < len(chars) && chars[i] != '\n' {
				i++
			}
		case c == '/' && at(i+1) == '*':
			depth := 0
			for i < len(chars) {
				if chars[i] == '/' && at(i+1) == '*' {
					depth++
					i += 2
				} else if chars[i] == '*' && at(i+1) == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case isWordStart(c):
			start := i
			for i < len(chars) && isWordPart(chars[i]) {
				i++
			}
			word := string(chars[start:i])
			// N'...' is a Unicode literal, not the word N.
			if !(strings.EqualFold(word, "N") && at(i) == '\'') {
				words = append(words, strings.ToUpper(word))
			}
		default:
			i++
		}
	}
	return words
}

// columnType is a column's type as DDL writes it, for
// sys.columns c JOIN sys.types t.
const columnType = `CASE WHEN t.is_user_defined = 1 THEN t.name
         WHEN t.name IN ('varchar', 'char', 'varbinary', 'binary')
           THEN t.name + '(' + CASE WHEN c.max_length = -1 THEN 'max'
                ELSE CAST(c.max_length AS varchar(10)) END + ')'
         WHEN t.name IN ('nvarchar', 'nchar')
           THEN t.name + '(' + CASE WHEN c.max_length = -1 THEN 'max'
                ELSE CAST(c.max_length / 2 AS varchar(10)) END + ')'
         WHEN t.name IN ('decimal', 'numeric')
           THEN t.name + '(' + CAST(c.precision AS varchar(10)) + ','
                + CAST(c.scale AS varchar(10)) + ')'
         WHEN t.name IN ('datetime2', 'time', 'datetimeoffset')
           THEN t.name + '(' + CAST(c.scale AS varchar(10)) + ')'
         ELSE t.name END`

// objectID is the OBJECT_ID of schema.name, as an expression.
func objectID(schema, name string) string {
	return "OBJECT_ID(QUOTENAME(" + nstr(schema) + ") + N'.' + QUOTENAME(" + nstr(name) + "))"
}

// nstr is a T-SQL Unicode string literal.
func nstr(s string) string {
	return "N'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// quoteIdent is a bracket-quoted identifier.
func quoteIdent(name string) string {
	return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
}

func qualified(schema *string, table string) string {
	if schema != nil && *schema != "" {
		return quoteIdent(*schema) + "." + quoteIdent(table)
	}
	return quoteIdent(table)
}
