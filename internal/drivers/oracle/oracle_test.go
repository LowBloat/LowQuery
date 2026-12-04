package oracle

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func TestPrepareSQLStripsTerminatorsOnlyForSQL(t *testing.T) {
	for in, want := range map[string]string{
		"select 1 from dual;":                               "select 1 from dual",
		"select 1 from dual\n/":                             "select 1 from dual",
		"begin null; end;\n/":                               "begin null; end;",
		"create or replace procedure p as begin null; end;": "create or replace procedure p as begin null; end;",
		"select 10/2 from dual":                             "select 10/2 from dual",
		"select 1 from dual ; ; \n":                         "select 1 from dual",
	} {
		if got := PrepareSQL(in); got != want {
			t.Errorf("PrepareSQL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsPLSQLDetectsUnits(t *testing.T) {
	for _, sql := range []string{
		"DECLARE x number; BEGIN null; END;",
		"create or replace editionable package body pkg as end;",
		"CREATE TRIGGER t BEFORE INSERT ON x BEGIN NULL; END;",
		"-- comment\nbegin null; end;",
	} {
		if !IsPLSQL(sql) {
			t.Errorf("not PL/SQL: %q", sql)
		}
	}
	for _, sql := range []string{"create table t (id number)", "create or replace view v as select 1 x from dual", ""} {
		if IsPLSQL(sql) {
			t.Errorf("PL/SQL: %q", sql)
		}
	}
}

func TestClassify(t *testing.T) {
	for sql, want := range map[string]statementKind{
		"(select 1 from dual)":   kindQuery,
		"with q as (select 1) x": kindQuery,
		"merge into t using u":   kindDML,
		"call p()":               kindPLSQL,
		"truncate table t":       kindDDL,
		"alter session set x=1":  kindDDL,
		"commit":                 kindOther,
	} {
		if got := classify(sql); got != want {
			t.Errorf("classify(%q) = %d, want %d", sql, got, want)
		}
	}
}

// --- Editable results ---

func str(s string) *string { return &s }

func TestParseSelectSingleTable(t *testing.T) {
	s, reason := parseSelect("select /*+ first_rows */ id, t.name, qty * 2 as dbl, q'[it's, from]' lit -- x\n from lq t where x = 'a, from' order by 1")
	if s == nil {
		t.Fatal(reason)
	}
	if s.schema != nil || s.table != "LQ" || s.alias == nil || *s.alias != "T" {
		t.Fatalf("shape: %+v", s)
	}
	want := []selItem{
		{kind: selColumn, qual: []string{}, name: "ID"},
		{kind: selColumn, qual: []string{"T"}, name: "NAME"},
		{kind: selExpr},
		{kind: selExpr},
	}
	if !itemsEqual(s.items, want) {
		t.Fatalf("items: %+v", s.items)
	}

	s, reason = parseSelect(`select m.*, "Some Col" as "x" from app."My Tab" m for update`)
	if s == nil {
		t.Fatal(reason)
	}
	if s.schema == nil || *s.schema != "APP" || s.table != "My Tab" {
		t.Fatalf("shape: %+v", s)
	}
	want = []selItem{
		{kind: selStar, qual: []string{"M"}},
		{kind: selColumn, qual: []string{}, name: "Some Col", alias: str("x")},
	}
	if !itemsEqual(s.items, want) {
		t.Fatalf("items: %+v", s.items)
	}

	// A subquery in WHERE does not change where the rows come from.
	if s, reason := parseSelect("select * from t where id in (select id from u group by id) fetch first 5 rows only"); s == nil {
		t.Fatal(reason)
	}
}

func itemsEqual(a, b []selItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.kind != y.kind || x.name != y.name || len(x.qual) != len(y.qual) {
			return false
		}
		for j := range x.qual {
			if x.qual[j] != y.qual[j] {
				return false
			}
		}
		if (x.alias == nil) != (y.alias == nil) || (x.alias != nil && *x.alias != *y.alias) {
			return false
		}
	}
	return true
}

func TestParseSelectRejectsOtherShapes(t *testing.T) {
	cases := []struct{ sql, reason string }{
		{"select a.id from a join b on a.id = b.id", roJoin},
		{"select * from a, b", roJoin},
		{"select * from a left outer join b using (id)", roJoin},
		{"select * from (select 1 x from dual)", roTable},
		{"select * from table(f())", roTable},
		{"with q as (select 1 from dual) select * from q", roTable},
		{"select distinct x from t", roGrouped},
		{"select x, count(*) from t group by x", roGrouped},
		{"select x from t having count(*) > 1", roGrouped},
		{"select x from t union all select x from u", roSet},
		{"select x from t where a = 1 minus select x from u", roSet},
		{"select level from t connect by level < 3", roComplex},
		{"select * from t as of scn 1", roComplex},
		{"select * from t sample (10)", roComplex},
		{"select * from t pivot (sum(v) for k in (1))", roComplex},
		{"select * from t@remote", roRemote},
		{"update t set x = 1", roTable},
		{"select 'unclosed from t", roComplex},
	}
	for _, c := range cases {
		s, reason := parseSelect(c.sql)
		if s != nil || reason != c.reason {
			t.Errorf("%s: got %+v %q, want %q", c.sql, s, reason, c.reason)
		}
	}
}

func tcol(name, typeName string) tableColumn {
	return tableColumn{name: name, typeName: typeName, nullable: true}
}

func sampleTable() *tableInfo {
	gen := tcol("TOTAL", "NUMBER")
	gen.generated = true
	return &tableInfo{
		owner: "APP",
		name:  "ORDERS",
		columns: []tableColumn{
			tcol("ID", "NUMBER(10)"),
			tcol("NAME", "VARCHAR2(50)"),
			gen,
			tcol("SEEN", "TIMESTAMP(6) WITH LOCAL TIME ZONE"),
		},
		key:     []string{"ID"},
		primary: true,
	}
}

func mustParse(t *testing.T, sql string) *selectShape {
	t.Helper()
	s, reason := parseSelect(sql)
	if s == nil {
		t.Fatalf("%s: %s", sql, reason)
	}
	return s
}

func TestMapColumnsToTheTable(t *testing.T) {
	info := sampleTable()
	tg, reason := mapColumns(mustParse(t, "select name, o.id, id + 1, total from orders o"), info, []string{"NAME", "ID", "ID+1", "TOTAL"})
	if tg == nil {
		t.Fatal(reason)
	}
	if *tg.Schema != "APP" || tg.Table != "ORDERS" || !reflect.DeepEqual(tg.Key, []int{1}) {
		t.Fatalf("target: %+v", tg)
	}
	if tg.Columns[0].Name != "NAME" || tg.Columns[1].TypeName != "NUMBER(10)" {
		t.Fatalf("columns: %+v %+v", tg.Columns[0], tg.Columns[1])
	}
	// Expression, virtual column.
	if tg.Columns[2] != nil || tg.Columns[3] != nil {
		t.Fatal("expression or virtual column is editable")
	}

	star := mustParse(t, "select * from orders")
	tg, reason = mapColumns(star, info, []string{"ID", "NAME", "TOTAL", "SEEN"})
	if tg == nil {
		t.Fatal(reason)
	}
	// TIMESTAMP WITH LOCAL TIME ZONE stays read-only.
	if !reflect.DeepEqual(tg.Key, []int{0}) || tg.Columns[3] != nil {
		t.Fatalf("star: %+v", tg)
	}

	// The result must line up with what the text says.
	if tg, _ := mapColumns(star, info, []string{"ID", "NAME"}); tg != nil {
		t.Fatal("short result mapped")
	}
	aliased := mustParse(t, "select id x from orders")
	if tg, _ := mapColumns(aliased, info, []string{"ID"}); tg != nil {
		t.Fatal("alias ignored")
	}
	if tg, reason := mapColumns(aliased, info, []string{"X"}); tg == nil {
		t.Fatal(reason)
	}

	_, reason = mapColumns(mustParse(t, "select name from orders"), info, []string{"NAME"})
	if reason != "Read-only: add the primary key columns (ID) to the query to edit rows." {
		t.Fatalf("reason: %q", reason)
	}

	// A qualifier that is not the table is not one of its columns.
	tg, reason = mapColumns(mustParse(t, "select s.id, id from orders"), info, []string{"ID", "ID"})
	if tg == nil {
		t.Fatal(reason)
	}
	if tg.Columns[0] != nil || !reflect.DeepEqual(tg.Key, []int{1}) {
		t.Fatalf("qualifier: %+v", tg)
	}
}

func TestBuildTableInfoChoosesTheKey(t *testing.T) {
	rows := [][]string{
		{"O", "TABLE", "APP", "T", "", ""},
		{"C", "B", "VARCHAR2(10)", "N", "NO", "2"},
		{"C", "A", "NUMBER", "Y", "NO", "1"},
		{"C", "C", "NUMBER", "N", "NO", "3"},
		{"K", "U", "T_A", "A", "", "1"},
		{"K", "U", "T_BC", "C", "", "2"},
		{"K", "U", "T_BC", "B", "", "1"},
	}
	l := buildTableInfo("T", rows)
	if l.table == nil {
		t.Fatal(l.readOnly)
	}
	var names []string
	for _, c := range l.table.columns {
		names = append(names, c.name)
	}
	if !reflect.DeepEqual(names, []string{"A", "B", "C"}) {
		t.Fatalf("columns: %v", names)
	}
	// T_A is on a nullable column.
	if !reflect.DeepEqual(l.table.key, []string{"B", "C"}) || l.table.primary {
		t.Fatalf("key: %v %v", l.table.key, l.table.primary)
	}

	withPK := append(append([][]string{}, rows...), []string{"K", "P", "T_PK", "A", "", "1"})
	l = buildTableInfo("T", withPK)
	if l.table == nil || !reflect.DeepEqual(l.table.key, []string{"A"}) || !l.table.primary {
		t.Fatalf("primary key: %+v", l)
	}

	if l := buildTableInfo("T", rows[:4]); l.table != nil || l.readOnly != "Read-only: table T has no primary key." {
		t.Fatalf("no key: %+v", l)
	}
	if l := buildTableInfo("V", [][]string{{"O", "VIEW", "APP", "V", "", ""}}); l.table != nil || !strings.Contains(l.readOnly, "view") {
		t.Fatalf("view: %+v", l)
	}
	if l := buildTableInfo("R", [][]string{{"O", "REMOTE", "APP", "R", "", ""}}); l.readOnly != roRemote {
		t.Fatalf("remote: %+v", l)
	}
	if l := buildTableInfo("X", nil); l.table != nil || l.readOnly == "" {
		t.Fatalf("missing: %+v", l)
	}
}

// Numbers are bound as digits and an exponent, which to_number reads
// whatever the session's NLS settings.
func TestParseNumberWithoutNLS(t *testing.T) {
	for in, want := range map[string]string{
		"123.4500":                            "12345E-2",
		"-0.001":                              "-1E-3",
		".5":                                  "5E-1",
		"+7":                                  "7E0",
		"0":                                   "0",
		"-0.0":                                "0",
		"15":                                  "15E0",
		" 42 ":                                "42E0",
		"12345678901234567890.123456789":      "12345678901234567890123456789E-9",
		"100":                                 "1E2",
		"-1000":                               "-1E3",
		"1" + strings.Repeat("0", 125):        "1E125",
		"0." + strings.Repeat("0", 120) + "1": "1E-121",
		strings.Repeat("9", 40):               strings.Repeat("9", 40) + "E0",
	} {
		got, ok := parseNumber(in)
		if !ok || got != want {
			t.Errorf("parseNumber(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "-", ".", "abc", "1e5", "1,5", "1.2.3", " ", "--1", strings.Repeat("9", 41)} {
		if got, ok := parseNumber(bad); ok {
			t.Errorf("parseNumber(%q) = %q", bad, got)
		}
	}
}

func TestFloatText(t *testing.T) {
	cases := []struct {
		in      string
		bits    int
		special string
		digits  string
	}{
		{"1.5", 64, "", "15E-1"},
		{"0.1", 64, "", "1E-1"},
		{"-2.25", 32, "", "-225E-2"},
		{"0", 64, "", "0E0"},
		{"1e300", 64, "", "1E300"},
		{"Inf", 64, "binary_double_infinity", ""},
		{"-Inf", 32, "-binary_float_infinity", ""},
		{"Nan", 64, "binary_double_nan", ""},
		{"1e400", 64, "binary_double_infinity", ""},
	}
	for _, c := range cases {
		special, digits, ok := floatText(c.in, c.bits)
		if !ok || special != c.special || digits != c.digits {
			t.Errorf("floatText(%q) = %q %q %v", c.in, special, digits, ok)
		}
	}
	if _, _, ok := floatText("abc", 64); ok {
		t.Error("abc accepted")
	}
}

func TestParseTimestampReadsDisplayedValues(t *testing.T) {
	v, ok := parseTimestamp("2024-05-01 13:45:07")
	if !ok || v != (timestampValue{year: 2024, month: 5, day: 1, hour: 13, minute: 45, second: 7}) {
		t.Fatalf("got %+v %v", v, ok)
	}
	if v, _ := parseTimestamp("2024-05-01 13:45:07.123"); v.nanos != 123_000_000 {
		t.Fatalf("nanos: %d", v.nanos)
	}
	v, _ = parseTimestamp("2024-05-01 13:45:07.123456789 -06:00")
	if v.nanos != 123_456_789 || v.tz != "-06:00" {
		t.Fatalf("tz: %+v", v)
	}
	if v, ok := parseTimestamp("2024-05-01"); !ok || v.hour != 0 || v.second != 0 {
		t.Fatalf("date only: %+v", v)
	}
	if _, ok := parseTimestamp("2024-05-01T13:45:07"); !ok {
		t.Fatal("T separator refused")
	}
	for _, bad := range []string{
		"2024-02-30 00:00:00",
		"2024-05-01 24:00:00",
		"2024-05-01 13:45",
		"2024-05-01 13:45:07.",
		"2024-05-01 13:45:07 +3",
		"2024-05-01 13:45:07.1234567890",
		"01/05/2024",
		"",
	} {
		if v, ok := parseTimestamp(bad); ok {
			t.Errorf("parseTimestamp(%q) = %+v", bad, v)
		}
	}

	// What formatTimestamp prints parses back to the same value.
	ts := time.Date(1999, 12, 31, 23, 59, 58, 120_000_000, time.UTC)
	shown := formatTimestamp(ts, 6, false)
	if shown != "1999-12-31 23:59:58.120000" {
		t.Fatalf("shown: %q", shown)
	}
	v, _ = parseTimestamp(shown)
	if v.timestampText() != "1999-12-31 23:59:58.120000000" || v.dateText() != "1999-12-31 23:59:58" {
		t.Fatalf("round trip: %+v", v)
	}
}

func TestFormatTimestampShowsTheOffset(t *testing.T) {
	zone := func(h, m int) *time.Location { return time.FixedZone("", h*3600+m*60) }
	cases := []struct {
		t      time.Time
		digits int
		want   string
	}{
		{time.Date(2025, 10, 31, 11, 52, 15, 456_000_000, zone(-6, 0)), 3, "2025-10-31 11:52:15.456 -06:00"},
		{time.Date(2023, 12, 31, 22, 30, 0, 0, zone(-3, -30)), 0, "2023-12-31 22:30:00 -03:30"},
		{time.Date(2024, 2, 29, 1, 30, 0, 0, zone(5, 30)), 0, "2024-02-29 01:30:00 +05:30"},
		{time.Date(2024, 2, 29, 1, 30, 0, 123_456_789, time.UTC), 9, "2024-02-29 01:30:00.123456789 +00:00"},
	}
	for _, c := range cases {
		if got := formatTimestamp(c.t, c.digits, true); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func TestIntervals(t *testing.T) {
	for in, want := range map[string]string{
		"+03 00:00:00.000000":   "P3DT0H0M0.000000000S",
		"+00 04:05:06.250000":   "P0DT4H5M6.250000000S",
		"-01 02:03:04.500000":   "P-1DT-2H-3M-4.-500000000S",
		"+1000 00:00:01.000001": "P1000DT0H0M1.000001000S",
	} {
		if got := intervalDS(in); got != want {
			t.Errorf("intervalDS(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"+01-02": "P1Y2M", "-01-02": "P-1Y-2M", "+00-00": "P0Y0M"} {
		if got := intervalYM(in); got != want {
			t.Errorf("intervalYM(%q) = %q, want %q", in, got, want)
		}
	}
	if got := intervalDS("odd"); got != "odd" {
		t.Errorf("unparsed interval: %q", got)
	}
}

func TestParseHexAndBool(t *testing.T) {
	if b, ok := parseHex("DEADbeef"); !ok || !reflect.DeepEqual(b, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Fatalf("hex: %v %v", b, ok)
	}
	if b, ok := parseHex(""); !ok || len(b) != 0 {
		t.Fatal("empty hex")
	}
	for _, bad := range []string{"ABC", "ZZ", "+1"} {
		if _, ok := parseHex(bad); ok {
			t.Errorf("hex %q accepted", bad)
		}
	}
	for in, want := range map[string]bool{"true": true, "FALSE": false, "1": true, " 0 ": false} {
		if v, ok := parseBool(in); !ok || v != want {
			t.Errorf("parseBool(%q) = %v %v", in, v, ok)
		}
	}
	if _, ok := parseBool("yes"); ok {
		t.Error("yes accepted")
	}
}

func TestColTypeOf(t *testing.T) {
	for typeName, want := range map[string]colType{
		"NUMBER(10,2)":                      colNumber,
		"FLOAT(126)":                        colNumber,
		"BINARY_FLOAT":                      colBinaryFloat,
		"BINARY_DOUBLE":                     colBinaryDouble,
		"DATE":                              colDate,
		"TIMESTAMP(6)":                      colTimestamp,
		"TIMESTAMP(3) WITH TIME ZONE":       colTimestampTZ,
		"TIMESTAMP(6) WITH LOCAL TIME ZONE": colNone,
		"VARCHAR2(20)":                      colText,
		"NCLOB":                             colText,
		"RAW(16)":                           colBinary,
		"BLOB":                              colBinary,
		"BOOLEAN":                           colBool,
		"INTERVAL DAY(2) TO SECOND(6)":      colNone,
		"LONG":                              colNone,
		"JSON":                              colNone,
		"XMLTYPE":                           colNone,
	} {
		if got := colTypeOf(typeName); got != want {
			t.Errorf("colTypeOf(%q) = %d, want %d", typeName, got, want)
		}
	}
}

func ecol(name, typeName string) *model.EditColumn {
	return &model.EditColumn{Name: name, TypeName: typeName}
}

func sampleTarget() model.EditTarget {
	return model.EditTarget{
		Schema: str("APP"),
		Table:  "My Tab",
		Columns: []*model.EditColumn{
			ecol("ID", "NUMBER(10)"),
			ecol("Some Value", "VARCHAR2(20)"),
			nil,
			ecol("D", "DATE"),
			ecol("TZ", "TIMESTAMP(6) WITH TIME ZONE"),
			ecol("BIN", "BLOB"),
			ecol("F", "BINARY_DOUBLE"),
		},
		Key: []int{0},
	}
}

func cell(column int, value *string) model.CellValue {
	return model.CellValue{Column: column, Value: value}
}

func plan(changes ...model.RowChange) ([]planned, error) {
	return planChanges(model.ApplyRequest{Target: sampleTarget(), Changes: changes})
}

func TestPlanChangesBuildsStatementsWithBinds(t *testing.T) {
	p, err := plan(
		model.RowChange{Op: model.OpUpdate, Key: []*string{str("10")},
			Values: []model.CellValue{cell(1, str("x")), cell(3, nil), cell(1, str("it's"))}},
		model.RowChange{Op: model.OpDelete, Key: []*string{nil}},
		model.RowChange{Op: model.OpInsert},
		model.RowChange{Op: model.OpInsert, Values: []model.CellValue{
			cell(3, str("2024-02-29 13:00:00")),
			cell(4, str("2024-02-29 13:00:00.5 +03:00")),
			cell(6, str("Inf")),
			cell(5, str("00ff")),
		}},
		model.RowChange{Op: model.OpUpdate, Key: []*string{str("7")}},
		model.RowChange{Op: model.OpUpdate, Key: []*string{str("8")}, Values: []model.CellValue{cell(6, str("-1.25"))}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(p) != 5 {
		t.Fatalf("%d statements", len(p))
	}
	check := func(i int, op changeOp, row int, sql string, binds ...any) {
		t.Helper()
		if p[i].op != op || p[i].row != row || p[i].sql != sql {
			t.Errorf("statement %d: %v row %d\n%s\nwant\n%s", i, p[i].op, p[i].row, p[i].sql, sql)
		}
		if len(binds) == 0 && len(p[i].binds) == 0 {
			return
		}
		if !reflect.DeepEqual(p[i].binds, binds) {
			t.Errorf("statement %d binds: %#v, want %#v", i, p[i].binds, binds)
		}
	}
	check(0, opUpdate, 1, `update "APP"."My Tab" set "Some Value" = :1, "D" = null where "ID" = to_number(:2)`, "it's", "1E1")
	check(1, opDelete, 2, `delete from "APP"."My Tab" where "ID" is null`)
	check(2, opInsert, 3, `insert into "APP"."My Tab" ("ID") values (default)`)
	check(3, opInsert, 4, `insert into "APP"."My Tab" ("D", "TZ", "F", "BIN") values (to_date(:1, 'YYYY-MM-DD HH24:MI:SS'), `+
		`to_timestamp_tz(:2, 'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM'), binary_double_infinity, :3)`,
		"2024-02-29 13:00:00", "2024-02-29 13:00:00.500000000 +03:00", []byte{0x00, 0xFF})
	check(4, opUpdate, 6, `update "APP"."My Tab" set "F" = to_binary_double(:1) where "ID" = to_number(:2)`, "-125E-2", "8E0")
}

func TestPlanChangesRejectsBadInput(t *testing.T) {
	invalid := func(changes ...model.RowChange) string {
		t.Helper()
		_, err := plan(changes...)
		e := apperr.From(err)
		if e == nil || e.Kind != apperr.Invalid {
			t.Fatalf("got %v", err)
		}
		return e.Message
	}
	// Expression column.
	invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cell(2, str("1"))}})
	if msg := invalid(model.RowChange{Op: model.OpDelete, Key: []*string{str("abc")}}); msg != "Column ID: 'abc' is not a valid number." {
		t.Errorf("message: %q", msg)
	}
	invalid(model.RowChange{Op: model.OpDelete})
	invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cell(3, str("2024-01-01 10:00:00.5"))}})
	invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cell(4, str("2024-01-01 10:00:00"))}})
	invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cell(6, str("fast"))}})
	invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cell(1, str(strings.Repeat("x", maxBindBytes+1)))}})
	invalid(model.RowChange{Op: "upsert"})
	if msg := invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cell(5, str("DEADBEEF… (40000 bytes)"))}}); msg != "This value is only a preview and cannot be saved." {
		t.Errorf("message: %q", msg)
	}
	target := sampleTarget()
	target.Table = `bad"name`
	if _, err := planChanges(model.ApplyRequest{Target: target, Changes: []model.RowChange{{Op: model.OpDelete, Key: []*string{str("1")}}}}); err == nil {
		t.Fatal("bad table name accepted")
	}
}

