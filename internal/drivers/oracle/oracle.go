// Package oracle is the Oracle session over go-ora, a pure Go implementation
// of the Oracle network protocol: no Oracle Client or Instant Client needs to
// be installed.
//
//   - The row limit is applied by sizing the fetch from it and closing the
//     cursor at the limit, without fetching the rest from the server.
//   - SQL statements lose their trailing `;`, PL/SQL keeps it, and a `/` on
//     its own line ends a block, as in SQL*Plus.
//   - DBMS_OUTPUT is enabled when the session opens and read after each
//     statement that is not a query.
//   - Cancel sends a break to the server, which stops the running statement
//     or fetch with ORA-01013; the session stays usable.
//   - go-ora never commits on its own: the session commits after DML and
//     PL/SQL when autocommit is on.
//   - TNS aliases are resolved by tns.go (TNS_ADMIN, ORACLE_HOME, the Windows
//     registry, clients on PATH; Latin-1 files, IFILE, NAMES.DEFAULT_DOMAIN)
//     and the driver receives the full descriptor.
package oracle

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/configurations"
	"github.com/sijms/go-ora/v2/network"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	maxOutputLines = 5000
	closedMessage  = "The connection to the server was closed."
	// fetchArray is the most rows fetched per round trip by Execute.
	fetchArray = 1000
)

// Session is one Oracle connection.
type Session struct {
	// mu serializes every call except Cancel.
	mu   sync.Mutex
	conn *goora.Connection
	// live mirrors conn for Close, which may not get mu while a call hangs.
	live atomic.Pointer[goora.Connection]
	// dial opens a new connection with the same settings (see reopen).
	dial func(ctx context.Context) (*goora.Connection, error)

	runMu     sync.Mutex
	cancelRun context.CancelFunc

	stateMu sync.Mutex
	state   model.TxState

	// Dictionary lookups for editable results, per table as written.
	tables map[tableKey]lookup

	serverVersion string
	currentUser   *string
	currentSchema *string
}

type tableKey struct {
	schema    string
	hasSchema bool
	table     string
}

var _ drivers.Session = (*Session)(nil)

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, p model.ConnectionProfile, password *string) (*Session, error) {
	descriptor, err := networkTarget(p)
	if err != nil {
		return nil, err
	}
	pw := ""
	if password != nil {
		pw = *password
	}
	user := strings.TrimSpace(p.User)
	privilege := strings.ToLower(strings.TrimSpace(string(p.OraclePrivilege)))
	s := &Session{
		state:  model.TxState{Autocommit: true},
		tables: map[tableKey]lookup{},
		dial: func(ctx context.Context) (*goora.Connection, error) {
			return dial(ctx, user, pw, descriptor, privilege)
		},
	}
	conn, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	s.setConn(conn)
	rows, err := textRows(ctx, conn,
		"select sys_context('USERENV', 'SESSION_USER'), sys_context('USERENV', 'CURRENT_SCHEMA') from dual")
	if err == nil && len(rows) == 0 {
		err = apperr.Internalf("The server did not report the session user.")
	}
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, err
	}
	s.serverVersion = "Oracle " + versionText(conn.SessionProperties["AUTH_VERSION_NO"])
	if rows[0][0] != "" {
		s.currentUser = model.Str(rows[0][0])
	}
	if rows[0][1] != "" {
		s.currentSchema = model.Str(rows[0][1])
	}
	return s, nil
}

// versionText formats AUTH_VERSION_NO as the Oracle drivers do (23.5.0.24.7).
func versionText(raw string) string {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	if n>>24&0xff >= 18 {
		return fmt.Sprintf("%d.%d.%d.%d.%d", n>>24&0xff, n>>16&0xff, n>>12&0x0f, n>>4&0xff, n&0x0f)
	}
	return fmt.Sprintf("%d.%d.%d.%d.%d", n>>24&0xff, n>>20&0x0f, n>>12&0x0f, n>>8&0x0f, n&0x0f)
}

// connectString builds the address of service and SID profiles as full
// descriptors, so they do not depend on name resolution.
func connectString(p model.ConnectionProfile) string {
	host := strings.TrimSpace(p.Host)
	port := p.Port
	if port == 0 {
		port = 1521
	}
	target := strings.TrimSpace(p.Database)
	switch p.OracleConnectType {
	case model.OracleSID:
		return fmt.Sprintf("(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=%s)(PORT=%d))(CONNECT_DATA=(SID=%s)))", host, port, target)
	case model.OracleTNS:
		return strings.TrimSpace(p.TnsAlias)
	case model.OracleCustom:
		return strings.TrimSpace(p.ConnectString)
	}
	return fmt.Sprintf("(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=%s)(PORT=%d))(CONNECT_DATA=(SERVICE_NAME=%s)))", host, port, target)
}

