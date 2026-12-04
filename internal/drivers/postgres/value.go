package postgres

// Decoding of the PostgreSQL binary format to text.
//
// Results are requested in binary format. Instead of relying on generic
// conversions (which fail on NUMERIC NaN/Infinity, infinite dates,
// extension types, etc.), each type is decoded here and formatted the way
// the server itself would in text output. timestamptz is shown in the
// machine's local zone, as a client with a local TimeZone would, and money
// as a plain number so it does not depend on lc_monetary.

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/model"
)

// binaryPreviewBytes is the number of bytes shown for very large binary
// values in the grid.
const binaryPreviewBytes = 32 * 1024

// decoder turns binary values into text. types resolves the type OIDs of
// the result; limit is the number of binary bytes shown as hex.
type decoder struct {
	types typeSet
	limit int
}

// row decodes one DataRow; a nil value is NULL.
func (d *decoder) row(oids []uint32, values [][]byte) (model.Row, error) {
	row := make(model.Row, len(values))
	for i, raw := range values {
		if raw == nil {
			continue
		}
		var oid uint32
		if i < len(oids) {
			oid = oids[i]
		}
		text, err := d.decode(d.types.get(oid), raw)
		if err != nil {
			return nil, fmt.Errorf("Column %d: %w", i+1, err)
		}
		row[i] = &text
	}
	return row, nil
}

