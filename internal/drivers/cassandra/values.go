package cassandra

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"net/netip"
	"strconv"
	"strings"
	"unicode"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// kindVector and kindUnknown extend gocql's type ids: vectors and unknown
// custom types both arrive as TypeCustom.
const (
	kindVector  gocql.Type = -1
	kindUnknown gocql.Type = -2
)

// ctype is a column type as the values are decoded here, built once per
// result column from the driver's TypeInfo. Values are read from their wire
// bytes, so collections keep the order the server sent and every digit of
// varint and decimal survives.
type ctype struct {
	kind gocql.Type
	// list, set, vector: [element]; map: [key, value]; tuple: its items;
	// UDT: its fields.
	elems []*ctype
	// UDT field names.
	fields []string
	// UDT name.
	name string
	// Vector dimensions.
	dims int
}

// typeOf converts the driver's type description.
func typeOf(info gocql.TypeInfo) *ctype {
	switch t := info.(type) {
	case gocql.CollectionType:
		switch t.Type() {
		case gocql.TypeMap:
			return &ctype{kind: gocql.TypeMap, elems: []*ctype{typeOf(t.Key), typeOf(t.Elem)}}
		case gocql.TypeList, gocql.TypeSet:
			return &ctype{kind: t.Type(), elems: []*ctype{typeOf(t.Elem)}}
		}
	case gocql.TupleTypeInfo:
		out := &ctype{kind: gocql.TypeTuple}
		for _, e := range t.Elems {
			out.elems = append(out.elems, typeOf(e))
		}
		return out
	case gocql.UDTTypeInfo:
		out := &ctype{kind: gocql.TypeUDT, name: t.Name}
		for _, f := range t.Elements {
			out.fields = append(out.fields, f.Name)
			out.elems = append(out.elems, typeOf(f.Type))
		}
		return out
	case gocql.VectorType:
		return &ctype{kind: kindVector, elems: []*ctype{typeOf(t.SubType)}, dims: t.Dimensions}
	case nil:
		return &ctype{kind: kindUnknown}
	}
	if _, ok := nativeNames[info.Type()]; ok {
		return &ctype{kind: info.Type()}
	}
	return &ctype{kind: kindUnknown}
}

var nativeNames = map[gocql.Type]string{
	gocql.TypeAscii:     "ascii",
	gocql.TypeBoolean:   "boolean",
	gocql.TypeBlob:      "blob",
	gocql.TypeCounter:   "counter",
	gocql.TypeDate:      "date",
	gocql.TypeDecimal:   "decimal",
	gocql.TypeDouble:    "double",
	gocql.TypeDuration:  "duration",
	gocql.TypeFloat:     "float",
	gocql.TypeInt:       "int",
	gocql.TypeBigInt:    "bigint",
	gocql.TypeText:      "text",
	gocql.TypeVarchar:   "text",
	gocql.TypeTimestamp: "timestamp",
	gocql.TypeInet:      "inet",
	gocql.TypeSmallInt:  "smallint",
	gocql.TypeTinyInt:   "tinyint",
	gocql.TypeTime:      "time",
	gocql.TypeTimeUUID:  "timeuuid",
	gocql.TypeUUID:      "uuid",
	gocql.TypeVarint:    "varint",
}

// typeName is the type as system_schema writes it: list<int>,
// map<text, int>, vector<float, 3>, a UDT by its name. Result metadata does
// not say which collections and UDTs are frozen.
func typeName(t *ctype) string {
	switch t.kind {
	case gocql.TypeList:
		return "list<" + typeName(t.elems[0]) + ">"
	case gocql.TypeSet:
		return "set<" + typeName(t.elems[0]) + ">"
	case gocql.TypeMap:
		return "map<" + typeName(t.elems[0]) + ", " + typeName(t.elems[1]) + ">"
	case kindVector:
		return "vector<" + typeName(t.elems[0]) + ", " + strconv.Itoa(t.dims) + ">"
	case gocql.TypeUDT:
		return quoteName(t.name)
	case gocql.TypeTuple:
		names := make([]string, len(t.elems))
		for i, e := range t.elems {
			names[i] = typeName(e)
		}
		return "tuple<" + strings.Join(names, ", ") + ">"
	}
	if n, ok := nativeNames[t.kind]; ok {
		return n
	}
	return "custom"
}

