// Package mysql is the MySQL and MariaDB session.
//
//   - go-sql-driver opens the connection (dial, TLS, authentication); the
//     session then speaks the command phase itself (wire.go), because the
//     driver does not expose column origins, status flags or warning counts.
//   - Statements run through the text protocol: the server formats every
//     value itself, so DECIMAL, DATETIME(6), zero dates and BIGINT UNSIGNED
//     arrive exactly as the server prints them.
//   - Statements that return rows run with sql_select_limit set to the row
//     limit + 1, so the server stops sending rows at the limit; it is
//     restored right after.
//   - The transaction state comes from the server status flags
//     (SERVER_STATUS_IN_TRANS, SERVER_STATUS_AUTOCOMMIT).
//   - Warnings are read with SHOW WARNINGS when the statement reports any.
//   - Cancel sends KILL QUERY over a separate short-lived connection.
//   - Grid editing: see edit.go.
package mysql

import (
	"context"
	"crypto/tls"
	"database/sql/driver"
	"errors"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	connectTimeout = 15 * time.Second
	// cancelGrace is how long a cancelled call waits for the server to stop
	// before the connection is cut.
	cancelGrace   = 15 * time.Second
	closedMessage = "The connection to the server was closed."
)

// Session is one MySQL or MariaDB connection.
type Session struct {
	// mu serializes every call except Cancel.
	mu sync.Mutex
	w  *wire
	// The driver's connection, kept to close it.
	dc driver.Conn
	// Opens the connections that send KILL QUERY.
	connector    driver.Connector
	connectionID uint64

	busy            atomic.Bool
	cancelRequested atomic.Bool

	stateMu sync.Mutex
	state   model.TxState

	// Catalog data per (schema, table) for grid editing; cleared by DDL.
	catalog map[[2]string]*tableInfo

	engine        model.Engine
	serverVersion string
	currentUser   *string
	currentSchema *string
}

var _ drivers.Session = (*Session)(nil)

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, profile model.ConnectionProfile, password *string) (*Session, error) {
	host := strings.TrimSpace(profile.Host)
	port := profile.Port
	if port == 0 {
		port = 3306
	}
	cfg := gomysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, strconv.Itoa(int(port)))
	cfg.User = strings.TrimSpace(profile.User)
	if password != nil {
		cfg.Passwd = *password
	}
	cfg.DBName = strings.TrimSpace(profile.Database)
	cfg.MultiStatements = true
	cfg.CheckConnLiveness = false
	cfg.ConnectionAttributes = "program_name:LowQuery"
	cfg.Logger = &gomysql.NopLogger{}
	cfg.Timeout = connectTimeout
	dialer := &net.Dialer{KeepAlive: 60 * time.Second}
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, addr)
	}

	dc, connector, err := openTLS(ctx, cfg, profile.SslMode, host)
	if err != nil {
		return nil, apperr.From(err)
	}
	w, err := takeOver(dc)
	if err != nil {
		_ = dc.Close()
		return nil, err
	}
	s := &Session{
		w:         w,
		dc:        dc,
		connector: connector,
		state:     model.TxState{Autocommit: true},
		catalog:   map[[2]string]*tableInfo{},
		engine:    profile.Engine,
	}
	sets, err := w.textRows("SELECT VERSION(), CURRENT_USER(), DATABASE(), CONNECTION_ID()")
	if err != nil {
		_ = dc.Close()
		e := *mapError(err)
		e.Kind = apperr.Connection
		return nil, &e
	}
	var row []*string
	if len(sets) > 0 && len(sets[0]) > 0 {
		row = sets[0][0]
	}
	s.serverVersion = productVersion(cellText(row, 0))
	if len(row) > 1 {
		s.currentUser = row[1]
	}
	if len(row) > 2 {
		s.currentSchema = row[2]
	}
	s.connectionID, _ = strconv.ParseUint(cellText(row, 3), 10, 64)
	if w.hasStatus {
		s.state = txStateFrom(w.status)
	}
	return s, nil
}

