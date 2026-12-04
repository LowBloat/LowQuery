package transfer

// SQL text for exports and imports: identifiers, value literals and INSERT
// statements in each database's syntax. Values arrive as the drivers format
// them, and every literal reads back as the same value in the same database.
//
// CQL (Cassandra) literals depend on the column's type, not only its kind (a
// uuid is bare, text is quoted, both are KindText), so they come from
// literalTyped, which reads the type (see cqlLiteral).

import (
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/model"
)

func isMySQL(e model.Engine) bool { return e == model.MySQL || e == model.MariaDB }

// ident quotes an identifier always: exports keep names exactly as the
// catalog has them (CQL too: `"` doubled, so case-sensitive names survive).
func ident(e model.Engine, name string) string {
	switch {
	case isMySQL(e):
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	case e == model.SQLServer:
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func qualified(e model.Engine, schema, name string) string {
	return ident(e, schema) + "." + ident(e, name)
}

// text is a plain string literal for catalog queries (names, never user
// data).
func text(e model.Engine, s string) string {
	body := strings.ReplaceAll(s, "'", "''")
	if e == model.SQLServer {
		return "N'" + body + "'"
	}
	return "'" + body + "'"
}

// kindOfType is the kind of value a column holds, from its declared type
// (catalog type names: numeric(12,2), VARCHAR2(50), datetime2(3)...).
func kindOfType(typeName string) model.ValueKind {
	t := asciiLower(typeName)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(t, w) {
				return true
			}
		}
		return false
	}
	switch {
	case strings.HasPrefix(t, "interval"):
		return model.KindOther
	case has("bool") || t == "bit":
		return model.KindBool
	case has("int", "numeric", "decimal", "number", "float", "double", "real", "money", "serial"):
		return model.KindNumber
	case has("date", "time", "year"):
		return model.KindTemporal
	case has("bytea", "blob", "binary", "raw", "image"):
		return model.KindBinary
	case has("json"):
		return model.KindJSON
	}
	return model.KindText
}

// kindOfCQLType is the kind of value a column holds, from its CQL type as
// system_schema writes it (int, frozen<map<text, int>>, vector<float, 3>...):
// collections, tuples, UDTs and vectors are KindOther.
func kindOfCQLType(typeName string) model.ValueKind {
	switch cqlNativeType(typeName) {
	case "tinyint", "smallint", "int", "bigint", "varint", "decimal", "float", "double", "counter":
		return model.KindNumber
	case "boolean":
		return model.KindBool
	case "timestamp", "date", "time", "duration":
		return model.KindTemporal
	case "blob":
		return model.KindBinary
	case "text", "varchar", "ascii", "uuid", "timeuuid", "inet":
		return model.KindText
	}
	return model.KindOther
}

// columnKind is the kind of a column of engine e from its declared type.
func columnKind(e model.Engine, typeName string) model.ValueKind {
	if e == model.Cassandra {
		return kindOfCQLType(typeName)
	}
	return kindOfType(typeName)
}

