package clickhouse

// Results arrive as TabSeparatedWithNamesAndTypes: a line of names, a line of
// types, then a line per row. The server formats every value, so types this
// client has never heard of still show as clickhouse-client shows them. The
// format is unambiguous: NULL is \N and a text "\N" is \\N.

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

const resultFormat = "TabSeparatedWithNamesAndTypes"

// baseType strips the wrappers that do not change how a value is written:
// LowCardinality(Nullable(String)) is String, SimpleAggregateFunction(max,
// DateTime) is DateTime. What is left keeps its arguments.
func baseType(t string) string {
	t = strings.TrimSpace(t)
	for {
		name, args, ok := splitType(t)
		if !ok {
			return t
		}
		switch name {
		case "Nullable", "LowCardinality":
			t = args
		case "SimpleAggregateFunction":
			i := topLevelComma(args)
			if i < 0 {
				return t
			}
			t = strings.TrimSpace(args[i+1:])
		default:
			return t
		}
	}
}

// splitType splits Name(arguments).
func splitType(t string) (name, args string, ok bool) {
	i := strings.IndexByte(t, '(')
	if i < 0 || !strings.HasSuffix(t, ")") {
		return t, "", false
	}
	return t[:i], strings.TrimSpace(t[i+1 : len(t)-1]), true
}

