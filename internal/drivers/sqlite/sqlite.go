// Package sqlite is the SQLite session on an embedded database file, through
// github.com/ncruces/go-sqlite3 (SQLite compiled to Go, no cgo).
//
// A connection is not safe for concurrent use: every call takes the session
// lock, so one statement runs at a time. The row limit stops stepping the
// statement at maxRows + 1. Cancel interrupts the running call through the
// connection's interrupt context, which SQLite checks from its progress
// handler while a statement runs.
//
// Grid editing: the column origins come from sqlite3_column_table_name and
// friends, which resolve views and subqueries to their base table. An
// EXPLAIN QUERY PLAN then checks that the rows come from one table instance
// (no joins, self-joins or compound selects, whose origins SQLite reports
// from one arm only). Keys come from pragma_table_xinfo, cached per session.
package sqlite

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	binaryPreviewBytes = 32 * 1024
	busyTimeout        = 5 * time.Second
)

// Session is an open SQLite database.
type Session struct {
	// lock is a one-slot semaphore: whoever holds it owns conn and catalog.
	lock    chan struct{}
	conn    *sqlite3.Conn
	catalog map[tableKey]*tableMeta
	version string

	stateMu sync.Mutex
	state   model.TxState

	// stop cancels the interrupt context of the call holding the lock.
	stopMu sync.Mutex
	stop   context.CancelFunc
}

var _ drivers.Session = (*Session)(nil)

// Connect opens the database file named by profile.Database. The file is
// created only when profile.CreateFile is set; ":memory:" and "file:" URIs
// are passed to SQLite as they are.
func Connect(ctx context.Context, profile model.ConnectionProfile) (*Session, error) {
	path := strings.TrimSpace(profile.Database)
	if path == "" {
		return nil, apperr.Invalidf("Choose the database file.")
	}
	special := path == ":memory:" || strings.HasPrefix(path, "file:")
	if !special && !profile.CreateFile {
		if _, err := os.Stat(path); err != nil {
			return nil, apperr.Connectionf("Database file not found: %s", path)
		}
	}
	flags := sqlite3.OPEN_READWRITE | sqlite3.OPEN_URI
	if profile.CreateFile {
		flags |= sqlite3.OPEN_CREATE
	}
	conn, err := sqlite3.OpenFlags(path, flags)
	if err != nil {
		return nil, connectionError(err)
	}
	version, err := setup(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return nil, connectionError(err)
	}
	return &Session{
		lock:    make(chan struct{}, 1),
		conn:    conn,
		catalog: map[tableKey]*tableMeta{},
		version: "SQLite " + version,
		state:   model.TxState{Autocommit: true},
	}, nil
}

// setup configures a new connection and returns the SQLite version. Opening
// is lazy: reading the schema catches files that are not databases now
// instead of on the first statement.
func setup(ctx context.Context, conn *sqlite3.Conn) (string, error) {
	conn.SetInterrupt(ctx)
	defer conn.SetInterrupt(context.Background())
	if err := conn.BusyTimeout(busyTimeout); err != nil {
		return "", err
	}
	if err := conn.Exec("PRAGMA foreign_keys = ON"); err != nil {
		return "", err
	}
	if _, err := scalar(conn, "SELECT count(*) FROM sqlite_schema"); err != nil {
		return "", err
	}
	return scalar(conn, "SELECT sqlite_version()")
}

func scalar(conn *sqlite3.Conn, sql string) (string, error) {
	stmt, _, err := conn.Prepare(sql)
	if err != nil {
		return "", err
	}
	defer stmt.Close()
	var out string
	if stmt.Step() {
		out = stmt.ColumnText(0)
	}
	return out, stmt.Err()
}

// acquire takes the session lock and arms the interrupt context of the call,
// which Cancel or ctx stop. release clears both.
func (s *Session) acquire(ctx context.Context) (release func(), err error) {
	if ctx.Err() != nil {
		return nil, apperr.CancelledErr()
	}
	select {
	case s.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, apperr.CancelledErr()
	}
	if s.conn == nil {
		<-s.lock
		return nil, apperr.Connectionf("The connection is closed.")
	}
	opCtx, cancel := context.WithCancel(ctx)
	s.stopMu.Lock()
	s.stop = cancel
	s.stopMu.Unlock()
	s.conn.SetInterrupt(opCtx)
	return func() {
		s.conn.SetInterrupt(context.Background())
		s.stopMu.Lock()
		s.stop = nil
		s.stopMu.Unlock()
		cancel()
		<-s.lock
	}, nil
}

