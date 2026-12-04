// Package drivers holds the Session every database engine implements. Each
// engine lives in its own subpackage and speaks its native protocol; there is
// no generic ODBC/JDBC layer. Rules every driver follows are in
// docs/ARCHITECTURE.md.
package drivers

import (
	"context"
	"strings"

	"github.com/LowBloat/LowQuery/internal/model"
)

// Session is an open connection. Each query tab has its own, so transactions
// do not mix across tabs.
//
// Execute, the metadata calls and the transaction calls are serialized by the
// driver (one statement at a time per connection). Cancel may be called from
// another goroutine while Execute runs and must interrupt it.
type Session interface {
	Engine() model.Engine
	ServerVersion() string
	CurrentUser() *string
	CurrentSchema() *string
	TxState() model.TxState

	Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error)
	Cancel(ctx context.Context) error
	SetAutocommit(ctx context.Context, on bool) (model.TxState, error)
	EndTransaction(ctx context.Context, commit bool) (model.TxState, error)

	ListSchemas(ctx context.Context) ([]string, error)
	ListObjects(ctx context.Context, schema string) ([]model.DbObject, error)
	ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error)
	// ObjectDDL returns the statements that create an object, read from the
	// database's own catalog. kind is one of the DbObject kinds.
	ObjectDDL(ctx context.Context, schema, name, kind string) (string, error)

	// ApplyChanges applies grid edits as one unit: with autocommit on they
	// commit together or not at all; with autocommit off they join the open
	// transaction behind a savepoint.
	ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error)

	// Stream runs a query and sends its columns, then its rows in batches of
	// StreamBatch, with values in full (see WithFullValues). Returns the
	// number of rows. Stops with a cancelled error when ctx is done.
	Stream(ctx context.Context, sql string, sink chan<- StreamEvent) (uint64, error)

	Close() error
}

// StreamEvent is what Session.Stream sends: Columns first, then Rows.
type StreamEvent struct {
	Columns []model.ColumnInfo
	Rows    []model.Row
}

// StreamBatch is the number of rows per StreamEvent.
const StreamBatch = 500

type fullValuesKey struct{}

// WithFullValues marks ctx so values are formatted in full: binary values are
// not cut to the grid's preview size.
func WithFullValues(ctx context.Context) context.Context {
	return context.WithValue(ctx, fullValuesKey{}, true)
}

// BinaryLimit is the number of bytes of a binary value shown as text:
// preview in the grid, all of them under WithFullValues.
func BinaryLimit(ctx context.Context, preview int) int {
	if full, _ := ctx.Value(fullValuesKey{}).(bool); full {
		return int(^uint(0) >> 1)
	}
	return preview
}

// FirstKeywords returns the first n words of the statement, uppercased,
// skipping whitespace and comments. Stops at the first punctuation.
func FirstKeywords(sql string, n int) []string {
	words := make([]string, 0, n)
	i := 0
	for i < len(sql) && len(words) < n {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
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
		case isAlpha(c) || c == '_':
			start := i
			for i < len(sql) && (isAlpha(sql[i]) || isDigit(sql[i]) || sql[i] == '_') {
				i++
			}
			words = append(words, strings.ToUpper(sql[start:i]))
		default:
			return words
		}
	}
	return words
}

func isAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }
