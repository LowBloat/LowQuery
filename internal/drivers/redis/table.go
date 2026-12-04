package redis

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/model"
)

// Replies as tables.

// grid holds rows of reply values before formatting.
type grid struct {
	names     []string
	rows      [][]value
	truncated bool
	notices   []string
}

func newGrid(names ...string) *grid {
	return &grid{names: names}
}

func (g *grid) finish() ([]model.ColumnInfo, []model.Row) {
	columns := make([]model.ColumnInfo, len(g.names))
	for i, name := range g.names {
		var values []value
		for _, r := range g.rows {
			if i < len(r) && r[i].typ != vNil {
				values = append(values, r[i])
			}
		}
		kind := columnKind(values)
		if name == "#" || name == "score" {
			kind = model.KindNumber
		}
		columns[i] = model.ColumnInfo{Name: name, TypeName: columnType(values), Kind: kind}
	}
	rows := make([]model.Row, len(g.rows))
	for i, r := range g.rows {
		row := make(model.Row, len(r))
		for j, v := range r {
			row[j] = cell(v)
		}
		rows[i] = row
	}
	return columns, rows
}

// limit keeps at most maxRows items (0 = all); true when some were dropped.
func limit[T any](items []T, maxRows int) ([]T, bool) {
	if maxRows > 0 && len(items) > maxRows {
		return items[:maxRows], true
	}
	return items, false
}

func isAggregate(v value) bool {
	switch v.typ {
	case vArray, vSet, vMap, vPush, vAttribute:
		return true
	}
	return false
}

func unwrapAttribute(v value) value {
	for v.typ == vAttribute && len(v.items) == 1 {
		v = v.items[0]
	}
	return v
}

// hasScores: sorted-set replies whose pairs are member and score.
func hasScores(name string, args [][]byte) bool {
	return strings.HasPrefix(name, "Z") &&
		(hasArg(args, "WITHSCORES") || name == "ZPOPMIN" || name == "ZPOPMAX")
}

// hasFieldPairs: commands whose RESP2 reply is a flat field/value list.
func hasFieldPairs(name string, args [][]byte) bool {
	switch name {
	case "HGETALL":
		return true
	case "CONFIG":
		return argIs(args, 1, "GET")
	case "HRANDFIELD":
		return hasArg(args, "WITHVALUES")
	}
	return false
}

func tabulate(name string, args [][]byte, v value, maxRows int) *grid {
	v = unwrapAttribute(v)
	if name == "INFO" {
		if text, ok := textOf(v); ok {
			rows, truncated := limit(infoRows(text), maxRows)
			g := newGrid("section", "key", "value")
			g.truncated = truncated
			for _, r := range rows {
				g.rows = append(g.rows, []value{simple(r[0]), simple(r[1]), simple(r[2])})
			}
			return g
		}
	}
	switch v.typ {
	case vArray, vSet, vPush:
		if v.typ == vArray && isScan(name) && len(v.items) == 2 && v.items[1].typ == vArray {
			items := v.items[1].items
			cursor := ""
			if c := cell(v.items[0]); c != nil {
				cursor = *c
			}
			var g *grid
			switch {
			case name == "HSCAN" && !hasArg(args, "NOVALUES"):
				g = pairs(items, "field", "value", maxRows)
			case name == "ZSCAN":
				g = pairs(items, "member", "score", maxRows)
			default:
				g = list(items, maxRows)
			}
			if cursor == "0" {
				g.notices = append(g.notices, "Next cursor: 0 (the scan is complete).")
			} else {
				g.notices = append(g.notices, "Next cursor: "+cursor)
			}
			return g
		}
		items := v.items
		if width := tupleWidth(items); width > 0 {
			var names []string
			switch {
			case width == 2 && hasScores(name, args):
				names = []string{"member", "score"}
			case width == 2 && (name == "XRANGE" || name == "XREVRANGE"):
				names = []string{"id", "fields"}
			default:
				for i := 1; i <= width; i++ {
					names = append(names, strconv.Itoa(i))
				}
			}
			g := &grid{names: names}
			items, g.truncated = limit(items, maxRows)
			for _, t := range items {
				g.rows = append(g.rows, t.items)
			}
			return g
		}
		flat := len(items)%2 == 0 && !slices.ContainsFunc(items, isAggregate)
		switch {
		case flat && hasScores(name, args):
			return pairs(items, "member", "score", maxRows)
		case flat && hasFieldPairs(name, args):
			return pairs(items, "field", "value", maxRows)
		}
		return list(items, maxRows)
	case vMap:
		g := newGrid("field", "value")
		entries, truncated := limit(v.pairs(), maxRows)
		g.truncated = truncated
		for _, e := range entries {
			g.rows = append(g.rows, []value{e[0], e[1]})
		}
		return g
	}
	g := newGrid("value")
	g.rows = [][]value{{v}}
	return g
}