func (d *decoder) decode(t *pgType, raw []byte) (string, error) {
	switch t.kind {
	case kindDomain:
		return d.decode(d.types.get(t.elem), raw)
	case kindEnum:
		return lossyUTF8(raw), nil
	case kindArray:
		return d.decodeArray(d.types.get(t.elem), raw)
	case kindRange:
		return d.decodeRange(d.types.get(t.elem), raw)
	case kindMultirange:
		return d.decodeMultirange(d.types.get(t.elem), raw)
	case kindComposite:
		fields := make([]*pgType, len(t.fields))
		for i, f := range t.fields {
			fields[i] = d.types.get(f)
		}
		return d.decodeRecord(fields, raw)
	}
	r := &reader{buf: raw}
	switch t.oid {
	case oidBool:
		b, err := r.u8()
		if err != nil {
			return "", err
		}
		if b != 0 {
			return "true", nil
		}
		return "false", nil
	case oidInt2:
		v, err := r.i16()
		return strconv.FormatInt(int64(v), 10), err
	case oidInt4:
		v, err := r.i32()
		return strconv.FormatInt(int64(v), 10), err
	case oidInt8:
		v, err := r.i64()
		return strconv.FormatInt(v, 10), err
	case oidOID, oidXID, oidCID, oidRegproc, oidRegprocedure, oidRegoper, oidRegoperator,
		oidRegclass, oidRegtype, oidRegconfig, oidRegdictionary, oidRegnamespace, oidRegrole,
		oidRegcollation:
		v, err := r.u32()
		return strconv.FormatUint(uint64(v), 10), err
	case oidXID8:
		v, err := r.u64()
		return strconv.FormatUint(v, 10), err
	case oidFloat4:
		v, err := r.f32()
		return formatFloat(float64(v), true), err
	case oidFloat8:
		v, err := r.f64()
		return formatFloat(v, false), err
	case oidNumeric:
		return numeric(raw)
	case oidMoney:
		v, err := r.i64()
		return money(v), err
	case oidText, oidVarchar, oidBpchar, oidName, oidUnknown, oidXML, oidRefcursor, oidCstring, oidJSON:
		return lossyUTF8(raw), nil
	case oidChar:
		b, err := r.u8()
		// One byte read as Latin-1, like Rust's char::from(u8).
		return string(rune(b)), err
	case oidJSONB, oidJSONPath:
		// The first byte is the format version (1).
		if len(raw) == 0 {
			return "", nil
		}
		return lossyUTF8(raw[1:]), nil
	case oidUUID:
		if len(raw) != 16 {
			return "", fmt.Errorf("invalid length for uuid: expected 16 bytes, found %d", len(raw))
		}
		return formatUUID(raw), nil
	case oidBytea:
		return hexBytea(raw, d.limit), nil
	case oidDate:
		v, err := r.i32()
		return date(v), err
	case oidTime:
		v, err := r.i64()
		return timeOfDay(v), err
	case oidTimetz:
		micros, err := r.i64()
		if err != nil {
			return "", err
		}
		// The zone comes in seconds WEST of UTC.
		zone, err := r.i32()
		if err != nil {
			return "", err
		}
		return timeOfDay(micros) + offset(-zone), nil
	case oidTimestamp:
		v, err := r.i64()
		return timestamp(v, false), err
	case oidTimestamptz:
		v, err := r.i64()
		return timestamp(v, true), err
	case oidInterval:
		micros, err := r.i64()
		if err != nil {
			return "", err
		}
		days, err := r.i32()
		if err != nil {
			return "", err
		}
		months, err := r.i32()
		if err != nil {
			return "", err
		}
		return interval(micros, days, months), nil
	case oidInet, oidCIDR:
		return inet(raw, t.oid == oidCIDR, d.limit)
	case oidMacaddr, oidMacaddr8:
		parts := make([]string, len(raw))
		for i, b := range raw {
			parts[i] = fmt.Sprintf("%02x", b)
		}
		return strings.Join(parts, ":"), nil
	case oidPoint:
		f, err := r.floats(2)
		if err != nil {
			return "", err
		}
		return "(" + f[0] + "," + f[1] + ")", nil
	case oidLseg, oidBox:
		f, err := r.floats(4)
		if err != nil {
			return "", err
		}
		open, close := "", ""
		if t.oid == oidLseg {
			open, close = "[", "]"
		}
		return open + "(" + f[0] + "," + f[1] + "),(" + f[2] + "," + f[3] + ")" + close, nil
	case oidLine:
		f, err := r.floats(3)
		if err != nil {
			return "", err
		}
		return "{" + f[0] + "," + f[1] + "," + f[2] + "}", nil
	case oidCircle:
		f, err := r.floats(3)
		if err != nil {
			return "", err
		}
		return "<(" + f[0] + "," + f[1] + ")," + f[2] + ">", nil
	case oidBit, oidVarbit:
		n, err := r.i32()
		if err != nil {
			return "", err
		}
		length := max(int(n), 0)
		var sb strings.Builder
		sb.Grow(length)
		for i := range length {
			var b byte
			if j := 4 + i/8; j < len(raw) {
				b = raw[j]
			}
			if b&(0x80>>(i%8)) != 0 {
				sb.WriteByte('1')
			} else {
				sb.WriteByte('0')
			}
		}
		return sb.String(), nil
	case oidPgLsn:
		v, err := r.u64()
		return fmt.Sprintf("%X/%X", v>>32, v&0xFFFF_FFFF), err
	case oidTID:
		block, err := r.u32()
		if err != nil {
			return "", err
		}
		off, err := r.u16()
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(%d,%d)", block, off), nil
	case oidRecord:
		return d.decodeRecord(nil, raw)
	case oidVoid:
		return "", nil
	}
	if t.name == "hstore" {
		return hstore(raw)
	}
	// citext and other textual extension types use plain UTF-8.
	return fallback(raw, d.limit), nil
}

var errTruncated = errors.New("truncated binary value")

type reader struct {
	buf []byte
	pos int
}

func (r *reader) take(n int) ([]byte, error) {
	if n < 0 || n > len(r.buf)-r.pos {
		return nil, errTruncated
	}
	b := r.buf[r.pos : r.pos+n]
	r.pos += n
	return b, nil
}