// cqlNativeType lowercases a CQL type name and strips frozen<...> wrappers;
// what is left is a native type name (int) or a collection, tuple, vector or
// UDT.
func cqlNativeType(typeName string) string {
	t := asciiLower(strings.TrimSpace(typeName))
	for strings.HasPrefix(t, "frozen<") && strings.HasSuffix(t, ">") {
		t = strings.TrimSpace(t[len("frozen<") : len(t)-1])
	}
	return t
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func stripSign(v string) string {
	if v != "" && (v[0] == '-' || v[0] == '+') {
		return v[1:]
	}
	return v
}

// isNumber reports whether v is a plain decimal number (optional sign,
// digits with at most one point, optional exponent).
func isNumber(v string) bool {
	v = stripSign(v)
	mantissa, exponent, hasExp := v, "", false
	if i := strings.IndexAny(v, "eE"); i >= 0 {
		mantissa, exponent, hasExp = v[:i], v[i+1:], true
	}
	digits := strings.Replace(mantissa, ".", "", 1)
	if digits == "" || !allDigits(digits) || strings.Count(mantissa, ".") > 1 {
		return false
	}
	if hasExp {
		e := stripSign(exponent)
		return e != "" && allDigits(e)
	}
	return true
}

// truth is true, false or neither (ok false), from the words drivers and
// spreadsheets use.
func truth(v string) (value bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "t", "1", "yes", "y", "sim", "s", "verdadeiro", "v":
		return true, true
	case "false", "f", "0", "no", "n", "não", "nao", "falso":
		return false, true
	}
	return false, false
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// hexDigits returns the hex digits of a binary value in any of the drivers'
// formats: \x... (PostgreSQL), 0x... (MySQL, SQL Server), X'...' (SQLite) or
// bare hex (Oracle).
func hexDigits(v string) (string, bool) {
	v = strings.TrimSpace(v)
	digits := v
	switch {
	case strings.HasPrefix(v, `\x`):
		digits = v[2:]
	case strings.HasPrefix(v, "0x") || strings.HasPrefix(v, "0X"):
		digits = v[2:]
	case (strings.HasPrefix(v, "X'") || strings.HasPrefix(v, "x'")) && strings.HasSuffix(v, "'") && len(v) >= 3:
		digits = v[2 : len(v)-1]
	}
	if len(digits)%2 != 0 {
		return "", false
	}
	for i := 0; i < len(digits); i++ {
		if !isHex(digits[i]) {
			return "", false
		}
	}
	return digits, true
}

func stringLiteral(e model.Engine, v string) string {
	switch {
	case isMySQL(e):
		// Backslash is an escape character in MySQL's default mode, as in
		// mysqldump output.
		return "'" + strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), "'", "''") + "'"
	case e == model.SQLServer:
		return "N'" + strings.ReplaceAll(v, "'", "''") + "'"
	case e == model.Oracle && utf8.RuneCountInString(v) > 1000:
		// A literal holds at most 4000 bytes: longer text is built from CLOB
		// pieces.
		runes := []rune(v)
		var parts []string
		for i := 0; i < len(runes); i += 1000 {
			end := min(i+1000, len(runes))
			parts = append(parts, "TO_CLOB('"+strings.ReplaceAll(string(runes[i:end]), "'", "''")+"')")
		}
		return strings.Join(parts, " || ")
	}
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

// literal writes a value as a literal of engine e, for a column of kind.
// CQL columns should go through literalTyped; here a CQL value is written as
// the plain CQL type of its kind (Other cannot be told apart: it is quoted).
func literal(e model.Engine, kind model.ValueKind, value *string) string {
	if e == model.Cassandra {
		ty := "text"
		switch kind {
		case model.KindNumber:
			ty = "decimal"
		case model.KindBool:
			ty = "boolean"
		case model.KindBinary:
			ty = "blob"
		case model.KindTemporal:
			ty = "timestamp"
		}
		return literalTyped(e, kind, ty, value)
	}
	if value == nil {
		return "NULL"
	}
	v := *value
	switch kind {
	case model.KindNumber:
		if t := strings.TrimSpace(v); isNumber(t) {
			return t
		}
	case model.KindBool:
		if b, ok := truth(v); ok {
			if e == model.Postgres || e == model.Oracle {
				if b {
					return "TRUE"
				}
				return "FALSE"
			}
			if b {
				return "1"
			}
			return "0"
		}
	case model.KindBinary:
		if h, ok := hexDigits(v); ok {
			switch e {
			case model.Postgres:
				return "decode('" + h + "', 'hex')"
			case model.SQLServer:
				return "0x" + h
			case model.Oracle:
				return "HEXTORAW('" + h + "')"
			}
			return "X'" + h + "'"
		}
	case model.KindTemporal:
		if e == model.Oracle {
			t := strings.TrimSpace(v)
			dashed := len(t) > 4 && t[4] == '-'
			switch {
			case len(t) == 10 && dashed:
				return "DATE '" + t + "'"
			case len(t) >= 19 && dashed:
				return "TIMESTAMP '" + t + "'"
			}
			return stringLiteral(e, t)
		}
	}
	return stringLiteral(e, v)
}

