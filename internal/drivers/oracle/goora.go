package oracle

// go-ora keeps some of what a client like this needs unexported: the full
// column descriptions (it exports only the type name), the network session
// (to interrupt a fetch, not only an execute) and the fetch size of the next
// query. These helpers reach them by reflection, checking each field's type
// so that a different go-ora version degrades (default fetch size, columns
// without detail, no interrupt while fetching) instead of misbehaving.

import (
	"context"
	"reflect"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/configurations"
	"github.com/sijms/go-ora/v2/network"
)

var (
	paramsType  = reflect.TypeOf((*[]goora.ParameterInfo)(nil))
	sessionType = reflect.TypeOf((*network.Session)(nil))
	configType  = reflect.TypeOf((*configurations.ConnectionConfig)(nil))
)

// describe returns the column descriptions of the current result set, or nil
// when go-ora does not keep them where expected.
func describe(ds *goora.DataSet) []goora.ParameterInfo {
	v := reflect.ValueOf(ds).Elem()
	sets, idx := v.FieldByName("resultSets"), v.FieldByName("index")
	if !sets.IsValid() || sets.Kind() != reflect.Slice || !idx.IsValid() || idx.Kind() != reflect.Int {
		return nil
	}
	i := int(idx.Int())
	if i < 0 || i >= sets.Len() {
		return nil
	}
	cols := sets.Index(i).FieldByName("cols")
	if !cols.IsValid() || cols.Type() != paramsType || cols.IsNil() {
		return nil
	}
	// A copy: go-ora keeps using its own.
	params := append([]goora.ParameterInfo(nil), *(*[]goora.ParameterInfo)(cols.UnsafePointer())...)
	lobDefines(ds, params)
	return params
}

// lobDefines undoes go-ora's renaming of LOB columns. To fetch LOB values
// with the rows, go-ora defines CLOB/NCLOB columns as LONG VARCHAR and
// BLOB (and VECTOR) columns as LONG RAW, and keeps those types in the column
// description. The server itself never describes a column as LONG VARCHAR,
// and describes LONG RAW only when the statement has a LONG column.
func lobDefines(ds *goora.DataSet, cols []goora.ParameterInfo) {
	hasLong := true
	v := reflect.ValueOf(ds).Elem()
	sets, idx := v.FieldByName("resultSets"), v.FieldByName("index")
	if sets.IsValid() && sets.Kind() == reflect.Slice && idx.IsValid() && idx.Kind() == reflect.Int {
		if i := int(idx.Int()); i >= 0 && i < sets.Len() {
			if parent := sets.Index(i).FieldByName("parent"); parent.IsValid() && parent.Kind() == reflect.Interface && !parent.IsNil() {
				stmt := parent.Elem()
				if stmt.Kind() == reflect.Pointer && !stmt.IsNil() && stmt.Elem().Kind() == reflect.Struct {
					if f := stmt.Elem().FieldByName("_hasLONG"); f.IsValid() && f.Kind() == reflect.Bool {
						hasLong = f.Bool()
					}
				}
			}
		}
	}
	for i := range cols {
		switch {
		case cols[i].DataType == goora.LongVarChar:
			cols[i].DataType = goora.OCIClobLocator
		case cols[i].DataType == goora.LongRaw && !hasLong:
			cols[i].DataType = goora.OCIBlobLocator
		}
	}
}

func connField(conn *goora.Connection, name string, typ reflect.Type) reflect.Value {
	if conn == nil {
		return reflect.Value{}
	}
	f := reflect.ValueOf(conn).Elem().FieldByName(name)
	if !f.IsValid() || f.Type() != typ || f.IsNil() {
		return reflect.Value{}
	}
	return f
}

// sessionOf returns the network session of a connection.
func sessionOf(conn *goora.Connection) *network.Session {
	f := connField(conn, "session", sessionType)
	if !f.IsValid() {
		return nil
	}
	return (*network.Session)(f.UnsafePointer())
}

// setPrefetch sets how many rows the next query fetches per round trip.
// go-ora sizes the fetch by row width when the value is its default, 25.
func setPrefetch(conn *goora.Connection, rows int) {
	f := connField(conn, "connOption", configType)
	if !f.IsValid() {
		return
	}
	if rows == 25 {
		rows = 26
	}
	(*configurations.ConnectionConfig)(f.UnsafePointer()).PrefetchRows = rows
}

// watch makes ctx interrupt the call that runs until the returned stop is
// called: the server receives a break and answers ORA-01013. go-ora does this
// for execute calls only; fetching more rows needs it too.
func watch(ctx context.Context, conn *goora.Connection) (stop func()) {
	sess := sessionOf(conn)
	if sess == nil || ctx.Done() == nil {
		return func() {}
	}
	done := sess.StartContext(ctx)
	return func() { sess.EndContext(done) }
}

// disconnect closes the socket of a connection without logging off, for a
// connection whose replies can no longer be read.
func disconnect(conn *goora.Connection) {
	if sess := sessionOf(conn); sess != nil {
		sess.Disconnect()
		return
	}
	_ = conn.Close()
}
