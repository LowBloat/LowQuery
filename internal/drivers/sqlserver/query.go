package sqlserver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"

	"github.com/golang-sql/sqlexp"
	mssql "github.com/microsoft/go-mssqldb"
)

// Reading a response
//
// Every request runs in the driver's message mode (a sqlexp.ReturnMessage
// argument), which hands the result sets over one at a time and reports
// server errors and INFO messages (PRINT, RAISERROR below severity 11) as
// messages instead of failing the request. A goroutine collects the
// messages while the result sets are read, so the driver never waits on a
// full message queue. Statement errors therefore do not stop the batch: the
// server runs the rest of it, as in SSMS, and the first error is reported
// once the whole response has been read.
//
// Closing the rows before the end of the response cancels the request with
// a TDS attention, so the response is always read to the end unless the
// call was cancelled.

// errStopped is what onRow returning false makes query return.
var errStopped = errors.New("reading stopped")

// msgEnd is queued after the driver's last message so the collector knows
// it has seen them all.
type msgEnd struct{}

// messages collects what the server reports besides rows.
type messages struct {
	rm      *sqlexp.ReturnMessage
	done    chan struct{}
	errs    []mssql.Error
	notices []string
}

func collectMessages(rm *sqlexp.ReturnMessage) *messages {
	m := &messages{rm: rm, done: make(chan struct{})}
	go func() {
		defer close(m.done)
		for {
			switch msg := rm.Message(context.Background()).(type) {
			case msgEnd:
				return
			case sqlexp.MsgError:
				var e mssql.Error
				if errors.As(msg.Error, &e) {
					m.errs = append(m.errs, e)
				}
			case sqlexp.MsgNotice:
				if text, ok := notice(msg.Message); ok {
					m.notices = append(m.notices, text)
				}
			}
		}
	}()
	return m
}

// finish waits until every message queued before it was collected.
func (m *messages) finish() {
	_ = sqlexp.ReturnMessageEnqueue(context.Background(), m.rm, msgEnd{})
	<-m.done
}

// notice is the text of an INFO message. Changes of database and language
// that USE and SET LANGUAGE report are left out, as SSMS does.
func notice(msg any) (string, bool) {
	switch m := msg.(type) {
	case mssql.Error:
		if m.Number == 5701 || m.Number == 5703 {
			return "", false
		}
		return strings.TrimRight(m.Message, " \r\n"), true
	case interface{ String() string }:
		return m.String(), true
	}
	return "", false
}

// queryHandler receives the result sets of a response, numbered from 0.
// Returning false stops reading: the rest of the request is cancelled.
type queryHandler struct {
	columns func(set int, cols []column) bool
	row     func(set int, values []driver.Value) bool
}

// keepBatch makes the driver send the text as a SQL batch: a single word
// would otherwise go as a stored procedure call (go-mssqldb's isProc).
func keepBatch(sql string) string {
	if strings.ContainsAny(sql, "\n\r") {
		return sql
	}
	return sql + "\n"
}

// query sends sql as a batch, or through sp_executesql when params are
// given (@P1, @P2...; nil is a NULL nvarchar), and reads the whole response.
// It returns the INFO messages and the first error: a transport error, the
// context's error when the request was cancelled, or the first server error.
func query(ctx context.Context, conn *mssql.Conn, text string, params []*string, h queryHandler) ([]string, error) {
	if len(params) == 0 {
		text = keepBatch(text)
	}
	st, err := conn.PrepareContext(ctx, text)
	if err != nil {
		return nil, err
	}
	stmt, ok := st.(*mssql.Stmt)
	if !ok {
		return nil, errors.New("unexpected statement type")
	}
	defer stmt.Close()

	args := make([]driver.NamedValue, len(params))
	for i, p := range params {
		var v driver.Value = sql.NullString{}
		if p != nil {
			v = *p
		}
		args[i] = driver.NamedValue{Name: "P" + strconv.Itoa(i+1), Ordinal: i + 1, Value: v}
	}
	// Turns on message mode for this request.
	rm := &sqlexp.ReturnMessage{}
	if err := conn.CheckNamedValue(&driver.NamedValue{Ordinal: len(args) + 1, Value: rm}); !errors.Is(err, driver.ErrRemoveArgument) {
		return nil, errors.New("the driver did not accept the message queue")
	}
	msgs := collectMessages(rm)

	rows, err := stmt.QueryContext(ctx, args)
	if err != nil {
		msgs.finish()
		return msgs.notices, err
	}
	rq, ok := rows.(*mssql.Rowsq)
	if !ok {
		_ = rows.Close()
		msgs.finish()
		return msgs.notices, errors.New("the driver did not use message mode")
	}

	fatal, stopped := readSets(ctx, rq, h)
	var closeErr error
	switch {
	case stopped:
		// Sends an attention for the rest of the request.
		closeErr = rq.Close()
	case fatal == nil:
		// The last DONE was read; wait for the reader to end so closing
		// does not cancel a finished request.
		for rq.Next(nil) == nil {
		}
		closeErr = rq.Close()
	case isServerError(fatal):
		closeErr = rq.Close()
	}
	// After a cancel the driver has already sent the attention and read
	// its acknowledgement; after a transport error the stream is lost.
	if closeErr != nil && !isServerError(closeErr) && fatal == nil {
		fatal = closeErr
	}
	msgs.finish()

	var serverErr error
	if len(msgs.errs) > 0 {
		serverErr = msgs.errs[0]
	}
	switch {
	case fatal != nil && isServerError(fatal) && serverErr != nil:
		return msgs.notices, serverErr
	case fatal != nil:
		return msgs.notices, fatal
	case stopped && ctx.Err() != nil:
		return msgs.notices, ctx.Err()
	case stopped:
		return msgs.notices, errStopped
	}
	return msgs.notices, serverErr
}