func isScan(name string) bool {
	switch name {
	case "SCAN", "SSCAN", "HSCAN", "ZSCAN":
		return true
	}
	return false
}

// tupleWidth is the width of a non-empty list whose items are all arrays of
// the same length (at least 2), or 0.
func tupleWidth(items []value) int {
	width := 0
	for _, item := range items {
		if item.typ != vArray || len(item.items) < 2 || (width != 0 && width != len(item.items)) {
			return 0
		}
		width = len(item.items)
	}
	return width
}

func list(items []value, maxRows int) *grid {
	g := newGrid("#", "value")
	items, g.truncated = limit(items, maxRows)
	for i, v := range items {
		g.rows = append(g.rows, []value{integer(int64(i) + 1), v})
	}
	return g
}

// pairs lays out a flat [a1, b1, a2, b2...] list as two columns.
func pairs(items []value, a, b string, maxRows int) *grid {
	if len(items)%2 != 0 {
		return list(items, maxRows)
	}
	g := newGrid(a, b)
	rows := make([][]value, 0, len(items)/2)
	for i := 0; i+1 < len(items); i += 2 {
		rows = append(rows, []value{items[i], items[i+1]})
	}
	g.rows, g.truncated = limit(rows, maxRows)
	return g
}

// infoRows returns [section, key, value] rows from INFO text (# Section
// and key:value lines).
func infoRows(text string) [][3]string {
	section := ""
	var rows [][3]string
	for _, line := range lines(text) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if name, ok := strings.CutPrefix(line, "#"); ok {
			section = strings.TrimSpace(name)
			continue
		}
		key, val, _ := strings.Cut(line, ":")
		rows = append(rows, [3]string{section, key, val})
	}
	return rows
}

// lines splits text on \n, dropping the \r of \r\n endings.
func lines(text string) []string {
	out := strings.Split(text, "\n")
	if len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	for i, l := range out {
		out[i] = strings.TrimSuffix(l, "\r")
	}
	return out
}

// configValue is the value of CONFIG GET <one parameter> (a map in RESP3,
// a pair in RESP2).
func configValue(v value) (string, bool) {
	switch {
	case v.typ == vMap && len(v.items) >= 2:
		return textOf(v.items[len(v.items)-1])
	case v.typ == vArray && len(v.items) == 2:
		return textOf(v.items[1])
	}
	return "", false
}

func typeName(v value) string {
	switch v.typ {
	case vNil:
		return "nil"
	case vInt:
		return "integer"
	case vDouble:
		return "double"
	case vBool:
		return "boolean"
	case vBigNumber:
		return "big number"
	case vBulk, vSimple:
		return "string"
	case vVerbatim:
		return "verbatim string"
	case vArray, vPush:
		return "array"
	case vSet:
		return "set"
	case vMap, vAttribute:
		return "map"
	case vError:
		return "error"
	}
	return "other"
}

func columnType(values []value) string {
	if len(values) == 0 {
		return "nil"
	}
	first := typeName(values[0])
	for _, v := range values[1:] {
		if typeName(v) != first {
			return "mixed"
		}
	}
	return first
}

func columnKind(values []value) model.ValueKind {
	all := func(f func(value) bool) bool {
		for _, v := range values {
			if !f(v) {
				return false
			}
		}
		return true
	}
	switch {
	case len(values) == 0:
		return model.KindText
	case all(func(v value) bool { return v.typ == vInt || v.typ == vDouble || v.typ == vBigNumber }):
		return model.KindNumber
	case all(func(v value) bool { return v.typ == vBool }):
		return model.KindBool
	case all(isAggregate):
		return model.KindJSON
	}
	return model.KindText
}

// cell is the text of a value: scalars as they are, nested values as
// compact JSON-like text, errors inside a reply (EXEC) as
// "(error) CODE message". Nil is NULL.
func cell(v value) *string {
	switch {
	case v.typ == vNil:
		return nil
	case v.typ == vError:
		return model.Str(errorText(v))
	case isAggregate(v):
		var out strings.Builder
		writeNested(&out, v)
		return model.Str(out.String())
	}
	return model.Str(scalarText(v))
}

func scalarText(v value) string {
	switch v.typ {
	case vInt:
		return strconv.FormatInt(v.i, 10)
	case vDouble:
		return doubleText(v.f)
	case vBool:
		return strconv.FormatBool(v.b)
	case vBigNumber, vSimple, vVerbatim:
		return lossy(v.s)
	case vBulk:
		return text(v.s)
	case vNil:
		return ""
	}
	if c := cell(v); c != nil {
		return *c
	}
	return ""
}