// networkTarget returns the descriptor the driver connects with. TNS aliases
// (and bare names typed as a custom connect string) are resolved here;
// Easy Connect strings become descriptors.
func networkTarget(p model.ConnectionProfile) (string, error) {
	ownDir := ""
	if p.ConfigDir != nil {
		ownDir = strings.TrimSpace(*p.ConfigDir)
	}
	switch p.OracleConnectType {
	case model.OracleTNS:
		descriptor, _, err := ResolveTNS(p.TnsAlias, ownDir)
		return descriptor, err
	case model.OracleCustom:
		target := connectString(p)
		switch {
		case target == "":
			return "", apperr.Invalidf("Enter the connect string.")
		case strings.HasPrefix(target, "("):
			return target, nil
		case !strings.ContainsAny(target, "(/:@ "):
			// A bare name is an alias.
			descriptor, _, err := ResolveTNS(target, ownDir)
			return descriptor, err
		}
		return easyConnect(target)
	}
	return connectString(p), nil
}

// easyConnect turns `[protocol://][//]host[:port][/service[:server][/instance]][?...]`
// into a descriptor.
func easyConnect(text string) (string, error) {
	invalid := apperr.Invalidf("The connect string %q is not a descriptor or an Easy Connect string (host:port/service).", text)
	rest := text
	protocol := "TCP"
	if i := strings.Index(rest, "://"); i >= 0 {
		protocol = strings.ToUpper(rest[:i])
		rest = rest[i+3:]
	}
	if protocol != "TCP" && protocol != "TCPS" {
		return "", invalid
	}
	rest = strings.TrimPrefix(rest, "//")
	if i := strings.IndexByte(rest, '?'); i >= 0 {
		rest = rest[:i]
	}
	var host string
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return "", invalid
		}
		host, rest = rest[1:end], rest[end+1:]
	} else if i := strings.IndexAny(rest, ":/"); i >= 0 {
		host, rest = rest[:i], rest[i:]
	} else {
		host, rest = rest, ""
	}
	port := "1521"
	if r, ok := strings.CutPrefix(rest, ":"); ok {
		port, rest = r, ""
		if i := strings.IndexByte(r, '/'); i >= 0 {
			port, rest = r[:i], r[i:]
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", invalid
		}
	}
	var service, server, instance string
	if r, ok := strings.CutPrefix(rest, "/"); ok {
		service = r
		if i := strings.IndexByte(service, '/'); i >= 0 {
			service, instance = service[:i], service[i+1:]
		}
		if i := strings.IndexByte(service, ':'); i >= 0 {
			service, server = service[:i], service[i+1:]
		}
	} else if rest != "" {
		return "", invalid
	}
	host, service = strings.TrimSpace(host), strings.TrimSpace(service)
	if host == "" || strings.ContainsFunc(host, unicode.IsSpace) {
		return "", invalid
	}
	if service == "" {
		return "", apperr.Invalidf("Add the service name to the connect string (host:port/service).")
	}
	data := "(SERVICE_NAME=" + service + ")"
	if server != "" {
		data += "(SERVER=" + strings.ToUpper(server) + ")"
	}
	if instance != "" {
		data += "(INSTANCE_NAME=" + instance + ")"
	}
	return fmt.Sprintf("(DESCRIPTION=(ADDRESS=(PROTOCOL=%s)(HOST=%s)(PORT=%s))(CONNECT_DATA=%s))", protocol, host, port, data), nil
}

// dial opens a connection and prepares the session (module name,
// DBMS_OUTPUT, no automatic commits).
func dial(ctx context.Context, user, password, descriptor, privilege string) (*goora.Connection, error) {
	cfg, err := goora.ParseConfig(goora.BuildUrl("localhost", 1521, "lowquery", user, password, nil))
	if err != nil {
		return nil, apperr.Connectionf("The connection settings are not valid: %v.", err)
	}
	cfg.ServiceName, cfg.SID = "", ""
	if err := cfg.UpdateDatabaseInfo(descriptor); err != nil {
		return nil, apperr.Connectionf("The connect descriptor is not valid: %v.", err)
	}
	if cfg.ServiceName == "" && cfg.SID == "" {
		return nil, apperr.Connectionf("The connect descriptor has no SERVICE_NAME or SID.")
	}
	if privilege != "" && privilege != "none" {
		cfg.DBAPrivilege = configurations.DBAPrivilegeFromString(privilege)
	}
	cfg.ProgramName = "LowQuery"
	cfg.ConnectTimeout = 15 * time.Second
	cfg.Lob = configurations.INLINE

	conn, err := goora.NewConnection("", cfg)
	if err != nil {
		return nil, apperr.Connectionf("%v", err)
	}
	if err := conn.OpenWithContext(ctx); err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, connectionError(err)
	}
	// go-ora commits after DML and PL/SQL until a transaction begins.
	_, _ = conn.Begin()
	if _, err := conn.ExecContext(ctx,
		"begin dbms_application_info.set_module('LowQuery', null); dbms_output.enable(null); end;", nil); err != nil {
		_ = conn.Close()
		return nil, mapError(err)
	}
	return conn, nil
}