// openTLS opens the driver connection for the profile's sslMode, like
// libpq: verify-full checks the chain and the host name; prefer and require
// encrypt without validating the certificate, and prefer falls back to
// plain TCP when the server has no TLS or the handshake fails.
func openTLS(ctx context.Context, base *gomysql.Config, mode model.SslMode, host string) (driver.Conn, driver.Connector, error) {
	with := func(t *tls.Config, fallback bool) *gomysql.Config {
		cfg := base.Clone()
		cfg.TLS = t
		cfg.AllowFallbackToPlaintext = fallback
		return cfg
	}
	lenient := func() *tls.Config {
		return &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	}
	switch mode {
	case model.SslDisable:
		return open(ctx, with(nil, false))
	case model.SslRequire:
		return open(ctx, with(lenient(), false))
	case model.SslVerifyFull:
		return open(ctx, with(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}, false))
	}
	dc, connector, err := open(ctx, with(lenient(), true))
	if err != nil && ctx.Err() == nil && tlsFailed(err) {
		return open(ctx, with(nil, false))
	}
	return dc, connector, err
}

// tlsFailed says whether a connection failed in the TLS handshake.
func tlsFailed(err error) bool {
	var ce *connectError
	if !errors.As(err, &ce) {
		return false
	}
	var header tls.RecordHeaderError
	var alert tls.AlertError
	var verify *tls.CertificateVerificationError
	return errors.As(ce.cause, &header) || errors.As(ce.cause, &alert) || errors.As(ce.cause, &verify) ||
		errors.Is(ce.cause, gomysql.ErrNoTLS) || strings.HasPrefix(ce.cause.Error(), "tls: ")
}

// connectError is a failed connection with the driver's error, which
// tlsFailed reads.
type connectError struct {
	err   *apperr.Error
	cause error
}

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

// open opens one driver connection within the connection timeout.
func open(ctx context.Context, cfg *gomysql.Config) (driver.Conn, driver.Connector, error) {
	connector, err := gomysql.NewConnector(cfg)
	if err != nil {
		return nil, nil, apperr.New(apperr.Invalid, err.Error())
	}
	dc, err := dial(ctx, connector)
	if err != nil {
		return nil, nil, err
	}
	return dc, connector, nil
}

func dial(ctx context.Context, connector driver.Connector) (driver.Conn, error) {
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	dc, err := connector.Connect(cctx)
	if err == nil {
		return dc, nil
	}
	switch {
	case ctx.Err() != nil:
		return nil, apperr.CancelledErr()
	case cctx.Err() != nil:
		return nil, apperr.New(apperr.Connection, "Timed out connecting to the server.")
	}
	e := *mapError(err)
	e.Kind = apperr.Connection
	return nil, &connectError{err: &e, cause: err}
}

func txStateFrom(status uint16) model.TxState {
	return model.TxState{
		Autocommit:    status&statusAutocommit != 0,
		InTransaction: status&statusInTrans != 0,
	}
}

func (s *Session) Engine() model.Engine   { return s.engine }
func (s *Session) ServerVersion() string  { return s.serverVersion }
func (s *Session) CurrentUser() *string   { return s.currentUser }
func (s *Session) CurrentSchema() *string { return s.currentSchema }
func closedErr() *apperr.Error            { return apperr.New(apperr.Connection, closedMessage) }

func (s *Session) TxState() model.TxState {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.state
}

// refreshState reads the transaction state from the last OK packet. After
// an error there is none, so a no-op statement fetches fresh flags.
func (s *Session) refreshState() {
	if !s.w.hasStatus && !s.w.isBroken() {
		_, _ = s.w.exec("DO 0")
	}
	if s.w.hasStatus {
		s.stateMu.Lock()
		s.state = txStateFrom(s.w.status)
		s.stateMu.Unlock()
	}
}

