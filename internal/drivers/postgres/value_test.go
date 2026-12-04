package postgres

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
func beI32(v int32) []byte { return be32(uint32(v)) }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// sized encodes a length-prefixed value; nil is NULL.
func sized(v []byte) []byte {
	if v == nil {
		return be32(math.MaxUint32)
	}
	return cat(be32(uint32(len(v))), v)
}

func numericBytes(ndigits, weight int16, sign, dscale uint16, digits ...int16) []byte {
	out := cat(be16(uint16(ndigits)), be16(uint16(weight)), be16(sign), be16(dscale))
	for _, d := range digits {
		out = append(out, be16(uint16(d))...)
	}
	return out
}

func TestNumericFormatsLikeServer(t *testing.T) {
	cases := []struct {
		raw  []byte
		want string
	}{
		// 12345.678 → digits [1, 2345, 6780], weight 1, scale 3
		{numericBytes(3, 1, 0, 3, 1, 2345, 6780), "12345.678"},
		// -0.0012 → [12], weight -1, scale 4
		{numericBytes(1, -1, 0x4000, 4, 12), "-0.0012"},
		// 0.00000001 → groups 0000 0001: digit [1], weight -2, scale 8
		{numericBytes(1, -2, 0, 8, 1), "0.00000001"},
		// 10000 → [1], weight 1, scale 0 (trailing zeros omitted from the digits)
		{numericBytes(1, 1, 0, 0, 1), "10000"},
		// 1.50 → scale 2 keeps the zero
		{numericBytes(2, 0, 0, 2, 1, 5000), "1.50"},
		{numericBytes(0, 0, 0, 0), "0"},
		{numericBytes(0, 0, 0xC000, 0), "NaN"},
		{numericBytes(0, 0, 0xD000, 0), "Infinity"},
		{numericBytes(0, 0, 0xF000, 0), "-Infinity"},
	}
	for _, c := range cases {
		got, err := numeric(c.raw)
		if err != nil || got != c.want {
			t.Errorf("numeric = %q, %v; want %q", got, err, c.want)
		}
	}
	if _, err := numeric([]byte{0, 1}); err == nil {
		t.Error("truncated numeric decoded")
	}
}