func (s *Session) setConn(conn *goora.Connection) {
	s.conn = conn
	s.live.Store(conn)
}

func (s *Session) Engine() model.Engine   { return model.Oracle }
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

// begin locks the session for one call and makes Cancel interrupt it.
func (s *Session) begin(ctx context.Context) (context.Context, func(), error) {
	s.mu.Lock()
	if s.conn == nil {
		s.mu.Unlock()
		return nil, nil, apperr.New(apperr.Connection, closedMessage)
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.runMu.Lock()
	s.cancelRun = cancel
	s.runMu.Unlock()
	return runCtx, func() {
		s.runMu.Lock()
		s.cancelRun = nil
		s.runMu.Unlock()
		cancel()
		s.mu.Unlock()
	}, nil
}

// run calls f on the connection. When the driver loses track of the
// server's reply, the connection is replaced.
func (s *Session) run(ctx context.Context, f func(conn *goora.Connection) error) error {
	err := f(s.conn)
	if err == nil {
		return nil
	}
	e := apperr.From(err)
	if ctx.Err() != nil {
		if s.conn.State != goora.Opened || e.Kind == apperr.Internal {
			_ = s.reopen(e)
		}
		if e.Kind == apperr.Cancelled {
			return e
		}
		return apperr.CancelledErr()
	}
	if e.Kind == apperr.Internal {
		return s.reopen(e)
	}
	return e
}

// reopen moves the session to a new connection after a protocol error: the
// rest of the reply is still unread on the socket and every later call would
// fail on it. The open transaction is lost with the old connection.
func (s *Session) reopen(cause *apperr.Error) error {
	s.stateMu.Lock()
	wasInTransaction := s.state.InTransaction
	s.state.InTransaction = false
	s.stateMu.Unlock()
	clear(s.tables)
	disconnect(s.conn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := s.dial(ctx)
	if err != nil {
		e := apperr.Connectionf("The Oracle driver could not read the server's reply, and reconnecting failed: %s",
			apperr.From(err).Message)
		e.Detail = cause.Message
		return e
	}
	s.setConn(conn)
	msg := "The Oracle driver could not read the server's reply, so LowQuery reopened the connection."
	if wasInTransaction {
		msg += " The open transaction was rolled back."
	}
	e := apperr.New(apperr.Database, msg)
	e.Detail = cause.Message
	return e
}

func connectionError(err error) *apperr.Error {
	var oe *network.OracleError
	if errors.As(err, &oe) {
		e := mapError(err)
		e.Kind = apperr.Connection
		return e
	}
	return apperr.Connectionf("%s", capitalize(err.Error()))
}

func capitalize(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if size == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// mapError converts a go-ora error: ORA-NNNNN errors keep their code and
// position, a lost connection says so, and anything else means the driver
// could not follow the server's reply (kind internal, see reopen).
func mapError(err error) *apperr.Error {
	if err == nil {
		return nil
	}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		code := fmt.Sprintf("ORA-%05d", oe.ErrCode)
		msg := oe.ErrMsg
		if msg == "" {
			msg = oe.Error()
		}
		msg = strings.TrimPrefix(msg, code+": ")
		msg = strings.TrimRightFunc(msg, unicode.IsSpace)
		e := apperr.New(apperr.Database, msg)
		// 1013: "user requested cancel of current operation".
		if oe.ErrCode == 1013 {
			e.Kind = apperr.Cancelled
		}
		if pos := oe.ErrPos(); pos > 0 {
			e.Position = &pos
		}
		e.Code = code
		return e
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, network.ErrConnReset) {
		return apperr.CancelledErr()
	}
	var ne net.Error
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &ne) {
		return apperr.New(apperr.Connection, closedMessage)
	}
	return apperr.Internalf("%s", capitalize(err.Error()))
}

func positional(args []any) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, a := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	return out
}

// openQuery runs a query and returns its cursor and columns.
func openQuery(ctx context.Context, conn *goora.Connection, sql string, prefetch int, args ...any) (*goora.DataSet, []column, error) {
	setPrefetch(conn, prefetch)
	rows, err := conn.QueryContext(ctx, sql, positional(args))
	if err != nil {
		return nil, nil, mapError(err)
	}
	ds, ok := rows.(*goora.DataSet)
	if !ok || ds == nil {
		if rows != nil {
			_ = rows.Close()
		}
		return nil, nil, apperr.Internalf("The Oracle driver returned an unexpected result (%T).", rows)
	}
	params := describe(ds)
	names := ds.Columns()
	cols := make([]column, len(names))
	for i, name := range names {
		if i < len(params) {
			cols[i] = columnOf(&params[i])
		} else {
			cols[i] = column{name: name}
		}
	}
	return ds, cols, nil
}

