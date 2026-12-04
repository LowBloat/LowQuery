package transfer

import (
	"reflect"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func sp(v string) *string { return &v }

func TestNumbersStayBareOnlyWhenNumeric(t *testing.T) {
	for _, v := range []string{"12", "-0.5", ".5", "1.5e-10"} {
		if !isNumber(v) {
			t.Errorf("%q should be a number", v)
		}
	}
	for _, v := range []string{"NaN", "1.2.3", "$12.00"} {
		if isNumber(v) {
			t.Errorf("%q should not be a number", v)
		}
	}
	if got := literal(model.Postgres, model.KindNumber, sp("12.50")); got != "12.50" {
		t.Error(got)
	}
	if got := literal(model.Postgres, model.KindNumber, sp("NaN")); got != "'NaN'" {
		t.Error(got)
	}
}

func TestStringsEscapePerEngine(t *testing.T) {
	v := sp(`it's a \ path`)
	cases := []struct {
		e    model.Engine
		want string
	}{
		{model.Postgres, `'it''s a \ path'`},
		{model.MySQL, `'it''s a \\ path'`},
		{model.SQLServer, `N'it''s a \ path'`},
	}
	for _, c := range cases {
		if got := literal(c.e, model.KindText, v); got != c.want {
			t.Errorf("%s: %s", c.e, got)
		}
	}
	if got := literal(model.Oracle, model.KindText, nil); got != "NULL" {
		t.Error(got)
	}
	lit := literal(model.Oracle, model.KindText, sp(strings.Repeat("a", 2500)))
	if n := strings.Count(lit, "TO_CLOB("); n != 3 {
		t.Errorf("%d pieces", n)
	}
	// Pieces are cut by characters, not bytes.
	lit = literal(model.Oracle, model.KindText, sp(strings.Repeat("ã", 1001)))
	if lit != "TO_CLOB('"+strings.Repeat("ã", 1000)+"') || TO_CLOB('ã')" {
		t.Error("multibyte pieces")
	}
}

func TestBinaryAndBooleans(t *testing.T) {
	cases := []struct {
		e    model.Engine
		kind model.ValueKind
		v    string
		want string
	}{
		{model.Postgres, model.KindBinary, `\xdeadbeef`, "decode('deadbeef', 'hex')"},
		{model.SQLServer, model.KindBinary, "0x00FF", "0x00FF"},
		{model.MySQL, model.KindBinary, "0x", "X''"},
		{model.SQLite, model.KindBinary, "X'0A'", "X'0A'"},
		{model.Oracle, model.KindBinary, "DEADBEEF", "HEXTORAW('DEADBEEF')"},
		{model.Postgres, model.KindBool, "true", "TRUE"},
		{model.SQLServer, model.KindBool, "false", "0"},
		{model.MySQL, model.KindBool, "Sim", "1"},
	}
	for _, c := range cases {
		if got := literal(c.e, c.kind, sp(c.v)); got != c.want {
			t.Errorf("%s %s %q: %s, want %s", c.e, c.kind, c.v, got, c.want)
		}
	}
}

func TestOracleDatesUseTypedLiterals(t *testing.T) {
	if got := literal(model.Oracle, model.KindTemporal, sp("2024-02-29")); got != "DATE '2024-02-29'" {
		t.Error(got)
	}
	if got := literal(model.Oracle, model.KindTemporal, sp("2024-02-29 13:45:10.250 -03:00")); got != "TIMESTAMP '2024-02-29 13:45:10.250 -03:00'" {
		t.Error(got)
	}
	if got := literal(model.Postgres, model.KindTemporal, sp("infinity")); got != "'infinity'" {
		t.Error(got)
	}
}

func TestTypesMapToKinds(t *testing.T) {
	cases := map[string]model.ValueKind{
		"numeric(12,2)":            model.KindNumber,
		"BINARY_DOUBLE":            model.KindNumber,
		"interval":                 model.KindOther,
		"timestamp with time zone": model.KindTemporal,
		"varbinary(max)":           model.KindBinary,
		"LONG RAW":                 model.KindBinary,
		"bit":                      model.KindBool,
		"character varying(50)":    model.KindText,
		"jsonb":                    model.KindJSON,
	}
	for ty, want := range cases {
		if got := kindOfType(ty); got != want {
			t.Errorf("%s: %s, want %s", ty, got, want)
		}
	}
}

func TestInsertsGroupRowsExceptInOracle(t *testing.T) {
	rows := []model.Row{{sp("1"), sp("x")}, {sp("2"), nil}}
	tg := &insertTarget{
		engine:  model.Postgres,
		table:   `"s"."t"`,
		columns: []string{`"a"`, `"b"`},
		kinds:   []model.ValueKind{model.KindNumber, model.KindText},
	}
	want := []string{"INSERT INTO \"s\".\"t\" (\"a\", \"b\") OVERRIDING SYSTEM VALUE VALUES\n(1, 'x'),\n(2, NULL)"}
	if got := insertStatements(tg, rows); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	tg.engine = model.Oracle
	if got := insertStatements(tg, rows); len(got) != 2 {
		t.Errorf("%q", got)
	}
	// More rows than fit in one statement.
	many := make([]model.Row, rowsPerInsert+1)
	for i := range many {
		many[i] = model.Row{sp("1"), nil}
	}
	tg.engine = model.SQLServer
	if got := insertStatements(tg, many); len(got) != 2 || strings.Count(got[0], "\n") != rowsPerInsert {
		t.Errorf("%d statements", len(got))
	}
}

func cql(kind model.ValueKind, ty, v string) string {
	return literalTyped(model.Cassandra, kind, ty, &v)
}

func TestCQLIdentifiersAndText(t *testing.T) {
	if got := ident(model.Cassandra, `My"Tbl`); got != `"My""Tbl"` {
		t.Error(got)
	}
	if got := qualified(model.Cassandra, "ks", "t"); got != `"ks"."t"` {
		t.Error(got)
	}
	if got := text(model.Cassandra, "it's"); got != "'it''s'" {
		t.Error(got)
	}
}

func TestCQLNumbersAndBooleansAreBare(t *testing.T) {
	n, b := model.KindNumber, model.KindBool
	cases := []struct {
		kind     model.ValueKind
		ty, v, w string
	}{
		{n, "int", "42", "42"},
		{n, "varint", "-123456789012345678901234567890", "-123456789012345678901234567890"},
		{n, "decimal", "1234567890.0987654321", "1234567890.0987654321"},
		{n, "double", "1.5e-10", "1.5e-10"},
		{n, "double", "NaN", "NaN"},
		{n, "float", "-Infinity", "-Infinity"},
		{n, "counter", "7", "7"},
		{b, "boolean", "true", "true"},
		{b, "boolean", "false", "false"},
	}
	for _, c := range cases {
		if got := cql(c.kind, c.ty, c.v); got != c.w {
			t.Errorf("%s %q: %s", c.ty, c.v, got)
		}
	}
	if got := literalTyped(model.Cassandra, model.KindText, "text", nil); got != "null" {
		t.Error(got)
	}
}

func TestCQLUUIDsBlobsAndDurationsAreBare(t *testing.T) {
	id := "123e4567-e89b-12d3-a456-426614174000"
	cases := []struct {
		kind     model.ValueKind
		ty, v, w string
	}{
		{model.KindText, "uuid", id, id},
		{model.KindText, "timeuuid", id, id},
		// Same kind, but a text column: quoted.
		{model.KindText, "text", id, "'" + id + "'"},
		{model.KindBinary, "blob", "0xDEADBEEF", "0xDEADBEEF"},
		{model.KindBinary, "blob", "0x", "0x"},
		{model.KindTemporal, "duration", "1y2mo3d4h5m6s7ms8us9ns", "1y2mo3d4h5m6s7ms8us9ns"},
	}
	for _, c := range cases {
		if got := cql(c.kind, c.ty, c.v); got != c.w {
			t.Errorf("%s %q: %s", c.ty, c.v, got)
		}
	}
}

func TestCQLTextAndTemporalAreQuoted(t *testing.T) {
	cases := []struct {
		kind     model.ValueKind
		ty, v, w string
	}{
		{model.KindText, "text", "it's \\ a \"x\"\nline", "'it''s \\ a \"x\"\nline'"},
		{model.KindText, "ascii", "abc", "'abc'"},
		{model.KindText, "varchar", "Ação ☃", "'Ação ☃'"},
		{model.KindText, "inet", "10.0.0.1", "'10.0.0.1'"},
		{model.KindTemporal, "timestamp", "2024-05-06 07:08:09.123+0000", "'2024-05-06 07:08:09.123+0000'"},
		{model.KindTemporal, "date", "2024-05-06", "'2024-05-06'"},
		{model.KindTemporal, "time", "07:08:09.123456789", "'07:08:09.123456789'"},
	}
	for _, c := range cases {
		if got := cql(c.kind, c.ty, c.v); got != c.w {
			t.Errorf("%s %q: %s", c.ty, c.v, got)
		}
	}
	// Without a type the kind decides.
	if got := literal(model.Cassandra, model.KindText, sp("a'b")); got != "'a''b'" {
		t.Error(got)
	}
	if got := literal(model.Cassandra, model.KindNumber, sp("5")); got != "5" {
		t.Error(got)
	}
	if got := literal(model.Cassandra, model.KindBool, sp("true")); got != "true" {
		t.Error(got)
	}
	if got := literal(model.Cassandra, model.KindTemporal, nil); got != "null" {
		t.Error(got)
	}
}

func TestCQLCollectionsTuplesUDTsAndVectorsAreVerbatim(t *testing.T) {
	for _, c := range [][2]string{
		{"list<int>", "[1, 2]"},
		{"set<text>", "{'a', 'it''s ; here'}"},
		{"map<text, int>", "{'a': 1, 'b': 2}"},
		{"frozen<map<text, frozen<list<int>>>>", "{'a': [1], 'b': []}"},
		{"tuple<int, text>", "(1, 'x')"},
		{"frozen<address>", "{street: 'Main', zip: 12345}"},
		{"vector<float, 3>", "[0.1, 0.2, 0.3]"},
	} {
		if got := cql(model.KindOther, c[0], c[1]); got != c[1] {
			t.Errorf("%s: %s", c[0], got)
		}
	}
}

func TestCQLTypesMapToKinds(t *testing.T) {
	cases := map[string]model.ValueKind{
		"int":                          model.KindNumber,
		"varint":                       model.KindNumber,
		"counter":                      model.KindNumber,
		"boolean":                      model.KindBool,
		"timestamp":                    model.KindTemporal,
		"duration":                     model.KindTemporal,
		"blob":                         model.KindBinary,
		"uuid":                         model.KindText,
		"inet":                         model.KindText,
		"list<int>":                    model.KindOther,
		"frozen<map<text, timestamp>>": model.KindOther,
		"tuple<int, text>":             model.KindOther,
		"vector<float, 3>":             model.KindOther,
		"frozen<address>":              model.KindOther,
	}
	for ty, want := range cases {
		if got := kindOfCQLType(ty); got != want {
			t.Errorf("%s: %s, want %s", ty, got, want)
		}
	}
	if got := columnKind(model.Cassandra, "list<int>"); got != model.KindOther {
		t.Error(got)
	}
	if got := columnKind(model.Postgres, "integer"); got != model.KindNumber {
		t.Error(got)
	}
}

func TestCQLInsertsAreOneRowEach(t *testing.T) {
	tg := &insertTarget{
		engine:  model.Cassandra,
		table:   `"ks"."t"`,
		columns: []string{`"id"`, `"name"`, `"tags"`},
		kinds:   []model.ValueKind{model.KindText, model.KindText, model.KindOther},
		types:   []string{"uuid", "text", "set<text>"},
		keys:    []bool{true, false, false},
	}
	rows := []model.Row{
		{sp("123e4567-e89b-12d3-a456-426614174000"), sp("it's"), sp("{'a', 'b'}")},
		{sp("123e4567-e89b-12d3-a456-426614174001"), nil, nil},
	}
	want := []string{
		`INSERT INTO "ks"."t" ("id", "name", "tags") VALUES (123e4567-e89b-12d3-a456-426614174000, 'it''s', {'a', 'b'})`,
		`INSERT INTO "ks"."t" ("id", "name", "tags") VALUES (123e4567-e89b-12d3-a456-426614174001, null, null)`,
	}
	if got := insertStatements(tg, rows); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
}

func TestCQLCounterTablesAreWrittenAsUpdates(t *testing.T) {
	tg := &insertTarget{
		engine:  model.Cassandra,
		table:   `"ks"."c"`,
		columns: []string{`"id"`, `"seq"`, `"hits"`, `"misses"`},
		kinds:   []model.ValueKind{model.KindText, model.KindNumber, model.KindNumber, model.KindNumber},
		types:   []string{"text", "int", "counter", "counter"},
		keys:    []bool{true, true, false, false},
	}
	rows := []model.Row{
		{sp("a'b"), sp("1"), sp("5"), sp("-2")},
		{sp("c"), sp("2"), sp("9"), nil},
		{sp("d"), sp("3"), nil, nil},
	}
	want := []string{
		`UPDATE "ks"."c" SET "hits" = "hits" + 5, "misses" = "misses" - 2 WHERE "id" = 'a''b' AND "seq" = 1`,
		`UPDATE "ks"."c" SET "hits" = "hits" + 9 WHERE "id" = 'c' AND "seq" = 2`,
	}
	if got := insertStatements(tg, rows); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	// With no key known, INSERTs (the server refuses them with its message).
	tg.keys = nil
	if got := insertStatements(tg, rows[:1]); len(got) != 1 || !strings.HasPrefix(got[0], "INSERT INTO") {
		t.Errorf("%q", got)
	}
}