// mapError turns protocol and driver errors into the app error: server
// errors keep their number and SQLSTATE, as "1045 (28000)".
func mapError(err error) *apperr.Error {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	var se *serverError
	if errors.As(err, &se) {
		return fromServer(se.code, se.state, se.message)
	}
	var me *gomysql.MySQLError
	if errors.As(err, &me) {
		state := ""
		if me.SQLState != [5]byte{} {
			state = string(me.SQLState[:])
		}
		return fromServer(me.Number, state, me.Message)
	}
	switch {
	case errors.Is(err, errClosed), errors.Is(err, driver.ErrBadConn), errors.Is(err, gomysql.ErrInvalidConn):
		return closedErr()
	case errors.Is(err, errMalformed):
		return apperr.New(apperr.Connection, "The server sent a packet LowQuery cannot read.")
	}
	return apperr.New(apperr.Connection, err.Error())
}

func fromServer(code uint16, state, message string) *apperr.Error {
	kind := apperr.Database
	if code == queryInterrupted {
		kind = apperr.Cancelled
	}
	e := &apperr.Error{Kind: kind, Message: strings.TrimRightFunc(message, unicode.IsSpace)}
	if state == "" {
		e.Code = strconv.Itoa(int(code))
	} else {
		e.Code = strconv.Itoa(int(code)) + " (" + state + ")"
	}
	return e
}

// watch sends KILL QUERY when ctx is done before the returned stop is
// called. If the server does not stop within cancelGrace, the connection
// is cut.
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
			return
		case <-ctx.Done():
		}
		_ = s.kill(context.Background())
		select {
		case <-done:
		case <-time.After(cancelGrace):
			s.w.cut()
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// kill sends KILL QUERY for this session's connection from a new one.
func (s *Session) kill(ctx context.Context) error {
	s.cancelRequested.Store(true)
	dc, err := dial(ctx, s.connector)
	if err != nil {
		return apperr.From(err)
	}
	defer func() { _ = dc.Close() }()
	execer, ok := dc.(driver.ExecerContext)
	if !ok {
		return apperr.Internalf("The MySQL driver cannot run statements.")
	}
	kctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if _, err := execer.ExecContext(kctx, "KILL QUERY "+strconv.FormatUint(s.connectionID, 10), nil); err != nil {
		return mapError(err)
	}
	return nil
}

func (s *Session) Cancel(ctx context.Context) error {
	if !s.busy.Load() {
		return nil
	}
	return s.kill(ctx)
}

// begin locks the session for a call that may be cancelled through ctx.
// end unlocks it after refreshing the transaction state.
func (s *Session) begin(ctx context.Context) (end func(), err error) {
	s.mu.Lock()
	if s.w.isBroken() {
		s.mu.Unlock()
		return nil, closedErr()
	}
	s.cancelRequested.Store(false)
	s.busy.Store(true)
	stop := s.watch(ctx)
	return func() {
		s.busy.Store(false)
		stop()
		s.refreshState()
		s.mu.Unlock()
	}, nil
}

// cancelled replaces the error of a call stopped through ctx.
func cancelled(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		if k := apperr.From(err).Kind; k == apperr.Connection || k == apperr.Cancelled {
			return apperr.CancelledErr()
		}
	}
	return err
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	result, err := s.run(ctx, req)
	end()
	if err != nil {
		return nil, cancelled(ctx, err)
	}
	if result.Columns != nil && s.cancelRequested.Swap(false) {
		// SELECT SLEEP(n) interrupted by KILL QUERY returns a row instead
		// of an error.
		return nil, &apperr.Error{
			Kind:    apperr.Cancelled,
			Message: "Query execution was interrupted",
			Code:    strconv.Itoa(queryInterrupted) + " (70100)",
		}
	}
	result.InTransaction = s.TxState().InTransaction
	result.Normalize()
	return result, nil
}

type collected struct {
	columns   []column
	rows      []model.Row
	truncated bool
	affected  *uint64
	warnings  uint16
}