func columnKind(t *ctype) model.ValueKind {
	switch t.kind {
	case gocql.TypeTinyInt, gocql.TypeSmallInt, gocql.TypeInt, gocql.TypeBigInt, gocql.TypeVarint,
		gocql.TypeDecimal, gocql.TypeFloat, gocql.TypeDouble, gocql.TypeCounter:
		return model.KindNumber
	case gocql.TypeBoolean:
		return model.KindBool
	case gocql.TypeTimestamp, gocql.TypeDate, gocql.TypeTime, gocql.TypeDuration:
		return model.KindTemporal
	case gocql.TypeBlob:
		return model.KindBinary
	case gocql.TypeText, gocql.TypeVarchar, gocql.TypeAscii, gocql.TypeUUID, gocql.TypeTimeUUID, gocql.TypeInet:
		return model.KindText
	}
	return model.KindOther
}

func isText(t *ctype) bool {
	return t.kind == gocql.TypeText || t.kind == gocql.TypeVarchar || t.kind == gocql.TypeAscii
}

// rawCell receives a column's bytes as they came from the server; nil is
// null. The bytes belong to the driver's frame: they are copied only when a
// row outlives the next Scan.
type rawCell struct{ data []byte }

func (c *rawCell) UnmarshalCQL(_ gocql.TypeInfo, data []byte) error {
	c.data = data
	return nil
}

// rowReader scans rows as raw bytes. gocql spreads a tuple column over one
// destination per item; the reader joins them back into the tuple's wire
// form, so every column is decoded the same way.
type rowReader struct {
	types []*ctype
	// Number of destinations of each column: 1, or the items of a tuple.
	widths []int
	cells  []rawCell
	dest   []any
}

func newRowReader(cols []gocql.ColumnInfo) *rowReader {
	r := &rowReader{}
	for _, c := range cols {
		t := typeOf(c.TypeInfo)
		r.types = append(r.types, t)
		width := 1
		if _, ok := c.TypeInfo.(gocql.TupleTypeInfo); ok {
			width = len(t.elems)
		}
		r.widths = append(r.widths, width)
	}
	total := 0
	for _, w := range r.widths {
		total += w
	}
	r.cells = make([]rawCell, total)
	r.dest = make([]any, total)
	for i := range r.cells {
		r.dest[i] = &r.cells[i]
	}
	return r
}

// values returns the bytes of each column of the scanned row. A tuple whose
// items are all null is read as a null tuple: gocql does not tell them
// apart.
func (r *rowReader) values(copyBytes bool) [][]byte {
	out := make([][]byte, len(r.types))
	pos := 0
	for i, t := range r.types {
		if t.kind == gocql.TypeTuple && r.widths[i] == len(t.elems) {
			items := r.cells[pos : pos+r.widths[i]]
			pos += r.widths[i]
			allNull := true
			for _, c := range items {
				if c.data != nil {
					allNull = false
				}
			}
			if allNull {
				continue
			}
			buf := []byte{}
			for _, c := range items {
				buf = appendBytes(buf, c.data)
			}
			out[i] = buf
			continue
		}
		data := r.cells[pos].data
		pos++
		if copyBytes && data != nil {
			data = append([]byte{}, data...)
		}
		out[i] = data
	}
	return out
}

// appendBytes writes a [bytes] value: its length, -1 for null, then the
// bytes.
func appendBytes(buf, data []byte) []byte {
	if data == nil {
		return binary.BigEndian.AppendUint32(buf, math.MaxUint32)
	}
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(data)))
	return append(buf, data...)
}