func TestDatesAndTimes(t *testing.T) {
	eq := func(got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	eq(date(0), "2000-01-01")
	eq(date(-1), "1999-12-31")
	eq(date(math.MaxInt32), "infinity")
	eq(date(math.MinInt32), "-infinity")
	eq(date(-730119), "0001-01-01")
	eq(date(-730120), "0001-12-31 BC")
	eq(date(1520), "2004-02-29")
	eq(timestamp(86_400_000_000+3_723_500_000, false), "2000-01-02 01:02:03.5")
	eq(timestamp(-1, false), "1999-12-31 23:59:59.999999")
	eq(timestamp(math.MaxInt64, true), "infinity")
	eq(timestamp(math.MinInt64, false), "-infinity")
	eq(timeOfDay(45_296_000_001), "12:34:56.000001")
	eq(timeOfDay(86_400_000_000), "24:00:00")
	eq(offset(-3*3600), "-03")
	eq(offset(5*3600+1800), "+05:30")
	eq(offset(-(3600 + 60 + 1)), "-01:01:01")
	eq(offset(0), "+00")
}

func TestTimestampWithZoneUsesLocalOffset(t *testing.T) {
	saved := localOffset
	defer func() { localOffset = saved }()
	localOffset = func(int64) int32 { return -3 * 3600 }
	if got := timestamp(0, true); got != "1999-12-31 21:00:00-03" {
		t.Errorf("got %q", got)
	}
	localOffset = func(int64) int32 { return 5*3600 + 1800 }
	if got := timestamp(250_000, true); got != "2000-01-01 05:30:00.25+05:30" {
		t.Errorf("got %q", got)
	}
}

func TestIntervals(t *testing.T) {
	cases := []struct {
		micros       int64
		days, months int32
		want         string
	}{
		{0, 0, 0, "00:00:00"},
		{14_706_000_000, 3, 14, "1 year 2 mons 3 days 04:05:06"},
		{-1_500_000, 1, 0, "1 day -00:00:01.5"},
		{0, -1, -25, "-2 years -1 mon -1 day"},
		{3_600_000_000 * 30, 0, 0, "30:00:00"},
	}
	for _, c := range cases {
		if got := interval(c.micros, c.days, c.months); got != c.want {
			t.Errorf("interval(%d, %d, %d) = %q, want %q", c.micros, c.days, c.months, got, c.want)
		}
	}
}

func TestArrays(t *testing.T) {
	d := &decoder{types: typeSet{}, limit: binaryPreviewBytes}
	raw := cat(be32(1), be32(1), be32(oidText), be32(3), be32(1),
		sized([]byte("a b")), sized(nil), sized([]byte("x")))
	got, err := d.decodeArray(builtinTypes[oidText], raw)
	if err != nil || got != `{"a b",NULL,x}` {
		t.Errorf("got %q, %v", got, err)
	}

	// Two dimensions with a lower bound other than 1.
	raw = cat(be32(2), be32(0), be32(oidInt4), be32(2), be32(0), be32(2), be32(1),
		sized(be32(1)), sized(be32(2)), sized(be32(3)), sized(be32(4)))
	got, err = d.decode(builtinTypes[1007], raw)
	if err != nil || got != "[0:1][1:2]={{1,2},{3,4}}" {
		t.Errorf("got %q, %v", got, err)
	}

	empty := cat(be32(0), be32(0), be32(oidInt4))
	if got, _ := d.decode(builtinTypes[1007], empty); got != "{}" {
		t.Errorf("empty array: %q", got)
	}

	if got := arrayElement("null"); got != `"null"` {
		t.Errorf("arrayElement(null) = %q", got)
	}
	if got := arrayElement(`a"b\c`); got != `"a\"b\\c"` {
		t.Errorf("arrayElement = %q", got)
	}
}

func TestInetValues(t *testing.T) {
	cases := []struct {
		raw  []byte
		cidr bool
		want string
	}{
		{[]byte{2, 32, 0, 4, 10, 0, 0, 1}, false, "10.0.0.1"},
		{[]byte{2, 24, 1, 4, 10, 0, 0, 0}, true, "10.0.0.0/24"},
		{[]byte{2, 24, 0, 4, 192, 168, 0, 1}, false, "192.168.0.1/24"},
		{cat([]byte{3, 128, 0, 16}, []byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}), false, "2001:db8::1"},
		{cat([]byte{3, 128, 0, 16}, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 1, 2, 3, 4}), false, "::ffff:1.2.3.4"},
	}
	for _, c := range cases {
		got, err := inet(c.raw, c.cidr, binaryPreviewBytes)
		if err != nil || got != c.want {
			t.Errorf("inet = %q, %v; want %q", got, err, c.want)
		}
	}
}

