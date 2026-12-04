package importers

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"
)

// String helpers with the semantics of the Rust code: ASCII-only case
// folding, split_once / rsplit_once, and integer parsing that accepts a
// leading '+'.

// bom is the byte order mark some editors put at the start of a file.
var bom = string(rune(0xFEFF))

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

// eqFold compares ignoring ASCII case.
func eqFold(a, b string) bool {
	return len(a) == len(b) && lowerASCII(a) == lowerASCII(b)
}

// stripPrefixFold removes prefix (ASCII case ignored); ok is false when s
// does not start with it.
func stripPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !eqFold(s[:len(prefix)], prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

// splitOnce splits at the first sep; ok is false when sep is missing.
func splitOnce(s, sep string) (string, string, bool) {
	return strings.Cut(s, sep)
}

// splitOr is split_once(sep).unwrap_or((s, "")).
func splitOr(s, sep string) (string, string) {
	a, b, _ := strings.Cut(s, sep)
	return a, b
}

// rsplitOnce splits at the last sep.
func rsplitOnce(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

func trimPlus(s string) string {
	if strings.HasPrefix(s, "+") && len(s) > 1 && s[1] != '+' && s[1] != '-' {
		return s[1:]
	}
	return s
}

// parseU16 is Rust's str::parse::<u16>.
func parseU16(s string) (uint16, bool) {
	n, err := strconv.ParseUint(trimPlus(s), 10, 16)
	return uint16(n), err == nil
}

// parseU8 is Rust's str::parse::<u8>.
func parseU8(s string) (uint8, bool) {
	n, err := strconv.ParseUint(trimPlus(s), 10, 8)
	return uint8(n), err == nil
}

// parseU32 is Rust's str::parse::<u32>.
func parseU32(s string) bool {
	_, err := strconv.ParseUint(trimPlus(s), 10, 32)
	return err == nil
}

// parseI64 is Rust's str::parse::<i64>.
func parseI64(s string) (int64, bool) {
	if strings.HasPrefix(s, "+") && len(s) > 1 && s[1] == '-' {
		return 0, false
	}
	n, err := strconv.ParseInt(trimPlus(s), 10, 64)
	return n, err == nil
}

// lossy is String::from_utf8_lossy.
func lossy(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

func isPathSep(c byte) bool {
	return c == '/' || (runtime.GOOS == "windows" && c == '\\')
}

// fileName is the last component of a path (Rust's Path::file_name), empty
// for a root or "..".
func fileName(p string) string {
	end := len(p)
	for end > 0 && isPathSep(p[end-1]) {
		end--
	}
	p = p[:end]
	i := len(p) - 1
	for i >= 0 && !isPathSep(p[i]) {
		i--
	}
	name := p[i+1:]
	if runtime.GOOS == "windows" && i < 0 && len(name) == 2 && name[1] == ':' {
		return ""
	}
	if name == ".." || name == "." {
		return ""
	}
	return name
}

// parentDir is the folder part of a path (Rust's Path::parent) without
// cleaning it; ok is false for a root.
func parentDir(p string) (string, bool) {
	i := len(p) - 1
	for i >= 0 && isPathSep(p[i]) {
		i--
	}
	for i >= 0 && !isPathSep(p[i]) {
		i--
	}
	if i < 0 {
		if p == "" || isPathSep(p[0]) {
			return "", false
		}
		return "", true
	}
	parent := p[:i+1]
	trimmed := strings.TrimRightFunc(parent, func(r rune) bool { return r < 0x80 && isPathSep(byte(r)) })
	if trimmed == "" {
		return parent[:1], true
	}
	if runtime.GOOS == "windows" && len(trimmed) == 2 && trimmed[1] == ':' {
		return parent[:3], true
	}
	return trimmed, true
}

// joinRaw appends a relative path to a folder the way Rust's Path::join
// does, without cleaning either.
func joinRaw(dir, rel string) string {
	if dir == "" {
		return rel
	}
	if isPathSep(dir[len(dir)-1]) {
		return dir + rel
	}
	return dir + string(os.PathSeparator) + rel
}