// topLevelComma is the first comma outside parentheses and quotes.
func topLevelComma(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '\'', '`':
			q := s[i]
			for i++; i < len(s) && s[i] != q; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func typeFamily(t string) string {
	name, _, _ := splitType(baseType(t))
	return name
}

// nullable says whether a column of type t takes NULL.
func nullable(t string) bool {
	return strings.HasPrefix(t, "Nullable(") || strings.HasPrefix(t, "LowCardinality(Nullable(") ||
		strings.HasPrefix(t, "Variant(") || t == "Dynamic" || strings.HasPrefix(t, "Dynamic(")
}

// ColumnKind is the kind of value a column of type t holds.
func ColumnKind(t string) model.ValueKind {
	name := typeFamily(t)
	switch {
	case name == "Bool":
		return model.KindBool
	case isNumeric(name):
		return model.KindNumber
	case name == "Date", name == "Date32", name == "DateTime", name == "DateTime64", name == "Time", name == "Time64":
		return model.KindTemporal
	case name == "JSON", name == "Object":
		return model.KindJSON
	case name == "String", name == "FixedString", name == "UUID", name == "IPv4", name == "IPv6",
		strings.HasPrefix(name, "Enum"):
		return model.KindText
	case name == "AggregateFunction":
		return model.KindBinary
	}
	return model.KindOther
}

func isNumeric(name string) bool {
	for _, p := range []string{"UInt", "Int", "Float", "BFloat", "Decimal"} {
		if rest, ok := strings.CutPrefix(name, p); ok && (rest == "" || (rest[0] >= '0' && rest[0] <= '9')) {
			return true
		}
	}
	return false
}

// composite types are written as one literal (['a','b'], (1,'x'), {'k':1}),
// already escaped inside: the TSV layer adds no escapes of its own.
func composite(name string) bool {
	switch name {
	case "Array", "Tuple", "Map", "Nested", "Point", "Ring", "LineString", "MultiLineString", "Polygon",
		"MultiPolygon", "Geometry":
		return true
	}
	return false
}

// decoder turns the cells of one column into values.
type decoder struct {
	family string
	// Bytes of a binary value shown before cutting it; negative keeps the
	// value as raw bytes (exports).
	preview int
}

// decode returns nil for NULL. Text that is not UTF-8 and aggregation states
// are shown as 0x...
func (d decoder) decode(cell []byte) *string {
	if len(cell) == 2 && cell[0] == '\\' && cell[1] == 'N' {
		return nil
	}
	raw := composite(d.family)
	if !raw && (d.family == "Variant" || d.family == "Dynamic") && len(cell) > 0 {
		// The value's own type is not in the header; composites start with
		// their bracket.
		raw = cell[0] == '[' || cell[0] == '(' || cell[0] == '{'
	}
	var v string
	if raw {
		v = string(cell)
	} else {
		v = unescape(cell)
	}
	if d.family == "FixedString" && utf8.ValidString(v) {
		// Padding the server adds back.
		v = strings.TrimRight(v, "\x00")
	}
	if d.preview >= 0 && (d.family == "AggregateFunction" || !utf8.ValidString(v)) {
		v = hexText(v, d.preview)
	}
	return &v
}

// hexText writes bytes as 0x..., cut to limit bytes.
func hexText(v string, limit int) string {
	if len(v) > limit {
		return "0x" + hex.EncodeToString([]byte(v[:limit])) + "…"
	}
	return "0x" + hex.EncodeToString([]byte(v))
}

// unescape reads the backslash escapes of TSV.
func unescape(cell []byte) string {
	first := -1
	for i, c := range cell {
		if c == '\\' {
			first = i
			break
		}
	}
	if first < 0 {
		return string(cell)
	}
	var b strings.Builder
	b.Grow(len(cell))
	b.Write(cell[:first])
	for i := first; i < len(cell); i++ {
		c := cell[i]
		if c != '\\' || i+1 == len(cell) {
			b.WriteByte(c)
			continue
		}
		i++
		switch cell[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case '0':
			b.WriteByte(0)
		case 'a':
			b.WriteByte('\a')
		case 'v':
			b.WriteByte('\v')
		default:
			b.WriteByte(cell[i])
		}
	}
	return b.String()
}

// table reads one TSV response.
type table struct {
	r *bufio.Reader
	// The X-ClickHouse-Exception-Tag header, which names the block of an
	// error written after rows were already sent. 25.8 writes the block
	// without a tag.
	tag      string
	columns  []model.ColumnInfo
	decoders []decoder
	// Servers before that append the bare error text instead. A result with one
	// column cannot tell it from a row by its shape, so rows are held back
	// by one.
	held    model.Row
	heldRaw string
	done    bool
}

const exceptionMark = "__exception__"

// legacyException finds an error an older server appended to the rows.
var legacyException = regexp.MustCompile(`Code: \d+(?:\.|, e\.displayText\(\) =) DB::Exception: `)

// errEmpty is a response without a result set (DDL, INSERT, SET).
var errEmpty = errors.New("no result set")

// line reads one line without its newline. An error the server wrote in the
// middle of the rows comes back as that error; a connection that ends early
// never looks like the end of the rows.
func (t *table) line() ([]byte, error) {
	line, err := t.r.ReadBytes('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil, io.EOF
		}
		if found := findLegacy(string(line)); found != nil {
			return nil, found
		}
		if errors.Is(err, io.EOF) {
			// Every row ends in a newline.
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	line = line[:len(line)-1]
	// Rows never hold a bare carriage return: it is escaped.
	if len(line) > 0 && line[len(line)-1] == '\r' {
		if bytes.HasSuffix(line, []byte(exceptionMark+"\r")) {
			return nil, t.exception()
		}
		head := exceptionMark + "\r\n" + t.tag
		if next, _ := t.r.Peek(len(head)); string(next) == head {
			return nil, t.exception()
		}
	}
	return line, nil
}

// exception reads the error block: the mark, unless it was read already, the
// tag, if the server has one, and the message.
func (t *table) exception() error {
	rest, _ := io.ReadAll(io.LimitReader(t.r, 64<<10))
	text := strings.TrimPrefix(string(rest), exceptionMark+"\r\n")
	if t.tag != "" {
		text = markedMessage(strings.TrimPrefix(text, t.tag+"\r\n"), t.tag)
	}
	return serverError(text, "")
}

func findLegacy(text string) error {
	if m := legacyException.FindStringIndex(text); m != nil {
		return serverError(text[m[0]:], "")
	}
	return nil
}

// openTable reads the names and types. errEmpty when there is no result set.
func openTable(body io.Reader, tag string, preview int) (*table, error) {
	t := &table{r: bufio.NewReaderSize(body, 64<<10), tag: tag}
	names, err := t.line()
	if errors.Is(err, io.EOF) {
		return nil, errEmpty
	}
	if err != nil {
		return nil, err
	}
	types, err := t.line()
	if err != nil {
		if errors.Is(err, io.EOF) {
			if found := findLegacy(string(names)); found != nil {
				return nil, found
			}
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	n, ty := strings.Split(string(names), "\t"), strings.Split(string(types), "\t")
	if len(n) != len(ty) {
		return nil, apperr.Internalf("The server's answer is not in the format LowQuery asked for.")
	}
	for i := range n {
		typeName := unescape([]byte(ty[i]))
		t.columns = append(t.columns, model.ColumnInfo{
			Name:     unescape([]byte(n[i])),
			TypeName: typeName,
			Kind:     ColumnKind(typeName),
		})
		t.decoders = append(t.decoders, decoder{family: typeFamily(typeName), preview: preview})
	}
	return t, nil
}

func (t *table) read() (model.Row, string, error) {
	line, err := t.line()
	if err != nil {
		return nil, "", err
	}
	row := make(model.Row, len(t.decoders))
	rest := line
	for i := range t.decoders {
		cell := rest
		tab := indexTab(rest)
		last := i == len(t.decoders)-1
		if last != (tab < 0) {
			if found := findLegacy(string(line)); found != nil {
				return nil, "", found
			}
			return nil, "", apperr.Internalf("The server sent a row with a different number of columns.")
		}
		if !last {
			cell, rest = rest[:tab], rest[tab+1:]
		}
		row[i] = t.decoders[i].decode(cell)
	}
	raw := ""
	if t.legacySingle() {
		raw = string(line)
	}
	return row, raw, nil
}

func (t *table) legacySingle() bool { return t.tag == "" && len(t.decoders) == 1 }

// next returns the next row, or io.EOF after the last one.
func (t *table) next() (model.Row, error) {
	if t.done {
		return nil, io.EOF
	}
	if !t.legacySingle() {
		row, _, err := t.read()
		return row, err
	}
	if t.held == nil {
		row, raw, err := t.read()
		if err != nil {
			return nil, err
		}
		t.held, t.heldRaw = row, raw
	}
	row, raw, err := t.read()
	if errors.Is(err, io.EOF) {
		// The last line of a failed query is its error.
		if found := findLegacy(t.heldRaw); found != nil && strings.HasSuffix(strings.TrimRight(t.heldRaw, " "), ")") {
			return nil, found
		}
		t.done = true
		return t.held, nil
	}
	if err != nil {
		return nil, err
	}
	out := t.held
	t.held, t.heldRaw = row, raw
	return out, nil
}

func indexTab(b []byte) int {
	for i, c := range b {
		if c == '\t' {
			return i
		}
	}
	return -1
}
