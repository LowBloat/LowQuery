package mysql

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

// Column types of the protocol.
const (
	typeDecimal    = 0
	typeTiny       = 1
	typeShort      = 2
	typeLong       = 3
	typeFloat      = 4
	typeDouble     = 5
	typeNull       = 6
	typeTimestamp  = 7
	typeLongLong   = 8
	typeInt24      = 9
	typeDate       = 10
	typeTime       = 11
	typeDateTime   = 12
	typeYear       = 13
	typeNewDate    = 14
	typeVarChar    = 15
	typeBit        = 16
	typeTimestamp2 = 17
	typeDateTime2  = 18
	typeTime2      = 19
	typeVector     = 242
	typeJSON       = 245
	typeNewDecimal = 246
	typeEnum       = 247
	typeSet        = 248
	typeTinyBlob   = 249
	typeMediumBlob = 250
	typeLongBlob   = 251
	typeBlob       = 252
	typeVarString  = 253
	typeString     = 254
	typeGeometry   = 255
)

// Column flags.
const (
	flagUnsigned = 32
	flagEnum     = 256
	flagSet      = 2048
)

const (
	binaryPreviewBytes = 32 * 1024
	maxWarnings        = 100
	// Character set number of `binary` (BLOB, BINARY, VARBINARY).
	binaryCharset = 63
	// ER_QUERY_INTERRUPTED.
	queryInterrupted = 1317
)

// lossyText turns bytes into text, replacing invalid UTF-8.
func lossyText(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

// formatBytes formats a text-protocol value. The server already printed
// numbers and dates (zero dates included); binary strings become 0x... and
// BIT a number. limit is the number of binary bytes shown (BinaryLimit).
func formatBytes(t byte, charset uint16, b []byte, limit int) string {
	switch {
	case t == typeBit && len(b) <= 8:
		var n uint64
		for _, x := range b {
			n = n<<8 | uint64(x)
		}
		return strconv.FormatUint(n, 10)
	case t == typeJSON:
		return lossyText(b)
	case t == typeVector && len(b)%4 == 0:
		items := make([]string, len(b)/4)
		for i := range items {
			items[i] = formatFloat32(math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:])))
		}
		return "[" + strings.Join(items, ",") + "]"
	case t == typeGeometry || t == typeBit || t == typeVector:
		return hexText(b, limit)
	case isStringType(t) && charset == binaryCharset:
		return hexText(b, limit)
	}
	return lossyText(b)
}

// formatFloat32 writes a float the way Rust's Display does: the shortest
// text that reads back the same, never in exponent form.
func formatFloat32(f float32) string {
	switch {
	case math.IsInf(float64(f), 1):
		return "inf"
	case math.IsInf(float64(f), -1):
		return "-inf"
	}
	return strconv.FormatFloat(float64(f), 'f', -1, 32)
}

func isStringType(t byte) bool {
	switch t {
	case typeVarChar, typeVarString, typeString, typeTinyBlob, typeMediumBlob, typeLongBlob, typeBlob:
		return true
	}
	return false
}

// hexText is 0x + uppercase hexadecimal, the way the mysql client shows
// binary data, cut to limit bytes.
func hexText(b []byte, limit int) string {
	shown := b[:min(len(b), limit)]
	const digits = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(2 + len(shown)*2)
	sb.WriteString("0x")
	for _, x := range shown {
		sb.WriteByte(digits[x>>4])
		sb.WriteByte(digits[x&0x0f])
	}
	if len(b) > len(shown) {
		sb.WriteString("… (" + strconv.Itoa(len(b)) + " bytes)")
	}
	return sb.String()
}

func valueKind(t byte, charset uint16) model.ValueKind {
	switch t {
	case typeTiny, typeShort, typeInt24, typeLong, typeLongLong, typeDecimal, typeNewDecimal,
		typeFloat, typeDouble, typeBit:
		return model.KindNumber
	case typeDate, typeNewDate, typeTime, typeTime2, typeDateTime, typeDateTime2, typeTimestamp,
		typeTimestamp2, typeYear:
		return model.KindTemporal
	case typeJSON:
		return model.KindJSON
	case typeGeometry:
		return model.KindBinary
	}
	if isStringType(t) && charset == binaryCharset {
		return model.KindBinary
	}
	if isStringType(t) || t == typeEnum || t == typeSet {
		return model.KindText
	}
	return model.KindOther
}

