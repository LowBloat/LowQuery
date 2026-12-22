package clickhouse

import (
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

// QuoteName writes an identifier in backticks, as SHOW CREATE does.
func QuoteName(name string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

// QuoteText writes a string literal; backslash is an escape character.
func QuoteText(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(v); i++ {
		switch c := v[i]; c {
		case '\'', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

// skipSpace skips whitespace and comments from i: --, //, #, #! and /* */,
// which nests.
func skipSpace(sql string, i int) int {
	for i < len(sql) {
		switch {
		case strings.IndexByte(" \t\n\r\f\v", sql[i]) >= 0:
			i++
		case strings.HasPrefix(sql[i:], "--"), strings.HasPrefix(sql[i:], "//"),
			strings.HasPrefix(sql[i:], "# "), strings.HasPrefix(sql[i:], "#!"):
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
		case strings.HasPrefix(sql[i:], "/*"):
			i = skipBlockComment(sql, i)
		default:
			return i
		}
	}
	return i
}

func skipBlockComment(sql string, i int) int {
	depth := 0
	for i < len(sql) {
		switch {
		case strings.HasPrefix(sql[i:], "/*"):
			depth++
			i += 2
		case strings.HasPrefix(sql[i:], "*/"):
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// skipQuoted skips a quoted run: backslash escapes, and the quote doubled
// stands for itself.
func skipQuoted(sql string, i int) int {
	q := sql[i]
	for i++; i < len(sql); i++ {
		switch sql[i] {
		case '\\':
			i++
		case q:
			if i+1 < len(sql) && sql[i+1] == q {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(sql)
}

// skipHeredoc skips $tag$ ... $tag$; i when there is none at i.
func skipHeredoc(sql string, i int) int {
	j := i + 1
	for j < len(sql) && isWordByte(sql[j]) {
		j++
	}
	if j >= len(sql) || sql[j] != '$' {
		return i
	}
	tag := sql[i : j+1]
	end := strings.Index(sql[j+1:], tag)
	if end < 0 {
		return i
	}
	return j + 1 + end + len(tag)
}

// words returns the first n bare words outside strings, quoted names and
// comments, uppercased. n < 0 returns them all.
func words(sql string, n int) []string {
	var out []string
	for i := skipSpace(sql, 0); i < len(sql) && (n < 0 || len(out) < n); i = skipSpace(sql, i) {
		switch c := sql[i]; {
		case c == '\'' || c == '"' || c == '`':
			i = skipQuoted(sql, i)
		case c == '$':
			if end := skipHeredoc(sql, i); end > i {
				i = end
			} else {
				i++
			}
		case isWordByte(c):
			start := i
			for i < len(sql) && isWordByte(sql[i]) {
				i++
			}
			out = append(out, strings.ToUpper(sql[start:i]))
		default:
			i++
		}
	}
	return out
}

// statement is what the session needs to know before sending a text.
type statement struct {
	first string
	// A query whose rows the `limit` setting may cut.
	query bool
	// Leaves something behind on the server that later statements use (SET,
	// temporary tables): needs a server session.
	stateful bool
	// Names databases themselves, so it must run even when the current one is
	// gone.
	database bool
	// ALTER ... UPDATE or DELETE, which finish in the background.
	mutation bool
}

func inspect(sql string) statement {
	kw := words(sql, 4)
	at := func(i int) string {
		if i < len(kw) {
			return kw[i]
		}
		return ""
	}
	st := statement{first: at(0)}
	switch st.first {
	case "SELECT", "FROM":
		st.query = true
	case "WITH":
		// WITH ... INSERT INTO ... SELECT: a limit would cut what is written.
		st.query = true
		for _, w := range words(sql, -1) {
			if w == "INSERT" {
				st.query = false
				break
			}
		}
	case "SET":
		st.stateful = true
	case "CREATE", "REPLACE":
		i := 1
		if at(1) == "OR" && at(2) == "REPLACE" {
			i = 3
		}
		st.stateful = at(i) == "TEMPORARY"
		st.database = at(i) == "DATABASE"
	case "DROP", "ATTACH", "DETACH", "RENAME", "UNDROP":
		st.database = at(1) == "DATABASE"
	case "SHOW":
		st.database = at(1) == "DATABASES"
	case "ALTER":
		for _, w := range words(sql, -1)[1:] {
			if w == "UPDATE" || w == "DELETE" {
				st.mutation = true
				break
			}
		}
	}
	return st
}

// useTarget reads the database of USE [DATABASE] db.
func useTarget(sql string) (string, bool) {
	i := skipSpace(sql, 0)
	if i+3 > len(sql) || !strings.EqualFold(sql[i:i+3], "USE") || (i+3 < len(sql) && isWordByte(sql[i+3])) {
		return "", false
	}
	i = skipSpace(sql, i+3)
	name, end := readName(sql, i)
	if strings.EqualFold(name, "DATABASE") && i < len(sql) && isWordByte(sql[i]) {
		if next, e := readName(sql, skipSpace(sql, end)); next != "" {
			name, end = next, e
		}
	}
	i = skipSpace(sql, end)
	for i < len(sql) && sql[i] == ';' {
		i = skipSpace(sql, i+1)
	}
	return name, name != "" && i == len(sql)
}

// readName reads a bare or quoted identifier at i.
func readName(sql string, i int) (string, int) {
	if i >= len(sql) {
		return "", i
	}
	if sql[i] == '`' || sql[i] == '"' {
		end := skipQuoted(sql, i)
		if end-1 <= i || sql[end-1] != sql[i] {
			return "", i
		}
		q := string(sql[i])
		return unescape([]byte(strings.ReplaceAll(sql[i+1:end-1], q+q, q))), end
	}
	start := i
	for i < len(sql) && isWordByte(sql[i]) {
		i++
	}
	return sql[start:i], i
}

// WritesToTable reports whether the materialized view created by ddl (as
// SHOW CREATE writes it) keeps its rows in a table of its own name: CREATE
// MATERIALIZED VIEW v [REFRESH ...] TO target.
func WritesToTable(ddl string) bool {
	head := ddl
	if i := strings.IndexByte(ddl, '('); i >= 0 {
		head = ddl[:i]
	}
	for _, w := range words(head, -1) {
		switch w {
		case "TO":
			return true
		case "AS", "ENGINE":
			return false
		}
	}
	return false
}

// Literal writes a value of an export or import as a literal for a column
// of type typeName. Values come from Stream: bytes that are not text are kept
// as they are, and compound values are already literals.
func Literal(typeName string, value *string) string {
	if value == nil {
		return "NULL"
	}
	v := *value
	name := typeFamily(typeName)
	switch {
	case composite(name):
		return v
	case name == "AggregateFunction":
		return "CAST(unhex('" + hexText(v, len(v))[2:] + "'), " + QuoteText(baseType(typeName)) + ")"
	case name == "Bool":
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "t", "1", "yes", "y", "sim", "s", "verdadeiro", "v":
			return "true"
		case "false", "f", "0", "no", "n", "não", "nao", "falso":
			return "false"
		}
	case isNumeric(name), strings.HasPrefix(name, "Interval"):
		t := strings.TrimSpace(v)
		if isNumber(t) {
			return t
		}
		switch strings.ToLower(t) {
		case "nan", "inf", "-inf":
			return strings.ToLower(t)
		}
	case name == "Variant" || name == "Dynamic":
		// The value's own type is lost: numbers and compound values are
		// written bare, anything else as text.
		if isNumber(v) || (v != "" && strings.IndexByte("[({", v[0]) >= 0) {
			return v
		}
	case (name == "String" || name == "FixedString") && !validText(v):
		return "unhex('" + hexText(v, len(v))[2:] + "')"
	}
	return QuoteText(v)
}

func isNumber(v string) bool {
	v = strings.TrimPrefix(strings.TrimPrefix(v, "-"), "+")
	digits, dot, exp := 0, false, false
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c == '.' && !dot && !exp:
			dot = true
		case (c == 'e' || c == 'E') && digits > 0 && !exp:
			exp = true
			if i+1 < len(v) && (v[i+1] == '-' || v[i+1] == '+') {
				i++
			}
			if i+1 >= len(v) {
				return false
			}
		default:
			return false
		}
	}
	return digits > 0
}

const noTransactions = "ClickHouse has no transactions here: every statement takes effect on its own."

// noKey says why no result can be edited: the primary key of a ClickHouse
// table orders it, but rows may repeat it.
const noKey = "ClickHouse tables have no unique key, so LowQuery can't tell which row a cell belongs to. " +
	"Change rows with ALTER TABLE ... UPDATE or DELETE FROM."

func notEditable() error { return apperr.Invalidf(noKey) }

var _ drivers.Session = (*Session)(nil)

var autocommit = model.TxState{Autocommit: true}
