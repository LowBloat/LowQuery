package cassandra

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"reflect"
	"strings"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"github.com/LowBloat/LowQuery/internal/model"
)

// Unit tests: no server needed.

func native(kind gocql.Type) *ctype { return &ctype{kind: kind} }

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// seq encodes a tuple or UDT body; collection prefixes it with the count.
func seq(items ...[]byte) []byte {
	var out []byte
	for _, it := range items {
		out = appendBytes(out, it)
	}
	return out
}

func collection(n int, items ...[]byte) []byte {
	return append(be32(uint32(n)), seq(items...)...)
}

func text(s string) []byte { return []byte(s) }

func litOf(t *testing.T, typ *ctype, data []byte) string {
	t.Helper()
	s, err := literal(typ, data)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func cell(t *testing.T, typ *ctype, data []byte) string {
	t.Helper()
	s, err := cellText(typ, data, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return "<null>"
	}
	return *s
}

func eq[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestIntegersKeepEveryDigit(t *testing.T) {
	eq(t, integerText(nil), "0")
	eq(t, integerText([]byte{0}), "0")
	eq(t, integerText([]byte{0x7f}), "127")
	eq(t, integerText([]byte{0xff}), "-1")
	eq(t, integerText([]byte{0x80}), "-128")
	eq(t, integerText([]byte{0x00, 0xff}), "255")
	// 2^64 and -(2^64) - 1
	eq(t, integerText([]byte{0x01, 0, 0, 0, 0, 0, 0, 0, 0}), "18446744073709551616")
	eq(t, integerText([]byte{0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}), "-18446744073709551617")
	n := []byte{0x01, 0x8e, 0xe9, 0x0f, 0xf6, 0xc3, 0x73, 0xe0, 0xee, 0x4e, 0x3f, 0x0a, 0xd2}
	eq(t, litOf(t, native(gocql.TypeVarint), n), "123456789012345678901234567890")
}

func TestDecimalsAreExact(t *testing.T) {
	eq(t, decimalText("12345", 2), "123.45")
	eq(t, decimalText("-5", 3), "-0.005")
	eq(t, decimalText("0", 2), "0.00")
	eq(t, decimalText("7", 0), "7")
	eq(t, decimalText("1", -3), "1E+3")
	eq(t, decimalText("-12", -3), "-1.2E+4")
	eq(t, decimalText("1", 10), "1E-10")
	eq(t, litOf(t, native(gocql.TypeDecimal), append(be32(2), 0x30, 0x39)), "123.45")
}

func TestFloatsRoundTrip(t *testing.T) {
	double := func(v float64) string { return litOf(t, native(gocql.TypeDouble), be64(math.Float64bits(v))) }
	float := func(v float32) string { return litOf(t, native(gocql.TypeFloat), be32(math.Float32bits(v))) }
	eq(t, double(0.1), "0.1")
	eq(t, float(0.1), "0.1")
	eq(t, double(1.0), "1")
	eq(t, double(math.NaN()), "NaN")
	eq(t, double(math.Inf(1)), "Infinity")
	eq(t, double(math.Inf(-1)), "-Infinity")
	eq(t, double(1.5e300), "1.5e300")
	eq(t, double(1e-7), "1e-7")
	eq(t, double(0.0), "0")
	eq(t, float(1e20), "1e20")
}

func TestTemporalValues(t *testing.T) {
	eq(t, cell(t, native(gocql.TypeTimestamp), be64(0)), "1970-01-01 00:00:00.000+0000")
	eq(t, timestampText(1_714_979_289_123), "2024-05-06 07:08:09.123+0000")
	eq(t, timestampText(-1), "1969-12-31 23:59:59.999+0000")
	eq(t, dateText(0), "1970-01-01")
	eq(t, dateText(19_849), "2024-05-06")
	eq(t, dateText(-719_529), "-0001-12-31")
	eq(t, cell(t, native(gocql.TypeDate), be32(1<<31)), "1970-01-01")
	eq(t, cell(t, native(gocql.TypeTime), be64(25_689_123_456_789)), "07:08:09.123456789")
	eq(t, litOf(t, native(gocql.TypeTimestamp), be64(0)), "'1970-01-01 00:00:00.000+0000'")
}

// vint encodes a signed variable-length integer, as the server does.
func vint(v int64) []byte {
	u := uint64(v<<1) ^ uint64(v>>63)
	n := max((639-bits.LeadingZeros64(u)*9)>>6, 1)
	buf := make([]byte, n)
	for i, x := n-1, u; i >= 0; i, x = i-1, x>>8 {
		buf[i] = byte(x)
	}
	if n == 9 {
		buf[0] = 0xff
	} else {
		buf[0] |= ^byte(0xff >> (n - 1))
	}
	return buf
}

func TestDurationsReadBack(t *testing.T) {
	eq(t, durationText(0, 0, 0), "0s")
	eq(t, durationText(14, 3, 14_706_007_008_009), "1y2mo3d4h5m6s7ms8us9ns")
	eq(t, durationText(-1, -2, -3_000_000_000), "-1mo2d3s")
	dur := native(gocql.TypeDuration)
	eq(t, litOf(t, dur, append(append(vint(1), vint(0)...), vint(0)...)), "1mo")
	eq(t, litOf(t, dur, append(append(vint(14), vint(3)...), vint(14_706_007_008_009)...)), "1y2mo3d4h5m6s7ms8us9ns")
	eq(t, litOf(t, dur, append(append(vint(-1), vint(-2)...), vint(-3_000_000_000)...)), "-1mo2d3s")
}

func TestScalars(t *testing.T) {
	eq(t, cell(t, native(gocql.TypeText), nil), "<null>")
	eq(t, cell(t, native(gocql.TypeText), text("it's")), "it's")
	eq(t, litOf(t, native(gocql.TypeText), text("it's")), "'it''s'")
	eq(t, cell(t, native(gocql.TypeBoolean), []byte{1}), "true")
	eq(t, cell(t, native(gocql.TypeCounter), be64(uint64(math.MaxUint64-3))), "-4")
	eq(t, cell(t, native(gocql.TypeBlob), []byte{0, 255}), "0x00ff")
	eq(t, cell(t, native(gocql.TypeBlob), []byte{}), "0x")
	eq(t, cell(t, native(gocql.TypeInet), []byte{127, 0, 0, 1}), "127.0.0.1")
	ip6 := make([]byte, 16)
	ip6[15] = 1
	eq(t, litOf(t, native(gocql.TypeInet), ip6), "'::1'")
	id := []byte{0x12, 0x3e, 0x45, 0x67, 0xe8, 0x9b, 0x12, 0xd3, 0xa4, 0x56, 0x42, 0x66, 0x14, 0x17, 0x40, 0x00}
	eq(t, cell(t, native(gocql.TypeUUID), id), "123e4567-e89b-12d3-a456-426614174000")
	eq(t, cell(t, native(gocql.TypeTimeUUID), id), "123e4567-e89b-12d3-a456-426614174000")
	eq(t, cell(t, native(gocql.TypeTinyInt), []byte{0x80}), "-128")
	eq(t, cell(t, native(gocql.TypeSmallInt), []byte{0x80, 0}), "-32768")
	eq(t, cell(t, native(gocql.TypeBigInt), be64(math.MaxInt64)), "9223372036854775807")
	// An empty value of a type without one shows as empty text.
	eq(t, cell(t, native(gocql.TypeInt), []byte{}), "")
	eq(t, litOf(t, native(gocql.TypeInt), []byte{}), "null")
	if _, err := literal(native(gocql.TypeInt), []byte{1, 2}); err == nil {
		t.Error("a short int should not decode")
	}
}

func TestCompositesAreCQLLiterals(t *testing.T) {
	intT, textT := native(gocql.TypeInt), native(gocql.TypeText)
	list := &ctype{kind: gocql.TypeList, elems: []*ctype{intT}}
	eq(t, cell(t, list, collection(2, be32(1), be32(2))), "[1, 2]")
	set := &ctype{kind: gocql.TypeSet, elems: []*ctype{textT}}
	eq(t, cell(t, set, collection(2, text("a"), text("b'"))), "{'a', 'b'''}")
	m := &ctype{kind: gocql.TypeMap, elems: []*ctype{textT, intT}}
	eq(t, cell(t, m, collection(1, text("a"), be32(1))), "{'a': 1}")
	tuple := &ctype{kind: gocql.TypeTuple, elems: []*ctype{intT, textT, intT}}
	eq(t, cell(t, tuple, seq(be32(1), text("x"), nil)), "(1, 'x', null)")
	udt := &ctype{
		kind:   gocql.TypeUDT,
		name:   "address",
		fields: []string{"street", "Zip", "floor"},
		elems:  []*ctype{textT, intT, intT},
	}
	eq(t, cell(t, udt, seq(text("Main"), be32(12345), nil)), `{street: 'Main', "Zip": 12345, floor: null}`)
	// Fields added to the type after the value was written are null.
	eq(t, cell(t, udt, seq(text("Main"))), `{street: 'Main', "Zip": null, floor: null}`)
	floatT := native(gocql.TypeFloat)
	vector := &ctype{kind: kindVector, elems: []*ctype{floatT}, dims: 2}
	eq(t, cell(t, vector, append(be32(math.Float32bits(0.5)), be32(math.Float32bits(1.5))...)), "[0.5, 1.5]")
	textVector := &ctype{kind: kindVector, elems: []*ctype{textT}, dims: 2}
	eq(t, cell(t, textVector, []byte{1, 'a', 2, 'b', 'c'}), "['a', 'bc']")
	nested := &ctype{kind: gocql.TypeMap, elems: []*ctype{textT, {kind: gocql.TypeList, elems: []*ctype{native(gocql.TypeBlob)}}}}
	eq(t, litOf(t, nested, collection(1, text("k"), collection(1, []byte{1}))), "{'k': [0x01]}")
	if _, err := literal(list, collection(3, be32(1))); err == nil {
		t.Error("a short list should not decode")
	}
}

func TestBlobPreviewIsCut(t *testing.T) {
	bytes := []byte(strings.Repeat("\xab", 10))
	eq(t, blob(bytes, 4), "0xabababab… (10 bytes)")
	eq(t, len(blob(bytes, math.MaxInt)), 22)
}

func TestLiteralsFollowTheColumnType(t *testing.T) {
	l := func(typ, v string) string { return CQLLiteral(typ, &v) }
	eq(t, l("int", "42"), "42")
	eq(t, l("varint", "-12345678901234567890"), "-12345678901234567890")
	eq(t, l("double", "NaN"), "NaN")
	eq(t, l("double", "1.5e-3"), "1.5e-3")
	eq(t, l("decimal", "1.50"), "1.50")
	eq(t, l("boolean", "TRUE"), "true")
	eq(t, l("text", "it's"), "'it''s'")
	eq(t, l("ascii", "x"), "'x'")
	eq(t, l("timestamp", "2024-05-06 07:08:09.123+0000"), "'2024-05-06 07:08:09.123+0000'")
	eq(t, l("date", "2024-05-06"), "'2024-05-06'")
	eq(t, l("time", "07:08:09"), "'07:08:09'")
	eq(t, l("inet", "::1"), "'::1'")
	eq(t, l("uuid", "123e4567-e89b-12d3-a456-426614174000"), "123e4567-e89b-12d3-a456-426614174000")
	eq(t, l("blob", "0x00ff"), "0x00ff")
	eq(t, l("duration", "1mo2d"), "1mo2d")
	eq(t, CQLLiteral("int", nil), "null")
	// Not a value of the type: quoted, so the server explains the error.
	eq(t, l("int", "abc"), "'abc'")
	eq(t, l("int", "1.2.3"), "'1.2.3'")
	eq(t, l("blob", "xyz"), "'xyz'")
	eq(t, l("boolean", "yes"), "'yes'")
	// Collections, tuples, UDTs and vectors are literals already.
	eq(t, l("list<int>", "[1, 2]"), "[1, 2]")
	eq(t, l("frozen<map<text, int>>", "{'a': 1}"), "{'a': 1}")
	eq(t, l("frozen<address>", "{zip: 1}"), "{zip: 1}")
	eq(t, l("tuple<int, text>", "(1, 'x')"), "(1, 'x')")
	eq(t, l("vector<float, 2>", "[0.5, 1.5]"), "[0.5, 1.5]")
	eq(t, l("FROZEN<LIST<TEXT>>", "['a']"), "['a']")
}

func TestNamesAreQuotedWhenNeeded(t *testing.T) {
	eq(t, quoteName("users"), "users")
	eq(t, quoteName("user_id2"), "user_id2")
	eq(t, quoteName("Users"), `"Users"`)
	eq(t, quoteName("2fast"), `"2fast"`)
	eq(t, quoteName("select"), `"select"`)
	eq(t, quoteName(`a"b`), `"a""b"`)
	eq(t, quoteName("with space"), `"with space"`)
	eq(t, quoteName(""), `""`)
}

func TestTypeNames(t *testing.T) {
	eq(t, typeName(native(gocql.TypeInt)), "int")
	eq(t, typeName(native(gocql.TypeVarchar)), "text")
	list := &ctype{kind: gocql.TypeList, elems: []*ctype{native(gocql.TypeText)}}
	eq(t, typeName(list), "list<text>")
	m := &ctype{kind: gocql.TypeMap, elems: []*ctype{native(gocql.TypeText), native(gocql.TypeInt)}}
	eq(t, typeName(m), "map<text, int>")
	eq(t, columnKind(m), model.KindOther)
	eq(t, typeName(&ctype{kind: kindVector, elems: []*ctype{native(gocql.TypeFloat)}, dims: 3}), "vector<float, 3>")
	eq(t, typeName(&ctype{kind: gocql.TypeTuple, elems: []*ctype{native(gocql.TypeInt), native(gocql.TypeText)}}),
		"tuple<int, text>")
	eq(t, typeName(&ctype{kind: gocql.TypeUDT, name: "Addr"}), `"Addr"`)
	eq(t, typeName(&ctype{kind: kindUnknown}), "custom")
	eq(t, columnKind(native(gocql.TypeVarint)), model.KindNumber)
	eq(t, columnKind(native(gocql.TypeBlob)), model.KindBinary)
	eq(t, columnKind(native(gocql.TypeUUID)), model.KindText)
	eq(t, columnKind(native(gocql.TypeTimestamp)), model.KindTemporal)
	eq(t, columnKind(native(gocql.TypeDuration)), model.KindTemporal)
	eq(t, columnKind(native(gocql.TypeBoolean)), model.KindBool)
}

func TestDriverTypesConvert(t *testing.T) {
	intInfo := gocql.NewNativeType(4, gocql.TypeInt, "")
	textInfo := gocql.NewNativeType(4, gocql.TypeVarchar, "")
	eq(t, typeName(typeOf(intInfo)), "int")
	tuple := gocql.TupleTypeInfo{Elems: []gocql.TypeInfo{intInfo, textInfo}}
	eq(t, typeName(typeOf(tuple)), "tuple<int, text>")
	udt := gocql.UDTTypeInfo{Keyspace: "ks", Name: "addr", Elements: []gocql.UDTField{
		{Name: "street", Type: textInfo}, {Name: "zip", Type: intInfo},
	}}
	eq(t, typeName(typeOf(udt)), "addr")
	eq(t, typeName(typeOf(gocql.VectorType{SubType: intInfo, Dimensions: 2})), "vector<int, 2>")
	m := gocql.NewNativeType(4, gocql.TypeCustom, "map<text, frozen<list<int>>>")
	eq(t, typeName(typeOf(m)), "map<text, list<int>>")

	// A tuple column arrives as one destination per item and is joined
	// back; all items null is a null tuple.
	r := newRowReader([]gocql.ColumnInfo{
		{Name: "id", TypeInfo: intInfo},
		{Name: "tp", TypeInfo: tuple},
		{Name: "ad", TypeInfo: udt},
	})
	if len(r.dest) != 4 {
		t.Fatalf("destinations: %d", len(r.dest))
	}
	fill := func(values ...[]byte) {
		for i, v := range values {
			if err := r.dest[i].(gocql.Unmarshaler).UnmarshalCQL(nil, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	show := func() []string {
		var out []string
		for i, v := range r.values(true) {
			out = append(out, cell(t, r.types[i], v))
		}
		return out
	}
	fill(be32(1), be32(7), text("x"), seq(text("Main"), be32(1)))
	if got := show(); !reflect.DeepEqual(got, []string{"1", "(7, 'x')", "{street: 'Main', zip: 1}"}) {
		t.Errorf("got %q", got)
	}
	fill(be32(2), nil, text("y"), nil)
	if got := show(); !reflect.DeepEqual(got, []string{"2", "(null, 'y')", "<null>"}) {
		t.Errorf("got %q", got)
	}
	fill(be32(3), nil, nil, nil)
	if got := show(); !reflect.DeepEqual(got, []string{"3", "<null>", "<null>"}) {
		t.Errorf("got %q", got)
	}
}

func TestContactPoints(t *testing.T) {
	eq(t, contactPoint("db1", 9042), "db1:9042")
	eq(t, contactPoint("db1:9043", 9042), "db1:9043")
	eq(t, contactPoint("::1", 9042), "[::1]:9042")
	eq(t, contactPoint("[::1]", 9042), "[::1]:9042")
	eq(t, contactPoint("[::1]:9043", 9042), "[::1]:9043")
}

func TestSyntaxErrorPositions(t *testing.T) {
	sql := "SELECT *\nFROM  WHERE"
	// "SELECT *" is 8 chars plus the newline, then column 6.
	p, ok := errorPosition(sql, "line 2:6 no viable alternative at input 'WHERE'")
	eq(t, ok, true)
	eq(t, p, 15)
	p, ok = errorPosition("x", "line 1:0 mismatched input")
	eq(t, ok, true)
	eq(t, p, 0)
	_, ok = errorPosition("x", "Unknown table")
	eq(t, ok, false)
	_, ok = errorPosition("x", "line 0:3 x")
	eq(t, ok, false)
	// The comment in front of every statement is taken back out.
	eq(t, unprefixed("line 1:4 no viable alternative at input 'SELEC'"), "line 1:0 no viable alternative at input 'SELEC'")
	eq(t, unprefixed("line 2:4 x"), "line 2:4 x")
	e := dbError(gocql.ErrCodeSyntax, "line 1:11 mismatched input 'FORM'", "SELECT * FORM t")
	eq(t, e.Code, "SyntaxError")
	eq(t, e.Message, "line 1:7 mismatched input 'FORM'")
	eq(t, *e.Position, 7)
	eq(t, dbError(gocql.ErrCodeCredentials, "bad", "").Kind, "connection")
	eq(t, dbError(gocql.ErrCodeInvalid, "unknown table", "").Code, "Invalid")
	eq(t, dbError(0x1700, "x", "").Code, "Other")
}

func TestUseTargets(t *testing.T) {
	cases := map[string]string{
		"USE ks":                   "ks",
		"use MyKs;":                "myks",
		`USE "MyKs"`:               "MyKs",
		`  USE "a""b" ; -- done`:   `a"b`,
		"/* x */ USE ks /* y */ ;": "ks",
	}
	for sql, want := range cases {
		got, ok := useTarget(sql)
		if !ok || got != want {
			t.Errorf("%q: got %q %v, want %q", sql, got, ok, want)
		}
	}
	for _, sql := range []string{"USE", "USE ks extra", `USE "open`, "USER x"} {
		if got, ok := useTarget(sql); ok {
			t.Errorf("%q: got %q", sql, got)
		}
	}
}

func TestAliasesAreFoundOutsideStrings(t *testing.T) {
	eq(t, hasAlias("SELECT id AS key FROM t"), true)
	eq(t, hasAlias("select id as key from t"), true)
	eq(t, hasAlias("SELECT id FROM t WHERE name = 'a as b'"), false)
	eq(t, hasAlias("SELECT \"as\", assigned FROM t -- as x\n"), false)
	eq(t, hasAlias("SELECT id FROM base"), false)
	eq(t, hasAlias("SELECT $$ as $$ FROM t /* as */"), false)
}

func TestPrimaryKeysAndOptions(t *testing.T) {
	col := func(name, kind string, position int32, descending bool) catalogColumn {
		return catalogColumn{name: name, typeName: "int", kind: kind, position: position, descending: descending}
	}
	columns := []catalogColumn{
		col("a", "partition_key", 0, false),
		col("b", "partition_key", 1, false),
		col("c", "clustering", 0, true),
		col("d", "regular", -1, false),
	}
	eq(t, primaryKey(columns), "(a, b), c")
	eq(t, primaryKey(columns[1:]), "b, c")
	var out strings.Builder
	writeCreate(&out, "CREATE TABLE ks.t", columns, []string{"comment = ''", "gc_grace_seconds = 864000"})
	eq(t, out.String(), "CREATE TABLE ks.t (\n    a int,\n    b int,\n    c int,\n    d int,\n    "+
		"PRIMARY KEY ((a, b), c)\n)\n    WITH CLUSTERING ORDER BY (c DESC)\n    "+
		"AND comment = ''\n    AND gc_grace_seconds = 864000;\n")
	eq(t, dollarBody("return a;"), "$$return a;$$")
	eq(t, dollarBody("a $$ b"), "'a $$ b'")

	shuffled := []catalogColumn{columns[3], columns[2], columns[1], columns[0]}
	sortCatalogColumns(shuffled)
	if !reflect.DeepEqual(shuffled, columns) {
		t.Errorf("sorted: %v", shuffled)
	}
}

func TestTableOptionsComeFromTheCatalogRow(t *testing.T) {
	textT := native(gocql.TypeText)
	f := &fetched{
		names: []string{"comment", "gc_grace_seconds", "caching", "read_repair_chance", "speculative_retry"},
		types: []*ctype{textT, native(gocql.TypeInt), {kind: gocql.TypeMap, elems: []*ctype{textT, textT}},
			native(gocql.TypeDouble), textT},
	}
	row := [][]byte{text("it's"), be32(3600), collection(1, text("keys"), text("ALL")),
		be64(math.Float64bits(0.1)), nil}
	want := []string{"caching = {'keys': 'ALL'}", "comment = 'it''s'", "gc_grace_seconds = 3600"}
	if got := tableOptions(f, row, false); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
	want = append(want, "read_repair_chance = 0.1")
	if got := tableOptions(f, row, true); !reflect.DeepEqual(got, want) {
		t.Errorf("legacy: got %q", got)
	}
}

func editTarget() *model.EditTarget {
	col := func(name, typ string) *model.EditColumn { return &model.EditColumn{Name: name, TypeName: typ} }
	return &model.EditTarget{
		Schema:  model.Str("My Ks"),
		Table:   "items",
		Columns: []*model.EditColumn{col("id", "int"), col("day", "date"), col("tags", "set<text>"), nil},
		Key:     []int{0, 1},
	}
}

func TestEditsBecomeCQL(t *testing.T) {
	changes := []model.RowChange{
		{Op: model.OpUpdate, Key: []*string{model.Str("1"), model.Str("2024-05-06")},
			Values: []model.CellValue{{Column: 2, Value: model.Str("{'a', 'b'}")}}},
		{Op: model.OpUpdate, Key: []*string{model.Str("9"), model.Str("2024-05-09")}},
		{Op: model.OpDelete, Key: []*string{model.Str("2"), model.Str("2024-05-07")}},
		{Op: model.OpInsert, Values: []model.CellValue{
			{Column: 0, Value: model.Str("3")},
			{Column: 1, Value: model.Str("2024-05-08")},
			{Column: 2, Value: nil},
		}},
	}
	statements, result, err := planChanges(editTarget(), changes)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`UPDATE "My Ks".items SET tags = {'a', 'b'} WHERE id = 1 AND day = '2024-05-06'`,
		`DELETE FROM "My Ks".items WHERE id = 2 AND day = '2024-05-07'`,
		`INSERT INTO "My Ks".items (id, day, tags) VALUES (3, '2024-05-08', null)`,
	}
	if !reflect.DeepEqual(statements, want) {
		t.Errorf("got %q", statements)
	}
	if result.Updated != 1 || result.Deleted != 1 || result.Inserted != 1 {
		t.Errorf("counts: %+v", result)
	}
}

func TestEditsRefuseKeyChangesAndExpressions(t *testing.T) {
	key := []*string{model.Str("1"), model.Str("2024-05-06")}
	change := func(column int) model.RowChange {
		return model.RowChange{Op: model.OpUpdate, Key: key, Values: []model.CellValue{{Column: column, Value: model.Str("5")}}}
	}
	_, _, err := planChanges(editTarget(), []model.RowChange{change(0)})
	if err == nil || !strings.Contains(err.Error(), "primary key") {
		t.Errorf("key update: %v", err)
	}
	_, _, err = planChanges(editTarget(), []model.RowChange{change(3)})
	if err == nil || !strings.Contains(err.Error(), "not a column") {
		t.Errorf("expression: %v", err)
	}
	short := model.RowChange{Op: model.OpDelete, Key: []*string{model.Str("1")}}
	if _, _, err := planChanges(editTarget(), []model.RowChange{short}); err == nil {
		t.Error("short key accepted")
	}
	nullKey := model.RowChange{Op: model.OpDelete, Key: []*string{model.Str("1"), nil}}
	if _, _, err := planChanges(editTarget(), []model.RowChange{nullKey}); err == nil {
		t.Error("null key accepted")
	}
	empty := model.RowChange{Op: model.OpInsert}
	if _, _, err := planChanges(editTarget(), []model.RowChange{empty}); err == nil {
		t.Error("empty insert accepted")
	}
	if _, _, err := planChanges(editTarget(), []model.RowChange{{Op: "merge"}}); err == nil {
		t.Error("unknown change accepted")
	}
}

func TestNoTransactions(t *testing.T) {
	s := &Session{}
	eq(t, s.TxState(), model.TxState{Autocommit: true})
	if _, err := s.SetAutocommit(t.Context(), false); err == nil {
		t.Error("autocommit off accepted")
	}
	if st, err := s.SetAutocommit(t.Context(), true); err != nil || !st.Autocommit {
		t.Errorf("autocommit on: %v %v", st, err)
	}
	if _, err := s.EndTransaction(t.Context(), true); err == nil {
		t.Error("commit accepted")
	}
	if _, err := s.ObjectDDL(t.Context(), "ks", "x", "sequence"); err == nil {
		t.Error("sequence DDL accepted")
	}
}

func TestConnectErrors(t *testing.T) {
	e := connectError(errors.New("gocql: unable to create session: unable to discover protocol version: " +
		"Provided username cassandra and/or password are incorrect"))
	eq(t, e.Kind, "connection")
	eq(t, e.Code, "AuthenticationError")
	e = connectError(errors.New(`authentication required (using "org.apache.cassandra.auth.PasswordAuthenticator")`))
	eq(t, e.Code, "AuthenticationError")
	e = connectError(errors.New("gocql: unable to create session: unable to connect to initial hosts: dial tcp: refused"))
	eq(t, e.Code, "")
	eq(t, connectError(gocql.ErrNoHosts).Message, "Enter at least one contact point.")
	eq(t, mapError(gocql.ErrNoConnections, "").Message, noNodeMessage)
	eq(t, mapError(context.Canceled, "").Kind, "cancelled")
}
