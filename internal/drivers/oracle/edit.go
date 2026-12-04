package oracle

// Applying grid changes. Values are bound as text and converted on the
// server with explicit formats (to_number on digits and an exponent,
// to_date/to_timestamp with a format mask), so nothing depends on the
// session's NLS settings.

import (
	"strconv"
	"strings"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// maxBindBytes is the largest string or RAW value bound as one value (the
// PL/SQL limit).
const maxBindBytes = 32767

// numberDigits is the number of digits an Oracle NUMBER mantissa can hold.
const numberDigits = 40

// colType says how a column's text is converted and bound.
type colType int

const (
	colNone colType = iota
	colNumber
	colBinaryFloat
	colBinaryDouble
	colDate
	colTimestamp
	colTimestampTZ
	colText
	colBinary
	colBool
)

// colTypeOf returns how the grid writes a column type. TIMESTAMP WITH LOCAL
// TIME ZONE, intervals, LONG, JSON, objects and the like stay read-only
// (colNone).
func colTypeOf(typeName string) colType {
	t := strings.ToUpper(strings.TrimSpace(typeName))
	if strings.HasPrefix(t, "TIMESTAMP") {
		switch {
		case strings.Contains(t, "LOCAL"):
			return colNone
		case strings.Contains(t, "TIME ZONE"):
			return colTimestampTZ
		default:
			return colTimestamp
		}
	}
	base := t
	if i := strings.IndexAny(base, "( "); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "NUMBER", "FLOAT", "INTEGER", "DECIMAL":
		return colNumber
	case "BINARY_FLOAT":
		return colBinaryFloat
	case "BINARY_DOUBLE":
		return colBinaryDouble
	case "DATE":
		return colDate
	case "VARCHAR2", "NVARCHAR2", "VARCHAR", "CHAR", "NCHAR", "CLOB", "NCLOB":
		return colText
	case "RAW", "BLOB":
		return colBinary
	case "BOOLEAN":
		return colBool
	}
	return colNone
}

type changeOp int

const (
	opUpdate changeOp = iota
	opDelete
	opInsert
)

type planned struct {
	// 1-based index of the change.
	row   int
	op    changeOp
	sql   string
	binds []any
}

// parseNumber reads `[-+]digits[.digits]` and returns it as
// `[-]digitsEexponent`, which to_number reads without a decimal or group
// character and so without depending on NLS settings.
func parseNumber(text string) (string, bool) {
	s := strings.TrimSpace(text)
	negative := false
	if rest, ok := strings.CutPrefix(s, "-"); ok {
		negative, s = true, rest
	} else {
		s = strings.TrimPrefix(s, "+")
	}
	intPart, frac, _ := strings.Cut(s, ".")
	if (intPart == "" && frac == "") || !allDigits(intPart) || !allDigits(frac) {
		return "", false
	}
	digits := strings.TrimLeft(intPart+frac, "0")
	exponent := -len(frac)
	trimmed := strings.TrimRight(digits, "0")
	exponent += len(digits) - len(trimmed)
	digits = trimmed
	if digits == "" {
		return "0", true
	}
	if len(digits) > numberDigits {
		return "", false
	}
	sign := ""
	if negative {
		sign = "-"
	}
	return sign + digits + "E" + strconv.Itoa(exponent), true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// floatText returns a BINARY_FLOAT/DOUBLE as an SQL expression: the
// special values by name, others as digits and an exponent for
// to_binary_float/to_binary_double.
func floatText(text string, bits int) (sqlName string, digits string, ok bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(text), bits)
	if err != nil {
		if ne, isNum := err.(*strconv.NumError); !isNum || ne.Err != strconv.ErrRange {
			return "", "", false
		}
	}
	prefix := "binary_double"
	if bits == 32 {
		prefix = "binary_float"
	}
	switch {
	case v != v:
		return prefix + "_nan", "", true
	case v > 0 && v*0.5 == v:
		return prefix + "_infinity", "", true
	case v < 0 && v*0.5 == v:
		return "-" + prefix + "_infinity", "", true
	}
	// 1.5e+00 -> 15E-1
	e := strconv.FormatFloat(v, 'e', -1, bits)
	mantissa, exp, _ := strings.Cut(e, "e")
	n, _ := strconv.Atoi(exp)
	intPart, frac, _ := strings.Cut(mantissa, ".")
	return "", intPart + frac + "E" + strconv.Itoa(n-len(frac)), true
}

