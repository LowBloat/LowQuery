package mongodb

import (
	"math"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/LowBloat/LowQuery/internal/model"
)

func mustParse(t *testing.T, text string) any {
	t.Helper()
	v, err := parseValue(text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return v
}

// shellText formats a parsed value back to shell syntax.
func shellText(t *testing.T, v any) string {
	t.Helper()
	return literal(v)
}

func TestLiteralRoundTrip(t *testing.T) {
	cases := []struct{ in, out string }{
		{`{a: 1, 'b': "x", "c": [1, 2.5, -3]}`, `{"a": 1, "b": "x", "c": [1, 2.5, -3]}`},
		{`{n: 3000000000}`, `{"n": NumberLong(3000000000)}`},
		{`{n: NumberLong("9007199254740993")}`, `{"n": NumberLong("9007199254740993")}`},
		{`{d: 1.0, e: 1e3, f: .5}`, `{"d": 1.0, "e": 1000.0, "f": 0.5}`},
		{`{x: NumberDecimal("1.50")}`, `{"x": NumberDecimal("1.50")}`},
		{`{_id: ObjectId("665f1c2a9b1e8a3d4c5b6a79")}`, `{"_id": ObjectId("665f1c2a9b1e8a3d4c5b6a79")}`},
		{`{at: ISODate("2024-05-01T10:00:00Z")}`, `{"at": ISODate("2024-05-01T10:00:00.000Z")}`},
		{`{at: new Date("2024-05-01")}`, `{"at": ISODate("2024-05-01T00:00:00.000Z")}`},
		{`{at: new Date(0)}`, `{"at": ISODate("1970-01-01T00:00:00.000Z")}`},
		{`{u: UUID("0123456789abcdef0123456789abcdef")}`, `{"u": UUID("01234567-89ab-cdef-0123-456789abcdef")}`},
		{`{b: BinData(0, "AQID")}`, `{"b": BinData(0, "AQID")}`},
		{`{r: /^ab\/c/i}`, `{"r": RegExp("^ab/c", "i")}`},
		{`{r: /^abc/gim}`, `{"r": /^abc/im}`},
		{`{t: Timestamp({t: 5, i: 2})}`, `{"t": Timestamp({t: 5, i: 2})}`},
		{`{t: Timestamp(5, 2)}`, `{"t": Timestamp({t: 5, i: 2})}`},
		{`{k: MinKey, m: MaxKey()}`, `{"k": MinKey(), "m": MaxKey()}`},
		{`{a: null, b: true, c: undefined}`, `{"a": null, "b": true, "c": undefined}`},
		{`{s: 'it\'s \u00e9\n'}`, `{"s": "it's é\n"}`},
		{`{"$oid": "665f1c2a9b1e8a3d4c5b6a79"}`, `ObjectId("665f1c2a9b1e8a3d4c5b6a79")`},
		{`{"$numberLong": "42"}`, `NumberLong(42)`},
		{`{"$date": {"$numberLong": "0"}}`, `ISODate("1970-01-01T00:00:00.000Z")`},
		{`{"$date": "2024-01-02T03:04:05.006Z"}`, `ISODate("2024-01-02T03:04:05.006Z")`},
		{`{"$binary": {"base64": "AQID", "subType": "05"}}`, `BinData(5, "AQID")`},
		{`{price: {$gt: 5, $lte: 10}, tags: {$in: ["a", "b",],},}`, `{"price": {"$gt": 5, "$lte": 10}, "tags": {"$in": ["a", "b"]}}`},
		{`/* c */ { a: 1 // comment
		}`, `{"a": 1}`},
		{`{a: -Infinity, b: NaN}`, `{"a": -Infinity, "b": NaN}`},
		{`{a: 0x1F, b: 5n}`, `{"a": 31, "b": NumberLong(5)}`},
	}
	for _, c := range cases {
		got := shellText(t, mustParse(t, c.in))
		if got != c.out {
			t.Errorf("%s\n got %s\nwant %s", c.in, got, c.out)
		}
		// What is printed reads back the same.
		if again := shellText(t, mustParse(t, got)); again != got {
			t.Errorf("round trip of %s gives %s", got, again)
		}
	}
}

func TestLiteralTypes(t *testing.T) {
	d := mustParse(t, `{i: 1, l: 2147483648, f: 1.5, neg: -2147483648}`).(bson.D)
	if _, ok := d[0].Value.(int32); !ok {
		t.Errorf("1 is %T", d[0].Value)
	}
	if _, ok := d[1].Value.(int64); !ok {
		t.Errorf("2147483648 is %T", d[1].Value)
	}
	if _, ok := d[2].Value.(float64); !ok {
		t.Errorf("1.5 is %T", d[2].Value)
	}
	if v, ok := d[3].Value.(int32); !ok || v != math.MinInt32 {
		t.Errorf("-2147483648 is %T %v", d[3].Value, d[3].Value)
	}
}

func TestLiteralErrors(t *testing.T) {
	for _, in := range []string{
		`{a: 1`, `{a 1}`, `[1, 2`, `'abc`, `ObjectId("xyz")`, `{a: foo}`, `{a: ${x}}`, "{a: `x${y}`}",
		`NumberInt(3000000000)`, `ISODate("not a date")`, `/abc/q`, `{a: 1} extra`,
	} {
		if _, err := parseValue(in); err == nil {
			t.Errorf("%s parsed", in)
		}
	}
}

func TestParseStatement(t *testing.T) {
	st, err := parseStatement(`db.orders.find({status: "open"}, {_id: 0}).sort({at: -1}).limit(5);`)
	if err != nil {
		t.Fatal(err)
	}
	if st.kind != stCollection || st.coll != "orders" || st.method.name != "find" || len(st.method.args) != 2 || len(st.chain) != 2 {
		t.Fatalf("%+v", st)
	}
	st, err = parseStatement(`db.system.users.find()`)
	if err != nil || st.coll != "system.users" {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatement(`db.getSiblingDB("shop")["my-orders"].countDocuments({})`)
	if err != nil || st.db != "shop" || st.coll != "my-orders" || st.method.name != "countDocuments" {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatement(`db.getCollection('a b').insertOne({x: 1})`)
	if err != nil || st.coll != "a b" {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatement(`db.runCommand({ping: 1})`)
	if err != nil || st.kind != stDatabase || st.method.name != "runCommand" {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatement("  show   collections ")
	if err != nil || st.kind != stShow || st.word != "collections" {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatement("use my-shop;")
	if err != nil || st.kind != stUse || st.word != "my-shop" {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatement("// only a comment")
	if err != nil || st != nil {
		t.Fatalf("%+v %v", st, err)
	}
	for _, bad := range []string{
		`SELECT * FROM t`, `db.orders`, `db.orders.find().foo`, `db.a.find(); db.b.find()`, `show`, `x = 1`,
	} {
		if _, err := parseStatement(bad); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
	// The error points at the mistake.
	_, err = parseStatement(`db.orders.find({a: 1,, b: 2})`)
	se, ok := err.(*syntaxError)
	if !ok || se.pos != strings.Index(`db.orders.find({a: 1,, b: 2})`, ",,")+1 {
		t.Fatalf("%v", err)
	}
}

func TestBuildQuery(t *testing.T) {
	st, _ := parseStatement(`db.orders.find({a: 1}).sort({b: 1}).skip(2).limit(1000)`)
	q, err := buildQuery(st, 100)
	if err != nil {
		t.Fatal(err)
	}
	if q.limit != 101 {
		t.Errorf("limit %d", q.limit)
	}
	st, _ = parseStatement(`db.orders.find().limit(10)`)
	q, _ = buildQuery(st, 100)
	if q.limit != 10 {
		t.Errorf("limit %d", q.limit)
	}
	st, _ = parseStatement(`db.orders.aggregate([{$match: {a: 1}}])`)
	q, _ = buildQuery(st, 50)
	p, _ := lookup(q.command, "pipeline")
	if arr := p.(bson.A); len(arr) != 2 || shellText(t, arr[1]) != `{"$limit": NumberLong(51)}` {
		t.Errorf("pipeline %v", shellText(t, p))
	}
	st, _ = parseStatement(`db.orders.aggregate([{$match: {a: 1}}, {$out: "x"}])`)
	q, _ = buildQuery(st, 50)
	p, _ = lookup(q.command, "pipeline")
	if len(p.(bson.A)) != 2 {
		t.Errorf("$out got a $limit")
	}
	st, _ = parseStatement(`db.orders.aggregate([]).sort({a: 1})`)
	if _, err := buildQuery(st, 50); err == nil {
		t.Error("sort after aggregate accepted")
	}
}

func TestWriteCommandGuards(t *testing.T) {
	for _, bad := range []string{
		`db.a.updateOne({}, {name: "x"})`,
		`db.a.replaceOne({}, {$set: {name: "x"}})`,
		`db.a.updateMany({}, {$set: {a: 1}, b: 2})`,
		`db.a.insertMany({a: 1})`,
		`db.a.insertOne([{a: 1}])`,
	} {
		st, err := parseStatement(bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writeCommand(st.coll, st.method); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	st, _ := parseStatement(`db.a.deleteMany({x: 1})`)
	cmd, _ := writeCommand(st.coll, st.method)
	if got := shellText(t, cmd); got != `{"delete": "a", "deletes": [{"q": {"x": 1}, "limit": 0}]}` {
		t.Errorf("%s", got)
	}
}

func TestCellValue(t *testing.T) {
	cases := []struct {
		text, typ, want string
	}{
		{"123", "string", `"123"`},
		{"123", "int", `123`},
		{"123", "long", `NumberLong(123)`},
		{"1.5", "int", `1.5`},
		{"2", "double", `2.0`},
		{"1.10", "decimal", `NumberDecimal("1.10")`},
		{"2024-05-01T10:00:00.000Z", "date", `ISODate("2024-05-01T10:00:00.000Z")`},
		{"665f1c2a9b1e8a3d4c5b6a79", "objectId", `ObjectId("665f1c2a9b1e8a3d4c5b6a79")`},
		{`ObjectId("665f1c2a9b1e8a3d4c5b6a79")`, "objectId", `ObjectId("665f1c2a9b1e8a3d4c5b6a79")`},
		{"hello", "string|int", `"hello"`},
		{"5", "string|int", `5`},
		{`{"a": [1]}`, "object", `{"a": [1]}`},
		{"true", "bool", `true`},
		{"anything", "null", `"anything"`},
	}
	for _, c := range cases {
		text := c.text
		v, err := cellValue(&text, c.typ)
		if err != nil {
			t.Errorf("%s (%s): %v", c.text, c.typ, err)
			continue
		}
		if got := shellText(t, v); got != c.want {
			t.Errorf("%s (%s) = %s, want %s", c.text, c.typ, got, c.want)
		}
	}
	bad := "{a: "
	if _, err := cellValue(&bad, "object"); err == nil {
		t.Error("broken object accepted")
	}
}

func TestTableColumns(t *testing.T) {
	tb := newTable()
	for _, d := range []bson.D{
		{{Key: "_id", Value: int32(1)}, {Key: "a", Value: "x"}},
		{{Key: "_id", Value: int32(2)}, {Key: "b", Value: 1.5}, {Key: "a", Value: int32(3)}},
	} {
		raw, _ := bson.Marshal(d)
		if err := tb.add(raw); err != nil {
			t.Fatal(err)
		}
	}
	cols := tb.columns()
	if len(cols) != 3 || cols[0].Name != "_id" || cols[1].Name != "a" || cols[2].Name != "b" {
		t.Fatalf("%+v", cols)
	}
	if cols[1].TypeName != "string|int" || cols[1].Kind != model.KindText || cols[2].Kind != model.KindNumber {
		t.Errorf("%+v", cols)
	}
	rows := tb.cells(formatter{})
	if rows[0][2] != nil || *rows[1][2] != "1.5" || *rows[1][1] != "3" {
		t.Errorf("rows %v", rows)
	}
}

func TestHostListAndURI(t *testing.T) {
	hosts, err := hostList("a, b:27018 ,::1", 27017)
	if err != nil || strings.Join(hosts, " ") != "a:27017 b:27018 [::1]:27017" {
		t.Fatalf("%v %v", hosts, err)
	}
	for uri, want := range map[string]string{
		"mongodb://u:p@h1,h2/shop?replicaSet=rs0": "shop",
		"mongodb+srv://cluster.example.net/":      "",
		"mongodb://h":                             "",
		"mongodb://u:p%2F@h/app":                  "app",
	} {
		if got := uriDatabase(uri); got != want {
			t.Errorf("%s: %q", uri, got)
		}
	}
}

func TestFormatDouble(t *testing.T) {
	for in, want := range map[float64]string{
		1: "1", 1.5: "1.5", 1234567: "1234567", 1e21: "1e+21", 0.0000001: "1e-07", -0.25: "-0.25",
	} {
		if got := formatDouble(in); got != want {
			t.Errorf("%v: %s", in, got)
		}
	}
}

func TestExtendedJSONRoundTrip(t *testing.T) {
	in := `{"a": NumberLong(5), "b": 1.0, "c": NumberDecimal("1.50"), "d": ISODate("2024-05-01T10:00:00.000Z"),
		"e": ObjectId("665f1c2a9b1e8a3d4c5b6a79"), "f": BinData(3, "AQID"), "g": /x/i, "h": Timestamp({t: 1, i: 2}),
		"i": MinKey(), "j": MaxKey(), "k": undefined, "l": Code("x()"), "m": new Date(-62198755200001), "n": NaN, "o": [1, "s", null, true]}`
	doc := mustParse(t, in)
	raw, err := bson.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	json := JSONDocument(raw)
	if !strings.Contains(json, `"a": {"$numberLong": "5"}`) || !strings.Contains(json, `"b": 1.0`) || !strings.Contains(json, `"d": {"$date": "2024-05-01T10:00:00.000Z"}`) {
		t.Errorf("json %s", json)
	}
	back := mustParse(t, json)
	if shellText(t, back) != shellText(t, doc) {
		t.Errorf("round trip\n%s\n%s", shellText(t, back), shellText(t, doc))
	}
}
