package sqlserver

import (
	"reflect"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func col(table, column, ty string) described {
	return described{schema: str("dbo"), table: str(table), column: str(column), typeName: str(ty)}
}

func expr(ty string) described { return described{typeName: str(ty)} }

func key(table string, index int64, primary bool, column string, nullable bool) keyPart {
	return keyPart{schema: "dbo", table: table, index: index, primary: primary, column: column, nullable: nullable}
}

func TestDetectionFindsTableAndKey(t *testing.T) {
	computed := col("t", "total", "int")
	computed.computed = true
	desc := []described{
		col("t", "name", "nvarchar(40)"),
		expr("int"),
		col("t", "b", "int"),
		col("t", "a", "int"),
		computed,
		col("t", "ver", "timestamp"),
	}
	keys := []keyPart{key("t", 1, true, "a", false), key("t", 1, true, "b", false)}
	target, reason := editTarget(desc, keys, 6)
	if target == nil {
		t.Fatal(reason)
	}
	if *target.Schema != "dbo" || target.Table != "t" || !reflect.DeepEqual(target.Key, []int{3, 2}) {
		t.Errorf("%+v", target)
	}
	if c := target.Columns[0]; c == nil || c.Name != "name" || c.TypeName != "nvarchar(40)" {
		t.Errorf("column 0: %+v", c)
	}
	if target.Columns[1] != nil || target.Columns[4] != nil || target.Columns[5] != nil {
		t.Error("expression, computed and rowversion columns must be read-only")
	}
}

func TestDetectionReadOnlyReasons(t *testing.T) {
	pk := []keyPart{key("t", 1, true, "id", false)}
	readOnly := func(desc []described, keys []keyPart, n int) string {
		t.Helper()
		target, reason := editTarget(desc, keys, n)
		if target != nil {
			t.Fatalf("editable: %+v", target)
		}
		return reason
	}
	if r := readOnly([]described{col("t", "id", "int"), col("u", "id", "int")}, pk, 2); !strings.Contains(r, "several tables") {
		t.Error(r)
	}
	if r := readOnly([]described{expr("int")}, pk, 1); r != onlyTableRows {
		t.Error(r)
	}
	if r := readOnly([]described{{err: str("uses a temp table")}}, pk, 1); r != onlyTableRows {
		t.Error(r)
	}
	// Column count does not match the result.
	readOnly([]described{col("t", "id", "int")}, pk, 2)
	// Key missing; browse mode added it as a hidden column.
	hidden := col("t", "id", "int")
	hidden.hidden = true
	if r := readOnly([]described{col("t", "name", "nvarchar(5)"), hidden}, pk, 1); r != "Read-only: add the primary key columns (id) to the query to edit rows." {
		t.Error(r)
	}
	// No key at all; a unique index on a nullable column does not count.
	if r := readOnly([]described{col("t", "id", "int")}, []keyPart{key("t", 2, false, "id", true)}, 1); r != "Read-only: table t has no primary key." {
		t.Error(r)
	}
	// A NOT NULL unique key is used when there is no primary key.
	target, reason := editTarget([]described{col("t", "x", "int"), col("t", "code", "varchar(5)")},
		[]keyPart{key("t", 2, false, "code", false)}, 2)
	if target == nil || !reflect.DeepEqual(target.Key, []int{1}) {
		t.Errorf("%+v %s", target, reason)
	}
	// Another database.
	other := col("t", "id", "int")
	other.otherDB = true
	if r := readOnly([]described{other}, pk, 1); !strings.Contains(r, "another database") {
		t.Error(r)
	}
	// Self join: the key shows twice.
	if r := readOnly([]described{col("t", "id", "int"), col("t", "id", "int")}, pk, 2); !strings.Contains(r, "more than once") {
		t.Error(r)
	}
	// Self join: browse mode added the other instance's key.
	if r := readOnly([]described{col("t", "id", "int"), col("t", "name", "int"), hidden}, pk, 2); !strings.Contains(r, "more than once") {
		t.Error(r)
	}
}

func TestValuesConvertWithFixedStyles(t *testing.T) {
	cases := map[string]string{
		"decimal(10, 2)":    "CAST(@P2 AS decimal(10,2))",
		"BIT":               "CAST(@P2 AS bit)",
		"datetime2(7)":      "CONVERT(datetime2(7), @P2, 121)",
		"datetimeoffset(3)": "CONVERT(datetimeoffset(3), @P2, 121)",
		"datetime":          "CONVERT(datetime, @P2, 121)",
		"time(3)":           "CAST(@P2 AS time(3))",
		"varbinary(max)":    "CONVERT(varbinary(max), @P2, 1)",
		"binary(4)":         "CONVERT(binary(4), @P2, 1)",
		"image":             "CONVERT(varbinary(max), @P2, 1)",
		"hierarchyid":       "CAST(CONVERT(varbinary(max), @P2, 1) AS hierarchyid)",
		"nvarchar(40)":      "@P2",
		"uniqueidentifier":  "CAST(@P2 AS uniqueidentifier)",
	}
	for ty, want := range cases {
		got, err := valueExpr(ty, 2)
		if err != nil || got != want {
			t.Errorf("%s: %q %v", ty, got, err)
		}
	}
	for _, bad := range []string{"timestamp", "sql_variant", "int); DROP TABLE x; --", "decimal(10,2", "varchar(-1)", ""} {
		if _, err := valueExpr(bad, 1); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func target() *model.EditTarget {
	c := func(name, ty string) *model.EditColumn { return &model.EditColumn{Name: name, TypeName: ty} }
	return &model.EditTarget{
		Schema: str("dbo"),
		Table:  "Order Items",
		Columns: []*model.EditColumn{
			c("Item Id", "int"),
			c("name", "nvarchar(40)"),
			nil,
			c("data", "varbinary(max)"),
			c("code", "char(3)"),
		},
		Key: []int{0, 4},
	}
}

func cv(column int, value *string) model.CellValue {
	return model.CellValue{Column: column, Value: value}
}

func TestChangeStatements(t *testing.T) {
	tg := target()
	s, err := buildChange(tg, model.RowChange{
		Op:     model.OpUpdate,
		Key:    []*string{str("7"), nil},
		Values: []model.CellValue{cv(1, str("it's")), cv(3, nil)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.op != opUpdate || s.sql != "UPDATE [dbo].[Order Items] SET [name] = @P1, [data] = CONVERT(varbinary(max), @P2, 1) "+
		"WHERE [Item Id] = CAST(@P3 AS int) AND [code] IS NULL" {
		t.Errorf("%s", s.sql)
	}
	if !reflect.DeepEqual(s.params, []*string{str("it's"), nil, str("7")}) {
		t.Errorf("params %v", s.params)
	}

	s, err = buildChange(tg, model.RowChange{Op: model.OpDelete, Key: []*string{str("7"), str("ab ")}}, nil)
	if err != nil || s.sql != "DELETE FROM [dbo].[Order Items] WHERE [Item Id] = CAST(@P1 AS int) AND [code] = @P2" {
		t.Errorf("%v %v", s, err)
	}

	s, err = buildChange(tg, model.RowChange{
		Op:     model.OpInsert,
		Values: []model.CellValue{cv(1, str("a")), cv(1, str("b")), cv(0, nil)},
	}, []string{"Item Id"})
	if err != nil || s.op != opInsert || s.sql != "INSERT INTO [dbo].[Order Items] ([name]) VALUES (@P1)" ||
		!reflect.DeepEqual(s.params, []*string{str("b")}) {
		t.Errorf("%+v %v", s, err)
	}

	s, err = buildChange(tg, model.RowChange{Op: model.OpInsert}, nil)
	if err != nil || s.sql != "INSERT INTO [dbo].[Order Items] DEFAULT VALUES" {
		t.Errorf("%+v %v", s, err)
	}

	// Nothing to set.
	s, err = buildChange(tg, model.RowChange{Op: model.OpUpdate, Key: []*string{str("1"), str("x")}}, nil)
	if err != nil || s != nil {
		t.Errorf("%+v %v", s, err)
	}
}

func TestInvalidChangesAreRejected(t *testing.T) {
	tg := target()
	k := []*string{str("1"), str("x")}
	invalid := func(change model.RowChange, identity []string) string {
		t.Helper()
		_, err := buildChange(tg, change, identity)
		e := apperr.From(err)
		if e == nil || e.Kind != apperr.Invalid {
			t.Fatalf("error %v", err)
		}
		return e.Message
	}
	// Expression column.
	if m := invalid(model.RowChange{Op: model.OpUpdate, Key: k, Values: []model.CellValue{cv(2, str("1"))}}, nil); !strings.Contains(m, "Column 3") {
		t.Error(m)
	}
	// Truncated binary preview.
	if m := invalid(model.RowChange{Op: model.OpUpdate, Key: k, Values: []model.CellValue{cv(3, str("0x00FF… (40000 bytes)"))}}, nil); m != "This value is only a preview and cannot be saved." {
		t.Error(m)
	}
	// Identity value on insert and identity change on update.
	id := []string{"Item Id"}
	if m := invalid(model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cv(0, str("5"))}}, id); !strings.Contains(m, "IDENTITY_INSERT") {
		t.Error(m)
	}
	if m := invalid(model.RowChange{Op: model.OpUpdate, Key: k, Values: []model.CellValue{cv(0, str("5"))}}, id); !strings.Contains(m, "identity") {
		t.Error(m)
	}
	// Key of the wrong length.
	invalid(model.RowChange{Op: model.OpDelete, Key: []*string{str("1")}}, nil)
	// Unknown operation.
	invalid(model.RowChange{Op: "upsert"}, nil)
	// Text that only looks like a preview is fine.
	if _, err := buildChange(tg, model.RowChange{Op: model.OpUpdate, Key: k, Values: []model.CellValue{cv(1, str("see… (below)"))}}, nil); err != nil {
		t.Error(err)
	}
}