func (r *reader) u8() (byte, error) {
	b, err := r.take(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (r *reader) u16() (uint16, error) {
	b, err := r.take(2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b), nil
}

func (r *reader) i16() (int16, error) {
	v, err := r.u16()
	return int16(v), err
}

func (r *reader) u32() (uint32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

func (r *reader) i32() (int32, error) {
	v, err := r.u32()
	return int32(v), err
}

func (r *reader) u64() (uint64, error) {
	b, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

func (r *reader) i64() (int64, error) {
	v, err := r.u64()
	return int64(v), err
}

func (r *reader) f32() (float32, error) {
	v, err := r.u32()
	return math.Float32frombits(v), err
}

func (r *reader) f64() (float64, error) {
	v, err := r.u64()
	return math.Float64frombits(v), err
}

// floats reads n float8 values formatted as text.
func (r *reader) floats(n int) ([]string, error) {
	out := make([]string, n)
	for i := range out {
		v, err := r.f64()
		if err != nil {
			return nil, err
		}
		out[i] = formatFloat(v, false)
	}
	return out, nil
}

// sized reads a length-prefixed value; nil means NULL (length -1).
func (r *reader) sized() ([]byte, bool, error) {
	n, err := r.i32()
	if err != nil {
		return nil, false, err
	}
	if n < 0 {
		return nil, false, nil
	}
	b, err := r.take(int(n))
	return b, true, err
}

// lossyUTF8 converts raw to a string, replacing each maximal invalid
// subsequence with U+FFFD (like Rust's String::from_utf8_lossy).
func lossyUTF8(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	var sb strings.Builder
	sb.Grow(len(raw) + 8)
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if r != utf8.RuneError || size > 1 {
			sb.Write(raw[i : i+size])
			i += size
			continue
		}
		sb.WriteRune(utf8.RuneError)
		i += invalidSubpart(raw[i:])
	}
	return sb.String()
}

// invalidSubpart is the length of the maximal prefix of an invalid UTF-8
// sequence: a lead byte followed by the continuation bytes it accepts.
func invalidSubpart(b []byte) int {
	lo, hi := byte(0x80), byte(0xBF)
	var need int
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		need = 2
	case c == 0xED:
		need, hi = 2, 0x9F
	case c == 0xF0:
		need, lo = 3, 0x90
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	case c == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	n := 1
	for k := 0; k < need && n < len(b); k++ {
		if b[n] < lo || b[n] > hi {
			break
		}
		n++
		lo, hi = 0x80, 0xBF
	}
	return n
}

// fallback shows raw as text when it looks like text, otherwise as
// hexadecimal, like bytea.
func fallback(raw []byte, limit int) string {
	if utf8.Valid(raw) {
		s := string(raw)
		text := true
		for _, c := range s {
			if unicode.IsControl(c) && c != '\n' && c != '\r' && c != '\t' {
				text = false
				break
			}
		}
		if text {
			return s
		}
	}
	return hexBytea(raw, limit)
}

func hexBytea(raw []byte, limit int) string {
	shown := raw[:min(len(raw), max(limit, 0))]
	var sb strings.Builder
	sb.Grow(2 + 2*len(shown))
	sb.WriteString(`\x`)
	sb.WriteString(hex.EncodeToString(shown))
	if len(raw) > len(shown) {
		fmt.Fprintf(&sb, "… (%d bytes)", len(raw))
	}
	return sb.String()
}

func formatUUID(b []byte) string {
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func formatFloat(v float64, single bool) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	case single:
		// Shortest representation that preserves the 32-bit value.
		return strconv.FormatFloat(float64(float32(v)), 'f', -1, 32)
	default:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
}

func money(cents int64) string {
	sign := ""
	abs := uint64(cents)
	if cents < 0 {
		sign = "-"
		abs = -abs
	}
	return fmt.Sprintf("%s%d.%02d", sign, abs/100, abs%100)
}

// numeric formats NUMERIC: base-10000 digits with weight and display scale.
func numeric(raw []byte) (string, error) {
	r := &reader{buf: raw}
	nd, err := r.i16()
	if err != nil {
		return "", err
	}
	w, err := r.i16()
	if err != nil {
		return "", err
	}
	sign, err := r.u16()
	if err != nil {
		return "", err
	}
	ds, err := r.u16()
	if err != nil {
		return "", err
	}
	switch sign {
	case 0xC000:
		return "NaN", nil
	case 0xD000:
		return "Infinity", nil
	case 0xF000:
		return "-Infinity", nil
	}
	ndigits := max(int(nd), 0)
	weight := int(w)
	dscale := int(ds)
	digits := make([]int16, ndigits)
	for i := range digits {
		if digits[i], err = r.i16(); err != nil {
			return "", err
		}
	}
	digit := func(i int) int16 {
		if i < 0 || i >= len(digits) {
			return 0
		}
		return digits[i]
	}

	var sb strings.Builder
	if sign == 0x4000 {
		sb.WriteByte('-')
	}
	if weight < 0 {
		sb.WriteByte('0')
	} else {
		for i := 0; i <= weight; i++ {
			if i == 0 {
				fmt.Fprintf(&sb, "%d", digit(i))
			} else {
				fmt.Fprintf(&sb, "%04d", digit(i))
			}
		}
	}
	if dscale > 0 {
		sb.WriteByte('.')
		var frac strings.Builder
		for i := weight + 1; frac.Len() < dscale; i++ {
			fmt.Fprintf(&frac, "%04d", digit(i))
		}
		sb.WriteString(frac.String()[:dscale])
	}
	return sb.String(), nil
}

// pgEpoch is 2000-01-01 in Unix seconds.
const pgEpoch = 946_684_800

// ymdFromDays returns the proleptic Gregorian date of a day count since
// 2000-01-01; year 0 is 1 BC.
func ymdFromDays(days int64) (year int64, month, day int) {
	t := time.Unix(pgEpoch+days*86_400, 0).UTC()
	return int64(t.Year()), int(t.Month()), t.Day()
}

// formatYMD formats a date and says whether it is BC.
func formatYMD(year int64, month, day int) (string, bool) {
	if year <= 0 {
		return fmt.Sprintf("%04d-%02d-%02d", 1-year, month, day), true
	}
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day), false
}

func date(days int32) string {
	switch days {
	case math.MaxInt32:
		return "infinity"
	case math.MinInt32:
		return "-infinity"
	}
	s, bc := formatYMD(ymdFromDays(int64(days)))
	if bc {
		return s + " BC"
	}
	return s
}

func fraction(micros int64) string {
	if micros == 0 {
		return ""
	}
	return strings.TrimRight(fmt.Sprintf(".%06d", micros), "0")
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func floorMod(a, b int64) int64 {
	return a - floorDiv(a, b)*b
}

func timeOfDay(micros int64) string {
	secs := floorDiv(micros, 1_000_000)
	frac := floorMod(micros, 1_000_000)
	return fmt.Sprintf("%02d:%02d:%02d%s", secs/3600, (secs/60)%60, secs%60, fraction(frac))
}

// offset formats seconds east of UTC: +03, -03:30.
func offset(east int32) string {
	sign := byte('+')
	abs := uint32(east)
	if east < 0 {
		sign = '-'
		abs = -abs
	}
	h, m, s := abs/3600, (abs/60)%60, abs%60
	switch {
	case m == 0 && s == 0:
		return fmt.Sprintf("%c%02d", sign, h)
	case s == 0:
		return fmt.Sprintf("%c%02d:%02d", sign, h, m)
	default:
		return fmt.Sprintf("%c%02d:%02d:%02d", sign, h, m, s)
	}
}

// localOffset is the machine's offset east of UTC at a Unix time.
var localOffset = func(unixSecs int64) int32 {
	_, east := time.Unix(unixSecs, 0).In(time.Local).Zone()
	return int32(east)
}

// timestamp formats TIMESTAMP(TZ): microseconds since 2000-01-01. With a
// time zone, shows the machine's local zone, as a client with a local
// TimeZone would.
func timestamp(micros int64, withTZ bool) string {
	switch micros {
	case math.MaxInt64:
		return "infinity"
	case math.MinInt64:
		return "-infinity"
	}
	tz := ""
	if withTZ {
		east := localOffset(floorDiv(micros, 1_000_000) + pgEpoch)
		micros += int64(east) * 1_000_000
		tz = offset(east)
	}
	days := floorDiv(micros, 86_400_000_000)
	inDay := floorMod(micros, 86_400_000_000)
	ymd, bc := formatYMD(ymdFromDays(days))
	s := ymd + " " + timeOfDay(inDay) + tz
	if bc {
		s += " BC"
	}
	return s
}

// interval formats in the postgres style (the server default):
// 1 year 2 mons 3 days 04:05:06.
func interval(micros int64, days, months int32) string {
	var parts []string
	plural := func(n int64, one, many string) string {
		if n == 1 || n == -1 {
			return fmt.Sprintf("%d %s", n, one)
		}
		return fmt.Sprintf("%d %s", n, many)
	}
	years := months / 12
	mons := months % 12
	if years != 0 {
		parts = append(parts, plural(int64(years), "year", "years"))
	}
	if mons != 0 {
		parts = append(parts, plural(int64(mons), "mon", "mons"))
	}
	if days != 0 {
		parts = append(parts, plural(int64(days), "day", "days"))
	}
	if micros != 0 || len(parts) == 0 {
		sign := ""
		abs := uint64(micros)
		if micros < 0 {
			sign = "-"
			abs = -abs
		}
		secs := abs / 1_000_000
		frac := int64(abs % 1_000_000)
		parts = append(parts, fmt.Sprintf("%s%02d:%02d:%02d%s",
			sign, secs/3600, (secs/60)%60, secs%60, fraction(frac)))
	}
	return strings.Join(parts, " ")
}

func inet(raw []byte, cidrType bool, limit int) (string, error) {
	r := &reader{buf: raw}
	family, err := r.u8()
	if err != nil {
		return "", err
	}
	bits, err := r.u8()
	if err != nil {
		return "", err
	}
	if _, err := r.u8(); err != nil { // is_cidr flag
		return "", err
	}
	n, err := r.u8()
	if err != nil {
		return "", err
	}
	addr, err := r.take(int(n))
	if err != nil {
		return "", err
	}
	var text string
	var maxBits byte
	switch {
	case family == 2 && n == 4:
		text = netip.AddrFrom4([4]byte(addr)).String()
		maxBits = 32
	case family == 3 && n == 16:
		text = netip.AddrFrom16([16]byte(addr)).String()
		maxBits = 128
	default:
		return hexBytea(raw, limit), nil
	}
	if cidrType || bits != maxBits {
		return fmt.Sprintf("%s/%d", text, bits), nil
	}
	return text, nil
}

func hstore(raw []byte) (string, error) {
	r := &reader{buf: raw}
	count, err := r.i32()
	if err != nil {
		return "", err
	}
	pairs := make([]string, 0, max(int(count), 0))
	for range max(int(count), 0) {
		key, _, err := r.sized()
		if err != nil {
			return "", err
		}
		v, ok, err := r.sized()
		if err != nil {
			return "", err
		}
		value := "NULL"
		if ok {
			value = `"` + escapeQuoted(lossyUTF8(v)) + `"`
		}
		pairs = append(pairs, `"`+escapeQuoted(lossyUTF8(key))+`"=>`+value)
	}
	return strings.Join(pairs, ", "), nil
}

func escapeQuoted(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
}

func containsAny(s string, special string) bool {
	for _, c := range s {
		if strings.ContainsRune(special, c) || unicode.IsSpace(c) {
			return true
		}
	}
	return false
}

// arrayElement quotes like array output: empty strings, a literal NULL,
// whitespace or special characters require quotes.
func arrayElement(s string) string {
	if s == "" || asciiEqualFold(s, "null") || containsAny(s, `{},"\`) {
		return `"` + escapeQuoted(s) + `"`
	}
	return s
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

type arrayDim struct {
	length int
	lower  int32
}

func (d *decoder) decodeArray(member *pgType, raw []byte) (string, error) {
	r := &reader{buf: raw}
	n, err := r.i32()
	if err != nil {
		return "", err
	}
	if _, err := r.i32(); err != nil { // has nulls
		return "", err
	}
	if _, err := r.u32(); err != nil { // element OID
		return "", err
	}
	ndim := max(int(n), 0)
	if ndim == 0 {
		return "{}", nil
	}
	dims := make([]arrayDim, ndim)
	total := 1
	bounds := false
	for i := range dims {
		length, err := r.i32()
		if err != nil {
			return "", err
		}
		lower, err := r.i32()
		if err != nil {
			return "", err
		}
		dims[i] = arrayDim{max(int(length), 0), lower}
		total *= dims[i].length
		bounds = bounds || lower != 1
	}
	var out strings.Builder
	if bounds {
		for _, dim := range dims {
			fmt.Fprintf(&out, "[%d:%d]", dim.lower, dim.lower+int32(dim.length)-1)
		}
		out.WriteByte('=')
	}
	elems := make([]string, 0, total)
	for range total {
		b, ok, err := r.sized()
		if err != nil {
			return "", err
		}
		if !ok {
			elems = append(elems, "NULL")
			continue
		}
		v, err := d.decode(member, b)
		if err != nil {
			return "", err
		}
		elems = append(elems, arrayElement(v))
	}
	idx := 0
	writeDims(&out, dims, elems, &idx)
	return out.String(), nil
}

func writeDims(out *strings.Builder, dims []arrayDim, elems []string, idx *int) {
	out.WriteByte('{')
	for i := range dims[0].length {
		if i > 0 {
			out.WriteByte(',')
		}
		if len(dims) > 1 {
			writeDims(out, dims[1:], elems, idx)
		} else if *idx < len(elems) {
			out.WriteString(elems[*idx])
			*idx++
		}
	}
	out.WriteByte('}')
}

func (d *decoder) decodeRange(inner *pgType, raw []byte) (string, error) {
	const (
		empty = 0x01
		lbInc = 0x02
		ubInc = 0x04
		lbInf = 0x08
		ubInf = 0x10
	)
	r := &reader{buf: raw}
	flags, err := r.u8()
	if err != nil {
		return "", err
	}
	if flags&empty != 0 {
		return "empty", nil
	}
	bound := func(inf bool) (string, error) {
		if inf {
			return "", nil
		}
		b, ok, err := r.sized()
		if err != nil || !ok {
			return "", err
		}
		v, err := d.decode(inner, b)
		if err != nil {
			return "", err
		}
		if containsAny(v, `,()[]"`) {
			return `"` + escapeQuoted(v) + `"`, nil
		}
		return v, nil
	}
	lower, err := bound(flags&lbInf != 0)
	if err != nil {
		return "", err
	}
	upper, err := bound(flags&ubInf != 0)
	if err != nil {
		return "", err
	}
	open, close := "(", ")"
	if flags&lbInc != 0 {
		open = "["
	}
	if flags&ubInc != 0 {
		close = "]"
	}
	return open + lower + "," + upper + close, nil
}

func (d *decoder) decodeMultirange(inner *pgType, raw []byte) (string, error) {
	r := &reader{buf: raw}
	count, err := r.i32()
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, max(int(count), 0))
	for range max(int(count), 0) {
		b, ok, err := r.sized()
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		v, err := d.decodeRange(inner, b)
		if err != nil {
			return "", err
		}
		parts = append(parts, v)
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

// decodeRecord decodes a composite type or record. Without the field types
// (anonymous record), it uses the built-in type of the OID carried in the
// value itself.
func (d *decoder) decodeRecord(fields []*pgType, raw []byte) (string, error) {
	r := &reader{buf: raw}
	n, err := r.i32()
	if err != nil {
		return "", err
	}
	count := max(int(n), 0)
	parts := make([]string, 0, count)
	for i := range count {
		fieldOID, err := r.u32()
		if err != nil {
			return "", err
		}
		var t *pgType
		if i < len(fields) {
			t = fields[i]
		} else {
			t = builtinTypes[fieldOID]
		}
		b, ok, err := r.sized()
		if err != nil {
			return "", err
		}
		if !ok {
			parts = append(parts, "")
			continue
		}
		var v string
		if t != nil {
			if v, err = d.decode(t, b); err != nil {
				return "", err
			}
		} else {
			v = fallback(b, d.limit)
		}
		if v == "" || containsAny(v, `,()"\`) {
			v = `"` + escapeQuoted(v) + `"`
		}
		parts = append(parts, v)
	}
	return "(" + strings.Join(parts, ",") + ")", nil
}