func TestDecodesScalars(t *testing.T) {
	d := &decoder{types: typeSet{}, limit: 4}
	cases := []struct {
		oid  uint32
		raw  []byte
		want string
	}{
		{oidBool, []byte{1}, "true"},
		{oidBool, []byte{0}, "false"},
		{oidInt2, be16(0xFFFF), "-1"},
		{oidInt8, be64(math.MaxUint64), "-1"},
		{oidOID, be32(math.MaxUint32), "4294967295"},
		{oidFloat4, be32(math.Float32bits(1.5)), "1.5"},
		{oidFloat4, be32(math.Float32bits(0.1)), "0.1"},
		{oidFloat8, be64(math.Float64bits(0.1)), "0.1"},
		{oidFloat8, be64(math.Float64bits(1e21)), "1000000000000000000000"},
		{oidFloat8, be64(math.Float64bits(math.Inf(1))), "Infinity"},
		{oidFloat8, be64(math.Float64bits(math.Copysign(0, -1))), "-0"},
		{oidFloat8, be64(math.Float64bits(math.NaN())), "NaN"},
		{oidMoney, be64(1234), "12.34"},
		{oidMoney, be64(uint64(math.MaxUint64 - 4)), "-0.05"},
		{oidText, []byte("olá"), "olá"},
		{oidText, []byte{'a', 0xE2, 0x82, 'b', 0xFF, 0xFE}, "a�b��"},
		{oidChar, []byte{0xE9}, "é"},
		{oidJSONB, cat([]byte{1}, []byte(`{"a": [1, 2]}`)), `{"a": [1, 2]}`},
		{oidUUID, []byte{0xa0, 0xee, 0xbc, 0x99, 0x9c, 0x0b, 0x4e, 0xf8, 0xbb, 0x6d, 0x6b, 0xb9, 0xbd, 0x38, 0x0a, 0x11},
			"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"},
		{oidBytea, []byte{0xde, 0xad, 0xbe, 0xef}, `\xdeadbeef`},
		{oidBytea, []byte{0xde, 0xad, 0xbe, 0xef, 0x00}, `\xdeadbeef… (5 bytes)`},
		{oidTime, be64(46_801_000_000), "13:00:01"},
		{oidTimetz, cat(be64(46_801_000_000), beI32(-19800)), "13:00:01+05:30"},
		{oidBit, cat(be32(5), []byte{0xA8}), "10101"},
		{oidPgLsn, be64(0x16_B374D848), "16/B374D848"},
		{oidTID, cat(be32(7), be16(3)), "(7,3)"},
		{oidMacaddr, []byte{8, 0, 0x2b, 1, 2, 3}, "08:00:2b:01:02:03"},
		{oidPoint, cat(be64(math.Float64bits(1.5)), be64(math.Float64bits(-2))), "(1.5,-2)"},
		{oidCircle, cat(be64(math.Float64bits(0)), be64(math.Float64bits(0)), be64(math.Float64bits(3))), "<(0,0),3>"},
		{oidVoid, nil, ""},
		// Unknown types: text when it looks like text, otherwise hex.
		{99999, []byte("citext value"), "citext value"},
		{99999, []byte{0, 1, 2}, `\x000102`},
	}
	for _, c := range cases {
		got, err := d.decode(d.types.get(c.oid), c.raw)
		if err != nil || got != c.want {
			t.Errorf("decode(%d, %x) = %q, %v; want %q", c.oid, c.raw, got, err, c.want)
		}
	}
	if _, err := d.decode(builtinTypes[oidInt4], []byte{1}); err == nil {
		t.Error("truncated int4 decoded")
	}
}

func TestBinaryLimitInFull(t *testing.T) {
	raw := make([]byte, binaryPreviewBytes+1)
	preview := hexBytea(raw, binaryPreviewBytes)
	if !strings.HasSuffix(preview, "… (32769 bytes)") {
		t.Errorf("preview ends with %q", preview[len(preview)-20:])
	}
	full := hexBytea(raw, math.MaxInt)
	if len(full) != 2+2*len(raw) {
		t.Errorf("full value has %d characters", len(full))
	}
}