// typeName is the type from the result metadata (INT UNSIGNED, VARBINARY...).
func typeName(t byte, flags uint16, charset uint16) string {
	binary := charset == binaryCharset
	var name string
	switch t {
	case typeDecimal, typeNewDecimal:
		name = "DECIMAL"
	case typeTiny:
		name = "TINYINT"
	case typeShort:
		name = "SMALLINT"
	case typeInt24:
		name = "MEDIUMINT"
	case typeLong:
		name = "INT"
	case typeLongLong:
		name = "BIGINT"
	case typeFloat:
		name = "FLOAT"
	case typeDouble:
		name = "DOUBLE"
	case typeNull:
		name = "NULL"
	case typeTimestamp, typeTimestamp2:
		name = "TIMESTAMP"
	case typeDate, typeNewDate:
		name = "DATE"
	case typeTime, typeTime2:
		name = "TIME"
	case typeDateTime, typeDateTime2:
		name = "DATETIME"
	case typeYear:
		name = "YEAR"
	case typeBit:
		name = "BIT"
	case typeJSON:
		name = "JSON"
	case typeVector:
		name = "VECTOR"
	case typeGeometry:
		name = "GEOMETRY"
	case typeEnum:
		name = "ENUM"
	case typeSet:
		name = "SET"
	case typeString:
		switch {
		case flags&flagEnum != 0:
			name = "ENUM"
		case flags&flagSet != 0:
			name = "SET"
		case binary:
			name = "BINARY"
		default:
			name = "CHAR"
		}
	case typeVarChar, typeVarString:
		if binary {
			name = "VARBINARY"
		} else {
			name = "VARCHAR"
		}
	case typeTinyBlob, typeMediumBlob, typeLongBlob, typeBlob:
		if binary {
			name = "BLOB"
		} else {
			name = "TEXT"
		}
	default:
		name = "UNKNOWN"
	}
	numeric := valueKind(t, charset) == model.KindNumber && t != typeBit
	if numeric && flags&flagUnsigned != 0 {
		return name + " UNSIGNED"
	}
	return name
}

func columnInfos(cols []column) []model.ColumnInfo {
	out := make([]model.ColumnInfo, len(cols))
	for i, c := range cols {
		out[i] = model.ColumnInfo{
			Name:     c.name,
			TypeName: typeName(c.typ, c.flags, c.charset),
			Kind:     valueKind(c.typ, c.charset),
		}
	}
	return out
}

func formatRow(cols []column, values [][]byte, limit int) model.Row {
	row := make(model.Row, len(cols))
	for i, c := range cols {
		if i < len(values) && values[i] != nil {
			v := formatBytes(c.typ, c.charset, values[i], limit)
			row[i] = &v
		}
	}
	return row
}

// productVersion is "MySQL 8.4.2" or "MariaDB 11.4.2", from VERSION().
func productVersion(version string) string {
	v := strings.TrimSpace(version)
	mariadb := strings.Contains(strings.ToLower(v), "mariadb")
	// Old MariaDB servers prefix the version with 5.5.5- for compatibility.
	if mariadb {
		v = strings.TrimPrefix(v, "5.5.5-")
	}
	number, _, _ := strings.Cut(v, "-")
	if mariadb {
		return "MariaDB " + number
	}
	return "MySQL " + number
}

// defaultExpr is COLUMN_DEFAULT as an SQL expression. MariaDB already
// writes literals quoted (and a NULL default as NULL); MySQL writes the bare
// value and marks expressions with DEFAULT_GENERATED.
func defaultExpr(value, extra string, mariadb bool) *string {
	if mariadb {
		if strings.EqualFold(value, "NULL") {
			return nil
		}
		return &value
	}
	if strings.Contains(strings.ToUpper(extra), "DEFAULT_GENERATED") {
		lower := strings.ToLower(value)
		for _, p := range []string{"current_timestamp", "now(", "localtime", "current_date"} {
			if strings.HasPrefix(lower, p) {
				return &value
			}
		}
		e := "(" + value + ")"
		return &e
	}
	if strings.HasPrefix(value, "b'") {
		return &value
	}
	e := "'" + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), "'", "''") + "'"
	return &e
}

func isSystemSchema(name string) bool {
	switch strings.ToLower(name) {
	case "mysql", "information_schema", "performance_schema", "sys":
		return true
	}
	return false
}