// timestampValue is a parsed date and time with an optional offset.
type timestampValue struct {
	year, month, day, hour, minute, second, nanos int
	tz                                            string
}

// parseTimestamp reads the format the grid shows:
// `YYYY-MM-DD[ HH:MI:SS[.fffffffff]][ +HH:MM]` (`T` may separate date and
// time). tz is the offset as `+HH:MM`, empty when there is none.
func parseTimestamp(text string) (timestampValue, bool) {
	var v timestampValue
	num := func(s string) (int, bool) {
		if s == "" || !allDigits(s) {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		return n, err == nil
	}
	s := strings.TrimSpace(text)
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		return v, false
	}
	var ok1, ok2, ok3 bool
	v.year, ok1 = num(s[:4])
	v.month, ok2 = num(s[5:7])
	v.day, ok3 = num(s[8:10])
	if !ok1 || !ok2 || !ok3 || v.year == 0 || v.month < 1 || v.month > 12 || v.day < 1 {
		return v, false
	}
	if time.Date(v.year, time.Month(v.month), v.day, 0, 0, 0, 0, time.UTC).Day() != v.day {
		return v, false
	}
	rest := s[10:]
	if len(rest) >= 9 && (rest[0] == ' ' || rest[0] == 'T') && rest[3] == ':' && rest[6] == ':' {
		var okH, okM, okS bool
		v.hour, okH = num(rest[1:3])
		v.minute, okM = num(rest[4:6])
		v.second, okS = num(rest[7:9])
		if !okH || !okM || !okS || v.hour > 23 || v.minute > 59 || v.second > 59 {
			return v, false
		}
		rest = rest[9:]
		if f, ok := strings.CutPrefix(rest, "."); ok {
			n := 0
			for n < len(f) && f[n] >= '0' && f[n] <= '9' {
				n++
			}
			if n == 0 || n > 9 {
				return v, false
			}
			frac, _ := num(f[:n])
			for i := n; i < 9; i++ {
				frac *= 10
			}
			v.nanos = frac
			rest = f[n:]
		}
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	if rest != "" {
		if len(rest) != 6 || (rest[0] != '+' && rest[0] != '-') || rest[3] != ':' {
			return v, false
		}
		hh, okH := num(rest[1:3])
		mm, okM := num(rest[4:6])
		if !okH || !okM || hh > 14 || mm > 59 {
			return v, false
		}
		v.tz = rest
	}
	return v, true
}

func (v timestampValue) dateText() string {
	return pad(v.year, 4) + "-" + pad(v.month, 2) + "-" + pad(v.day, 2) + " " +
		pad(v.hour, 2) + ":" + pad(v.minute, 2) + ":" + pad(v.second, 2)
}

func (v timestampValue) timestampText() string {
	return v.dateText() + "." + pad(v.nanos, 9)
}

func pad(n, width int) string {
	s := strconv.Itoa(n)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

func parseHex(text string) ([]byte, bool) {
	s := strings.TrimSpace(text)
	if len(s)%2 != 0 {
		return nil, false
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(s); i += 2 {
		n, err := strconv.ParseUint(s[i:i+2], 16, 8)
		if err != nil {
			return nil, false
		}
		out[i/2] = byte(n)
	}
	return out, true
}

func parseBool(text string) (bool, bool) {
	switch strings.ToUpper(strings.TrimSpace(text)) {
	case "TRUE", "1":
		return true, true
	case "FALSE", "0":
		return false, true
	}
	return false, false
}

// quoteIdent quotes an identifier. Oracle names cannot contain double quotes.
func quoteIdent(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\"\x00") {
		return "", apperr.Invalidf("Invalid name: %s", name)
	}
	return `"` + name + `"`, nil
}

func tooLong(name string) error {
	return apperr.Invalidf("Column %s: values longer than %d bytes cannot be saved from the grid.", name, maxBindBytes)
}

// sqlBuilder collects the binds of one statement, numbered in order of
// appearance.
type sqlBuilder struct {
	binds []any
}

func (b *sqlBuilder) bind(v any) string {
	b.binds = append(b.binds, v)
	return ":" + strconv.Itoa(len(b.binds))
}

// value returns the SQL expression for a value of col: a bind, wrapped in
// the conversion its type needs.
func (b *sqlBuilder) value(col *model.EditColumn, text string) (string, error) {
	name := col.Name
	bad := func(what string) error {
		return apperr.Invalidf("Column %s: '%s' is not a valid %s.", name, text, what)
	}
	switch colTypeOf(col.TypeName) {
	case colNumber:
		n, ok := parseNumber(text)
		if !ok {
			return "", bad("number")
		}
		return "to_number(" + b.bind(n) + ")", nil
	case colBinaryFloat, colBinaryDouble:
		bits, fn := 64, "to_binary_double"
		if colTypeOf(col.TypeName) == colBinaryFloat {
			bits, fn = 32, "to_binary_float"
		}
		special, digits, ok := floatText(text, bits)
		if !ok {
			return "", bad("number")
		}
		if special != "" {
			return special, nil
		}
		return fn + "(" + b.bind(digits) + ")", nil
	case colDate:
		v, ok := parseTimestamp(text)
		if !ok || v.tz != "" || v.nanos != 0 {
			return "", bad("date (YYYY-MM-DD HH:MI:SS)")
		}
		return "to_date(" + b.bind(v.dateText()) + ", 'YYYY-MM-DD HH24:MI:SS')", nil
	case colTimestamp:
		v, ok := parseTimestamp(text)
		if !ok || v.tz != "" {
			return "", bad("timestamp (YYYY-MM-DD HH:MI:SS.FF)")
		}
		return "to_timestamp(" + b.bind(v.timestampText()) + ", 'YYYY-MM-DD HH24:MI:SS.FF9')", nil
	case colTimestampTZ:
		v, ok := parseTimestamp(text)
		if !ok || v.tz == "" {
			return "", bad("timestamp with time zone (YYYY-MM-DD HH:MI:SS.FF +HH:MM)")
		}
		return "to_timestamp_tz(" + b.bind(v.timestampText()+" "+v.tz) + ", 'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM')", nil
	case colText:
		if len(text) > maxBindBytes {
			return "", tooLong(name)
		}
		return b.bind(text), nil
	case colBinary:
		if strings.Contains(text, "… (") {
			return "", apperr.Invalidf("This value is only a preview and cannot be saved.")
		}
		data, ok := parseHex(text)
		if !ok {
			return "", bad("hexadecimal value")
		}
		if len(data) > maxBindBytes {
			return "", tooLong(name)
		}
		return b.bind(data), nil
	case colBool:
		v, ok := parseBool(text)
		if !ok {
			return "", bad("boolean (TRUE or FALSE)")
		}
		// A literal: go-ora binds booleans with a type the server only
		// accepts from clients that announce it.
		if v {
			return "true", nil
		}
		return "false", nil
	}
	return "", apperr.Invalidf("Column %s cannot be edited here.", name)
}

func (b *sqlBuilder) valueOrNull(col *model.EditColumn, value *string) (string, error) {
	if value == nil {
		return "null", nil
	}
	return b.value(col, *value)
}

// keyFilter returns `k1 = :n and k2 is null ...`.
func (b *sqlBuilder) keyFilter(keyCols []*model.EditColumn, key []*string) (string, error) {
	if len(key) != len(keyCols) {
		return "", apperr.Invalidf("The row key does not match the result.")
	}
	parts := make([]string, len(key))
	for i, col := range keyCols {
		ident, err := quoteIdent(col.Name)
		if err != nil {
			return "", err
		}
		if key[i] == nil {
			parts[i] = ident + " is null"
			continue
		}
		expr, err := b.value(col, *key[i])
		if err != nil {
			return "", err
		}
		parts[i] = ident + " = " + expr
	}
	return strings.Join(parts, " and "), nil
}

func editColumn(target *model.EditTarget, index int) (*model.EditColumn, error) {
	if index < 0 || index >= len(target.Columns) || target.Columns[index] == nil {
		return nil, apperr.Invalidf("Result column %d cannot be edited.", index+1)
	}
	return target.Columns[index], nil
}

type columnValue struct {
	col   *model.EditColumn
	value *string
}

// changeValues returns the values by table column; a column given twice
// keeps the last value.
func changeValues(target *model.EditTarget, values []model.CellValue) ([]columnValue, error) {
	out := make([]columnValue, 0, len(values))
	for _, v := range values {
		col, err := editColumn(target, v.Column)
		if err != nil {
			return nil, err
		}
		replaced := false
		for i := range out {
			if out[i].col.Name == col.Name {
				out[i].value = v.Value
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, columnValue{col: col, value: v.Value})
		}
	}
	return out, nil
}

// planChanges builds every statement before anything runs, so bad input
// changes nothing.
func planChanges(req model.ApplyRequest) ([]planned, error) {
	target := &req.Target
	table, err := quoteIdent(target.Table)
	if err != nil {
		return nil, err
	}
	if target.Schema != nil {
		schema, err := quoteIdent(*target.Schema)
		if err != nil {
			return nil, err
		}
		table = schema + "." + table
	}
	keyCols := make([]*model.EditColumn, len(target.Key))
	for i, k := range target.Key {
		if keyCols[i], err = editColumn(target, k); err != nil {
			return nil, err
		}
	}
	out := make([]planned, 0, len(req.Changes))
	for n, change := range req.Changes {
		var b sqlBuilder
		p := planned{row: n + 1}
		switch change.Op {
		case model.OpUpdate:
			values, err := changeValues(target, change.Values)
			if err != nil {
				return nil, err
			}
			if len(values) == 0 {
				continue
			}
			sets := make([]string, len(values))
			for i, v := range values {
				expr, err := b.valueOrNull(v.col, v.value)
				if err != nil {
					return nil, err
				}
				ident, err := quoteIdent(v.col.Name)
				if err != nil {
					return nil, err
				}
				sets[i] = ident + " = " + expr
			}
			filter, err := b.keyFilter(keyCols, change.Key)
			if err != nil {
				return nil, err
			}
			p.op = opUpdate
			p.sql = "update " + table + " set " + strings.Join(sets, ", ") + " where " + filter
		case model.OpDelete:
			filter, err := b.keyFilter(keyCols, change.Key)
			if err != nil {
				return nil, err
			}
			p.op = opDelete
			p.sql = "delete from " + table + " where " + filter
		case model.OpInsert:
			values, err := changeValues(target, change.Values)
			if err != nil {
				return nil, err
			}
			p.op = opInsert
			if len(values) == 0 {
				// Oracle has no DEFAULT VALUES: name one column as DEFAULT.
				var first *model.EditColumn
				for _, c := range target.Columns {
					if c != nil {
						first = c
						break
					}
				}
				if first == nil {
					return nil, apperr.Invalidf("This result has no editable columns.")
				}
				ident, err := quoteIdent(first.Name)
				if err != nil {
					return nil, err
				}
				p.sql = "insert into " + table + " (" + ident + ") values (default)"
			} else {
				names := make([]string, len(values))
				exprs := make([]string, len(values))
				for i, v := range values {
					if names[i], err = quoteIdent(v.col.Name); err != nil {
						return nil, err
					}
					if exprs[i], err = b.valueOrNull(v.col, v.value); err != nil {
						return nil, err
					}
				}
				p.sql = "insert into " + table + " (" + strings.Join(names, ", ") + ") values (" +
					strings.Join(exprs, ", ") + ")"
			}
		default:
			return nil, apperr.Invalidf("Unknown change: %s.", change.Op)
		}
		p.binds = b.binds
		out = append(out, p)
	}
	return out, nil
}

func notSaved(row int, matched int64) error {
	if matched == 0 {
		return apperr.Newf(apperr.Database,
			"Row %d was not saved: 0 rows matched its key (changed or removed by someone else).", row)
	}
	return apperr.Newf(apperr.Database, "Row %d was not saved: %d rows matched its key.", row, matched)
}