func (s *Session) run(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	sql := prepareSQL(req.SQL)
	limit := req.MaxRows > 0 && isSelectLike(sql)
	if limit {
		if _, err := s.w.exec("SET SESSION sql_select_limit = " + strconv.FormatUint(uint64(req.MaxRows)+1, 10)); err != nil {
			return nil, mapError(err)
		}
	}

	started := time.Now()
	out, err := s.readResults(sql, req.MaxRows, drivers.BinaryLimit(ctx, binaryPreviewBytes))
	elapsed := uint64(time.Since(started).Milliseconds())

	var notices []string
	if err == nil && out.warnings > 0 {
		notices = s.readWarnings()
	}
	if limit {
		_, _ = s.w.exec("SET SESSION sql_select_limit = DEFAULT")
	}
	if isDDL(sql) {
		clear(s.catalog)
	}
	if err != nil {
		e := *mapError(err)
		if e.Kind == apperr.Database {
			e.Position = errorPosition(sql, e.Message)
		}
		return nil, &e
	}

	result := &model.ExecResult{
		Rows:         out.rows,
		Truncated:    out.truncated,
		RowsAffected: out.affected,
		ElapsedMs:    elapsed,
		Notices:      notices,
	}
	if out.columns != nil {
		result.Columns = columnInfos(out.columns)
		if !s.cancelRequested.Load() {
			if target, reason := s.detectTarget(sql, out.columns); target != nil {
				result.Editable = target
			} else {
				result.ReadOnlyReason = &reason
			}
		}
	}
	return result, nil
}

// readResults reads every result: the first one with columns is kept (up
// to maxRows), the others are drained; affected rows are summed.
func (s *Session) readResults(sql string, maxRows, binaryLimit int) (*collected, error) {
	resp, err := s.w.query(sql)
	if err != nil {
		return nil, err
	}
	out := &collected{}
	for {
		more, err := resp.next()
		if err != nil {
			return nil, err
		}
		if !more {
			break
		}
		if resp.columns == nil {
			n := resp.ok.affected
			if out.affected != nil {
				n += *out.affected
			}
			out.affected = &n
			out.warnings = max(out.warnings, resp.ok.warnings)
			continue
		}
		keep := out.columns == nil
		if keep {
			out.columns = resp.columns
			out.rows = []model.Row{}
		}
		for {
			values, err := resp.row()
			if err != nil {
				return nil, err
			}
			if values == nil {
				break
			}
			if !keep {
				continue
			}
			if maxRows > 0 && len(out.rows) >= maxRows {
				out.truncated = true
				continue
			}
			out.rows = append(out.rows, formatRow(resp.columns, values, binaryLimit))
		}
		out.warnings = max(out.warnings, resp.ok.warnings)
	}
	if resp.localInfile {
		return nil, apperr.New(apperr.Invalid, "LowQuery does not send local files (LOAD DATA LOCAL INFILE).")
	}
	return out, nil
}

// readWarnings returns "Level Code: Message" lines from SHOW WARNINGS.
func (s *Session) readWarnings() []string {
	sets, err := s.w.textRows("SHOW WARNINGS LIMIT " + strconv.Itoa(maxWarnings))
	if err != nil || len(sets) == 0 {
		return nil
	}
	out := make([]string, 0, len(sets[0]))
	for _, r := range sets[0] {
		out = append(out, cellText(r, 0)+" "+cellText(r, 1)+": "+cellText(r, 2))
	}
	return out
}

// detectTarget is the editable target of a row-returning result, or why it
// is read-only. Catalog errors end in a read-only reason, never in a failed
// query.
func (s *Session) detectTarget(sql string, columns []column) (*model.EditTarget, string) {
	if !mayBeEditable(sql) {
		return nil, notATable
	}
	origins := make([]*origin, len(columns))
	for i, c := range columns {
		origins[i] = originOf(c)
	}
	schema, table, reason := singleTable(origins)
	if reason != "" {
		return nil, reason
	}
	info, err := s.tableInfo(schema, table)
	if err != nil {
		return nil, unknownTable
	}
	return editTarget(schema, table, info, origins)
}

// tableInfo returns the table type, columns and unique keys, cached per
// session.
func (s *Session) tableInfo(schema, table string) (*tableInfo, error) {
	key := [2]string{schema, table}
	if info := s.catalog[key]; info != nil {
		return info, nil
	}
	sets, err := s.w.textRows(catalogSQL(schema, table))
	if err != nil {
		return nil, err
	}
	for len(sets) < 3 {
		sets = append(sets, nil)
	}
	info := tableInfoFrom(sets[0], sets[1], sets[2])
	if len(s.catalog) >= 256 {
		clear(s.catalog)
	}
	s.catalog[key] = info
	return info, nil
}