// prepareSQL drops the trailing ; (the interface may keep it) and spaces.
func prepareSQL(sql string) string {
	text := strings.TrimRightFunc(sql, isSpace)
	for strings.HasSuffix(text, ";") {
		text = strings.TrimRightFunc(text[:len(text)-1], isSpace)
	}
	return text
}

// isSpace is Unicode White_Space, as Rust's trim.
func isSpace(r rune) bool { return unicode.IsSpace(r) }

func firstKeyword(sql string) string {
	if kw := drivers.FirstKeywords(sql, 1); len(kw) > 0 {
		return kw[0]
	}
	return ""
}

// isSelectLike says whether sql_select_limit applies to the statement's
// top-level SELECT.
func isSelectLike(sql string) bool {
	switch firstKeyword(sql) {
	case "SELECT", "WITH", "TABLE", "VALUES":
		return true
	case "":
		return strings.HasPrefix(skipComments(sql), "(")
	}
	return false
}

func skipComments(sql string) string {
	s := strings.TrimLeftFunc(sql, isSpace)
	for {
		switch {
		case strings.HasPrefix(s, "--") || strings.HasPrefix(s, "#"):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = strings.TrimLeftFunc(s[i+1:], isSpace)
			} else {
				s = ""
			}
		case strings.HasPrefix(s, "/*"):
			if i := strings.Index(s[2:], "*/"); i >= 0 {
				s = strings.TrimLeftFunc(s[2+i+2:], isSpace)
			} else {
				s = ""
			}
		default:
			return s
		}
	}
}

// isDDL says whether the statement changes the structure the editing cache
// describes.
func isDDL(sql string) bool {
	switch firstKeyword(sql) {
	case "CREATE", "ALTER", "DROP", "RENAME":
		return true
	}
	return false
}

// errorPosition is the position (0-based, in characters) of a syntax error,
// from MySQL's "... near '<rest of the statement>' at line N". The quoted
// text is the statement from the error on, cut at 80 characters.
func errorPosition(sql, message string) *int {
	const near, atLine = " near '", "' at line "
	start := strings.Index(message, near)
	end := strings.LastIndex(message, atLine)
	if start < 0 || end < 0 {
		return nil
	}
	start += len(near)
	if end < start {
		return nil
	}
	snippet := message[start:end]
	digits := message[end+len(atLine):]
	n := 0
	for n < len(digits) && digits[n] >= '0' && digits[n] <= '9' {
		n++
	}
	line, err := strconv.Atoi(digits[:n])
	if err != nil {
		return nil
	}
	var b int
	switch {
	case snippet == "":
		// The statement ended too early.
		b = len(strings.TrimRightFunc(sql, isSpace))
	case strings.HasSuffix(sql, snippet):
		b = len(sql) - len(snippet)
	default:
		lineStart := 0
		for i := 1; i < line; i++ {
			nl := strings.IndexByte(sql[lineStart:], '\n')
			if nl < 0 {
				return nil
			}
			lineStart += nl + 1
		}
		at := strings.Index(sql[lineStart:], snippet)
		if at < 0 {
			return nil
		}
		b = lineStart + at
	}
	p := utf8.RuneCountInString(sql[:b])
	return &p
}

// stringLiteral is a string literal that reads the same whatever sql_mode
// says about backslashes: hexadecimal with a character set introducer.
func stringLiteral(s string) string {
	const digits = "0123456789ABCDEF"
	var sb strings.Builder
	sb.Grow(12 + len(s)*2)
	sb.WriteString("_utf8mb4 X'")
	for i := 0; i < len(s); i++ {
		sb.WriteByte(digits[s[i]>>4])
		sb.WriteByte(digits[s[i]&0x0f])
	}
	sb.WriteByte('\'')
	return sb.String()
}

// bindLiterals replaces each ? outside quotes and backticks with the
// string literal of the next value. Metadata queries use it.
func bindLiterals(sql string, values ...string) string {
	var sb strings.Builder
	next := 0
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch c {
		case '\'', '"', '`':
			j := i + 1
			for j < len(sql) && sql[j] != c {
				if sql[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			j = min(j, len(sql)-1)
			sb.WriteString(sql[i : j+1])
			i = j
		case '?':
			if next < len(values) {
				sb.WriteString(stringLiteral(values[next]))
				next++
			} else {
				sb.WriteByte(c)
			}
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}