func TestNotSaved(t *testing.T) {
	if e := apperr.From(notSaved(2, 0)); e.Kind != apperr.Database || !strings.HasPrefix(e.Message, "Row 2 was not saved: 0 rows") {
		t.Fatalf("got %#v", e)
	}
	if e := apperr.From(notSaved(1, 3)); e.Message != "Row 1 was not saved: 3 rows matched its key." {
		t.Fatalf("got %q", e.Message)
	}
}

// --- Values ---

func TestColumnTypeNamesAndKinds(t *testing.T) {
	cases := []struct {
		c    column
		name string
		kind model.ValueKind
	}{
		{column{dataType: goora.NCHAR, charLen: 30}, "VARCHAR2(30)", model.KindText},
		{column{dataType: goora.NCHAR, csForm: 2, charLen: 3}, "NVARCHAR2(3)", model.KindText},
		{column{dataType: goora.CHAR, charLen: 5}, "CHAR(5)", model.KindText},
		{column{dataType: goora.NUMBER, precision: 38, scale: 0xFF}, "NUMBER", model.KindNumber},
		{column{dataType: goora.NUMBER, precision: 0, scale: 0}, "NUMBER", model.KindNumber},
		{column{dataType: goora.NUMBER, precision: 10}, "NUMBER(10)", model.KindNumber},
		{column{dataType: goora.NUMBER, precision: 8, scale: 2}, "NUMBER(8,2)", model.KindNumber},
		{column{dataType: goora.NUMBER, precision: 5, scale: 0xFE}, "NUMBER(5,-2)", model.KindNumber},
		{column{dataType: goora.RAW, maxLen: 16}, "RAW(16)", model.KindBinary},
		{column{dataType: goora.DATE}, "DATE", model.KindTemporal},
		{column{dataType: goora.TIMESTAMP, scale: 6}, "TIMESTAMP(6)", model.KindTemporal},
		{column{dataType: goora.TIMESTAMPTZ, scale: 3}, "TIMESTAMP(3) WITH TIME ZONE", model.KindTemporal},
		{column{dataType: goora.TimeStampeLTZ, scale: 6}, "TIMESTAMP(6) WITH LOCAL TIME ZONE", model.KindTemporal},
		{column{dataType: goora.IntervalDS_DTY, precision: 2, scale: 6}, "INTERVAL DAY(2) TO SECOND(6)", model.KindTemporal},
		{column{dataType: goora.IntervalYM_DTY, precision: 2}, "INTERVAL YEAR(2) TO MONTH", model.KindTemporal},
		{column{dataType: goora.IBDouble}, "BINARY_DOUBLE", model.KindNumber},
		{column{dataType: goora.IBFloat}, "BINARY_FLOAT", model.KindNumber},
		{column{dataType: goora.OCIClobLocator}, "CLOB", model.KindText},
		{column{dataType: goora.OCIClobLocator, csForm: 2}, "NCLOB", model.KindText},
		{column{dataType: goora.OCIBlobLocator}, "BLOB", model.KindBinary},
		{column{dataType: goora.Boolean}, "BOOLEAN", model.KindBool},
		{column{dataType: goora.JSON}, "JSON", model.KindJSON},
		{column{dataType: goora.ROWID}, "ROWID", model.KindText},
		{column{dataType: goora.REFCURSOR}, "CURSOR", model.KindOther},
		{column{dataType: goora.XMLType, typeName: "XMLTYPE"}, "XMLTYPE", model.KindOther},
	}
	for _, c := range cases {
		if got := c.c.dataTypeName(); got != c.name {
			t.Errorf("type %d: name %q, want %q", c.c.dataType, got, c.name)
		}
		if got := c.c.kind(); got != c.kind {
			t.Errorf("type %d: kind %s, want %s", c.c.dataType, got, c.kind)
		}
	}
}