// literalTyped writes a value as a literal of engine e, for a column of kind
// and declared type typeName (DbColumn.TypeName, the same text as
// ColumnInfo.TypeName). Only CQL reads the type: numbers, booleans, uuids,
// blobs and durations are bare, text and temporal values quoted, and
// collections, tuples, UDTs and vectors (whose cell text is already a CQL
// literal) are kept as they are.
func literalTyped(e model.Engine, kind model.ValueKind, typeName string, value *string) string {
	if e == model.Cassandra {
		return cqlLiteral(typeName, value)
	}
	return literal(e, kind, value)
}

// insertTarget is where rows go: the table and the columns written, with
// their kinds.
type insertTarget struct {
	engine model.Engine
	// Qualified, quoted table name.
	table string
	// Quoted column names.
	columns []string
	kinds   []model.ValueKind
	// Declared types of the columns, as DbColumn.TypeName. Only CQL reads
	// them; other engines may pass nil.
	types []string
	// Whether each column is part of the primary key. Only CQL reads it (to
	// address counter updates); may be nil.
	keys []bool
}

func (t *insertTarget) typeAt(i int) string {
	if i < len(t.types) {
		return t.types[i]
	}
	return ""
}

func (t *insertTarget) keyAt(i int) bool { return i < len(t.keys) && t.keys[i] }

// rowsPerInsert is the number of rows per INSERT where the engine takes
// several (SQL Server allows 1000).
const rowsPerInsert = 100

// writeInserts writes the INSERT statements for rows, each ending in `;` and
// a new line.
func writeInserts(w io.Writer, t *insertTarget, rows []model.Row) error {
	for _, stmt := range insertStatements(t, rows) {
		if _, err := io.WriteString(w, stmt+";\n"); err != nil {
			return err
		}
	}
	return nil
}

// insertStatements returns the INSERT statements for rows, without
// terminators. Several rows share a statement except in Oracle and CQL;
// PostgreSQL inserts override identity columns that only accept generated
// values.
func insertStatements(t *insertTarget, rows []model.Row) []string {
	head := "INSERT INTO " + t.table + " (" + strings.Join(t.columns, ", ") + ")"
	if t.engine == model.Postgres {
		head += " OVERRIDING SYSTEM VALUE"
	}
	if t.engine == model.Cassandra {
		for i := range t.columns {
			if isCounter(t.typeAt(i)) {
				return counterUpdates(t, rows)
			}
		}
	}
	tuple := func(row model.Row) string {
		n := min(len(row), len(t.kinds))
		values := make([]string, n)
		for i := range n {
			values[i] = literalTyped(t.engine, t.kinds[i], t.typeAt(i), row[i])
		}
		return "(" + strings.Join(values, ", ") + ")"
	}
	// CQL has no multi-row INSERT.
	per := rowsPerInsert
	if t.engine == model.Oracle || t.engine == model.Cassandra {
		per = 1
	}
	var out []string
	for start := 0; start < len(rows); start += per {
		chunk := rows[start:min(start+per, len(rows))]
		values := make([]string, len(chunk))
		for i, row := range chunk {
			values[i] = tuple(row)
		}
		if len(values) == 1 {
			out = append(out, head+" VALUES "+values[0])
		} else {
			out = append(out, head+" VALUES\n"+strings.Join(values, ",\n"))
		}
	}
	return out
}

func isCounter(typeName string) bool { return cqlNativeType(typeName) == "counter" }

