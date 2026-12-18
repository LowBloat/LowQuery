package mongodb

// Values written the way mongosh reads them: JavaScript object and array
// literals (unquoted or quoted keys, single or double quotes, trailing
// commas, comments) with the shell's constructors (ObjectId, ISODate,
// NumberLong, NumberDecimal, UUID, BinData, Timestamp...) and regular
// expressions. They become BSON values exactly: an integer that fits 32 bits
// is an int, a larger one a long (mongosh would round it to a double), and a
// number with a point or an exponent is a double.
//
// Documents of Extended JSON ({"$oid": ...}, {"$date": ...},
// {"$numberLong": ...}...) become the value they describe, so documents
// exported by mongoexport or Compass can be pasted as they are.

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// syntaxError is a mistake in the text at a byte offset.
type syntaxError struct {
	pos int
	msg string
}

func (e *syntaxError) Error() string { return e.msg }

type lexer struct {
	src string
	pos int
}

func (l *lexer) fail(format string, args ...any) error {
	return &syntaxError{pos: l.pos, msg: fmt.Sprintf(format, args...)}
}

func (l *lexer) failAt(pos int, format string, args ...any) error {
	return &syntaxError{pos: pos, msg: fmt.Sprintf(format, args...)}
}

func (l *lexer) eof() bool { return l.pos >= len(l.src) }

func (l *lexer) peek() byte {
	if l.pos < len(l.src) {
		return l.src[l.pos]
	}
	return 0
}

func (l *lexer) peekAt(n int) byte {
	if l.pos+n < len(l.src) {
		return l.src[l.pos+n]
	}
	return 0
}

// skip passes over whitespace and comments.
func (l *lexer) skip() {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			l.pos++
		case c == '/' && l.peekAt(1) == '/':
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		case c == '/' && l.peekAt(1) == '*':
			end := strings.Index(l.src[l.pos+2:], "*/")
			if end < 0 {
				l.pos = len(l.src)
				return
			}
			l.pos += end + 4
		default:
			r, size := utf8.DecodeRuneInString(l.src[l.pos:])
			// U+00A0, U+FEFF and other Unicode spaces count as whitespace in JS.
			if r != utf8.RuneError && (unicode.IsSpace(r) || r == '\uFEFF') {
				l.pos += size
				continue
			}
			return
		}
	}
}

// accept skips whitespace and consumes c when it comes next.
func (l *lexer) accept(c byte) bool {
	l.skip()
	if l.peek() == c {
		l.pos++
		return true
	}
	return false
}

