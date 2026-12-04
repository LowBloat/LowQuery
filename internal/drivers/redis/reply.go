package redis

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
)

// valueType is the RESP type of a reply value. RESP2 replies map onto the
// same types (status lines are simple strings, null bulk strings and null
// arrays are nil).
type valueType uint8

const (
	vNil valueType = iota
	vInt
	vDouble
	vBool
	vBigNumber
	vBulk
	vSimple
	vVerbatim
	vArray
	vSet
	vMap
	vPush
	vAttribute
	vError
)

// value is one reply, parsed from the raw RESP bytes so that map order,
// sets, doubles and binary strings survive as they are.
type value struct {
	typ valueType
	i   int64
	f   float64
	b   bool
	// Bulk, simple and verbatim strings (verbatim without its format
	// prefix), big numbers.
	s []byte
	// Array, set and push items; map entries as key, value, key, value...;
	// the reply an attribute is attached to, as its only item.
	items []value
	// Error replies: the first word (ERR, WRONGTYPE...) and the rest.
	code      string
	detail    string
	hasDetail bool
}

func bulk(s string) value       { return value{typ: vBulk, s: []byte(s)} }
func simple(s string) value     { return value{typ: vSimple, s: []byte(s)} }
func integer(i int64) value     { return value{typ: vInt, i: i} }
func array(items []value) value { return value{typ: vArray, items: items} }

// pairs returns the entries of a map.
func (v value) pairs() [][2]value {
	out := make([][2]value, 0, len(v.items)/2)
	for i := 0; i+1 < len(v.items); i += 2 {
		out = append(out, [2]value{v.items[i], v.items[i+1]})
	}
	return out
}

// errorValue splits an error line the way redis-rs does: the code is the
// first word, the detail the rest.
func errorValue(line []byte) value {
	code, detail, found := strings.Cut(string(line), " ")
	return value{typ: vError, code: code, detail: detail, hasDetail: found}
}

var errIncomplete = errors.New("incomplete reply")

// parseReply parses one complete RESP2/RESP3 reply.
func parseReply(raw []byte) (value, error) {
	p := parser{buf: raw}
	v, err := p.value(0)
	if err != nil {
		return value{}, err
	}
	return v, nil
}

type parser struct {
	buf []byte
	pos int
}

// maxDepth bounds nesting, as a guard against malformed input.
const maxDepth = 512

func (p *parser) line() ([]byte, error) {
	i := bytes.Index(p.buf[p.pos:], []byte("\r\n"))
	if i < 0 {
		return nil, errIncomplete
	}
	line := p.buf[p.pos : p.pos+i]
	p.pos += i + 2
	return line, nil
}

func (p *parser) length(text []byte) (int, error) {
	n, err := strconv.Atoi(string(text))
	if err != nil {
		return 0, errors.New("invalid length in reply")
	}
	return n, nil
}

// blob reads n bytes and the CRLF after them.
func (p *parser) blob(n int) ([]byte, error) {
	if n < 0 || p.pos+n+2 > len(p.buf) {
		return nil, errIncomplete
	}
	out := p.buf[p.pos : p.pos+n]
	p.pos += n + 2
	return out, nil
}

func (p *parser) values(n, depth int) ([]value, error) {
	items := make([]value, 0, min(n, 1024))
	for range n {
		v, err := p.value(depth + 1)
		if err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, nil
}

func (p *parser) value(depth int) (value, error) {
	if depth > maxDepth {
		return value{}, errors.New("reply nested too deeply")
	}
	line, err := p.line()
	if err != nil {
		return value{}, err
	}
	if len(line) == 0 {
		return value{}, errors.New("empty reply line")
	}
	head, rest := line[0], line[1:]
	switch head {
	case '+':
		return value{typ: vSimple, s: rest}, nil
	case '-':
		return errorValue(rest), nil
	case ':':
		n, err := strconv.ParseInt(string(rest), 10, 64)
		if err != nil {
			return value{}, errors.New("invalid integer in reply")
		}
		return integer(n), nil
	case '_':
		return value{typ: vNil}, nil
	case ',':
		f, err := strconv.ParseFloat(string(rest), 64)
		if err != nil {
			return value{}, errors.New("invalid double in reply")
		}
		return value{typ: vDouble, f: f}, nil
	case '#':
		return value{typ: vBool, b: len(rest) > 0 && rest[0] == 't'}, nil
	case '(':
		return value{typ: vBigNumber, s: rest}, nil
	case '$', '=', '!':
		n, err := p.length(rest)
		if err != nil {
			return value{}, err
		}
		if n < 0 {
			return value{typ: vNil}, nil
		}
		data, err := p.blob(n)
		if err != nil {
			return value{}, err
		}
		switch head {
		case '=':
			// "txt:" or "mkd:" first.
			if len(data) >= 4 && data[3] == ':' {
				data = data[4:]
			}
			return value{typ: vVerbatim, s: data}, nil
		case '!':
			return errorValue(data), nil
		}
		return value{typ: vBulk, s: data}, nil
	case '*', '~', '>':
		n, err := p.length(rest)
		if err != nil {
			return value{}, err
		}
		if n < 0 {
			return value{typ: vNil}, nil
		}
		items, err := p.values(n, depth)
		if err != nil {
			return value{}, err
		}
		typ := vArray
		if head == '~' {
			typ = vSet
		} else if head == '>' {
			typ = vPush
		}
		return value{typ: typ, items: items}, nil
	case '%', '|':
		n, err := p.length(rest)
		if err != nil {
			return value{}, err
		}
		if n < 0 {
			return value{typ: vNil}, nil
		}
		entries, err := p.values(2*n, depth)
		if err != nil {
			return value{}, err
		}
		if head == '%' {
			return value{typ: vMap, items: entries}, nil
		}
		// An attribute comes before the reply it describes.
		data, err := p.value(depth + 1)
		if err != nil {
			return value{}, err
		}
		return value{typ: vAttribute, items: []value{data}}, nil
	}
	return value{}, errors.New("unknown reply type " + strconv.QuoteRune(rune(head)))
}
