package redis

import (
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// Argument parsing, with redis-cli's rules (sdssplitargs).

func isSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', 0x0b, 0x0c:
		return true
	}
	return false
}

func hexValue(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// splitArgs splits a command line into arguments the way redis-cli does:
// double quotes take \n \r \t \b \a \\ \" and \xHH, single quotes only \',
// and a closing quote must be followed by a space or the end.
func splitArgs(line string) ([][]byte, error) {
	b := []byte(line)
	invalidAt := func(message string, at int) error {
		e := apperr.New(apperr.Invalid, message)
		pos := utf8.RuneCountInString(line[:at])
		e.Position = &pos
		return e
	}
	at := func(i int) (byte, bool) {
		if i < len(b) {
			return b[i], true
		}
		return 0, false
	}
	args := [][]byte{}
	p := 0
	for {
		for p < len(b) && isSpace(b[p]) {
			p++
		}
		if p >= len(b) {
			return args, nil
		}
		current := []byte{}
		inDouble, inSingle := false, false
		quoteStart := 0
	word:
		for {
			switch {
			case inDouble:
				if p >= len(b) {
					return nil, invalidAt("Unbalanced quotes in the command.", quoteStart)
				}
				next, hasNext := at(p + 1)
				switch {
				case b[p] == '\\' && hasNext && next == 'x':
					hc, _ := at(p + 2)
					lc, _ := at(p + 3)
					hi, okHi := hexValue(hc)
					lo, okLo := hexValue(lc)
					if okHi && okLo {
						current = append(current, hi*16+lo)
						p += 3
					} else {
						p++
						current = append(current, 'x')
					}
				case b[p] == '\\' && hasNext:
					p++
					c := b[p]
					switch c {
					case 'n':
						c = '\n'
					case 'r':
						c = '\r'
					case 't':
						c = '\t'
					case 'b':
						c = 0x08
					case 'a':
						c = 0x07
					}
					current = append(current, c)
				case b[p] == '"':
					if hasNext && !isSpace(next) {
						return nil, invalidAt("A closing quote must be followed by a space.", p)
					}
					p++
					break word
				default:
					current = append(current, b[p])
				}
			case inSingle:
				if p >= len(b) {
					return nil, invalidAt("Unbalanced quotes in the command.", quoteStart)
				}
				next, hasNext := at(p + 1)
				switch {
				case b[p] == '\\' && hasNext && next == '\'':
					p++
					current = append(current, '\'')
				case b[p] == '\'':
					if hasNext && !isSpace(next) {
						return nil, invalidAt("A closing quote must be followed by a space.", p)
					}
					p++
					break word
				default:
					current = append(current, b[p])
				}
			case p >= len(b) || isSpace(b[p]):
				break word
			case b[p] == '"':
				inDouble = true
				quoteStart = p
			case b[p] == '\'':
				inSingle = true
				quoteStart = p
			default:
				current = append(current, b[p])
			}
			p++
		}
		args = append(args, current)
	}
}

// argIs reports whether argument i is word, ignoring ASCII case.
func argIs(args [][]byte, i int, word string) bool {
	return i < len(args) && equalFoldASCII(args[i], word)
}

func equalFoldASCII(a []byte, word string) bool {
	if len(a) != len(word) {
		return false
	}
	for i := range a {
		if upperASCII(a[i]) != upperASCII(word[i]) {
			return false
		}
	}
	return true
}

func upperASCII(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - 'a' + 'A'
	}
	return c
}

// hasArg reports whether any argument after the command name is word.
func hasArg(args [][]byte, word string) bool {
	for _, a := range args[min(1, len(args)):] {
		if equalFoldASCII(a, word) {
			return true
		}
	}
	return false
}