func (l *lexer) expect(c byte, what string) error {
	if !l.accept(c) {
		return l.fail("Expected %s.", what)
	}
	return nil
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdentPart(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }

// ident reads a JavaScript name ("" when none comes next).
func (l *lexer) ident() string {
	l.skip()
	start := l.pos
	if l.pos < len(l.src) && isIdentStart(l.src[l.pos]) {
		l.pos++
		for l.pos < len(l.src) && isIdentPart(l.src[l.pos]) {
			l.pos++
		}
	}
	return l.src[start:l.pos]
}

// stringLit reads a quoted string: '...', "..." or `...` (without
// placeholders), with JavaScript escapes.
func (l *lexer) stringLit() (string, error) {
	l.skip()
	start := l.pos
	quote := l.peek()
	l.pos++
	var b strings.Builder
	for {
		if l.eof() {
			return "", l.failAt(start, "Unterminated string.")
		}
		c := l.src[l.pos]
		switch {
		case c == quote:
			l.pos++
			return b.String(), nil
		case c == '\\':
			l.pos++
			if err := l.escape(&b); err != nil {
				return "", err
			}
		case quote == '`' && c == '$' && l.peekAt(1) == '{':
			return "", l.fail("Template placeholders (${...}) are not supported.")
		case (c == '\n' || c == '\r') && quote != '`':
			return "", l.failAt(start, "Unterminated string.")
		default:
			r, size := utf8.DecodeRuneInString(l.src[l.pos:])
			b.WriteRune(r)
			l.pos += size
		}
	}
}

func (l *lexer) escape(b *strings.Builder) error {
	if l.eof() {
		return l.fail("Unterminated string.")
	}
	c := l.src[l.pos]
	l.pos++
	switch c {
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
	case 'v':
		b.WriteByte('\v')
	case '0':
		b.WriteByte(0)
	case '\r':
		// Line continuation.
		if l.peek() == '\n' {
			l.pos++
		}
	case '\n':
	case 'x':
		if l.pos+2 > len(l.src) {
			return l.fail("Invalid \\x escape.")
		}
		n, err := strconv.ParseUint(l.src[l.pos:l.pos+2], 16, 8)
		if err != nil {
			return l.fail("Invalid \\x escape.")
		}
		b.WriteRune(rune(n))
		l.pos += 2
	case 'u':
		r, err := l.unicodeEscape()
		if err != nil {
			return err
		}
		b.WriteRune(r)
	default:
		l.pos--
		r, size := utf8.DecodeRuneInString(l.src[l.pos:])
		b.WriteRune(r)
		l.pos += size
	}
	return nil
}

// unicodeEscape reads the rest of \uXXXX, \u{X...} or a surrogate pair.
func (l *lexer) unicodeEscape() (rune, error) {
	if l.peek() == '{' {
		end := strings.IndexByte(l.src[l.pos:], '}')
		if end < 0 {
			return 0, l.fail("Invalid \\u escape.")
		}
		n, err := strconv.ParseUint(l.src[l.pos+1:l.pos+end], 16, 32)
		if err != nil || n > unicode.MaxRune {
			return 0, l.fail("Invalid \\u escape.")
		}
		l.pos += end + 1
		return rune(n), nil
	}
	read := func() (rune, bool) {
		if l.pos+4 > len(l.src) {
			return 0, false
		}
		n, err := strconv.ParseUint(l.src[l.pos:l.pos+4], 16, 16)
		if err != nil {
			return 0, false
		}
		l.pos += 4
		return rune(n), true
	}
	r, ok := read()
	if !ok {
		return 0, l.fail("Invalid \\u escape.")
	}
	if r >= 0xD800 && r < 0xDC00 && strings.HasPrefix(l.src[l.pos:], `\u`) {
		save := l.pos
		l.pos += 2
		if lo, ok := read(); ok && lo >= 0xDC00 && lo < 0xE000 {
			return (r-0xD800)<<10 + (lo - 0xDC00) + 0x10000, nil
		}
		l.pos = save
	}
	return r, nil
}

// number reads a numeric literal (the sign is handled by the caller).
func (l *lexer) number(negative bool) (any, error) {
	start := l.pos
	sign := ""
	if negative {
		sign = "-"
	}
	if l.peek() == '0' && (l.peekAt(1) == 'x' || l.peekAt(1) == 'X') {
		l.pos += 2
		digits := l.pos
		for l.pos < len(l.src) && strings.IndexByte("0123456789abcdefABCDEF_", l.src[l.pos]) >= 0 {
			l.pos++
		}
		n, err := strconv.ParseInt(sign+strings.ReplaceAll(l.src[digits:l.pos], "_", ""), 16, 64)
		if err != nil {
			return nil, l.failAt(start, "Invalid number.")
		}
		return intValue(n), nil
	}
	isFloat := false
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case c >= '0' && c <= '9' || c == '_':
		case c == '.':
			isFloat = true
		case c == 'e' || c == 'E':
			isFloat = true
			if n := l.peekAt(1); n == '+' || n == '-' {
				l.pos++
			}
		default:
			goto done
		}
		l.pos++
	}