func TestFormatValue(t *testing.T) {
	ctx := context.Background()
	date := time.Date(2024, 2, 29, 13, 45, 10, 250_000_000, time.UTC)
	cases := []struct {
		c    column
		v    any
		want string
	}{
		{column{dataType: goora.NUMBER}, "12.", "12"},
		{column{dataType: goora.NUMBER}, "-0.5", "-0.5"},
		{column{dataType: goora.DATE}, date, "2024-02-29 13:45:10"},
		{column{dataType: goora.TIMESTAMP, scale: 6}, date, "2024-02-29 13:45:10.250000"},
		{column{dataType: goora.TIMESTAMP, scale: 0}, date, "2024-02-29 13:45:10"},
		{column{dataType: goora.TIMESTAMPTZ, scale: 3}, date.In(time.FixedZone("", -3*3600)), "2024-02-29 10:45:10.250 -03:00"},
		{column{dataType: goora.IntervalYM_DTY}, "+01-02", "P1Y2M"},
		{column{dataType: goora.IBDouble}, 0.1, "0.1"},
		{column{dataType: goora.IBFloat}, float32(1.5), "1.5"},
		{column{dataType: goora.IBFloat}, float32(0.1), "0.1"},
		{column{dataType: goora.IBDouble}, math.Inf(-1), "-Inf"},
		{column{dataType: goora.RAW}, []byte{0xDE, 0xAD}, "DEAD"},
		{column{dataType: goora.Boolean}, true, "TRUE"},
		{column{dataType: goora.VECTOR}, []uint8{1, 0xFF}, "[1,-1]"},
		{column{dataType: goora.VECTOR}, []float32{1.5, -2}, "[1.5,-2]"},
		{column{dataType: goora.NCHAR}, "olá", "olá"},
		{column{dataType: goora.OCIFileLocator}, goora.BFile{}, "(bfile)"},
	}
	for _, c := range cases {
		got := formatValue(ctx, c.c, c.v)
		if got == nil || *got != c.want {
			t.Errorf("%T %v: got %v, want %q", c.v, c.v, text(got), c.want)
		}
	}
	if formatValue(ctx, column{dataType: goora.NUMBER}, nil) != nil {
		t.Error("NULL is not nil")
	}
}