// clearInterrupt lets cleanup statements (ROLLBACK after a cancelled call)
// run once the call has been interrupted.
func (s *Session) clearInterrupt() {
	s.conn.SetInterrupt(context.Background())
}

func (s *Session) Engine() model.Engine   { return model.SQLite }
func (s *Session) ServerVersion() string  { return s.version }
func (s *Session) CurrentUser() *string   { return nil }
func (s *Session) CurrentSchema() *string { return model.Str("main") }
func (s *Session) TxState() model.TxState { s.stateMu.Lock(); defer s.stateMu.Unlock(); return s.state }

func (s *Session) setInTransaction(on bool) {
	s.stateMu.Lock()
	s.state.InTransaction = on
	s.stateMu.Unlock()
}

// Close closes the connection once the running call, if any, returns.
func (s *Session) Close() error {
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	if s.conn == nil {
		return nil
	}
	err := s.conn.Close()
	s.conn = nil
	if err != nil {
		return mapError(err, "")
	}
	return nil
}

// Cancel interrupts the running call, if any. It may be called from any
// goroutine.
func (s *Session) Cancel(context.Context) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	return nil
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	autocommit := s.TxState().Autocommit
	started := time.Now()
	result, err := s.run(ctx, req.SQL, req.MaxRows, autocommit)
	// SQLite knows whether a transaction is open, including one started or
	// ended by the user's own BEGIN/COMMIT/ROLLBACK.
	inTransaction := !s.conn.GetAutocommit()
	s.setInTransaction(inTransaction)
	if err != nil {
		return nil, err
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.InTransaction = inTransaction
	result.Normalize()
	return result, nil
}

// SetAutocommit switches the commit mode. Switching back to autocommit
// commits pending work, as JDBC clients do.
func (s *Session) SetAutocommit(ctx context.Context, on bool) (model.TxState, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return model.TxState{}, err
	}
	defer release()
	var outcome error
	if on && !s.conn.GetAutocommit() {
		outcome = s.conn.Exec("COMMIT")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.InTransaction = !s.conn.GetAutocommit()
	if outcome != nil {
		return model.TxState{}, mapError(outcome, "")
	}
	s.state.Autocommit = on
	return s.state, nil
}

func (s *Session) EndTransaction(ctx context.Context, commit bool) (model.TxState, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return model.TxState{}, err
	}
	defer release()
	var outcome error
	if !s.conn.GetAutocommit() {
		if commit {
			outcome = s.conn.Exec("COMMIT")
		} else {
			outcome = s.conn.Exec("ROLLBACK")
		}
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.state.InTransaction = !s.conn.GetAutocommit()
	if outcome != nil {
		return model.TxState{}, mapError(outcome, "")
	}
	return s.state, nil
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	rows, err := s.queryRows(ctx,
		`SELECT name FROM pragma_database_list
		 ORDER BY CASE name WHEN 'main' THEN 0 WHEN 'temp' THEN 2 ELSE 1 END, name`)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r[0])
	}
	return out, nil
}

func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	rows, err := s.queryRows(ctx, `SELECT name, type FROM `+quoteIdent(schema)+`.sqlite_schema
		 WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		 ORDER BY type, name`)
	if err != nil {
		return nil, err
	}
	out := make([]model.DbObject, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.DbObject{Name: r[0], Kind: r[1]})
	}
	return out, nil
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	// table_xinfo also lists generated columns; hidden = 1 are the hidden
	// columns of virtual tables.
	rows, err := s.queryRows(ctx,
		`SELECT name, type, "notnull", pk, dflt_value FROM pragma_table_xinfo(?1, ?2)
		 WHERE hidden <> 1 ORDER BY cid`, table, schema)
	if err != nil {
		return nil, err
	}
	out := make([]model.DbColumn, 0, len(rows))
	for _, r := range rows {
		c := model.DbColumn{
			Name:       r[0],
			TypeName:   r[1],
			Nullable:   r[2] == "0",
			PrimaryKey: r[3] != "0",
		}
		if r[4] != "" {
			c.DefaultValue = model.Str(r[4])
		}
		out = append(out, c)
	}
	return out, nil
}