done:
	text := strings.ReplaceAll(l.src[start:l.pos], "_", "")
	if l.pos < len(l.src) && l.src[l.pos] == 'n' {
		// BigInt literal: 123n.
		l.pos++
		n, err := strconv.ParseInt(sign+text, 10, 64)
		if err != nil {
			return nil, l.failAt(start, "Invalid number.")
		}
		return n, nil
	}
	if l.pos < len(l.src) && isIdentPart(l.src[l.pos]) {
		return nil, l.failAt(start, "Invalid number.")
	}
	if !isFloat {
		if n, err := strconv.ParseInt(sign+text, 10, 64); err == nil {
			return intValue(n), nil
		}
	}
	f, err := strconv.ParseFloat(sign+text, 64)
	if err != nil && !isRangeErr(err) {
		return nil, l.failAt(start, "Invalid number.")
	}
	return f, nil
}

func isRangeErr(err error) bool {
	ne, ok := err.(*strconv.NumError)
	return ok && ne.Err == strconv.ErrRange
}

// intValue is an int when it fits 32 bits, a long otherwise.
func intValue(n int64) any {
	if n >= math.MinInt32 && n <= math.MaxInt32 {
		return int32(n)
	}
	return n
}

// regexLit reads /pattern/flags.
func (l *lexer) regexLit() (bson.Regex, error) {
	start := l.pos
	l.pos++
	inClass := false
	var pattern strings.Builder
	for {
		if l.eof() || l.src[l.pos] == '\n' {
			return bson.Regex{}, l.failAt(start, "Unterminated regular expression.")
		}
		c := l.src[l.pos]
		if c == '\\' && l.pos+1 < len(l.src) {
			// "\/" is just "/" to the regex engine.
			if l.src[l.pos+1] == '/' {
				pattern.WriteByte('/')
			} else {
				pattern.WriteString(l.src[l.pos : l.pos+2])
			}
			l.pos += 2
			continue
		}
		l.pos++
		switch {
		case c == '[':
			inClass = true
		case c == ']':
			inClass = false
		case c == '/' && !inClass:
			flagsStart := l.pos
			for l.pos < len(l.src) && isIdentPart(l.src[l.pos]) {
				l.pos++
			}
			flags, err := regexOptions(l.src[flagsStart:l.pos])
			if err != nil {
				return bson.Regex{}, l.failAt(flagsStart, "%s", err.Error())
			}
			return bson.Regex{Pattern: pattern.String(), Options: flags}, nil
		}
		pattern.WriteByte(c)
	}
}

// regexOptions turns JavaScript flags into the BSON options MongoDB
// accepts (sorted, as BSON requires). g and y have no meaning there.
func regexOptions(flags string) (string, error) {
	keep := ""
	for _, f := range "ilmsux" {
		if strings.ContainsRune(flags, f) {
			keep += string(f)
		}
	}
	for _, f := range flags {
		if !strings.ContainsRune("ilmsuxgy", f) {
			return "", fmt.Errorf("Invalid regular expression flag %q.", f)
		}
	}
	return keep, nil
}

// value reads one value.
func (l *lexer) value() (any, error) {
	l.skip()
	if l.eof() {
		return nil, l.fail("Expected a value.")
	}
	start := l.pos
	c := l.peek()
	switch {
	case c == '{':
		return l.object()
	case c == '[':
		return l.array()
	case c == '"' || c == '\'' || c == '`':
		return l.stringLit()
	case c == '/':
		return l.regexLit()
	case c == '-' || c == '+':
		l.pos++
		l.skip()
		if word := l.peekWord(); word == "Infinity" || word == "NaN" {
			l.ident()
			if word == "NaN" {
				return math.NaN(), nil
			}
			if c == '-' {
				return math.Inf(-1), nil
			}
			return math.Inf(1), nil
		}
		if d := l.peek(); !(d >= '0' && d <= '9' || d == '.') {
			return nil, l.failAt(start, "Expected a number after %c.", c)
		}
		return l.number(c == '-')
	case c >= '0' && c <= '9' || c == '.' && l.peekAt(1) >= '0' && l.peekAt(1) <= '9':
		return l.number(false)
	case isIdentStart(c):
		return l.word()
	}
	r, _ := utf8.DecodeRuneInString(l.src[l.pos:])
	return nil, l.fail("Unexpected %q.", r)
}