// next reads the next row; io.EOF at the end. ctx interrupts the fetch.
func next(ctx context.Context, conn *goora.Connection, ds *goora.DataSet, dest []driver.Value) error {
	stop := watch(ctx, conn)
	err := ds.Next(dest)
	stop()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
		return mapError(err)
	}
	return ctx.Err()
}

// textRows runs a query and returns its values as text, NULL as "".
func textRows(ctx context.Context, conn *goora.Connection, sql string, args ...any) ([][]string, error) {
	ds, cols, err := openQuery(ctx, conn, sql, 500, args...)
	if err != nil {
		return nil, err
	}
	defer ds.Close()
	var out [][]string
	dest := make([]driver.Value, len(cols))
	for {
		if err := next(ctx, conn, ds, dest); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, mapError(err)
		}
		row := make([]string, len(cols))
		for i, c := range cols {
			if v := formatValue(ctx, c, dest[i]); v != nil {
				row[i] = *v
			}
		}
		out = append(out, row)
	}
}

// firstTexts returns the first column of every row, as text.
func firstTexts(ctx context.Context, conn *goora.Connection, sql string, args ...any) ([]string, error) {
	rows, err := textRows(ctx, conn, sql, args...)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r[0]
	}
	return out, nil
}

func execSQL(ctx context.Context, conn *goora.Connection, sql string, args ...any) (int64, error) {
	res, err := conn.ExecContext(ctx, sql, positional(args))
	if err != nil {
		return 0, mapError(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// endTx commits or rolls back. go-ora's transaction object does it with the
// protocol's own call and turns automatic commits back on, so they are
// turned off again.
func endTx(ctx context.Context, conn *goora.Connection, commit bool) error {
	tx, err := conn.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return mapError(err)
	}
	if commit {
		err = tx.Commit()
	} else {
		err = tx.Rollback()
	}
	_, _ = conn.Begin()
	if err != nil {
		return mapError(err)
	}
	return nil
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	sql := PrepareSQL(req.SQL)
	var result *model.ExecResult
	err = s.run(ctx, func(conn *goora.Connection) error {
		var err error
		result, err = s.execute(ctx, conn, sql, req.MaxRows)
		return err
	})
	if err != nil {
		return nil, err
	}
	result.InTransaction = s.TxState().InTransaction
	result.Normalize()
	return result, nil
}

func (s *Session) execute(ctx context.Context, conn *goora.Connection, sql string, maxRows int) (*model.ExecResult, error) {
	started := time.Now()
	result := &model.ExecResult{}
	kind := classify(sql)
	if kind == kindQuery {
		prefetch := fetchArray
		if maxRows > 0 && maxRows+1 < fetchArray {
			prefetch = maxRows + 1
		}
		ds, cols, err := openQuery(ctx, conn, sql, prefetch)
		if err != nil {
			return nil, err
		}
		result.Columns = columnInfos(cols)
		dest := make([]driver.Value, len(cols))
		for {
			err := next(ctx, conn, ds, dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = ds.Close()
				return nil, mapError(err)
			}
			if maxRows > 0 && len(result.Rows) == maxRows {
				result.Truncated = true
				break
			}
			row := make(model.Row, len(cols))
			for i, c := range cols {
				row[i] = formatValue(ctx, c, dest[i])
			}
			result.Rows = append(result.Rows, row)
		}
		_ = ds.Close()
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = c.name
		}
		target, reason, tableCols := s.editTarget(ctx, conn, sql, names)
		restoreBooleans(result, tableCols)
		if target != nil {
			result.Editable = target
		} else {
			result.ReadOnlyReason = &reason
		}
	} else {
		if kind != kindDML {
			// DDL, ALTER SESSION (current schema) or PL/SQL may change what a
			// table name resolves to.
			clear(s.tables)
		}
		affected, err := execSQL(ctx, conn, sql)
		if err != nil {
			return nil, err
		}
		if kind == kindDML {
			n := uint64(affected)
			result.RowsAffected = &n
		}
		kw := drivers.FirstKeywords(sql, 2)
		first, second := "", ""
		if len(kw) > 0 {
			first = kw[0]
		}
		if len(kw) > 1 {
			second = kw[1]
		}
		switch {
		case (first == "COMMIT" || first == "ROLLBACK") && second != "TO":
			s.setInTransaction(false)
		case kind == kindDDL:
			// DDL implicitly commits the transaction.
			s.setInTransaction(false)
		case kind == kindDML || kind == kindPLSQL:
			if s.TxState().Autocommit {
				if err := endTx(ctx, conn, true); err != nil {
					return nil, err
				}
				s.setInTransaction(false)
			} else {
				s.setInTransaction(true)
			}
		}
		result.Notices = readDBMSOutput(ctx, conn)
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	return result, nil
}

// DBMS_OUTPUT is read in round trips of up to outputChunks out binds of
// outputChunkChars characters each: binds over 4000 bytes fail on servers
// with MAX_STRING_SIZE = STANDARD, and 1000 characters take at most 4000
// bytes.
const (
	outputChunks     = 16
	outputChunkChars = 1000
)

// dbmsOutputSQL reads pending DBMS_OUTPUT lines, each as its length in
// characters, a colon and the line (cut to 3900 bytes), while another line
// of the largest size still fits in the chunks. :1 is the status of the last
// GET_LINE (1 when no lines are left), :2 onwards the chunks.
var dbmsOutputSQL = func() string {
	var b strings.Builder
	limit := outputChunks*outputChunkChars - 3905
	fmt.Fprintf(&b, `declare
  l varchar2(32767);
  s integer := 0;
  buf varchar2(32767);
  n integer := 0;
begin
  while n < 1000 and nvl(length(buf), 0) <= %d and nvl(lengthb(buf), 0) <= %d loop
    dbms_output.get_line(l, s);
    exit when s <> 0;
    l := substrb(l, 1, 3900);
    buf := buf || nvl(length(l), 0) || ':' || l;
    n := n + 1;
  end loop;
  :1 := s;
`, limit, 32767-3905)
	for i := 0; i < outputChunks; i++ {
		fmt.Fprintf(&b, "  :%d := substr(buf, %d, %d);\n", i+2, i*outputChunkChars+1, outputChunkChars)
	}
	b.WriteString("end;")
	return b.String()
}()

// readDBMSOutput returns the pending DBMS_OUTPUT lines.
func readDBMSOutput(ctx context.Context, conn *goora.Connection) []string {
	lines := []string{}
	chunks := make([]string, outputChunks)
	for len(lines) < maxOutputLines {
		var status int64
		args := []any{goora.Out{Dest: &status}}
		for i := range chunks {
			chunks[i] = ""
			args = append(args, goora.Out{Dest: &chunks[i], Size: outputChunkChars})
		}
		if _, err := conn.ExecContext(ctx, dbmsOutputSQL, positional(args)); err != nil {
			break
		}
		lines = append(lines, splitOutput(strings.Join(chunks, ""))...)
		if status != 0 {
			break
		}
	}
	if len(lines) > maxOutputLines {
		lines = lines[:maxOutputLines]
	}
	return lines
}

// splitOutput reads the `length:line` pieces of dbmsOutputSQL.
func splitOutput(buf string) []string {
	var out []string
	rest := []rune(buf)
	for len(rest) > 0 {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == 0 || i >= len(rest) || rest[i] != ':' {
			break
		}
		n, _ := strconv.Atoi(string(rest[:i]))
		rest = rest[i+1:]
		if n > len(rest) {
			n = len(rest)
		}
		out = append(out, string(rest[:n]))
		rest = rest[n:]
	}
	return out
}

// editTarget works out whether the rows of a query can be edited, and how.
// It also returns the table column behind each result column, when the
// query reads one table.
func (s *Session) editTarget(ctx context.Context, conn *goora.Connection, sql string, names []string) (*model.EditTarget, string, []*tableColumn) {
	shape, reason := parseSelect(sql)
	if shape == nil {
		return nil, reason, nil
	}
	if shape.table == "DUAL" && (shape.schema == nil || *shape.schema == "SYS") {
		return nil, roTable, nil
	}
	key := tableKey{table: shape.table}
	if shape.schema != nil {
		key.schema, key.hasSchema = *shape.schema, true
	}
	l, ok := s.tables[key]
	if !ok {
		var schema any
		if shape.schema != nil {
			schema = *shape.schema
		}
		rows, err := textRows(ctx, conn, lookupSQL, schema, shape.table, schema, shape.table, shape.table)
		if err != nil {
			return nil, roUnknown, nil
		}
		l = buildTableInfo(shape.table, rows)
		s.tables[key] = l
	}
	if l.table == nil {
		return nil, l.readOnly, nil
	}
	target, reason := mapColumns(shape, l.table, names)
	return target, reason, resultColumns(shape, l.table, names)
}

// restoreBooleans shows BOOLEAN table columns as booleans. go-ora does not
// announce BOOLEAN support when it connects, so Oracle 23ai sends them as
// NUMBER 1/0; the table's own column types tell them apart.
func restoreBooleans(result *model.ExecResult, tableCols []*tableColumn) {
	for i, tc := range tableCols {
		if tc == nil || i >= len(result.Columns) || tc.typeName != "BOOLEAN" ||
			result.Columns[i].Kind != model.KindNumber {
			continue
		}
		result.Columns[i].TypeName = "BOOLEAN"
		result.Columns[i].Kind = model.KindBool
		for _, row := range result.Rows {
			if v := row[i]; v != nil {
				b := "TRUE"
				if *v == "0" {
					b = "FALSE"
				}
				row[i] = &b
			}
		}
	}
}

func (s *Session) Cancel(ctx context.Context) error {
	s.runMu.Lock()
	cancel := s.cancelRun
	s.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (s *Session) SetAutocommit(ctx context.Context, on bool) (model.TxState, error) {
	if on && s.TxState().InTransaction {
		// Switching back to autocommit commits pending work, as JDBC
		// clients do.
		if _, err := s.EndTransaction(ctx, true); err != nil {
			return s.TxState(), err
		}
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.Autocommit = on
	return s.state, nil
}

func (s *Session) EndTransaction(ctx context.Context, commit bool) (model.TxState, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return s.TxState(), err
	}
	defer end()
	err = s.run(ctx, func(conn *goora.Connection) error { return endTx(ctx, conn, commit) })
	if err != nil {
		return s.TxState(), err
	}
	s.setInTransaction(false)
	return s.TxState(), nil
}

// metadata runs a dictionary query on the session.
func (s *Session) metadata(ctx context.Context, sql string, args ...any) ([][]string, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	var rows [][]string
	err = s.run(ctx, func(conn *goora.Connection) error {
		var err error
		rows, err = textRows(ctx, conn, sql, args...)
		return err
	})
	return rows, err
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	// Schemas with objects: the user's first, Oracle-maintained ones last.
	// ORACLE_MAINTAINED only exists from 12c on.
	rows, err := s.metadata(ctx, `select username from all_users u
                 where u.username = sys_context('USERENV', 'CURRENT_SCHEMA')
                    or exists (select 1 from all_objects o where o.owner = u.username)
                 order by case when username = sys_context('USERENV', 'CURRENT_SCHEMA') then 0
                               when oracle_maintained = 'Y' then 2 else 1 end, username`)
	if err != nil {
		if k := apperr.From(err).Kind; k != apperr.Database {
			return nil, err
		}
		rows, err = s.metadata(ctx, `select username from all_users u
                     where u.username = sys_context('USERENV', 'CURRENT_SCHEMA')
                        or exists (select 1 from all_objects o where o.owner = u.username)
                     order by case when username = sys_context('USERENV', 'CURRENT_SCHEMA')
                                   then 0 else 1 end, username`)
		if err != nil {
			return nil, err
		}
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r[0]
	}
	return out, nil
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	rows, err := s.metadata(ctx, `select object_name,
                        case object_type when 'TABLE' then 'table' when 'VIEW' then 'view'
                             when 'MATERIALIZED VIEW' then 'matview' when 'SEQUENCE' then 'sequence'
                             when 'FUNCTION' then 'function' when 'PROCEDURE' then 'procedure'
                             when 'PACKAGE' then 'package' when 'TYPE' then 'type'
                             when 'SYNONYM' then 'synonym' end
                 from all_objects
                 where owner = :1 and object_type in ('TABLE','VIEW','MATERIALIZED VIEW','SEQUENCE',
                       'FUNCTION','PROCEDURE','PACKAGE','TYPE','SYNONYM')
                   and object_name not like 'BIN$%'
                   and not (object_type = 'TABLE' and exists (
                        select 1 from all_mviews m where m.owner = all_objects.owner
                        and m.mview_name = all_objects.object_name))
                 order by 2, 1`, schema)
	if err != nil {
		return nil, err
	}
	out := make([]model.DbObject, len(rows))
	for i, r := range rows {
		out[i] = model.DbObject{Name: r[0], Kind: r[1]}
	}
	return out, nil
}

// columnsSQL lists a table's columns. DATA_DEFAULT is a LONG, which SQL
// cannot trim or test; its VARCHAR2 copy DATA_DEFAULT_VC exists from 23ai
// on. Before that the LONG itself is read, with IDENTITY_COLUMN (12c on) to
// leave out identity sequences; servers older still list no defaults.
func columnsSQL(defaultExpr string) string {
	return `select c.column_name,
                        case
                          when c.data_type in ('VARCHAR2','NVARCHAR2','CHAR','NCHAR','RAW')
                            then c.data_type || '(' || case when c.char_length > 0 then c.char_length else c.data_length end || ')'
                          when c.data_type = 'NUMBER' and c.data_precision is not null
                            then 'NUMBER(' || c.data_precision ||
                                 case when c.data_scale > 0 then ',' || c.data_scale end || ')'
                          else c.data_type end,
                        c.nullable,
                        case when exists (
                          select 1 from all_constraints k
                          join all_cons_columns kc on kc.owner = k.owner
                           and kc.constraint_name = k.constraint_name
                          where k.owner = c.owner and k.table_name = c.table_name
                            and k.constraint_type = 'P' and kc.column_name = c.column_name)
                        then 'Y' else 'N' end, ` + defaultExpr + `
                 from all_tab_columns c
                 where c.owner = :1 and c.table_name = :2
                 order by c.column_id`
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	var rows [][]string
	var err error
	for _, expr := range []string{
		"case when c.identity_column = 'YES' then null else trim(c.data_default_vc) end, null",
		"c.data_default, c.identity_column",
		"null, null",
	} {
		rows, err = s.metadata(ctx, columnsSQL(expr), schema, table)
		if err == nil || apperr.From(err).Kind != apperr.Database {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]model.DbColumn, len(rows))
	for i, r := range rows {
		out[i] = model.DbColumn{
			Name:       r[0],
			TypeName:   r[1],
			Nullable:   r[2] == "Y",
			PrimaryKey: r[3] == "Y",
		}
		if d := strings.TrimSpace(r[4]); d != "" && r[5] != "YES" {
			out[i].DefaultValue = model.Str(d)
		}
	}
	return out, nil
}

// ObjectDDL reads DDL from DBMS_METADATA, with a table's indexes (other than
// those behind its keys), triggers and comments; PL/SQL units come from
// their source.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	objectTypes := map[string]string{
		"table": "TABLE", "view": "VIEW", "matview": "MATERIALIZED_VIEW", "sequence": "SEQUENCE",
		"function": "FUNCTION", "procedure": "PROCEDURE", "package": "PACKAGE", "type": "TYPE",
		"synonym": "SYNONYM",
	}
	objectType, ok := objectTypes[kind]
	if !ok {
		return "", apperr.Invalidf("LowQuery cannot script a %s on Oracle.", kind)
	}
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return "", err
	}
	defer end()
	var out string
	err = s.run(ctx, func(conn *goora.Connection) error {
		var err error
		switch kind {
		case "function", "procedure", "package", "type":
			out, err = unitSource(ctx, conn, schema, name, objectType)
		default:
			out, err = metadataDDL(ctx, conn, schema, name, objectType, kind == "table")
		}
		return err
	})
	return out, err
}