// counterUpdates writes the rows of a CQL table with counter columns.
// Counters cannot be INSERTed, so each row becomes
// `UPDATE t SET c = c + n WHERE key = ...`: loaded into an empty table (a
// fresh export script, or an import that deleted the rows) the counters hold
// the exported values, and on a table that has rows the values are added to
// them. A row without a counter value has nothing to add and is left out.
// With no key columns known no UPDATE can address the row, so INSERTs are
// written and the server refuses them with its message.
func counterUpdates(t *insertTarget, rows []model.Row) []string {
	n := len(t.columns)
	lit := func(row model.Row, i int) string {
		kind := model.KindOther
		if i < len(t.kinds) {
			kind = t.kinds[i]
		}
		var v *string
		if i < len(row) {
			v = row[i]
		}
		return literalTyped(t.engine, kind, t.typeAt(i), v)
	}
	anyKey := false
	for i := range n {
		anyKey = anyKey || t.keyAt(i)
	}
	var out []string
	if !anyKey {
		head := "INSERT INTO " + t.table + " (" + strings.Join(t.columns, ", ") + ")"
		for _, row := range rows {
			values := make([]string, n)
			for i := range n {
				values[i] = lit(row, i)
			}
			out = append(out, head+" VALUES ("+strings.Join(values, ", ")+")")
		}
		return out
	}
	for _, row := range rows {
		var sets []string
		for i := range n {
			if !isCounter(t.typeAt(i)) || i >= len(row) || row[i] == nil {
				continue
			}
			c, v := t.columns[i], lit(row, i)
			if abs, ok := strings.CutPrefix(v, "-"); ok {
				sets = append(sets, c+" = "+c+" - "+abs)
			} else {
				sets = append(sets, c+" = "+c+" + "+v)
			}
		}
		if len(sets) == 0 {
			continue
		}
		var wheres []string
		for i := range n {
			if t.keyAt(i) {
				wheres = append(wheres, t.columns[i]+" = "+lit(row, i))
			}
		}
		out = append(out, "UPDATE "+t.table+" SET "+strings.Join(sets, ", ")+" WHERE "+strings.Join(wheres, " AND "))
	}
	return out
}

// cqlLiteral turns a cell's text into a CQL literal for a column of typeName
// (the type as system_schema writes it). Numbers, booleans, uuids, blobs and
// durations are bare, text and temporal values quoted; collections, tuples,
// vectors and UDTs are already CQL literals in cell text and stay as they
// are. nil is null.
//
// This is the Cassandra driver's cqlLiteral (internal/drivers/cassandra,
// values.go), which that package does not export; keep the two in step.
func cqlLiteral(typeName string, value *string) string {
	if value == nil {
		return "null"
	}
	v := *value
	trimmed := strings.TrimSpace(v)
	ok := false
	switch cqlNativeType(typeName) {
	case "tinyint", "smallint", "int", "bigint", "varint", "decimal", "float", "double", "counter":
		ok = trimmed == "NaN" || trimmed == "Infinity" || trimmed == "-Infinity" || isNumber(trimmed)
	case "boolean":
		if b := asciiLower(trimmed); b == "true" || b == "false" {
			return b
		}
	case "uuid", "timeuuid":
		ok = isUUID(trimmed)
	case "blob":
		ok = isCQLBlob(trimmed)
	case "duration":
		ok = trimmed != "" && strings.IndexFunc(trimmed, unicode.IsSpace) < 0
	case "text", "varchar", "ascii", "inet", "timestamp", "date", "time":
		return quoteCQL(v)
	default:
		// Collections, tuples, vectors and UDTs.
		return v
	}
	if ok {
		return trimmed
	}
	return quoteCQL(v)
}

func quoteCQL(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func isUUID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !isHex(c) {
			return false
		}
	}
	return true
}

func isCQLBlob(v string) bool {
	h, ok := strings.CutPrefix(v, "0x")
	if !ok || len(h)%2 != 0 {
		return false
	}
	for i := 0; i < len(h); i++ {
		if !isHex(h[i]) {
			return false
		}
	}
	return true
}