func (l *lexer) peekWord() string {
	save := l.pos
	w := l.ident()
	l.pos = save
	return w
}

func (l *lexer) object() (any, error) {
	start := l.pos
	l.pos++
	doc := bson.D{}
	for {
		if l.accept('}') {
			return extendedJSON(doc, l, start)
		}
		l.skip()
		var key string
		switch c := l.peek(); {
		case c == '"' || c == '\'' || c == '`':
			k, err := l.stringLit()
			if err != nil {
				return nil, err
			}
			key = k
		case c >= '0' && c <= '9':
			n, err := l.number(false)
			if err != nil {
				return nil, err
			}
			key = fmt.Sprint(n)
		case isIdentStart(c):
			key = l.ident()
		case c == '[':
			return nil, l.fail("Computed keys ([...]) are not supported.")
		case c == 0:
			return nil, l.failAt(start, "Unclosed {.")
		default:
			return nil, l.fail("Expected a field name.")
		}
		if err := l.expect(':', `":" after the field name`); err != nil {
			return nil, err
		}
		v, err := l.value()
		if err != nil {
			return nil, err
		}
		doc = append(doc, bson.E{Key: key, Value: v})
		if !l.accept(',') {
			if !l.accept('}') {
				if l.eof() {
					return nil, l.failAt(start, "Unclosed {.")
				}
				return nil, l.fail(`Expected "," or "}".`)
			}
			return extendedJSON(doc, l, start)
		}
	}
}

func (l *lexer) array() (any, error) {
	start := l.pos
	l.pos++
	arr := bson.A{}
	for {
		if l.accept(']') {
			return arr, nil
		}
		v, err := l.value()
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
		if !l.accept(',') {
			if !l.accept(']') {
				if l.eof() {
					return nil, l.failAt(start, "Unclosed [.")
				}
				return nil, l.fail(`Expected "," or "]".`)
			}
			return arr, nil
		}
	}
}

// word reads a keyword or a constructor call.
func (l *lexer) word() (any, error) {
	start := l.pos
	name := l.ident()
	isNew := false
	if name == "new" {
		isNew = true
		name = l.ident()
		if name == "" {
			return nil, l.fail("Expected a constructor after new.")
		}
	}
	// Namespaced helpers: Long.fromString("1"), ObjectId.createFromHexString(...).
	if !isNew {
		save := l.pos
		if l.accept('.') {
			if member := l.ident(); member != "" {
				name += "." + member
			} else {
				l.pos = save
			}
		} else {
			l.pos = save
		}
	}
	switch name {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null":
		return nil, nil
	case "undefined":
		return bson.Undefined{}, nil
	case "NaN":
		return math.NaN(), nil
	case "Infinity":
		return math.Inf(1), nil
	case "MinKey", "MaxKey":
		// mongosh accepts MinKey and MinKey() alike.
		save := l.pos
		if !l.accept('(') {
			l.pos = save
			if name == "MinKey" {
				return bson.MinKey{}, nil
			}
			return bson.MaxKey{}, nil
		}
		l.pos = save
	}
	if !l.accept('(') {
		return nil, l.failAt(start, "Unknown name %s.", name)
	}
	var args []any
	if !l.accept(')') {
		for {
			v, err := l.value()
			if err != nil {
				return nil, err
			}
			args = append(args, v)
			if l.accept(')') {
				break
			}
			if !l.accept(',') {
				return nil, l.fail(`Expected "," or ")".`)
			}
		}
	}
	v, err := construct(name, args)
	if err != nil {
		return nil, l.failAt(start, "%s", err.Error())
	}
	return v, nil
}