func TestRangesRecordsAndCatalogTypes(t *testing.T) {
	types := typeSet{
		// A domain over int4, an enum, a composite (int4, text[]) and a
		// user range over numeric.
		90001: {oid: 90001, name: "posint", schema: "public", kind: kindDomain, elem: oidInt4},
		90002: {oid: 90002, name: "mood", schema: "app", kind: kindEnum},
		90003: {oid: 90003, name: "pair", schema: "app", kind: kindComposite, fields: []uint32{oidInt4, 1009}},
		90004: {oid: 90004, name: "_pair", schema: "app", kind: kindArray, elem: 90003},
		90005: {oid: 90005, name: "hstore", schema: "public"},
	}
	d := &decoder{types: types, limit: binaryPreviewBytes}

	int4range := cat([]byte{0x02}, sized(be32(1)), sized(be32(10)))
	cases := []struct {
		oid  uint32
		raw  []byte
		want string
	}{
		{3904, int4range, "[1,10)"},
		{3904, []byte{0x01}, "empty"},
		{3904, cat([]byte{0x08 | 0x04}, sized(be32(5))), "(,5]"},
		{3910 - 2, cat([]byte{0x02 | 0x10}, sized(be64(0))), `["2000-01-01 00:00:00",)`},
		{4451, cat(be32(2), sized(int4range), sized(cat([]byte{0x02}, sized(be32(20)), sized(be32(30))))), "{[1,10),[20,30)}"},
		{oidRecord, cat(be32(3), be32(oidInt4), sized(be32(1)), be32(oidText), sized([]byte("x")),
			be32(oidText), sized(nil)), "(1,x,)"},
		{oidRecord, cat(be32(2), be32(oidText), sized([]byte("a b")), be32(oidText), sized([]byte{})), `("a b","")`},
		{90001, be32(42), "42"},
		{90002, []byte("happy"), "happy"},
		{90003, cat(be32(2), be32(oidInt4), sized(be32(7)),
			be32(1009), sized(cat(be32(1), be32(0), be32(oidText), be32(2), be32(1), sized([]byte("a")), sized([]byte("b c"))))),
			`(7,"{a,\"b c\"}")`},
		{90005, cat(be32(2), sized([]byte("k")), sized([]byte(`v"1`)), sized([]byte("n")), sized(nil)), `"k"=>"v\"1", "n"=>NULL`},
	}
	for _, c := range cases {
		got, err := d.decode(d.types.get(c.oid), c.raw)
		if err != nil || got != c.want {
			t.Errorf("decode(%d) = %q, %v; want %q", c.oid, got, err, c.want)
		}
	}

	labels := map[uint32]string{
		oidInt4: "int4", 1007: "int4[]", oidVarchar: "varchar", 90001: "posint", 90002: "app.mood",
		90004: "app.pair[]", 3904: "int4range",
	}
	for oid, want := range labels {
		if got := types.label(oid); got != want {
			t.Errorf("label(%d) = %q, want %q", oid, got, want)
		}
	}
	kinds := map[uint32]model.ValueKind{
		oidInt4: model.KindNumber, oidMoney: model.KindNumber, oidBool: model.KindBool,
		oidTimestamptz: model.KindTemporal, oidBytea: model.KindBinary, oidJSONB: model.KindJSON,
		oidUUID: model.KindText, 1007: model.KindOther, 3904: model.KindOther, oidRecord: model.KindOther,
		90001: model.KindNumber, 90002: model.KindText, 90003: model.KindOther, oidInet: model.KindOther,
	}
	for oid, want := range kinds {
		if got := types.valueKind(oid); got != want {
			t.Errorf("valueKind(%d) = %q, want %q", oid, got, want)
		}
	}
}

func TestClassifiesCatalogRows(t *testing.T) {
	s := func(v string) *string { return &v }
	row := func(typtype, typlen, elem, base, rngsub, multisub string) []*string {
		return []*string{s("90100"), s("t"), s("public"), s(typtype), s(typlen), s(elem), s(base), s("0"), s(rngsub), s(multisub)}
	}
	cases := []struct {
		row  []*string
		kind typeKind
		elem uint32
	}{
		{row("b", "-1", "0", "0", "0", "0"), kindSimple, 0},
		{row("b", "-1", "25", "0", "0", "0"), kindArray, 25},
		// name-like fixed-length types with typelem are not arrays.
		{row("b", "64", "18", "0", "0", "0"), kindSimple, 0},
		{row("d", "4", "0", "23", "0", "0"), kindDomain, 23},
		{row("e", "4", "0", "0", "0", "0"), kindEnum, 0},
		{row("p", "-1", "0", "0", "0", "0"), kindPseudo, 0},
		{row("c", "-1", "0", "0", "0", "0"), kindComposite, 0},
		{row("r", "-1", "0", "0", "1700", "0"), kindRange, 1700},
		{row("m", "-1", "0", "0", "0", "1082"), kindMultirange, 1082},
	}
	for i, c := range cases {
		got := typeFromCatalog(c.row)
		if got.kind != c.kind || got.elem != c.elem || got.oid != 90100 || got.name != "t" {
			t.Errorf("case %d: %+v", i, got)
		}
	}
}