// cellText is a value as the grid shows it: text as it is, temporal values
// and addresses unquoted, blobs cut to limit bytes, everything else as its
// CQL literal (collections and UDTs as valid CQL literals). nil is null.
func cellText(t *ctype, data []byte, limit int) (*string, error) {
	if data == nil {
		return nil, nil
	}
	var s string
	var err error
	switch {
	case isText(t):
		s = string(data)
	case t.kind == gocql.TypeBlob:
		s = blob(data, limit)
	case len(data) == 0:
		// An empty value of a type that has no empty form.
		s = ""
	case t.kind == gocql.TypeTimestamp || t.kind == gocql.TypeDate || t.kind == gocql.TypeTime ||
		t.kind == gocql.TypeInet:
		s, err = plain(t, data)
	default:
		s, err = literal(t, data)
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func badValue(t *ctype, data []byte) error {
	return apperr.Internalf("A %s value of %d bytes cannot be read.", typeName(t), len(data))
}

// plain is the text of a temporal value or an address, unquoted.
func plain(t *ctype, data []byte) (string, error) {
	switch t.kind {
	case gocql.TypeTimestamp:
		if len(data) != 8 {
			return "", badValue(t, data)
		}
		return timestampText(int64(binary.BigEndian.Uint64(data))), nil
	case gocql.TypeDate:
		if len(data) != 4 {
			return "", badValue(t, data)
		}
		return dateText(int64(binary.BigEndian.Uint32(data)) - (1 << 31)), nil
	case gocql.TypeTime:
		if len(data) != 8 {
			return "", badValue(t, data)
		}
		return timeText(int64(binary.BigEndian.Uint64(data))), nil
	case gocql.TypeInet:
		switch len(data) {
		case 4:
			return netip.AddrFrom4([4]byte(data)).String(), nil
		case 16:
			return netip.AddrFrom16([16]byte(data)).String(), nil
		}
		return "", badValue(t, data)
	}
	return "", nil
}

// blob is 0x00ff, cut to limit bytes with the full size noted.
func blob(data []byte, limit int) string {
	shown := data
	if len(shown) > limit {
		shown = shown[:limit]
	}
	s := "0x" + hex.EncodeToString(shown)
	if len(data) > len(shown) {
		s += fmt.Sprintf("… (%d bytes)", len(data))
	}
	return s
}

// literal is a value as a CQL literal, as it is written inside a
// collection. nil is null.
func literal(t *ctype, data []byte) (string, error) {
	if data == nil {
		return "null", nil
	}
	if isText(t) {
		return quoteStr(string(data)), nil
	}
	if t.kind == gocql.TypeBlob {
		return blob(data, math.MaxInt), nil
	}
	if len(data) == 0 {
		// An empty value of a type that has no empty form.
		return "null", nil
	}
	fixed := func(n int) error {
		if len(data) != n {
			return badValue(t, data)
		}
		return nil
	}
	switch t.kind {
	case gocql.TypeBoolean:
		if err := fixed(1); err != nil {
			return "", err
		}
		return strconv.FormatBool(data[0] != 0), nil
	case gocql.TypeTinyInt:
		if err := fixed(1); err != nil {
			return "", err
		}
		return strconv.Itoa(int(int8(data[0]))), nil
	case gocql.TypeSmallInt:
		if err := fixed(2); err != nil {
			return "", err
		}
		return strconv.Itoa(int(int16(binary.BigEndian.Uint16(data)))), nil
	case gocql.TypeInt:
		if err := fixed(4); err != nil {
			return "", err
		}
		return strconv.Itoa(int(int32(binary.BigEndian.Uint32(data)))), nil
	case gocql.TypeBigInt, gocql.TypeCounter:
		if err := fixed(8); err != nil {
			return "", err
		}
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(data)), 10), nil
	case gocql.TypeFloat:
		if err := fixed(4); err != nil {
			return "", err
		}
		return floatText(float64(math.Float32frombits(binary.BigEndian.Uint32(data))), 32), nil
	case gocql.TypeDouble:
		if err := fixed(8); err != nil {
			return "", err
		}
		return floatText(math.Float64frombits(binary.BigEndian.Uint64(data)), 64), nil
	case gocql.TypeVarint:
		return integerText(data), nil
	case gocql.TypeDecimal:
		if len(data) < 4 {
			return "", badValue(t, data)
		}
		scale := int32(binary.BigEndian.Uint32(data))
		return decimalText(integerText(data[4:]), scale), nil
	case gocql.TypeUUID, gocql.TypeTimeUUID:
		if err := fixed(16); err != nil {
			return "", err
		}
		return uuidText(data), nil
	case gocql.TypeTimestamp, gocql.TypeDate, gocql.TypeTime, gocql.TypeInet:
		s, err := plain(t, data)
		if err != nil {
			return "", err
		}
		return quoteStr(s), nil
	case gocql.TypeDuration:
		months, n, err := readVInt(data)
		if err != nil {
			return "", badValue(t, data)
		}
		days, m, err := readVInt(data[n:])
		if err != nil {
			return "", badValue(t, data)
		}
		nanos, _, err := readVInt(data[n+m:])
		if err != nil {
			return "", badValue(t, data)
		}
		return durationText(int32(months), int32(days), nanos), nil
	case gocql.TypeList, gocql.TypeSet:
		items, err := collectionItems(t, data, 1)
		if err != nil {
			return "", err
		}
		if t.kind == gocql.TypeList {
			return "[" + strings.Join(items, ", ") + "]", nil
		}
		return "{" + strings.Join(items, ", ") + "}", nil
	case gocql.TypeMap:
		items, err := collectionItems(t, data, 2)
		if err != nil {
			return "", err
		}
		pairs := make([]string, 0, len(items)/2)
		for i := 0; i+1 < len(items); i += 2 {
			pairs = append(pairs, items[i]+": "+items[i+1])
		}
		return "{" + strings.Join(pairs, ", ") + "}", nil
	case kindVector:
		items, err := vectorItems(t, data)
		if err != nil {
			return "", err
		}
		return "[" + strings.Join(items, ", ") + "]", nil
	case gocql.TypeTuple:
		items, err := sequenceItems(t, data)
		if err != nil {
			return "", err
		}
		return "(" + strings.Join(items, ", ") + ")", nil
	case gocql.TypeUDT:
		items, err := sequenceItems(t, data)
		if err != nil {
			return "", err
		}
		for i := range items {
			items[i] = quoteName(t.fields[i]) + ": " + items[i]
		}
		return "{" + strings.Join(items, ", ") + "}", nil
	}
	// A custom type the driver does not know: its bytes.
	return blob(data, math.MaxInt), nil
}