// readSets reads every result set. fatal is an error that ended the
// response (transport, cancel, severe server error); stopped says the
// handler or ctx ended it early.
func readSets(ctx context.Context, rq *mssql.Rowsq, h queryHandler) (fatal error, stopped bool) {
	set := -1
	for {
		err := rq.NextResultSet()
		if errors.Is(err, io.EOF) {
			return nil, false
		}
		if err != nil {
			return err, false
		}
		if !atColumns(rq) {
			// The end of a statement without rows.
			continue
		}
		set++
		cols := describe(rq)
		if h.columns != nil && !h.columns(set, cols) {
			return nil, true
		}
		dest := make([]driver.Value, len(cols))
		for {
			if ctx.Err() != nil {
				return nil, true
			}
			err := rq.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err, false
			}
			if h.row != nil && !h.row(set, dest) {
				return nil, true
			}
			clear(dest)
		}
	}
}

// atColumns says whether NextResultSet stopped at the metadata of a result
// set rather than at the end of a statement. The driver keeps that in an
// unexported field; Columns would read ahead when it is not set.
func atColumns(rq *mssql.Rowsq) bool {
	return reflect.ValueOf(rq).Elem().FieldByName("cols").Len() > 0
}

// describe reads the columns of the current result set.
func describe(rq *mssql.Rowsq) []column {
	names := rq.Columns()
	cols := make([]column, len(names))
	for i, name := range names {
		cols[i] = column{name: name, dbType: dbTypeName(rq, i)}
		if _, scale, ok := precisionScale(rq, i); ok {
			cols[i].scale = int(scale)
		}
	}
	return cols
}

// dbTypeName guards against the driver's panic on types it cannot name.
func dbTypeName(rq *mssql.Rowsq, i int) (name string) {
	defer func() {
		if recover() != nil {
			name = ""
		}
	}()
	return rq.ColumnTypeDatabaseTypeName(i)
}

func precisionScale(rq *mssql.Rowsq, i int) (p, s int64, ok bool) {
	defer func() {
		if recover() != nil {
			p, s, ok = 0, 0, false
		}
	}()
	return rq.ColumnTypePrecisionScale(i)
}

// isServerError says whether err came from the server (the connection is
// still usable), as opposed to a transport error or a cancel.
func isServerError(err error) bool {
	var e mssql.Error
	return errors.As(err, &e)
}

// isCancel says whether err is the context's: the driver sent an attention
// and the server acknowledged it.
func isCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// textRows formats rows of internal queries.
func textRow(cols []column, values []driver.Value) []*string {
	out := make([]*string, len(values))
	for i, v := range values {
		out[i] = formatValue(cols[i], v, binaryPreviewBytes)
	}
	return out
}

// fetchAll runs sql and returns every result set as text.
func fetchAll(ctx context.Context, conn *mssql.Conn, text string, params ...*string) ([][][]*string, error) {
	var sets [][][]*string
	var cols []column
	_, err := query(ctx, conn, text, params, queryHandler{
		columns: func(_ int, c []column) bool {
			cols = c
			sets = append(sets, [][]*string{})
			return true
		},
		row: func(set int, values []driver.Value) bool {
			sets[set] = append(sets[set], textRow(cols, values))
			return true
		},
	})
	if err != nil {
		return nil, err
	}
	return sets, nil
}

// fetch runs sql and returns the rows of its first result set as text.
func fetch(ctx context.Context, conn *mssql.Conn, text string) ([][]*string, error) {
	sets, err := fetchAll(ctx, conn, text)
	if err != nil {
		return nil, err
	}
	if len(sets) == 0 {
		return nil, nil
	}
	return sets[0], nil
}

// cell is the value of column i, nil when missing or NULL.
func cell(row []*string, i int) *string {
	if i < len(row) {
		return row[i]
	}
	return nil
}

func cellText(row []*string, i int) string {
	if v := cell(row, i); v != nil {
		return *v
	}
	return ""
}

// intAt is the integer in column i of the first row, 0 when missing.
func intAt(rows [][]*string, i int) int64 {
	if len(rows) == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(cellText(rows[0], i), 10, 64)
	return n
}

// flag reads a bit column: true or 1.
func flag(row []*string, i int) bool {
	v := cellText(row, i)
	return v == "true" || v == "1"
}
