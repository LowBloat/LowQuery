package mysql

import (
	"reflect"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func o(alias, table, column string) *origin {
	return &origin{schema: "db", alias: alias, table: table, column: column}
}

func sp(s string) *string { return &s }

// keyRows builds STATISTICS rows (index, column); an empty column is an
// expression key part (NULL).
func keyRows(keys ...[2]string) [][]*string {
	out := make([][]*string, len(keys))
	for i, k := range keys {
		out[i] = []*string{sp(k[0]), nil}
		if k[1] != "" {
			out[i][1] = sp(k[1])
		}
	}
	return out
}

func testInfo(keys ...[2]string) *tableInfo {
	return tableInfoFrom(
		[][]*string{{sp("BASE TABLE")}},
		[][]*string{
			{sp("id"), sp("int"), sp("NO"), sp("auto_increment")},
			{sp("code"), sp("varchar(10)"), sp("NO"), sp("")},
			{sp("Name"), sp("varchar(20)"), sp("YES"), sp("")},
			{sp("up"), sp("varchar(20)"), sp("YES"), sp("VIRTUAL GENERATED")},
		},
		keyRows(keys...),
	)
}

func TestFindsTheSingleSourceTable(t *testing.T) {
	if s, tb, r := singleTable([]*origin{o("t", "t", "id"), nil, o("t", "t", "name")}); s != "db" || tb != "t" || r != "" {
		t.Errorf("single: %q %q %q", s, tb, r)
	}
	if _, _, r := singleTable([]*origin{o("a", "t", "id"), o("b", "t", "id")}); r != severalTabs {
		t.Errorf("self-join: %q", r)
	}
	if _, _, r := singleTable([]*origin{o("t", "t", "id"), o("u", "u", "id")}); r != severalTabs {
		t.Errorf("join: %q", r)
	}
	if _, _, r := singleTable([]*origin{nil, nil}); r != notATable {
		t.Errorf("expressions: %q", r)
	}
	derived := o("x", "x", "id")
	derived.schema = ""
	if _, _, r := singleTable([]*origin{derived}); r != notATable {
		t.Errorf("derived: %q", r)
	}
}

func TestBuildsEditTargets(t *testing.T) {
	pk := testInfo([2]string{"PRIMARY", "id"})
	origins := []*origin{o("t", "t", "name"), nil, o("t", "t", "ID"), o("t", "t", "up")}
	target, reason := editTarget("db", "t", pk, origins)
	if target == nil {
		t.Fatal(reason)
	}
	if !reflect.DeepEqual(target.Key, []int{2}) || *target.Schema != "db" {
		t.Errorf("key %v schema %s", target.Key, *target.Schema)
	}
	if c := target.Columns[0]; c == nil || c.Name != "Name" || c.TypeName != "varchar(20)" {
		t.Errorf("column 0: %+v", c)
	}
	if target.Columns[1] != nil || target.Columns[2].Name != "id" {
		t.Errorf("columns 1, 2: %+v %+v", target.Columns[1], target.Columns[2])
	}
	// Generated columns stay read-only.
	if target.Columns[3] != nil {
		t.Error("generated column is editable")
	}

	if _, r := editTarget("db", "t", pk, []*origin{o("t", "t", "code")}); r !=
		"Read-only: add the primary key columns (id) to the query to edit rows." {
		t.Errorf("missing key: %q", r)
	}
	if _, r := editTarget("db", "t", testInfo(), origins); r != "Read-only: table t has no primary key." {
		t.Errorf("no key: %q", r)
	}

	// Without a primary key: unique keys on NOT NULL columns only.
	unique := testInfo([2]string{"a_name", "Name"}, [2]string{"b_code", "code"}, [2]string{"b_code", "id"})
	target, reason = editTarget("db", "t", unique,
		[]*origin{o("t", "t", "id"), o("t", "t", "Name"), o("t", "t", "code")})
	if target == nil || !reflect.DeepEqual(target.Key, []int{2, 0}) {
		t.Errorf("unique key: %+v %q", target, reason)
	}
	if _, r := editTarget("db", "t", unique, []*origin{o("t", "t", "id")}); r !=
		"Read-only: add the key columns (code, id) to the query to edit rows." {
		t.Errorf("missing unique key: %q", r)
	}
	nullable := testInfo([2]string{"a_name", "Name"})
	if _, r := editTarget("db", "t", nullable, origins); r != "Read-only: table t has no primary key." {
		t.Errorf("nullable key: %q", r)
	}
	// Expression key parts are unusable.
	functional := testInfo([2]string{"f", ""})
	if functional.keys[0].parts[0] != nil {
		t.Fatal("expression part read as a column")
	}
	if target, _ := editTarget("db", "t", functional, origins); target != nil {
		t.Error("functional key accepted")
	}

	view := testInfo([2]string{"PRIMARY", "id"})
	view.tableType = "VIEW"
	if _, r := editTarget("db", "t", view, origins); r != notATable {
		t.Errorf("view: %q", r)
	}
	if _, r := editTarget("db", "t", &tableInfo{}, origins); r != notATable {
		t.Errorf("missing table: %q", r)
	}
}

func kindOf(err error) apperr.Kind {
	if err == nil {
		return ""
	}
	return apperr.From(err).Kind
}

func TestConvertsValues(t *testing.T) {
	for typ, want := range map[string]conversion{
		"varbinary(16)":       convHex,
		"LONGBLOB":            convHex,
		"point":               convHex,
		"bit(5)":              convBit,
		"tinyint(1)":          convBool,
		"tinyint(1) unsigned": convBool,
		"tinyint(4)":          convText,
		"bigint unsigned":     convText,
		"json":                convText,
		"vector(3)":           convVector,
		"blob_like_name":      convText,
	} {
		if got := conversionOf(typ); got != want {
			t.Errorf("conversionOf(%q) = %d, want %d", typ, got, want)
		}
	}

	text := func(conv conversion, v string) string {
		t.Helper()
		p, err := bindValue(conv, v)
		if err != nil || p.kind != paramText {
			t.Fatalf("bindValue(%q): %v %v", v, p, err)
		}
		return p.text
	}
	if got := text(convHex, "0x00FF10"); got != "00FF10" {
		t.Errorf("hex: %q", got)
	}
	if got := text(convHex, "cafe"); got != "cafe" {
		t.Errorf("hex without prefix: %q", got)
	}
	if got := text(convHex, "0x"); got != "" {
		t.Errorf("empty hex: %q", got)
	}
	for _, bad := range []string{"0x0", "0xZZ"} {
		if _, err := bindValue(convHex, bad); kindOf(err) != apperr.Invalid {
			t.Errorf("%q: %v", bad, err)
		}
	}
	preview := formatBytes(typeBlob, binaryCharset, make([]byte, binaryPreviewBytes+1), binaryPreviewBytes)
	if _, err := bindValue(convHex, preview); kindOf(err) != apperr.Invalid || apperr.From(err).Message != previewMsg {
		t.Errorf("preview: %v", err)
	}
	for in, want := range map[string]uint64{
		"21": 21, "0x15": 21, "b'10101'": 21, "18446744073709551615": math64,
	} {
		p, err := bindValue(convBit, in)
		if err != nil || p.kind != paramUint || p.num != want {
			t.Errorf("bit %q: %v %v", in, p, err)
		}
	}
	if _, err := bindValue(convBit, "x"); err == nil {
		t.Error("bit x accepted")
	}
	for in, want := range map[string]string{"TRUE": "1", "false": "0", "1": "1"} {
		if got := text(convBool, in); got != want {
			t.Errorf("bool %q: %q", in, got)
		}
	}
	raw := "it's \"x\"\n\\ … (3 bytes)"
	if got := text(convText, raw); got != raw {
		t.Errorf("text: %q", got)
	}
	for _, c := range []struct {
		conv   conversion
		engine model.Engine
		want   string
	}{
		{convHex, model.MySQL, "UNHEX(?)"},
		{convVector, model.MySQL, "STRING_TO_VECTOR(?)"},
		{convVector, model.MariaDB, "VEC_FromText(?)"},
		{convText, model.MySQL, "?"},
	} {
		if got := placeholder(c.conv, c.engine); got != c.want {
			t.Errorf("placeholder(%d, %s) = %q", c.conv, c.engine, got)
		}
	}
}

const math64 = 18446744073709551615

func testTarget() *model.EditTarget {
	col := func(name, typ string) *model.EditColumn { return &model.EditColumn{Name: name, TypeName: typ} }
	return &model.EditTarget{
		Schema: sp("my db"),
		Table:  "Order`s",
		Columns: []*model.EditColumn{
			col("Order Id", "int"),
			col("data", "blob"),
			nil,
			col("flags", "bit(3)"),
			col("k2", "varchar(5)"),
		},
		Key: []int{0, 4},
	}
}

func cv(column int, value *string) model.CellValue {
	return model.CellValue{Column: column, Value: value}
}

func TestBuildsChangeStatements(t *testing.T) {
	target := testTarget()
	key := []*string{sp("7"), nil}
	check := func(change model.RowChange, sql string, params ...param) {
		t.Helper()
		s, err := buildChange(target, model.MySQL, change)
		if err != nil {
			t.Fatal(err)
		}
		if s == nil || s.sql != sql {
			t.Fatalf("sql:\n got %+v\nwant %s", s, sql)
		}
		if len(s.params) != len(params) || (len(params) > 0 && !reflect.DeepEqual(s.params, params)) {
			t.Errorf("params: got %v, want %v", s.params, params)
		}
	}
	check(model.RowChange{Op: model.OpUpdate, Key: key,
		Values: []model.CellValue{cv(1, sp("0xCAFE")), cv(3, sp("5")), cv(1, nil)}},
		"UPDATE `my db`.`Order``s` SET `data` = UNHEX(?), `flags` = ? WHERE `Order Id` = ? AND `k2` IS NULL",
		param{}, uintParam(5), textParam("7"))
	check(model.RowChange{Op: model.OpDelete, Key: key},
		"DELETE FROM `my db`.`Order``s` WHERE `Order Id` = ? AND `k2` IS NULL", textParam("7"))
	check(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cv(4, sp("a'b")), cv(1, sp("0x00"))}},
		"INSERT INTO `my db`.`Order``s` (`k2`, `data`) VALUES (?, UNHEX(?))", textParam("a'b"), textParam("00"))
	check(model.RowChange{Op: model.OpInsert}, "INSERT INTO `my db`.`Order``s` () VALUES ()")

	if s, err := buildChange(target, model.MySQL, model.RowChange{Op: model.OpUpdate, Key: key}); s != nil || err != nil {
		t.Errorf("empty update: %+v %v", s, err)
	}

	// Expression columns and malformed keys are rejected.
	for _, bad := range []model.RowChange{
		{Op: model.OpUpdate, Key: key, Values: []model.CellValue{cv(2, sp("x"))}},
		{Op: model.OpDelete, Key: []*string{sp("7")}},
		{Op: model.OpInsert, Values: []model.CellValue{cv(9, sp("x"))}},
		{Op: "merge"},
	} {
		if _, err := buildChange(target, model.MySQL, bad); kindOf(err) != apperr.Invalid {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	// The row number goes in the detail.
	e := apperr.From(atRow(apperr.New(apperr.Invalid, "x"), 2))
	if e.Detail != "Row 3 was not saved." {
		t.Errorf("detail %q", e.Detail)
	}
}

func TestReadsMatchedRows(t *testing.T) {
	if n, ok := matchedRows("Rows matched: 1  Changed: 0  Warnings: 0"); !ok || n != 1 {
		t.Errorf("matched 1: %d %v", n, ok)
	}
	if n, ok := matchedRows("Rows matched: 0  Changed: 0  Warnings: 0"); !ok || n != 0 {
		t.Errorf("matched 0: %d %v", n, ok)
	}
	if _, ok := matchedRows(""); ok {
		t.Error("empty info")
	}
	if checkMatched(0, 1) != nil {
		t.Error("one row")
	}
	e := apperr.From(checkMatched(2, 0))
	if e.Kind != apperr.Database ||
		e.Message != "Row 3 was not saved: 0 rows matched its key (changed or removed by someone else)." {
		t.Errorf("no row: %+v", e)
	}
	if checkMatched(0, 2) == nil {
		t.Error("two rows")
	}
}
