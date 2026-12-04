package mysql

// Grid editing: the result column metadata names the schema, table and
// column behind each value (empty for expressions); the table type, column
// types and unique keys come from information_schema in one round trip and
// are cached per session. Changes run as prepared statements with text
// parameters, which the server converts to the column type.

import (
	"strconv"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	notATable    = "Read-only: only rows from a table can be edited."
	severalTabs  = "Read-only: the result combines columns from several tables."
	unknownTable = "Read-only: the table behind this result could not be read."
	previewMsg   = "This value is only a preview and cannot be saved."
	// Savepoint that bounds grid edits inside the user's transaction.
	savepoint = "lq_apply"
)

// mayBeEditable says whether a statement's metadata can name a single
// source table: plain queries, not VALUES or set operations.
func mayBeEditable(sql string) bool {
	return isSelectLike(sql) && firstKeyword(sql) != "VALUES" && !hasSetOperation(sql)
}

func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// hasSetOperation says whether the statement combines queries (UNION,
// INTERSECT, EXCEPT): the column metadata does not say which query each
// row came from.
func hasSetOperation(sql string) bool {
	b := sql
	i := 0
	for i < len(b) {
		c := b[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i++
			for i < len(b) && b[i] != c {
				if b[i] == '\\' && c != '`' {
					i++
				}
				i++
			}
			i++
		case c == '#':
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case c == '-' && i+1 < len(b) && b[i+1] == '-' && (i+2 >= len(b) || isASCIISpace(b[i+2])):
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			i += 2
			for i < len(b) && !(b[i] == '*' && i+1 < len(b) && b[i+1] == '/') {
				i++
			}
			i += 2
		case isWordByte(c):
			start := i
			for i < len(b) && isWordByte(b[i]) {
				i++
			}
			word := b[start:i]
			if strings.EqualFold(word, "UNION") || strings.EqualFold(word, "INTERSECT") ||
				strings.EqualFold(word, "EXCEPT") {
				return true
			}
		default:
			i++
		}
	}
	return false
}

// origin is where a result column comes from, as the protocol reports it.
type origin struct {
	schema string
	// Table alias in the query (tells a self-join apart).
	alias  string
	table  string
	column string
}

// originOf is nil for expressions, aggregates and literals (no original
// table).
func originOf(c column) *origin {
	if c.orgTable == "" || c.orgName == "" {
		return nil
	}
	return &origin{schema: c.schema, alias: c.table, table: c.orgTable, column: c.orgName}
}

// singleTable is the one (schema, table) every base column of the result
// comes from, or why there is none.
func singleTable(origins []*origin) (schema, table, reason string) {
	var found *origin
	for _, o := range origins {
		if o == nil {
			continue
		}
		if found == nil {
			found = o
		} else if found.schema != o.schema || found.table != o.table || found.alias != o.alias {
			return "", "", severalTabs
		}
	}
	// Derived and temporary result tables have no schema.
	if found == nil || found.schema == "" {
		return "", "", notATable
	}
	return found.schema, found.table, ""
}

// tableInfo is the catalog data of one table.
type tableInfo struct {
	// BASE TABLE, VIEW...; empty when the table was not found.
	tableType string
	columns   []tableColumn
	// Unique indexes (PRIMARY included) with their columns in key order; a
	// nil part is an expression.
	keys []tableKey
}

type tableColumn struct {
	name string
	// COLUMN_TYPE, as in DDL: int unsigned, varbinary(16), bit(5).
	columnType string
	nullable   bool
	generated  bool
}

type tableKey struct {
	name  string
	parts []*string
}

func cellText(row []*string, i int) string {
	if i < len(row) && row[i] != nil {
		return *row[i]
	}
	return ""
}

// tableInfoFrom reads the three result sets of catalogSQL.
func tableInfoFrom(tables, columns, keys [][]*string) *tableInfo {
	info := &tableInfo{}
	if len(tables) > 0 {
		info.tableType = cellText(tables[0], 0)
	}
	for _, r := range columns {
		extra := strings.ToUpper(cellText(r, 3))
		generated := false
		for _, g := range []string{"VIRTUAL GENERATED", "STORED GENERATED", "PERSISTENT GENERATED"} {
			if strings.Contains(extra, g) {
				generated = true
			}
		}
		info.columns = append(info.columns, tableColumn{
			name:       cellText(r, 0),
			columnType: cellText(r, 1),
			nullable:   cellText(r, 2) == "YES",
			generated:  generated,
		})
	}
	for _, r := range keys {
		name := cellText(r, 0)
		var part *string
		if len(r) > 1 && r[1] != nil {
			p := *r[1]
			part = &p
		}
		if n := len(info.keys); n > 0 && info.keys[n-1].name == name {
			info.keys[n-1].parts = append(info.keys[n-1].parts, part)
		} else {
			info.keys = append(info.keys, tableKey{name: name, parts: []*string{part}})
		}
	}
	return info
}