// construct builds the value of a shell constructor.
func construct(name string, args []any) (any, error) {
	str := func(i int) (string, bool) {
		if i < len(args) {
			s, ok := args[i].(string)
			return s, ok
		}
		return "", false
	}
	want := func(min, max int) error {
		if len(args) < min || len(args) > max {
			if min == max {
				return fmt.Errorf("%s takes %d argument(s).", name, min)
			}
			return fmt.Errorf("%s takes %d to %d arguments.", name, min, max)
		}
		return nil
	}
	switch name {
	case "ObjectId", "ObjectID", "ObjectId.createFromHexString":
		if err := want(0, 1); err != nil {
			return nil, err
		}
		if len(args) == 0 {
			return bson.NewObjectID(), nil
		}
		s, ok := str(0)
		if !ok {
			return nil, fmt.Errorf("ObjectId takes a hexadecimal string.")
		}
		id, err := bson.ObjectIDFromHex(s)
		if err != nil {
			return nil, fmt.Errorf("Invalid ObjectId: %q (24 hexadecimal digits).", s)
		}
		return id, nil
	case "ISODate", "Date":
		return dateValue(name, args)
	case "NumberInt", "Int32":
		if err := want(0, 1); err != nil {
			return nil, err
		}
		if len(args) == 0 {
			return int32(0), nil
		}
		n, err := integerArg(args[0], 32)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		return int32(n), nil
	case "NumberLong", "Long", "Long.fromString", "Long.fromNumber", "BigInt":
		if err := want(0, 1); err != nil {
			return nil, err
		}
		if len(args) == 0 {
			return int64(0), nil
		}
		n, err := integerArg(args[0], 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		return n, nil
	case "NumberDecimal", "Decimal128", "Decimal128.fromString":
		if err := want(0, 1); err != nil {
			return nil, err
		}
		text := "0"
		if len(args) == 1 {
			switch v := args[0].(type) {
			case string:
				text = v
			case int32, int64:
				text = fmt.Sprint(v)
			case float64:
				text = strconv.FormatFloat(v, 'g', -1, 64)
			default:
				return nil, fmt.Errorf("%s takes a string.", name)
			}
		}
		d, err := bson.ParseDecimal128(strings.TrimSpace(text))
		if err != nil {
			return nil, fmt.Errorf("Invalid decimal: %q.", text)
		}
		return d, nil
	case "Double", "Number":
		if err := want(1, 1); err != nil {
			return nil, err
		}
		switch v := args[0].(type) {
		case int32:
			return float64(v), nil
		case int64:
			return float64(v), nil
		case float64:
			return v, nil
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return nil, fmt.Errorf("Invalid number: %q.", v)
			}
			return f, nil
		}
		return nil, fmt.Errorf("%s takes a number.", name)
	case "UUID":
		if err := want(0, 1); err != nil {
			return nil, err
		}
		if len(args) == 0 {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			b[6] = b[6]&0x0f | 0x40
			b[8] = b[8]&0x3f | 0x80
			return bson.Binary{Subtype: bson.TypeBinaryUUID, Data: b}, nil
		}
		s, _ := str(0)
		b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
		if err != nil || len(b) != 16 {
			return nil, fmt.Errorf("Invalid UUID: %q.", s)
		}
		return bson.Binary{Subtype: bson.TypeBinaryUUID, Data: b}, nil
	case "MD5":
		if err := want(1, 1); err != nil {
			return nil, err
		}
		s, _ := str(0)
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != 16 {
			return nil, fmt.Errorf("Invalid MD5: %q.", s)
		}
		return bson.Binary{Subtype: bson.TypeBinaryMD5, Data: b}, nil
	case "BinData", "HexData", "Binary.createFromBase64", "Binary.createFromHexString":
		if err := want(2, 2); err != nil {
			return nil, err
		}
		sub, err := integerArg(args[0], 8)
		data, ok := str(1)
		if name == "Binary.createFromBase64" || name == "Binary.createFromHexString" {
			// These take (data, subtype).
			sub, err = integerArg(args[1], 8)
			data, ok = str(0)
		}
		if err != nil || sub < 0 || sub > 255 || !ok {
			return nil, fmt.Errorf("%s takes a subtype and a string.", name)
		}
		var b []byte
		if name == "HexData" || name == "Binary.createFromHexString" {
			b, err = hex.DecodeString(data)
		} else {
			b, err = base64.StdEncoding.DecodeString(data)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: invalid data.", name)
		}
		return bson.Binary{Subtype: byte(sub), Data: b}, nil
	case "Timestamp":
		if len(args) == 1 {
			if d, ok := args[0].(bson.D); ok {
				var t, i int64
				for _, e := range d {
					n, err := integerArg(e.Value, 64)
					if err != nil {
						return nil, fmt.Errorf("Timestamp: %v", err)
					}
					switch e.Key {
					case "t":
						t = n
					case "i":
						i = n
					default:
						return nil, fmt.Errorf("Timestamp takes {t: seconds, i: increment}.")
					}
				}
				return timestamp(t, i)
			}
		}
		if err := want(0, 2); err != nil {
			return nil, err
		}
		var t, i int64
		var err error
		if len(args) > 0 {
			if t, err = integerArg(args[0], 64); err != nil {
				return nil, fmt.Errorf("Timestamp: %v", err)
			}
		}
		if len(args) > 1 {
			if i, err = integerArg(args[1], 64); err != nil {
				return nil, fmt.Errorf("Timestamp: %v", err)
			}
		}
		return timestamp(t, i)
	case "MinKey":
		return bson.MinKey{}, want(0, 0)
	case "MaxKey":
		return bson.MaxKey{}, want(0, 0)
	case "RegExp", "BSONRegExp":
		if err := want(1, 2); err != nil {
			return nil, err
		}
		if r, ok := args[0].(bson.Regex); ok && len(args) == 1 {
			return r, nil
		}
		p, ok := str(0)
		if !ok {
			return nil, fmt.Errorf("%s takes a string.", name)
		}
		flags, _ := str(1)
		opts, err := regexOptions(flags)
		if err != nil {
			return nil, err
		}
		return bson.Regex{Pattern: p, Options: opts}, nil
	case "Code":
		if err := want(1, 2); err != nil {
			return nil, err
		}
		code, ok := str(0)
		if !ok {
			return nil, fmt.Errorf("Code takes a string.")
		}
		if len(args) == 2 {
			scope, ok := args[1].(bson.D)
			if !ok {
				return nil, fmt.Errorf("The scope of Code is a document.")
			}
			raw, err := bson.Marshal(scope)
			if err != nil {
				return nil, err
			}
			return bson.CodeWithScope{Code: bson.JavaScript(code), Scope: raw}, nil
		}
		return bson.JavaScript(code), nil
	case "DBRef":
		if err := want(2, 3); err != nil {
			return nil, err
		}
		coll, ok := str(0)
		if !ok {
			return nil, fmt.Errorf("DBRef takes a collection name.")
		}
		d := bson.D{{Key: "$ref", Value: coll}, {Key: "$id", Value: args[1]}}
		if db, ok := str(2); ok {
			d = append(d, bson.E{Key: "$db", Value: db})
		}
		return d, nil
	}
	return nil, fmt.Errorf("Unknown function %s.", name)
}