func TestBinaryValuesArePreviewed(t *testing.T) {
	data := make([]byte, 40000)
	preview := hexText(context.Background(), data)
	if !strings.HasSuffix(preview, "… (40000 bytes)") || len(preview) != 2*binaryPreviewBytes+len("… (40000 bytes)") {
		t.Fatalf("preview of %d characters", len(preview))
	}
	full := hexText(drivers.WithFullValues(context.Background()), data)
	if len(full) != 80000 {
		t.Fatalf("full value of %d characters", len(full))
	}
}

// --- Connection ---

func TestVersionText(t *testing.T) {
	v23 := 23<<24 | 5<<16 | 0<<12 | 24<<4 | 7
	v12 := 12<<24 | 2<<20 | 0<<12 | 1<<8 | 0
	for raw, want := range map[string]string{
		strconv.Itoa(v23): "23.5.0.24.7",
		strconv.Itoa(v12): "12.2.0.1.0",
		"odd":             "odd",
	} {
		if got := versionText(raw); got != want {
			t.Errorf("versionText(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestEasyConnect(t *testing.T) {
	for in, want := range map[string]string{
		"db.example:1522/sales":         "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db.example)(PORT=1522))(CONNECT_DATA=(SERVICE_NAME=sales)))",
		"//db/sales":                    "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=sales)))",
		"tcps://db:2484/sales?wallet=x": "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCPS)(HOST=db)(PORT=2484))(CONNECT_DATA=(SERVICE_NAME=sales)))",
		"db/sales:dedicated/inst1":      "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=sales)(SERVER=DEDICATED)(INSTANCE_NAME=inst1)))",
		"[::1]:1521/free":               "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=::1)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=free)))",
	} {
		got, err := easyConnect(in)
		if err != nil || got != want {
			t.Errorf("easyConnect(%q) = %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"db:1521", "ldap://db/x", "db:port/x", ":1521/x", "db extra/x"} {
		if got, err := easyConnect(bad); err == nil || apperr.From(err).Kind != apperr.Invalid {
			t.Errorf("easyConnect(%q) = %q %v", bad, got, err)
		}
	}
}

func TestNetworkTarget(t *testing.T) {
	p := model.DefaultProfile()
	p.Engine = model.Oracle
	p.Host = " db "
	p.Port = 1522
	p.Database = "FREEPDB1"
	p.OracleConnectType = model.OracleService
	if got, _ := networkTarget(p); got != "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db)(PORT=1522))(CONNECT_DATA=(SERVICE_NAME=FREEPDB1)))" {
		t.Errorf("service: %s", got)
	}
	p.OracleConnectType = model.OracleSID
	p.Port = 0
	if got, _ := networkTarget(p); got != "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db)(PORT=1521))(CONNECT_DATA=(SID=FREEPDB1)))" {
		t.Errorf("sid: %s", got)
	}
	p.OracleConnectType = model.OracleCustom
	p.ConnectString = "  "
	if _, err := networkTarget(p); apperr.From(err).Kind != apperr.Invalid {
		t.Errorf("empty connect string: %v", err)
	}
	p.ConnectString = "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCPS)(HOST=h)(PORT=2484))(CONNECT_DATA=(SERVICE_NAME=s)))"
	if got, _ := networkTarget(p); got != p.ConnectString {
		t.Errorf("descriptor: %s", got)
	}
	p.ConnectString = "h:1/s"
	if got, _ := networkTarget(p); !strings.Contains(got, "(HOST=h)(PORT=1)") {
		t.Errorf("easy connect: %s", got)
	}
	// TNS aliases resolve through the folder of the profile.
	dir := t.TempDir()
	writeFile(t, dir, "tnsnames.ora", "SALES=(DESCRIPTION=(ADDRESS=(HOST=a)(PORT=1)))\n")
	p.ConfigDir = &dir
	p.ConnectString = "sales"
	if got, err := networkTarget(p); err != nil || got != "(DESCRIPTION=(ADDRESS=(HOST=a)(PORT=1)))" {
		t.Errorf("custom alias: %q %v", got, err)
	}
	p.OracleConnectType = model.OracleTNS
	p.TnsAlias = "missing"
	if _, err := networkTarget(p); err == nil || !strings.Contains(err.Error(), "tnsnames.ora") {
		t.Errorf("missing alias: %v", err)
	}
}

func TestSplitOutput(t *testing.T) {
	if got := splitOutput("3:olá0:5:mundo"); !reflect.DeepEqual(got, []string{"olá", "", "mundo"}) {
		t.Fatalf("got %q", got)
	}
	if got := splitOutput("4:a:b:2:12"); !reflect.DeepEqual(got, []string{"a:b:", "12"}) {
		t.Fatalf("got %q", got)
	}
	if got := splitOutput(""); len(got) != 0 {
		t.Fatalf("got %q", got)
	}
}

func TestMapError(t *testing.T) {
	if e := mapError(context.Canceled); e.Kind != apperr.Cancelled {
		t.Fatalf("cancel: %#v", e)
	}
	if e := mapError(apperr.Invalidf("x")); e.Kind != apperr.Invalid {
		t.Fatalf("app error: %#v", e)
	}
	oe := &network.OracleError{ErrCode: 942, ErrMsg: "ORA-00942: table or view does not exist\n"}
	e := mapError(fmt.Errorf("query: %w", oe))
	if e.Kind != apperr.Database || e.Code != "ORA-00942" || e.Message != "table or view does not exist" || e.Position != nil {
		t.Fatalf("ORA-00942: %#v", e)
	}
	if e := mapError(network.NewOracleError(1013)); e.Kind != apperr.Cancelled || e.Code != "ORA-01013" {
		t.Fatalf("ORA-01013: %#v", e)
	}
	if e := mapError(io.EOF); e.Kind != apperr.Connection {
		t.Fatalf("EOF: %#v", e)
	}
	if e := connectionError(&network.OracleError{ErrCode: 1017, ErrMsg: "ORA-01017: invalid credential"}); e.Kind != apperr.Connection || e.Code != "ORA-01017" {
		t.Fatalf("ORA-01017: %#v", e)
	}
}

func TestRefusedConnectionFailsFast(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	p := model.DefaultProfile()
	p.Engine = model.Oracle
	p.Host = "127.0.0.1"
	p.Port = uint16(port)
	p.User = "lowquery"
	p.Database = "FREEPDB1"
	p.OracleConnectType = model.OracleService
	pw := "x"
	started := time.Now()
	_, err = Connect(context.Background(), p, &pw)
	if e := apperr.From(err); e == nil || e.Kind != apperr.Connection {
		t.Fatalf("got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("took %v", elapsed)
	}
}

func TestBooleansFromTheTableTypes(t *testing.T) {
	info := &tableInfo{owner: "APP", name: "T", columns: []tableColumn{tcol("ID", "NUMBER"), tcol("B", "BOOLEAN")}, key: []string{"ID"}}
	cols := resultColumns(mustParse(t, "select b, b + 0 x from t"), info, []string{"B", "X"})
	if len(cols) != 2 || cols[0] == nil || cols[1] != nil {
		t.Fatalf("columns: %+v", cols)
	}
	r := &model.ExecResult{
		Columns: []model.ColumnInfo{{Name: "B", TypeName: "NUMBER", Kind: model.KindNumber}, {Name: "X", TypeName: "NUMBER", Kind: model.KindNumber}},
		Rows:    []model.Row{{str("1"), str("1")}, {str("0"), str("0")}, {nil, nil}},
	}
	restoreBooleans(r, cols)
	if r.Columns[0].Kind != model.KindBool || r.Columns[0].TypeName != "BOOLEAN" || r.Columns[1].Kind != model.KindNumber {
		t.Fatalf("columns: %+v", r.Columns)
	}
	if got := texts(r.Rows); !reflect.DeepEqual(got, [][]string{{"TRUE", "1"}, {"FALSE", "0"}, {"NULL", "NULL"}}) {
		t.Fatalf("rows: %v", got)
	}

	target := model.EditTarget{Table: "T", Columns: []*model.EditColumn{ecol("ID", "NUMBER"), ecol("B", "BOOLEAN")}, Key: []int{0}}
	p, err := planChanges(model.ApplyRequest{Target: target, Changes: []model.RowChange{
		{Op: model.OpUpdate, Key: []*string{str("1")}, Values: []model.CellValue{cell(1, str("FALSE"))}},
	}})
	if err != nil || p[0].sql != `update "T" set "B" = false where "ID" = to_number(:1)` {
		t.Fatalf("plan: %+v %v", p, err)
	}
}

func TestDBMSOutputChunksFitStandardStrings(t *testing.T) {
	if n := strings.Count(dbmsOutputSQL, ":= substr(buf,"); n != outputChunks {
		t.Fatalf("%d chunks", n)
	}
	// Each chunk fits a 4000-byte bind, at up to 4 bytes per character.
	if outputChunkChars*4 > 4000 {
		t.Fatal("chunks too large")
	}
}