// ObjectDDL returns the statements SQLite keeps for the table or view, then
// its indexes and triggers.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	if kind != "table" && kind != "view" {
		return "", apperr.Invalidf("LowQuery cannot script a %s on SQLite.", kind)
	}
	rows, err := s.queryRows(ctx, `SELECT sql FROM `+quoteIdent(schema)+`.sqlite_schema
		 WHERE sql IS NOT NULL
		   AND ((type IN ('table', 'view') AND name = ?1)
		        OR (type IN ('index', 'trigger') AND tbl_name = ?1))
		 ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'view' THEN 0 WHEN 'index' THEN 1 ELSE 2 END,
		          name`, name)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		sql := strings.TrimRight(strings.TrimRightFunc(r[0], unicode.IsSpace), ";")
		parts = append(parts, sql+";\n")
	}
	return strings.Join(parts, "\n"), nil
}

// Stream steps through the rows of a query, sending them in batches with
// values in full. It does not close sink.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	stmt, err := s.prepare(sql)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	if stmt == nil || stmt.ColumnCount() == 0 {
		return 0, apperr.Invalidf("The statement returns no rows.")
	}
	n := stmt.ColumnCount()
	info := make([]model.ColumnInfo, n)
	for i := range n {
		decl := strings.TrimSpace(stmt.ColumnDeclType(i))
		kind := classKind(0)
		if decl != "" {
			kind = declaredKind(decl)
		}
		info[i] = model.ColumnInfo{Name: stmt.ColumnName(i), TypeName: decl, Kind: kind}
	}
	send := func(ev drivers.StreamEvent) error {
		select {
		case sink <- ev:
			return nil
		case <-ctx.Done():
			return apperr.CancelledErr()
		}
	}
	if err := send(drivers.StreamEvent{Columns: info}); err != nil {
		return 0, err
	}
	limit := drivers.BinaryLimit(drivers.WithFullValues(ctx), binaryPreviewBytes)
	var total uint64
	batch := make([]model.Row, 0, drivers.StreamBatch)
	for stmt.Step() {
		row := make(model.Row, n)
		for i := range n {
			row[i] = cell(stmt, i, stmt.ColumnType(i), limit)
		}
		batch = append(batch, row)
		total++
		if len(batch) == drivers.StreamBatch {
			if err := send(drivers.StreamEvent{Rows: batch}); err != nil {
				return total, err
			}
			batch = make([]model.Row, 0, drivers.StreamBatch)
		}
	}
	if err := stmt.Err(); err != nil {
		if ctx.Err() != nil {
			return total, apperr.CancelledErr()
		}
		return total, mapError(err, sql)
	}
	if len(batch) > 0 {
		if err := send(drivers.StreamEvent{Rows: batch}); err != nil {
			return total, err
		}
	}
	return total, nil
}

// queryRows runs a metadata query with text parameters; NULL reads as "".
func (s *Session) queryRows(ctx context.Context, sql string, params ...string) ([][]string, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	stmt, err := s.prepare(sql)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	for i, p := range params {
		if err := stmt.BindText(i+1, p); err != nil {
			return nil, mapError(err, sql)
		}
	}
	n := stmt.ColumnCount()
	var out [][]string
	for stmt.Step() {
		cells := make([]string, n)
		for i := range n {
			if v := cell(stmt, i, stmt.ColumnType(i), binaryPreviewBytes); v != nil {
				cells[i] = *v
			}
		}
		out = append(out, cells)
	}
	if err := stmt.Err(); err != nil {
		return nil, mapError(err, sql)
	}
	return out, nil
}

// prepare compiles one statement and rejects SQL that holds more than one.
// The statement is nil when sql holds only comments.
func (s *Session) prepare(sql string) (*sqlite3.Stmt, error) {
	stmt, tail, err := s.conn.Prepare(sql)
	if err != nil {
		return nil, mapError(err, sql)
	}
	if tail != "" {
		next, _, err := s.conn.Prepare(tail)
		if err != nil {
			_ = stmt.Close()
			return nil, mapError(err, sql)
		}
		if next != nil {
			_ = next.Close()
			_ = stmt.Close()
			return nil, apperr.Invalidf("Only one statement can run at a time.")
		}
	}
	return stmt, nil
}