// unitSource returns a PL/SQL unit from its stored source, as SQL Developer
// shows it, spec and body together.
func unitSource(ctx context.Context, conn *goora.Connection, schema, name, objectType string) (string, error) {
	var b strings.Builder
	for _, unit := range []string{objectType, objectType + " BODY"} {
		lines, err := firstTexts(ctx, conn,
			"select text from all_source where owner = :1 and name = :2 and type = :3 order by line",
			schema, name, unit)
		if err != nil {
			return "", err
		}
		if len(lines) == 0 {
			continue
		}
		source := strings.TrimRightFunc(strings.Join(lines, ""), unicode.IsSpace)
		b.WriteString("CREATE OR REPLACE " + source + "\n/\n\n")
	}
	return b.String(), nil
}

func metadataDDL(ctx context.Context, conn *goora.Connection, schema, name, objectType string, table bool) (string, error) {
	if _, err := execSQL(ctx, conn, `begin
                   dbms_metadata.set_transform_param(dbms_metadata.session_transform, 'SQLTERMINATOR', true);
                   dbms_metadata.set_transform_param(dbms_metadata.session_transform, 'PRETTY', true);
                   dbms_metadata.set_transform_param(dbms_metadata.session_transform, 'STORAGE', false);
                 end;`); err != nil {
		return "", err
	}
	defer func() {
		_, _ = execSQL(context.Background(), conn,
			"begin dbms_metadata.set_transform_param(dbms_metadata.session_transform, 'DEFAULT'); end;")
	}()
	parts, err := firstTexts(ctx, conn, "select dbms_metadata.get_ddl(:1, :2, :3) from dual", objectType, name, schema)
	if err != nil {
		return "", err
	}
	if table {
		for _, sql := range []string{
			`select dbms_metadata.get_ddl('INDEX', i.index_name, i.owner)
                         from all_indexes i
                         where i.table_owner = :1 and i.table_name = :2 and i.index_type <> 'LOB'
                           and not exists (
                             select 1 from all_constraints k
                             where k.owner = i.table_owner and k.table_name = i.table_name
                               and k.index_name = i.index_name and k.constraint_type in ('P', 'U'))
                         order by i.index_name`,
			`select dbms_metadata.get_ddl('TRIGGER', t.trigger_name, t.owner)
                         from all_triggers t
                         where t.table_owner = :1 and t.table_name = :2
                         order by t.trigger_name`,
		} {
			more, err := firstTexts(ctx, conn, sql, schema, name)
			if err != nil {
				return "", err
			}
			parts = append(parts, more...)
		}
		// ORA-31608 when the table has no comments.
		comments, err := firstTexts(ctx, conn,
			"select dbms_metadata.get_dependent_ddl('COMMENT', :1, :2) from dual", name, schema)
		if err == nil {
			parts = append(parts, comments...)
		} else if apperr.From(err).Kind != apperr.Database {
			return "", err
		}
	}
	kept := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n") + "\n", nil
}