// reader walks the [bytes] values of a collection, tuple or UDT.
type reader struct {
	data []byte
	bad  bool
}

func (r *reader) int32() int32 {
	if len(r.data) < 4 {
		r.bad = true
		return 0
	}
	n := int32(binary.BigEndian.Uint32(r.data))
	r.data = r.data[4:]
	return n
}

// bytes reads one [bytes] value; nil is null.
func (r *reader) bytes() []byte {
	n := r.int32()
	if r.bad || n < 0 {
		return nil
	}
	if int(n) > len(r.data) {
		r.bad = true
		return nil
	}
	out := r.data[:n]
	r.data = r.data[n:]
	return out
}

// collectionItems reads a list or set (per = 1) or a map (per = 2, keys and
// values alternate) as literals.
func collectionItems(t *ctype, data []byte, per int) ([]string, error) {
	r := &reader{data: data}
	n := r.int32()
	if r.bad || n < 0 {
		return nil, badValue(t, data)
	}
	var out []string
	for i := 0; i < int(n); i++ {
		for j := 0; j < per; j++ {
			v := r.bytes()
			if r.bad {
				return nil, badValue(t, data)
			}
			s, err := literal(t.elems[j], v)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// sequenceItems reads the items of a tuple or the fields of a UDT; the ones
// missing at the end are null.
func sequenceItems(t *ctype, data []byte) ([]string, error) {
	r := &reader{data: data}
	out := make([]string, len(t.elems))
	for i, e := range t.elems {
		var v []byte
		if len(r.data) > 0 {
			v = r.bytes()
			if r.bad {
				return nil, badValue(t, data)
			}
		}
		s, err := literal(e, v)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

// vectorItems reads a vector: fixed-size items one after the other,
// variable-size ones each behind its length, as gocql writes them.
func vectorItems(t *ctype, data []byte) ([]string, error) {
	sub := t.elems[0]
	out := make([]string, 0, t.dims)
	if t.dims <= 0 {
		return out, nil
	}
	variable := vectorVariable(sub)
	size := len(data) / t.dims
	for i := 0; i < t.dims; i++ {
		if variable {
			n, used, err := readUVInt(data)
			if err != nil || uint64(len(data)-used) < n {
				return nil, badValue(t, data)
			}
			size = int(n)
			data = data[used:]
		}
		if len(data) < size {
			return nil, badValue(t, data)
		}
		s, err := literal(sub, data[:size])
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		data = data[size:]
	}
	return out, nil
}

func vectorVariable(t *ctype) bool {
	switch t.kind {
	case gocql.TypeBigInt, gocql.TypeBoolean, gocql.TypeTimestamp, gocql.TypeDouble, gocql.TypeFloat,
		gocql.TypeInt, gocql.TypeTimeUUID, gocql.TypeUUID:
		return false
	case kindVector:
		return vectorVariable(t.elems[0])
	}
	return true
}

// readUVInt reads Cassandra's unsigned variable-length integer: the leading
// one bits of the first byte count the bytes that follow.
func readUVInt(data []byte) (uint64, int, error) {
	if len(data) == 0 {
		return 0, 0, fmt.Errorf("unexpected end of value")
	}
	first := data[0]
	extra := bits.LeadingZeros8(^first)
	if len(data) < extra+1 {
		return 0, 0, fmt.Errorf("unexpected end of value")
	}
	var v uint64
	if extra < 8 {
		v = uint64(first & (0xff >> extra))
	}
	for i := 1; i <= extra; i++ {
		v = v<<8 | uint64(data[i])
	}
	return v, extra + 1, nil
}

// readVInt reads a signed (zigzag) variable-length integer.
func readVInt(data []byte) (int64, int, error) {
	u, n, err := readUVInt(data)
	if err != nil {
		return 0, 0, err
	}
	return int64(u>>1) ^ -int64(u&1), n, nil
}

func uuidText(b []byte) string {
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// floatText is the shortest round-trip text; very large or small magnitudes
// use an exponent (1.5e300, 1e-7).
func floatText(v float64, size int) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	case v != 0 && (math.Abs(v) >= 1e16 || math.Abs(v) < 1e-5):
		s := strconv.FormatFloat(v, 'e', -1, size)
		mantissa, exp, _ := strings.Cut(s, "e")
		neg := strings.HasPrefix(exp, "-")
		exp = strings.TrimLeft(exp, "+-")
		exp = strings.TrimLeft(exp, "0")
		if exp == "" {
			exp = "0"
		}
		if neg {
			exp = "-" + exp
		}
		return mantissa + "e" + exp
	}
	return strconv.FormatFloat(v, 'f', -1, size)
}

// integerText is the decimal text of a two's complement big-endian integer.
func integerText(b []byte) string {
	if len(b) == 0 {
		return "0"
	}
	n := new(big.Int).SetBytes(b)
	if b[0]&0x80 != 0 {
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(8*len(b))))
	}
	return n.String()
}

// decimalText writes unscaled × 10^-scale the way Java's
// BigDecimal.toString does: plain when the exponent allows, scientific
// otherwise.
func decimalText(unscaled string, scale int32) string {
	sign, digits := "", unscaled
	if strings.HasPrefix(unscaled, "-") {
		sign, digits = "-", unscaled[1:]
	}
	adjusted := -int64(scale) + int64(len(digits)) - 1
	if scale == 0 {
		return unscaled
	}
	if scale > 0 && adjusted >= -6 {
		s := int(scale)
		if len(digits) > s {
			return sign + digits[:len(digits)-s] + "." + digits[len(digits)-s:]
		}
		return sign + "0." + strings.Repeat("0", s-len(digits)) + digits
	}
	mantissa := digits[:1]
	if len(digits) > 1 {
		mantissa += "." + digits[1:]
	}
	exp := strconv.FormatInt(adjusted, 10)
	if adjusted >= 0 {
		exp = "+" + exp
	}
	return sign + mantissa + "E" + exp
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func floorMod(a, b int64) int64 { return a - floorDiv(a, b)*b }

// civilFromDays is the year, month and day of a day count since
// 1970-01-01.
func civilFromDays(days int64) (int64, int64, int64) {
	z := days + 719_468
	era := floorDiv(z, 146_097)
	doe := floorMod(z, 146_097)
	yoe := (doe - doe/1460 + doe/36_524 - doe/146_096) / 365
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	day := doy - (153*mp+2)/5 + 1
	month := mp + 3
	if mp >= 10 {
		month = mp - 9
	}
	year := yoe + era*400
	if month <= 2 {
		year++
	}
	return year, month, day
}

func dateText(days int64) string {
	y, m, d := civilFromDays(days)
	if y < 0 {
		return fmt.Sprintf("-%04d-%02d-%02d", -y, m, d)
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
}

// timestampText is 2024-05-06 07:08:09.123+0000.
func timestampText(millis int64) string {
	secs := floorDiv(millis, 1000)
	ms := floorMod(millis, 1000)
	day := floorDiv(secs, 86_400)
	tod := floorMod(secs, 86_400)
	return fmt.Sprintf("%s %02d:%02d:%02d.%03d+0000", dateText(day), tod/3600, tod%3600/60, tod%60, ms)
}

// timeText is 07:08:09.123456789.
func timeText(nanos int64) string {
	secs := floorDiv(nanos, 1_000_000_000)
	frac := floorMod(nanos, 1_000_000_000)
	return fmt.Sprintf("%02d:%02d:%02d.%09d", secs/3600, secs%3600/60, secs%60, frac)
}

// durationText is 1y2mo3d4h5m6s7ms8us9ns, the form CQL reads back.
func durationText(months, days int32, nanos int64) string {
	negative := months < 0 || days < 0 || nanos < 0
	abs := func(v int64) uint64 {
		if v < 0 {
			return uint64(-v)
		}
		return uint64(v)
	}
	mo, d, ns := abs(int64(months)), abs(int64(days)), abs(nanos)
	var b strings.Builder
	put := func(n uint64, unit string) {
		if n > 0 {
			b.WriteString(strconv.FormatUint(n, 10))
			b.WriteString(unit)
		}
	}
	put(mo/12, "y")
	put(mo%12, "mo")
	put(d, "d")
	put(ns/3_600_000_000_000, "h")
	put(ns/60_000_000_000%60, "m")
	put(ns/1_000_000_000%60, "s")
	put(ns/1_000_000%1000, "ms")
	put(ns/1000%1000, "us")
	put(ns%1000, "ns")
	out := b.String()
	if out == "" {
		out = "0s"
	}
	if negative {
		out = "-" + out
	}
	return out
}

// reserved holds CQL's reserved words (Cassandra 3.0 to 5.0): they need
// quotes as names.
var reserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`ADD ALLOW ALTER AND APPLY ASC AUTHORIZE BATCH BEGIN BY
		COLUMNFAMILY CREATE DEFAULT DELETE DESC DESCRIBE DROP ENTRIES EXECUTE FROM FULL GRANT IF IN
		INDEX INFINITY INSERT INTO IS KEYSPACE LIMIT MATERIALIZED MODIFY NAN NORECURSIVE NOT NULL OF
		ON OR ORDER PRIMARY RENAME REPLACE REVOKE SCHEMA SELECT SET TABLE TO TOKEN TRUNCATE UNLOGGED
		UPDATE USE USING VIEW WHERE WITH`) {
		reserved[w] = true
	}
}

// quoteName writes an identifier as CQL reads it back: bare when it is
// lowercase and not a reserved word, otherwise double-quoted.
func quoteName(name string) string {
	bare := name != "" && name[0] >= 'a' && name[0] <= 'z'
	for i := 0; bare && i < len(name); i++ {
		c := name[i]
		bare = (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
	}
	if bare && !reserved[strings.ToUpper(name)] {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func quoteStr(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// cqlLiteral turns a cell's text into a CQL literal for a column of
// typeName (the type as system_schema writes it). Numbers, booleans, uuids,
// blobs and durations are bare, text and temporal values quoted;
// collections, tuples, vectors and UDTs are already CQL literals in cell
// text and stay as they are. nil is null.
func cqlLiteral(typeName string, value *string) string {
	if value == nil {
		return "null"
	}
	v := *value
	t := asciiLower(strings.TrimSpace(typeName))
	for strings.HasPrefix(t, "frozen<") && strings.HasSuffix(t, ">") {
		t = strings.TrimSpace(t[len("frozen<") : len(t)-1])
	}
	trimmed := strings.TrimSpace(v)
	ok := false
	switch t {
	case "tinyint", "smallint", "int", "bigint", "varint", "decimal", "float", "double", "counter":
		ok = isNumber(trimmed)
	case "boolean":
		if b := asciiLower(trimmed); b == "true" || b == "false" {
			return b
		}
	case "uuid", "timeuuid":
		ok = isUUID(trimmed)
	case "blob":
		ok = isBlob(trimmed)
	case "duration":
		ok = trimmed != "" && strings.IndexFunc(trimmed, unicode.IsSpace) < 0
	case "text", "varchar", "ascii", "inet", "timestamp", "date", "time":
		return quoteStr(v)
	default:
		// Collections, tuples, vectors and UDTs.
		return v
	}
	if ok {
		return trimmed
	}
	return quoteStr(v)
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isNumber(v string) bool {
	if v == "NaN" || v == "Infinity" || v == "-Infinity" {
		return true
	}
	body := strings.TrimPrefix(v, "-")
	if body == v {
		body = strings.TrimPrefix(v, "+")
	}
	mantissa, exponent, hasExp := body, "", false
	if i := strings.IndexAny(body, "eE"); i >= 0 {
		mantissa, exponent, hasExp = body[:i], body[i+1:], true
	}
	digits := strings.Replace(mantissa, ".", "", 1)
	if digits == "" || !isDigits(digits) || strings.Count(mantissa, ".") > 1 {
		return false
	}
	if hasExp {
		e := strings.TrimPrefix(exponent, "-")
		if e == exponent {
			e = strings.TrimPrefix(exponent, "+")
		}
		return e != "" && isDigits(e)
	}
	return true
}

func isUUID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !isHex(c) {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isBlob(v string) bool {
	h, ok := strings.CutPrefix(v, "0x")
	if !ok || len(h)%2 != 0 {
		return false
	}
	for i := 0; i < len(h); i++ {
		if !isHex(h[i]) {
			return false
		}
	}
	return true
}