func timestamp(t, i int64) (any, error) {
	if t < 0 || t > math.MaxUint32 || i < 0 || i > math.MaxUint32 {
		return nil, fmt.Errorf("Timestamp values must fit 32 bits.")
	}
	return bson.Timestamp{T: uint32(t), I: uint32(i)}, nil
}

// integerArg reads an integer argument given as a number or a string.
func integerArg(v any, bits int) (int64, error) {
	var n int64
	switch x := v.(type) {
	case int32:
		n = int64(x)
	case int64:
		n = x
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) || math.Abs(x) >= 1<<63 {
			return 0, fmt.Errorf("%v is not an integer.", x)
		}
		n = int64(x)
	case string:
		p, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not an integer.", x)
		}
		n = p
	default:
		return 0, fmt.Errorf("expected an integer.")
	}
	if bits < 64 {
		lo, hi := int64(-1)<<(bits-1), int64(1)<<(bits-1)-1
		if bits == 8 {
			lo, hi = 0, 255
		}
		if n < lo || n > hi {
			return 0, fmt.Errorf("%d does not fit %d bits.", n, bits)
		}
	}
	return n, nil
}

// dateValue builds ISODate(...) and Date(...): no argument is now, a string
// is an ISO 8601 date (UTC unless it has an offset), a number milliseconds
// since 1970, and several numbers year, month (from 0), day... in UTC.
func dateValue(name string, args []any) (any, error) {
	switch len(args) {
	case 0:
		return bson.NewDateTimeFromTime(time.Now()), nil
	case 1:
		switch v := args[0].(type) {
		case string:
			t, err := parseDate(v)
			if err != nil {
				return nil, fmt.Errorf("Invalid date: %q.", v)
			}
			return bson.NewDateTimeFromTime(t), nil
		case int32, int64, float64:
			ms, err := integerArg(v, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", name, err)
			}
			return bson.DateTime(ms), nil
		case bson.DateTime:
			return v, nil
		}
		return nil, fmt.Errorf("%s takes a date string or milliseconds.", name)
	}
	parts := make([]int64, 7)
	parts[2] = 1
	if len(args) > 7 {
		return nil, fmt.Errorf("%s takes at most 7 numbers.", name)
	}
	for i, a := range args {
		n, err := integerArg(a, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		parts[i] = n
	}
	t := time.Date(int(parts[0]), time.Month(parts[1]+1), int(parts[2]), int(parts[3]), int(parts[4]), int(parts[5]), int(parts[6])*int(time.Millisecond), time.UTC)
	return bson.NewDateTimeFromTime(t), nil
}

var dateLayouts = []string{
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02",
}

// parseDate reads an ISO 8601 date; without an offset it is UTC, as in
// mongosh.
func parseDate(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range dateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid date")
}

// extendedJSON turns the wrapper documents of MongoDB Extended JSON into
// their value; other documents stay as they are.
func extendedJSON(doc bson.D, l *lexer, start int) (any, error) {
	if len(doc) == 0 || len(doc) > 2 || !strings.HasPrefix(doc[0].Key, "$") {
		return doc, nil
	}
	fail := func(what string) (any, error) {
		return nil, l.failAt(start, "Invalid Extended JSON %s.", what)
	}
	field := func(d bson.D, key string) (any, bool) {
		for _, e := range d {
			if e.Key == key {
				return e.Value, true
			}
		}
		return nil, false
	}
	v := doc[0].Value
	s, isString := v.(string)
	if len(doc) == 2 {
		// {"$binary": "...", "$type": "00"} (legacy) and {"$regex", "$options"}.
		switch {
		case doc[0].Key == "$binary" && doc[1].Key == "$type" && isString:
			t, _ := doc[1].Value.(string)
			sub, err := strconv.ParseUint(t, 16, 8)
			b, err2 := base64.StdEncoding.DecodeString(s)
			if err != nil || err2 != nil {
				return fail("$binary")
			}
			return bson.Binary{Subtype: byte(sub), Data: b}, nil
		case doc[0].Key == "$regex" && doc[1].Key == "$options" && isString:
			// A query operator too: {$regex: "a", $options: "i"} means the
			// same thing either way.
			return doc, nil
		case doc[0].Key == "$code" && doc[1].Key == "$scope" && isString:
			scope, ok := doc[1].Value.(bson.D)
			if !ok {
				return fail("$scope")
			}
			raw, err := bson.Marshal(scope)
			if err != nil {
				return fail("$scope")
			}
			return bson.CodeWithScope{Code: bson.JavaScript(s), Scope: raw}, nil
		case doc[0].Key == "$ref" || doc[0].Key == "$id":
			return doc, nil
		}
		return doc, nil
	}
	switch doc[0].Key {
	case "$oid":
		id, err := bson.ObjectIDFromHex(s)
		if !isString || err != nil {
			return fail("$oid")
		}
		return id, nil
	case "$date":
		switch x := v.(type) {
		case string:
			t, err := parseDate(x)
			if err != nil {
				return fail("$date")
			}
			return bson.NewDateTimeFromTime(t), nil
		case int32, int64, float64:
			ms, err := integerArg(x, 64)
			if err != nil {
				return fail("$date")
			}
			return bson.DateTime(ms), nil
		case bson.D:
			if n, ok := field(x, "$numberLong"); ok {
				if ns, ok := n.(string); ok {
					if ms, err := strconv.ParseInt(ns, 10, 64); err == nil {
						return bson.DateTime(ms), nil
					}
				}
			}
			if ms, ok := x[0].Value.(int64); ok && len(x) == 1 {
				return bson.DateTime(ms), nil
			}
		}
		return fail("$date")
	case "$numberLong":
		n, err := strconv.ParseInt(s, 10, 64)
		if !isString || err != nil {
			return fail("$numberLong")
		}
		return n, nil
	case "$numberInt":
		n, err := strconv.ParseInt(s, 10, 32)
		if !isString || err != nil {
			return fail("$numberInt")
		}
		return int32(n), nil
	case "$numberDouble":
		switch s {
		case "Infinity":
			return math.Inf(1), nil
		case "-Infinity":
			return math.Inf(-1), nil
		case "NaN":
			return math.NaN(), nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if !isString || err != nil {
			return fail("$numberDouble")
		}
		return f, nil
	case "$numberDecimal":
		d, err := bson.ParseDecimal128(s)
		if !isString || err != nil {
			return fail("$numberDecimal")
		}
		return d, nil
	case "$binary":
		d, ok := v.(bson.D)
		if !ok {
			return doc, nil
		}
		b64, _ := field(d, "base64")
		sub, _ := field(d, "subType")
		bs, ok1 := b64.(string)
		ss, ok2 := sub.(string)
		if !ok1 || !ok2 {
			return fail("$binary")
		}
		b, err := base64.StdEncoding.DecodeString(bs)
		n, err2 := strconv.ParseUint(ss, 16, 8)
		if err != nil || err2 != nil {
			return fail("$binary")
		}
		return bson.Binary{Subtype: byte(n), Data: b}, nil
	case "$uuid":
		b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
		if !isString || err != nil || len(b) != 16 {
			return fail("$uuid")
		}
		return bson.Binary{Subtype: bson.TypeBinaryUUID, Data: b}, nil
	case "$timestamp":
		d, ok := v.(bson.D)
		if !ok {
			return fail("$timestamp")
		}
		t, _ := field(d, "t")
		i, _ := field(d, "i")
		tn, err := integerArg(t, 64)
		in, err2 := integerArg(i, 64)
		if err != nil || err2 != nil {
			return fail("$timestamp")
		}
		ts, err := timestamp(tn, in)
		if err != nil {
			return fail("$timestamp")
		}
		return ts, nil
	case "$regularExpression":
		d, ok := v.(bson.D)
		if !ok {
			return fail("$regularExpression")
		}
		p, _ := field(d, "pattern")
		o, _ := field(d, "options")
		ps, ok1 := p.(string)
		os, ok2 := o.(string)
		if !ok1 || !ok2 {
			return fail("$regularExpression")
		}
		return bson.Regex{Pattern: ps, Options: os}, nil
	case "$minKey":
		return bson.MinKey{}, nil
	case "$maxKey":
		return bson.MaxKey{}, nil
	case "$undefined":
		return bson.Undefined{}, nil
	case "$code":
		if !isString {
			return fail("$code")
		}
		return bson.JavaScript(s), nil
	case "$symbol":
		if !isString {
			return fail("$symbol")
		}
		return bson.Symbol(s), nil
	}
	return doc, nil
}

// parseValue reads text that holds exactly one value.
func parseValue(text string) (any, error) {
	l := &lexer{src: text}
	v, err := l.value()
	if err != nil {
		return nil, err
	}
	l.skip()
	if !l.eof() {
		return nil, l.fail("Unexpected text after the value.")
	}
	return v, nil
}