// run runs one statement. In manual-commit mode a transaction is opened
// first and stays open until the user ends it.
func (s *Session) run(ctx context.Context, sql string, maxRows int, autocommit bool) (*model.ExecResult, error) {
	if isBlank(sql) {
		return &model.ExecResult{}, nil
	}
	first := ""
	if kw := drivers.FirstKeywords(sql, 1); len(kw) > 0 {
		first = kw[0]
	}
	// Transaction control is the user's own; VACUUM, ATTACH and DETACH
	// cannot run inside a transaction, and several PRAGMAs are ignored or
	// fail there.
	skipBegin := false
	switch first {
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE",
		"VACUUM", "ATTACH", "DETACH", "PRAGMA":
		skipBegin = true
	}
	opened := !autocommit && s.conn.GetAutocommit() && !skipBegin
	if opened {
		if err := s.conn.Exec("BEGIN"); err != nil {
			return nil, mapError(err, "")
		}
	}
	result, err := s.statement(ctx, sql, maxRows, first)
	if err != nil && opened && !s.conn.GetAutocommit() {
		// The failed statement was the only one in the transaction opened
		// for it: do not leave an empty transaction behind.
		s.clearInterrupt()
		_ = s.conn.Exec("ROLLBACK")
	}
	return result, err
}

func (s *Session) statement(ctx context.Context, sql string, maxRows int, first string) (*model.ExecResult, error) {
	stmt, err := s.prepare(sql)
	if err != nil {
		return nil, err
	}
	if stmt == nil {
		return &model.ExecResult{}, nil
	}
	defer stmt.Close()
	readonly := stmt.ReadOnly()
	if !readonly || first == "ATTACH" || first == "DETACH" {
		// DDL may change keys: reload them on the next query.
		clear(s.catalog)
	}
	n := stmt.ColumnCount()
	if n == 0 {
		if err := stmt.Exec(); err != nil {
			return nil, mapError(err, sql)
		}
		result := &model.ExecResult{}
		// Changes keeps the count of the last DML, so it only means
		// something right after one. WITH without result columns is DML.
		switch first {
		case "INSERT", "UPDATE", "DELETE", "REPLACE", "WITH":
			changes := uint64(s.conn.Changes())
			result.RowsAffected = &changes
		}
		return result, nil
	}

	names := make([]string, n)
	decls := make([]string, n)
	for i := range n {
		names[i] = stmt.ColumnName(i)
		decls[i] = strings.TrimSpace(stmt.ColumnDeclType(i))
	}
	editable := readonly && (first == "SELECT" || first == "WITH")
	var origins []*origin
	if editable {
		origins = columnOrigins(stmt)
	}
	// Storage class of the first non-null value, for columns without a
	// declared type (expressions). Zero means none yet.
	classes := make([]sqlite3.Datatype, n)
	limit := drivers.BinaryLimit(ctx, binaryPreviewBytes)
	rows := []model.Row{}
	truncated := false
	for stmt.Step() {
		if maxRows > 0 && len(rows) == maxRows {
			truncated = true
			break
		}
		row := make(model.Row, n)
		for i := range n {
			t := stmt.ColumnType(i)
			if classes[i] == 0 && t != sqlite3.NULL {
				classes[i] = t
			}
			row[i] = cell(stmt, i, t, limit)
		}
		rows = append(rows, row)
	}
	if err := stmt.Err(); err != nil {
		return nil, mapError(err, sql)
	}
	// Reset the statement before the plan query below.
	_ = stmt.Close()

	columns := make([]model.ColumnInfo, n)
	for i := range n {
		if decls[i] != "" {
			columns[i] = model.ColumnInfo{Name: names[i], TypeName: decls[i], Kind: declaredKind(decls[i])}
		} else {
			columns[i] = model.ColumnInfo{Name: names[i], TypeName: className(classes[i]), Kind: classKind(classes[i])}
		}
	}
	result := &model.ExecResult{Columns: columns, Rows: rows, Truncated: truncated}
	if editable {
		target, reason := s.editTarget(sql, origins, decls)
		if target != nil {
			result.Editable = target
		} else {
			result.ReadOnlyReason = model.Str(reason)
		}
	}
	return result, nil
}

// isBlank reports SQL that is only whitespace, comments and semicolons:
// SQLite prepares nothing.
func isBlank(sql string) bool {
	i := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == ';':
			i++
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			i += 2
			for i+1 < len(sql) && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			i += 2
		default:
			return false
		}
	}
	return true
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