// doubleText formats a double the way Rust prints an f64: shortest form,
// no exponent unless the plain form is longer than 24 characters.
func doubleText(d float64) string {
	switch {
	case math.IsNaN(d):
		return "nan"
	case math.IsInf(d, 1):
		return "inf"
	case math.IsInf(d, -1):
		return "-inf"
	}
	plain := strconv.FormatFloat(d, 'f', -1, 64)
	if len(plain) <= 24 {
		return plain
	}
	mantissa, exp, _ := strings.Cut(strconv.FormatFloat(d, 'e', -1, 64), "e")
	n, _ := strconv.Atoi(exp)
	return mantissa + "e" + strconv.Itoa(n)
}

func errorText(v value) string {
	if v.hasDetail {
		return "(error) " + v.code + " " + v.detail
	}
	return "(error) " + v.code
}

// text shows bytes as text when they are readable UTF-8, otherwise in
// redis-cli's quoted form with escapes ("\xff"), which never loses data.
func text(b []byte) string {
	if utf8.Valid(b) {
		readable := true
		for _, r := range string(b) {
			if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
				readable = false
				break
			}
		}
		if readable {
			return string(b)
		}
	}
	return repr(b)
}

// repr is redis-cli's sdscatrepr.
func repr(b []byte) string {
	var out strings.Builder
	out.Grow(len(b) + 2)
	out.WriteByte('"')
	for _, c := range b {
		switch {
		case c == '\\':
			out.WriteString(`\\`)
		case c == '"':
			out.WriteString(`\"`)
		case c == '\n':
			out.WriteString(`\n`)
		case c == '\r':
			out.WriteString(`\r`)
		case c == '\t':
			out.WriteString(`\t`)
		case c == 0x07:
			out.WriteString(`\a`)
		case c == 0x08:
			out.WriteString(`\b`)
		case c >= 0x20 && c <= 0x7e:
			out.WriteByte(c)
		default:
			fmt.Fprintf(&out, `\x%02x`, c)
		}
	}
	out.WriteByte('"')
	return out.String()
}

func lossy(b []byte) string { return strings.ToValidUTF8(string(b), "�") }

// jsonString writes s as a JSON string, escaping like serde_json: quotes,
// backslashes and control characters only.
func jsonString(out *strings.Builder, s string) {
	const hex = "0123456789abcdef"
	out.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			out.WriteString(`\"`)
		case r == '\\':
			out.WriteString(`\\`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case r == 0x08:
			out.WriteString(`\b`)
		case r == 0x0c:
			out.WriteString(`\f`)
		case r < 0x20:
			out.WriteString(`\u00`)
			out.WriteByte(hex[r>>4])
			out.WriteByte(hex[r&0xf])
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
}

// writeNested writes compact JSON-like text. Binary strings keep
// redis-cli escapes.
func writeNested(out *strings.Builder, v value) {
	switch v.typ {
	case vNil:
		out.WriteString("null")
	case vInt:
		out.WriteString(strconv.FormatInt(v.i, 10))
	case vDouble:
		if math.IsNaN(v.f) || math.IsInf(v.f, 0) {
			jsonString(out, doubleText(v.f))
		} else {
			out.WriteString(doubleText(v.f))
		}
	case vBool:
		out.WriteString(strconv.FormatBool(v.b))
	case vBigNumber:
		out.WriteString(lossy(v.s))
	case vBulk:
		if utf8.Valid(v.s) {
			jsonString(out, string(v.s))
		} else {
			out.WriteString(repr(v.s))
		}
	case vSimple, vVerbatim:
		jsonString(out, lossy(v.s))
	case vArray, vSet, vPush:
		out.WriteByte('[')
		for i, item := range v.items {
			if i > 0 {
				out.WriteByte(',')
			}
			writeNested(out, item)
		}
		out.WriteByte(']')
	case vMap:
		out.WriteByte('{')
		for i, e := range v.pairs() {
			if i > 0 {
				out.WriteByte(',')
			}
			switch e[0].typ {
			case vBulk, vSimple, vVerbatim:
				writeNested(out, e[0])
			default:
				var key strings.Builder
				writeNested(&key, e[0])
				jsonString(out, key.String())
			}
			out.WriteByte(':')
			writeNested(out, e[1])
		}
		out.WriteByte('}')
	case vAttribute:
		if len(v.items) == 1 {
			writeNested(out, v.items[0])
		} else {
			out.WriteString("null")
		}
	case vError:
		jsonString(out, errorText(v))
	default:
		out.WriteString("null")
	}
}

// textOf is the text of a string-like reply.
func textOf(v value) (string, bool) {
	switch v.typ {
	case vBulk, vSimple, vVerbatim:
		return lossy(v.s), true
	}
	return "", false
}

// bytesOf is the content of a bulk or simple string.
func bytesOf(v value) ([]byte, bool) {
	switch v.typ {
	case vBulk, vSimple:
		return v.s, true
	}
	return nil, false
}