func (t *tableInfo) column(name string) *tableColumn {
	for i := range t.columns {
		if sameColumn(t.columns[i].name, name) {
			return &t.columns[i]
		}
	}
	return nil
}

// sameColumn: column names are case-insensitive in MySQL and MariaDB.
func sameColumn(a, b string) bool {
	return a == b || strings.ToLower(a) == strings.ToLower(b)
}

// catalogSQL is three statements in one round trip: table type, columns,
// unique keys.
func catalogSQL(schema, table string) string {
	filter := "TABLE_SCHEMA = " + stringLiteral(schema) + " AND TABLE_NAME = " + stringLiteral(table)
	return "SELECT TABLE_TYPE FROM information_schema.TABLES WHERE " + filter + ";\n" +
		"SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, EXTRA FROM information_schema.COLUMNS " +
		"WHERE " + filter + " ORDER BY ORDINAL_POSITION;\n" +
		"SELECT INDEX_NAME, COLUMN_NAME FROM information_schema.STATISTICS " +
		"WHERE " + filter + " AND NON_UNIQUE = 0 ORDER BY INDEX_NAME, SEQ_IN_INDEX"
}

// editTarget is the edit target once the source table is known: its
// primary key (or, without one, a unique key on NOT NULL columns) must be in
// the result. Without a target, the reason says why.
func editTarget(schema, table string, info *tableInfo, origins []*origin) (*model.EditTarget, string) {
	// SYSTEM VERSIONED: MariaDB tables that keep row history.
	if info.tableType != "BASE TABLE" && info.tableType != "SYSTEM VERSIONED" {
		return nil, notATable
	}
	var primary *tableKey
	for i := range info.keys {
		if info.keys[i].name == "PRIMARY" {
			primary = &info.keys[i]
			break
		}
	}
	var candidates [][]*string
	if primary != nil {
		candidates = [][]*string{primary.parts}
	} else {
	keys:
		for _, k := range info.keys {
			for _, p := range k.parts {
				if p == nil {
					continue keys
				}
				if c := info.column(*p); c == nil || c.nullable {
					continue keys
				}
			}
			candidates = append(candidates, k.parts)
		}
	}
	if len(candidates) == 0 {
		return nil, "Read-only: table " + table + " has no primary key."
	}
	position := func(name string) int {
		for i, o := range origins {
			if o != nil && sameColumn(o.column, name) {
				return i
			}
		}
		return -1
	}
	var key []int
candidates:
	for _, parts := range candidates {
		positions := make([]int, 0, len(parts))
		for _, p := range parts {
			if p == nil {
				continue candidates
			}
			i := position(*p)
			if i < 0 {
				continue candidates
			}
			positions = append(positions, i)
		}
		key = positions
		break
	}
	if key == nil {
		var names []string
		for _, p := range candidates[0] {
			if p != nil {
				names = append(names, *p)
			}
		}
		what := "key"
		if primary != nil {
			what = "primary key"
		}
		return nil, "Read-only: add the " + what + " columns (" + strings.Join(names, ", ") +
			") to the query to edit rows."
	}
	columns := make([]*model.EditColumn, len(origins))
	for i, o := range origins {
		if o == nil {
			continue
		}
		c := info.column(o.column)
		if c == nil {
			continue
		}
		// Generated columns cannot be written; key columns still need their
		// name for the WHERE clause.
		if c.generated && !containsInt(key, i) {
			continue
		}
		columns[i] = &model.EditColumn{Name: c.name, TypeName: c.columnType}
	}
	s := schema
	return &model.EditTarget{Schema: &s, Table: table, Columns: columns, Key: key}, ""
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// conversion is how a grid value is sent for a column type (COLUMN_TYPE).
type conversion int

const (
	// Text parameter; the server converts it to the column type.
	convText conversion = iota
	// TINYINT(1)/BOOLEAN: also accepts true and false.
	convBool
	// Binary strings and geometry, shown as 0x...: sent as hex to UNHEX().
	convHex
	// BIT, shown as a number: sent as an integer.
	convBit
	// VECTOR, shown as [1.5,-2].
	convVector
)

func conversionOf(columnType string) conversion {
	t := strings.ToLower(strings.TrimSpace(columnType))
	base := t
	if i := strings.IndexAny(t, "( "); i >= 0 {
		base = t[:i]
	}
	switch base {
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "geometry", "point",
		"linestring", "polygon", "multipoint", "multilinestring", "multipolygon",
		"geometrycollection", "geomcollection":
		return convHex
	case "bit":
		return convBit
	case "vector":
		return convVector
	case "bool", "boolean":
		return convBool
	case "tinyint":
		if strings.HasPrefix(t, "tinyint(1)") {
			return convBool
		}
	}
	return convText
}

// placeholder is the SQL for one bound value of the given conversion.
func placeholder(conv conversion, engine model.Engine) string {
	switch {
	case conv == convHex:
		return "UNHEX(?)"
	case conv == convVector && engine == model.MariaDB:
		return "VEC_FromText(?)"
	case conv == convVector:
		return "STRING_TO_VECTOR(?)"
	}
	return "?"
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// bindValue is the parameter for a grid value shown by formatBytes.
func bindValue(conv conversion, text string) (param, error) {
	switch conv {
	case convBool:
		t := strings.TrimSpace(text)
		switch {
		case strings.EqualFold(t, "true"):
			return textParam("1"), nil
		case strings.EqualFold(t, "false"):
			return textParam("0"), nil
		}
		return textParam(text), nil
	case convHex:
		if strings.Contains(text, "… (") {
			return param{}, apperr.New(apperr.Invalid, previewMsg)
		}
		t := strings.TrimSpace(text)
		digits := t
		if strings.HasPrefix(t, "0x") || strings.HasPrefix(t, "0X") {
			digits = t[2:]
		}
		valid := len(digits)%2 == 0
		for i := 0; valid && i < len(digits); i++ {
			valid = isHexDigit(digits[i])
		}
		if !valid {
			return param{}, apperr.New(apperr.Invalid, "Binary values are written in hexadecimal, like 0x00FF.")
		}
		return textParam(digits), nil
	case convBit:
		n, ok := parseBit(text)
		if !ok {
			return param{}, apperr.New(apperr.Invalid,
				"BIT values are written as a number, like 5, or as 0x05 or b'101'.")
		}
		return uintParam(n), nil
	}
	return textParam(text), nil
}

// parseUint parses like Rust's from_str_radix: an optional leading +.
func parseUint(s string, base int) (uint64, bool) {
	if len(s) > 1 && s[0] == '+' {
		s = s[1:]
	}
	if s == "" || s[0] == '+' || s[0] == '-' || strings.Contains(s, "_") {
		return 0, false
	}
	n, err := strconv.ParseUint(s, base, 64)
	return n, err == nil
}

// parseBit reads 21, 0x15 or b'10101'.
func parseBit(text string) (uint64, bool) {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "0x") || strings.HasPrefix(t, "0X") {
		h := t[2:]
		if h == "" || len(h) > 16 {
			return 0, false
		}
		return parseUint(h, 16)
	}
	if (strings.HasPrefix(t, "b'") || strings.HasPrefix(t, "B'")) && len(t) >= 3 && strings.HasSuffix(t, "'") {
		bits := t[2 : len(t)-1]
		if bits == "" || len(bits) > 64 {
			return 0, false
		}
		return parseUint(bits, 2)
	}
	return parseUint(t, 10)
}

// quoteIdent is a backtick-quoted identifier.
func quoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func tableRef(target *model.EditTarget) string {
	if target.Schema != nil && *target.Schema != "" {
		return quoteIdent(*target.Schema) + "." + quoteIdent(target.Table)
	}
	return quoteIdent(target.Table)
}

func editColumn(target *model.EditTarget, index int) (*model.EditColumn, error) {
	if index >= 0 && index < len(target.Columns) && target.Columns[index] != nil {
		return target.Columns[index], nil
	}
	return nil, apperr.Invalidf("Column %d of the result cannot be edited.", index+1)
}

// statement is one prepared statement for a grid change.
type statement struct {
	sql    string
	params []param
}

type assignment struct {
	col   *model.EditColumn
	value *string
}

// assignments are the values per table column; a column given twice keeps
// the last value.
func assignments(target *model.EditTarget, values []model.CellValue) ([]assignment, error) {
	var out []assignment
	for _, v := range values {
		col, err := editColumn(target, v.Column)
		if err != nil {
			return nil, err
		}
		found := false
		for i := range out {
			if sameColumn(out[i].col.Name, col.Name) {
				out[i].value = v.Value
				found = true
				break
			}
		}
		if !found {
			out = append(out, assignment{col: col, value: v.Value})
		}
	}
	return out, nil
}

// bound appends the parameter of one value and returns its placeholder.
func bound(col *model.EditColumn, v *string, engine model.Engine, params *[]param) (string, error) {
	conv := conversionOf(col.TypeName)
	if v == nil {
		*params = append(*params, param{})
	} else {
		p, err := bindValue(conv, *v)
		if err != nil {
			return "", err
		}
		*params = append(*params, p)
	}
	return placeholder(conv, engine), nil
}

// pushWhere appends " WHERE k1 = ? AND k2 IS NULL", with the key values in
// params.
func pushWhere(sb *strings.Builder, params *[]param, target *model.EditTarget, engine model.Engine,
	key []*string) error {
	if len(key) != len(target.Key) {
		return apperr.New(apperr.Invalid, "The row key does not match the result's key columns.")
	}
	for n, index := range target.Key {
		col, err := editColumn(target, index)
		if err != nil {
			return err
		}
		if n == 0 {
			sb.WriteString(" WHERE ")
		} else {
			sb.WriteString(" AND ")
		}
		sb.WriteString(quoteIdent(col.Name))
		if key[n] == nil {
			sb.WriteString(" IS NULL")
			continue
		}
		conv := conversionOf(col.TypeName)
		p, err := bindValue(conv, *key[n])
		if err != nil {
			return err
		}
		sb.WriteString(" = " + placeholder(conv, engine))
		*params = append(*params, p)
	}
	return nil
}

// buildChange is the statement for one change; nil when an update changes
// nothing.
func buildChange(target *model.EditTarget, engine model.Engine, change model.RowChange) (*statement, error) {
	table := tableRef(target)
	var params []param
	var sb strings.Builder
	switch change.Op {
	case model.OpUpdate:
		set, err := assignments(target, change.Values)
		if err != nil {
			return nil, err
		}
		if len(set) == 0 {
			return nil, nil
		}
		sb.WriteString("UPDATE " + table + " SET ")
		for n, a := range set {
			if n > 0 {
				sb.WriteString(", ")
			}
			p, err := bound(a.col, a.value, engine, &params)
			if err != nil {
				return nil, err
			}
			sb.WriteString(quoteIdent(a.col.Name) + " = " + p)
		}
		if err := pushWhere(&sb, &params, target, engine, change.Key); err != nil {
			return nil, err
		}
	case model.OpDelete:
		sb.WriteString("DELETE FROM " + table)
		if err := pushWhere(&sb, &params, target, engine, change.Key); err != nil {
			return nil, err
		}
	case model.OpInsert:
		set, err := assignments(target, change.Values)
		if err != nil {
			return nil, err
		}
		if len(set) == 0 {
			sb.WriteString("INSERT INTO " + table + " () VALUES ()")
			break
		}
		names := make([]string, len(set))
		holders := make([]string, len(set))
		for i, a := range set {
			names[i] = quoteIdent(a.col.Name)
			if holders[i], err = bound(a.col, a.value, engine, &params); err != nil {
				return nil, err
			}
		}
		sb.WriteString("INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") VALUES (" +
			strings.Join(holders, ", ") + ")")
	default:
		return nil, apperr.Invalidf("Unknown change %q.", change.Op)
	}
	return &statement{sql: sb.String(), params: params}, nil
}

// atRow adds the 1-based row number to an error about one change.
func atRow(err error, index int) error {
	e := *apperr.From(err)
	if e.Detail == "" {
		e.Detail = "Row " + strconv.Itoa(index+1) + " was not saved."
	}
	return &e
}

// matchedRows is the rows an UPDATE matched, from the OK packet's info text
// ("Rows matched: 1  Changed: 0  Warnings: 0"; translated servers keep the
// order). Affected rows count only changed rows.
func matchedRows(info string) (uint64, bool) {
	start := strings.IndexFunc(info, func(r rune) bool { return r >= '0' && r <= '9' })
	if start < 0 {
		return 0, false
	}
	end := start
	for end < len(info) && info[end] >= '0' && info[end] <= '9' {
		end++
	}
	n, err := strconv.ParseUint(info[start:end], 10, 64)
	return n, err == nil
}

func checkMatched(index int, matched uint64) error {
	row := strconv.Itoa(index + 1)
	switch matched {
	case 1:
		return nil
	case 0:
		return apperr.New(apperr.Database,
			"Row "+row+" was not saved: 0 rows matched its key (changed or removed by someone else).")
	}
	return apperr.New(apperr.Database, "Row "+row+" was not saved: "+strconv.FormatUint(matched, 10)+
		" rows matched its key, which must match one.")
}
