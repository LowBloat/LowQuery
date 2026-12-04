package sqlite

import (
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// declaredKind is the kind for a declared type, following SQLite's affinity
// rules plus the common names for booleans, dates and JSON.
func declaredKind(decl string) model.ValueKind {
	t := strings.ToUpper(decl)
	has := func(s string) bool { return strings.Contains(t, s) }
	switch {
	case has("BOOL"):
		return model.KindBool
	case has("JSON"):
		return model.KindJSON
	case has("DATE") || has("TIME"):
		return model.KindTemporal
	case has("INT"):
		return model.KindNumber
	case has("CHAR") || has("CLOB") || has("TEXT") || has("STRING") || has("UUID"):
		return model.KindText
	case has("BLOB") || has("BINARY"):
		return model.KindBinary
	case has("REAL") || has("FLOA") || has("DOUB") || has("NUM") || has("DEC") || has("MONEY"):
		return model.KindNumber
	}
	return model.KindOther
}

// className names a storage class; zero (no value seen) is NULL.
func className(class sqlite3.Datatype) string {
	switch class {
	case sqlite3.INTEGER:
		return "INTEGER"
	case sqlite3.FLOAT:
		return "REAL"
	case sqlite3.TEXT:
		return "TEXT"
	case sqlite3.BLOB:
		return "BLOB"
	}
	return "NULL"
}

func classKind(class sqlite3.Datatype) model.ValueKind {
	switch class {
	case sqlite3.INTEGER, sqlite3.FLOAT:
		return model.KindNumber
	case sqlite3.TEXT:
		return model.KindText
	case sqlite3.BLOB:
		return model.KindBinary
	}
	return model.KindOther
}

// cell formats column i of the current row, of storage class t; binary
// values show their first limit bytes.
func cell(stmt *sqlite3.Stmt, i int, t sqlite3.Datatype, limit int) *string {
	var s string
	switch t {
	case sqlite3.NULL:
		return nil
	case sqlite3.INTEGER:
		s = strconv.FormatInt(stmt.ColumnInt64(i), 10)
	case sqlite3.FLOAT:
		s = formatReal(stmt.ColumnFloat(i))
	case sqlite3.BLOB:
		s = blob(stmt.ColumnRawBlob(i), limit)
	default:
		s = lossyUTF8(stmt.ColumnRawText(i))
	}
	return &s
}

// lossyUTF8 replaces invalid UTF-8 with U+FFFD.
func lossyUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			out.WriteRune(utf8.RuneError)
		} else {
			out.Write(b[:size])
		}
		b = b[size:]
	}
	return out.String()
}

// formatReal is the shortest text that reads back as the same double. It
// always shows it is a REAL (3.0, 1.0e+300), like the sqlite3 shell.
func formatReal(v float64) string {
	if math.IsNaN(v) {
		return "NaN"
	}
	if math.IsInf(v, 1) {
		return "Inf"
	}
	if math.IsInf(v, -1) {
		return "-Inf"
	}
	abs := math.Abs(v)
	if abs != 0 && (abs < 1e-5 || abs >= 1e16) {
		s := strconv.FormatFloat(v, 'e', -1, 64)
		mantissa, exp, _ := strings.Cut(s, "e")
		if !strings.Contains(mantissa, ".") {
			mantissa += ".0"
		}
		n, _ := strconv.Atoi(exp)
		sign := "+"
		if n < 0 {
			sign = "-"
			n = -n
		}
		return mantissa + "e" + sign + strconv.Itoa(n)
	}
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// blob writes X'00FF' like a blob literal; values longer than limit show
// their first limit bytes and the full size.
func blob(b []byte, limit int) string {
	shown := b[:min(len(b), limit)]
	var s strings.Builder
	s.Grow(len(shown)*2 + 3)
	s.WriteString("X'")
	s.WriteString(strings.ToUpper(hex.EncodeToString(shown)))
	s.WriteByte('\'')
	if len(b) > len(shown) {
		s.WriteString("… (" + strconv.Itoa(len(b)) + " bytes)")
	}
	return s.String()
}

type affinityKind int

const (
	affInteger affinityKind = iota
	affText
	affBlob
	affReal
	affNumeric
)

// affinity is the column affinity of a declared type (SQLite "Datatypes",
// 3.1).
func affinity(decl string) affinityKind {
	t := strings.ToUpper(decl)
	has := func(s string) bool { return strings.Contains(t, s) }
	switch {
	case has("INT"):
		return affInteger
	case has("CHAR") || has("CLOB") || has("TEXT"):
		return affText
	case has("BLOB") || strings.TrimSpace(t) == "":
		return affBlob
	case has("REAL") || has("FLOA") || has("DOUB"):
		return affReal
	}
	return affNumeric
}

// toValue converts grid text back to a value for a column with the declared
// type: nil, int64, float64, string or []byte. Numeric affinities bind
// numbers; columns without affinity (BLOB or no type) keep their storage
// class through the display format: X'..' is a blob, and text that the
// formatter would print for an integer or real is that number.
func toValue(text *string, decl string) (any, error) {
	if text == nil {
		return nil, nil
	}
	t := *text
	if strings.HasPrefix(t, "X'") && strings.Contains(t, "'… (") {
		return nil, apperr.Invalidf("This value is only a preview and cannot be saved.")
	}
	switch affinity(decl) {
	case affInteger, affReal, affNumeric:
		trimmed := strings.TrimSpace(t)
		boolean := strings.Contains(strings.ToUpper(decl), "BOOL")
		switch {
		case boolean && strings.EqualFold(trimmed, "true"):
			return int64(1), nil
		case boolean && strings.EqualFold(trimmed, "false"):
			return int64(0), nil
		}
		if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return i, nil
		}
		if f, ok := parseReal(trimmed); ok {
			return f, nil
		}
	case affBlob:
		if b, ok := hexBlob(t); ok {
			return b, nil
		}
		if i, err := strconv.ParseInt(t, 10, 64); err == nil && strconv.FormatInt(i, 10) == t {
			return i, nil
		}
		if f, ok := parseReal(t); ok && formatReal(f) == t {
			return f, nil
		}
	}
	return t, nil
}

// parseReal reads a decimal or exponent literal, or the Inf the formatter
// prints.
func parseReal(t string) (float64, bool) {
	switch t {
	case "Inf", "+Inf":
		return math.Inf(1), true
	case "-Inf":
		return math.Inf(-1), true
	}
	digit := false
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case strings.IndexByte("+-.eE", c) >= 0:
		default:
			return 0, false
		}
	}
	if !digit {
		return 0, false
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		// Out of range reads as infinity or zero, as in Rust.
		var ne *strconv.NumError
		if errors.As(err, &ne) && ne.Err == strconv.ErrRange {
			return f, true
		}
		return 0, false
	}
	return f, true
}

// hexBlob reads the bytes of an X'00FF' literal.
func hexBlob(t string) ([]byte, bool) {
	var rest string
	switch {
	case strings.HasPrefix(t, "X'"):
		rest = t[2:]
	case strings.HasPrefix(t, "x'"):
		rest = t[2:]
	default:
		return nil, false
	}
	digits, ok := strings.CutSuffix(rest, "'")
	if !ok || len(digits)%2 != 0 {
		return nil, false
	}
	b, err := hex.DecodeString(digits)
	if err != nil {
		return nil, false
	}
	if b == nil {
		b = []byte{}
	}
	return b, true
}