func (s *Session) SetAutocommit(ctx context.Context, on bool) (model.TxState, error) {
	// Turning autocommit on commits the open transaction (server rule).
	if on {
		return s.control(ctx, "SET autocommit = 1")
	}
	return s.control(ctx, "SET autocommit = 0")
}

func (s *Session) EndTransaction(ctx context.Context, commit bool) (model.TxState, error) {
	if commit {
		return s.control(ctx, "COMMIT")
	}
	return s.control(ctx, "ROLLBACK")
}

func (s *Session) control(ctx context.Context, sql string) (model.TxState, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return s.TxState(), err
	}
	_, err = s.w.exec(sql)
	end()
	if err != nil {
		return s.TxState(), cancelled(ctx, mapError(err))
	}
	return s.TxState(), nil
}

// textRows runs a metadata query, binding values as string literals, and
// returns the rows of its first result set.
func (s *Session) textRows(sql string, values ...string) ([][]*string, error) {
	sets, err := s.w.textRows(bindLiterals(sql, values...))
	if err != nil {
		return nil, mapError(err)
	}
	if len(sets) == 0 {
		return nil, nil
	}
	return sets[0], nil
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	current, err := s.textRows("SELECT DATABASE()")
	if err != nil {
		return nil, cancelled(ctx, err)
	}
	cur := ""
	if len(current) > 0 {
		cur = cellText(current[0], 0)
	}
	rows, err := s.textRows("SELECT SCHEMA_NAME FROM information_schema.SCHEMATA")
	if err != nil {
		return nil, cancelled(ctx, err)
	}
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = cellText(r, 0)
	}
	rank := func(n string) int {
		switch {
		case n == cur:
			return 0
		case isSystemSchema(n):
			return 2
		}
		return 1
	}
	sort.SliceStable(names, func(i, j int) bool {
		ri, rj := rank(names[i]), rank(names[j])
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	return names, nil
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	rows, err := s.textRows(`SELECT TABLE_NAME,
                        CASE TABLE_TYPE WHEN 'VIEW' THEN 'view' WHEN 'SYSTEM VIEW' THEN 'view'
                             WHEN 'SEQUENCE' THEN 'sequence' ELSE 'table' END
                 FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?
                 UNION ALL
                 SELECT ROUTINE_NAME, CASE ROUTINE_TYPE WHEN 'FUNCTION' THEN 'function'
                                      ELSE 'procedure' END
                 FROM information_schema.ROUTINES
                 WHERE ROUTINE_SCHEMA = ? AND ROUTINE_TYPE IN ('FUNCTION', 'PROCEDURE')`, schema, schema)
	if err != nil {
		return nil, cancelled(ctx, err)
	}
	out := make([]model.DbObject, len(rows))
	for i, r := range rows {
		out[i] = model.DbObject{Name: cellText(r, 0), Kind: cellText(r, 1)}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	rows, err := s.textRows(`SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_KEY,
                        COLUMN_DEFAULT IS NULL, COLUMN_DEFAULT, EXTRA
                 FROM information_schema.COLUMNS
                 WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
                 ORDER BY ORDINAL_POSITION`, schema, table)
	if err != nil {
		return nil, cancelled(ctx, err)
	}
	mariadb := s.engine == model.MariaDB
	out := make([]model.DbColumn, len(rows))
	for i, r := range rows {
		c := model.DbColumn{
			Name:       cellText(r, 0),
			TypeName:   cellText(r, 1),
			Nullable:   cellText(r, 2) == "YES",
			PrimaryKey: cellText(r, 3) == "PRI",
		}
		if cellText(r, 4) == "0" {
			c.DefaultValue = defaultExpr(cellText(r, 5), cellText(r, 6), mariadb)
		}
		out[i] = c
	}
	return out, nil
}

// ObjectDDL is the SHOW CREATE output, with routines and triggers between
// DELIMITER lines so the script runs as written.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	var what string
	column := 1
	switch kind {
	case "table":
		what = "TABLE"
	case "view":
		what = "VIEW"
	case "sequence":
		what = "SEQUENCE"
	case "function":
		what, column = "FUNCTION", 2
	case "procedure":
		what, column = "PROCEDURE", 2
	default:
		return "", apperr.Invalidf("LowQuery cannot script a %s on this server.", kind)
	}
	end, err := s.begin(ctx)
	if err != nil {
		return "", err
	}
	defer end()
	target := quoteIdent(schema) + "." + quoteIdent(name)
	def, err := s.showCreate("SHOW CREATE "+what+" "+target, column)
	if err != nil {
		return "", cancelled(ctx, err)
	}
	if strings.TrimSpace(def) == "" {
		return def, nil
	}
	var out strings.Builder
	if kind == "function" || kind == "procedure" {
		out.WriteString("DELIMITER $$\n" + def + "$$\nDELIMITER ;\n")
	} else {
		out.WriteString(def + ";\n")
	}
	if kind == "table" {
		triggers, err := s.textRows(`SELECT TRIGGER_NAME FROM information_schema.TRIGGERS
                     WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ?
                     ORDER BY ACTION_ORDER, TRIGGER_NAME`, schema, name)
		if err != nil {
			return "", cancelled(ctx, err)
		}
		if len(triggers) > 0 {
			out.WriteString("\nDELIMITER $$\n")
			for _, t := range triggers {
				sql := "SHOW CREATE TRIGGER " + quoteIdent(schema) + "." + quoteIdent(cellText(t, 0))
				def, err := s.showCreate(sql, 2)
				if err != nil {
					return "", cancelled(ctx, err)
				}
				out.WriteString(def + "$$\n")
			}
			out.WriteString("DELIMITER ;\n")
		}
	}
	return out.String(), nil
}

// showCreate is one column of a SHOW CREATE ... row.
func (s *Session) showCreate(sql string, column int) (string, error) {
	rows, err := s.textRows(sql)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return cellText(rows[0], column), nil
}

// Stream reads the rows of a query as the server sends them, in batches.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	total, err := s.stream(ctx, sql, sink)
	end()
	if err != nil {
		return total, cancelled(ctx, err)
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

func (s *Session) stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	resp, err := s.w.query(sql)
	if err != nil {
		return 0, mapError(err)
	}
	more, err := resp.next()
	if err != nil {
		return 0, mapError(err)
	}
	if !more || resp.columns == nil {
		if err := resp.drain(); err != nil {
			return 0, mapError(err)
		}
		return 0, apperr.New(apperr.Invalid, "The statement returns no rows.")
	}
	// The watcher sends KILL QUERY once ctx is done; what the server still
	// sends is read and dropped.
	stopped := func() error {
		_ = resp.drain()
		return apperr.CancelledErr()
	}
	cols := resp.columns
	if !send(ctx, sink, drivers.StreamEvent{Columns: columnInfos(cols)}) {
		return 0, stopped()
	}
	limit := drivers.BinaryLimit(drivers.WithFullValues(ctx), binaryPreviewBytes)
	var total uint64
	batch := make([]model.Row, 0, drivers.StreamBatch)
	for {
		values, err := resp.row()
		if err != nil {
			return total, mapError(err)
		}
		if values == nil {
			break
		}
		batch = append(batch, formatRow(cols, values, limit))
		total++
		if len(batch) == drivers.StreamBatch {
			if !send(ctx, sink, drivers.StreamEvent{Rows: batch}) {
				return total, stopped()
			}
			batch = make([]model.Row, 0, drivers.StreamBatch)
		}
	}
	if err := resp.drain(); err != nil {
		return total, mapError(err)
	}
	if len(batch) > 0 && !send(ctx, sink, drivers.StreamEvent{Rows: batch}) {
		return total, apperr.CancelledErr()
	}
	return total, nil
}

// ApplyChanges applies grid edits. With autocommit on they run in their own
// transaction; otherwise they join the session's transaction behind a
// savepoint, so a failure undoes only them and the transaction stays open.
func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	// Bad input is rejected before anything runs.
	statements := make([]*statement, len(req.Changes))
	for i, c := range req.Changes {
		st, err := buildChange(&req.Target, s.engine, c)
		if err != nil {
			return nil, atRow(err, i)
		}
		statements[i] = st
	}
	end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	state := s.TxState()
	own := state.Autocommit && !state.InTransaction
	started := time.Now()
	result, err := s.applyInTransaction(&req, statements, own)
	end()
	if err != nil {
		return nil, cancelled(ctx, err)
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.InTransaction = s.TxState().InTransaction
	return result, nil
}

// applyInTransaction runs the changes between START TRANSACTION and COMMIT
// (own) or inside a savepoint of the open transaction; any error undoes
// them all.
func (s *Session) applyInTransaction(req *model.ApplyRequest, statements []*statement, own bool) (*model.ApplyResult, error) {
	begin := "SAVEPOINT " + savepoint
	if own {
		begin = "START TRANSACTION"
	}
	if _, err := s.w.exec(begin); err != nil {
		return nil, mapError(err)
	}
	result, err := s.runChanges(req, statements)
	var endSQL string
	switch {
	case err == nil && own:
		endSQL = "COMMIT"
	case err == nil:
		endSQL = "RELEASE SAVEPOINT " + savepoint
	case own:
		endSQL = "ROLLBACK"
	default:
		endSQL = "ROLLBACK TO SAVEPOINT " + savepoint
	}
	_, endErr := s.w.exec(endSQL)
	if err != nil {
		if !own {
			_, _ = s.w.exec("RELEASE SAVEPOINT " + savepoint)
		}
		return nil, err
	}
	if endErr != nil {
		if own {
			_, _ = s.w.exec("ROLLBACK")
		}
		return nil, mapError(endErr)
	}
	return result, nil
}

func (s *Session) runChanges(req *model.ApplyRequest, statements []*statement) (*model.ApplyResult, error) {
	out := &model.ApplyResult{}
	for i, st := range statements {
		if st == nil {
			continue
		}
		change := req.Changes[i]
		ok, _, err := s.w.runPrepared(st.sql, st.params)
		if err != nil {
			return nil, atRow(mapError(err), i)
		}
		switch change.Op {
		case model.OpInsert:
			out.Inserted++
		case model.OpDelete:
			if err := checkMatched(i, ok.affected); err != nil {
				return nil, err
			}
			out.Deleted++
		case model.OpUpdate:
			matched := ok.affected
			if matched != 1 {
				// Unchanged values: ask how many rows the key matched.
				if n, found := matchedRows(ok.info); found {
					matched = n
				} else if matched, err = s.countRows(&req.Target, change.Key); err != nil {
					return nil, atRow(err, i)
				}
			}
			if err := checkMatched(i, matched); err != nil {
				return nil, err
			}
			out.Updated++
		}
	}
	return out, nil
}

// countRows counts the rows with the given key (an UPDATE that changed
// nothing left it as is).
func (s *Session) countRows(target *model.EditTarget, key []*string) (uint64, error) {
	var sb strings.Builder
	sb.WriteString("SELECT COUNT(*) FROM " + tableRef(target))
	var params []param
	if err := pushWhere(&sb, &params, target, s.engine, key); err != nil {
		return 0, err
	}
	_, sets, err := s.w.runPrepared(sb.String(), params)
	if err != nil {
		return 0, mapError(err)
	}
	if len(sets) == 0 || len(sets[0]) == 0 {
		return 0, nil
	}
	n, _ := strconv.ParseUint(cellText(sets[0][0], 0), 10, 64)
	return n, nil
}

// Close closes the connection; a running call is interrupted.
func (s *Session) Close() error {
	if !s.mu.TryLock() {
		_ = s.w.nc.Close()
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	broken := s.w.isBroken()
	s.w.broken.Store(true)
	// The driver sends COM_QUIT and closes the socket.
	err := s.dc.Close()
	if broken {
		return nil
	}
	return err
}