func send(ctx context.Context, sink chan<- drivers.StreamEvent, ev drivers.StreamEvent) bool {
	select {
	case sink <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// Stream reads the rows of a query from its cursor, in batches of
// StreamBatch.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer end()
	ctx = drivers.WithFullValues(ctx)
	sql = strings.TrimRight(strings.TrimSpace(sql), ";")
	var total uint64
	err = s.run(ctx, func(conn *goora.Connection) error {
		ds, cols, err := openQuery(ctx, conn, sql, drivers.StreamBatch)
		if err != nil {
			return err
		}
		defer ds.Close()
		if !send(ctx, sink, drivers.StreamEvent{Columns: columnInfos(cols)}) {
			return apperr.CancelledErr()
		}
		batch := make([]model.Row, 0, drivers.StreamBatch)
		dest := make([]driver.Value, len(cols))
		for {
			err := next(ctx, conn, ds, dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return mapError(err)
			}
			row := make(model.Row, len(cols))
			for i, c := range cols {
				row[i] = formatValue(ctx, c, dest[i])
			}
			batch = append(batch, row)
			total++
			if len(batch) == drivers.StreamBatch {
				if !send(ctx, sink, drivers.StreamEvent{Rows: batch}) {
					return apperr.CancelledErr()
				}
				batch = make([]model.Row, 0, drivers.StreamBatch)
			}
		}
		if len(batch) > 0 && !send(ctx, sink, drivers.StreamEvent{Rows: batch}) {
			return apperr.CancelledErr()
		}
		return nil
	})
	return total, err
}

// ApplyChanges applies grid edits: with autocommit on they commit together
// or not at all; with autocommit off they join the open transaction behind a
// savepoint, so a failure undoes only them.
func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	plan, err := planChanges(req)
	if err != nil {
		return nil, err
	}
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	started := time.Now()
	out := &model.ApplyResult{}
	err = s.run(ctx, func(conn *goora.Connection) error {
		autocommit := s.TxState().Autocommit
		if !autocommit {
			if _, err := execSQL(ctx, conn, "savepoint lq_grid_apply"); err != nil {
				return err
			}
		}
		if err := runChanges(ctx, conn, plan, out); err != nil {
			if autocommit {
				_ = endTx(context.Background(), conn, false)
			} else {
				_, _ = execSQL(context.Background(), conn, "rollback to savepoint lq_grid_apply")
			}
			return err
		}
		if autocommit {
			if err := endTx(ctx, conn, true); err != nil {
				_ = endTx(context.Background(), conn, false)
				return err
			}
			s.setInTransaction(false)
		} else if len(plan) > 0 {
			s.setInTransaction(true)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.ElapsedMs = uint64(time.Since(started).Milliseconds())
	out.InTransaction = s.TxState().InTransaction
	return out, nil
}

func runChanges(ctx context.Context, conn *goora.Connection, plan []planned, out *model.ApplyResult) error {
	for _, p := range plan {
		affected, err := execSQL(ctx, conn, p.sql, p.binds...)
		if err != nil {
			e := *apperr.From(err)
			// The position points into the generated statement, not the
			// editor.
			e.Position = nil
			return &e
		}
		if affected != 1 {
			return notSaved(p.row, affected)
		}
		switch p.op {
		case opUpdate:
			out.Updated++
		case opDelete:
			out.Deleted++
		case opInsert:
			out.Inserted++
		}
	}
	return nil
}

// Close logs off; a running call is interrupted first.
func (s *Session) Close() error {
	_ = s.Cancel(context.Background())
	locked := make(chan struct{})
	go func() {
		s.mu.Lock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		// The server does not answer the break: drop the socket.
		if conn := s.live.Load(); conn != nil {
			disconnect(conn)
		}
		<-locked
	}
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil
	}
	conn := s.conn
	s.conn = nil
	s.live.Store(nil)
	_ = conn.Close()
	return nil
}
