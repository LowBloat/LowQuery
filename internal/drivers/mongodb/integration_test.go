package mongodb

// Tests against a real server. They only run with LQ_MONGODB_HOST set (and
// optionally LQ_MONGODB_PORT, default 27017, LQ_MONGODB_USER and
// LQ_MONGODB_PASSWORD), or with LQ_MONGODB_URI. They work in a database
// named lq_test_<time> that they drop at the end. Saving grid edits in a
// transaction needs a replica set; on a standalone server the test checks
// the writes run one by one.

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func mongoProfile(t *testing.T) (model.ConnectionProfile, *string) {
	t.Helper()
	host, uri := os.Getenv("LQ_MONGODB_HOST"), os.Getenv("LQ_MONGODB_URI")
	if host == "" && uri == "" {
		t.Skip("LQ_MONGODB_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Name = "test"
	p.Engine = model.MongoDB
	p.Host = host
	p.Port = defaultPort
	p.ConnectString = uri
	if port, err := strconv.ParseUint(os.Getenv("LQ_MONGODB_PORT"), 10, 16); err == nil {
		p.Port = uint16(port)
	}
	p.SslMode = model.SslDisable
	p.User = os.Getenv("LQ_MONGODB_USER")
	p.Database = "lq_test_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	var password *string
	if pw := os.Getenv("LQ_MONGODB_PASSWORD"); pw != "" {
		password = &pw
	}
	return p, password
}

func mongoSession(t *testing.T) *Session {
	t.Helper()
	p, password := mongoProfile(t)
	s, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Execute(context.Background(), model.ExecRequest{SQL: "db.dropDatabase()"})
		_ = s.Close()
	})
	return s
}

func run(t *testing.T, s *Session, cmd string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: cmd, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return r
}

func names(r *model.ExecResult) []string {
	out := make([]string, len(r.Columns))
	for i, c := range r.Columns {
		out[i] = c.Name
	}
	return out
}

func texts(row model.Row) []string {
	out := make([]string, len(row))
	for i, v := range row {
		if v == nil {
			out[i] = "<nil>"
		} else {
			out[i] = *v
		}
	}
	return out
}

func TestIntegrationQueries(t *testing.T) {
	s := mongoSession(t)
	if !strings.HasPrefix(s.ServerVersion(), "MongoDB ") {
		t.Errorf("version %q", s.ServerVersion())
	}
	r := run(t, s, `db.items.insertMany([
		{_id: 1, name: "pen", price: NumberDecimal("1.50"), tags: ["office"], at: ISODate("2024-05-01T10:00:00Z")},
		{_id: 2, name: "book", price: NumberDecimal("12.00"), stock: NumberLong(5), dims: {w: 1.0, h: 2.5}},
		{_id: 3, name: "mug", qty: 3}
	])`, 0)
	if r.RowsAffected == nil || *r.RowsAffected != 3 || len(r.Rows) != 3 {
		t.Fatalf("insert: %+v", r)
	}

	r = run(t, s, `db.items.find({}).sort({_id: 1})`, 0)
	if got := strings.Join(names(r), ","); got != "_id,name,price,tags,at,stock,dims,qty" {
		t.Errorf("columns %s", got)
	}
	if got := texts(r.Rows[0]); strings.Join(got, "|") != `1|pen|1.50|["office"]|2024-05-01T10:00:00.000Z|<nil>|<nil>|<nil>` {
		t.Errorf("row 0 %v", got)
	}
	if got := *r.Rows[1][6]; got != `{"w": 1.0, "h": 2.5}` {
		t.Errorf("dims %s", got)
	}
	if r.Editable == nil || r.Editable.Key[0] != 0 || *r.Editable.Schema != *s.CurrentSchema() {
		t.Errorf("editable %+v %v", r.Editable, r.ReadOnlyReason)
	}
	if r.Columns[2].TypeName != "decimal" || r.Columns[2].Kind != model.KindNumber || r.Columns[4].Kind != model.KindTemporal {
		t.Errorf("types %+v", r.Columns)
	}

	// The server stops at the row limit.
	r = run(t, s, `db.items.find().sort({_id: 1})`, 2)
	if len(r.Rows) != 2 || !r.Truncated {
		t.Errorf("limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = run(t, s, `db.items.find().sort({_id: 1}).limit(2)`, 2)
	if len(r.Rows) != 2 || r.Truncated {
		t.Errorf("user limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = run(t, s, `db.items.aggregate([{$sort: {_id: -1}}, {$project: {name: 1}}])`, 1)
	if len(r.Rows) != 1 || !r.Truncated || *r.Rows[0][1] != "mug" || r.Editable != nil {
		t.Errorf("aggregate %+v", r)
	}
	r = run(t, s, `db.items.find({}, {name: {$toUpper: "$name"}})`, 0)
	if r.Editable != nil {
		t.Error("computed projection is editable")
	}

	r = run(t, s, `db.items.countDocuments({price: {$exists: true}})`, 0)
	if *r.Rows[0][0] != "2" {
		t.Errorf("count %v", texts(r.Rows[0]))
	}
	r = run(t, s, `db.items.find({qty: {$gt: 1}}).count()`, 0)
	if *r.Rows[0][0] != "1" {
		t.Errorf("cursor count %v", texts(r.Rows[0]))
	}
	r = run(t, s, `db.items.distinct("name")`, 0)
	if len(r.Rows) != 3 || r.Columns[0].Name != "name" {
		t.Errorf("distinct %+v", r)
	}

	r = run(t, s, `db.items.updateMany({price: {$exists: true}}, {$inc: {stock: 1}})`, 0)
	if *r.RowsAffected != 2 || !strings.Contains(r.Notices[0], "Matched 2 documents, modified 2") {
		t.Errorf("update %+v %v", r, r.Notices)
	}
	r = run(t, s, `db.items.updateOne({_id: 9}, {$set: {name: "new"}}, {upsert: true})`, 0)
	if len(r.Rows) != 1 || *r.Rows[0][0] != "9" {
		t.Errorf("upsert %+v", r)
	}
	r = run(t, s, `db.items.findOneAndUpdate({_id: 9}, {$set: {name: "newer"}}, {returnDocument: "after"})`, 0)
	if len(r.Rows) != 1 || *r.Rows[0][1] != "newer" {
		t.Errorf("findOneAndUpdate %+v", r)
	}
	r = run(t, s, `db.items.deleteOne({_id: 9})`, 0)
	if *r.RowsAffected != 1 {
		t.Errorf("delete %+v", r)
	}

	r = run(t, s, `db.items.createIndex({name: 1}, {unique: true})`, 0)
	if *r.Rows[0][0] != "name_1" {
		t.Errorf("createIndex %v", texts(r.Rows[0]))
	}
	r = run(t, s, `db.items.getIndexes()`, 0)
	if len(r.Rows) != 2 {
		t.Errorf("indexes %d", len(r.Rows))
	}
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: `db.items.insertOne({_id: 10, name: "pen"})`})
	if e := apperr.From(err); e == nil || !strings.HasPrefix(e.Code, "11000") {
		t.Errorf("duplicate key: %v", err)
	}

	r = run(t, s, `db.items.find({_id: 1}).explain()`, 0)
	if !slices.ContainsFunc(r.Rows, func(row model.Row) bool { return *row[0] == "queryPlanner" }) {
		t.Errorf("explain %v", r.Rows)
	}
	r = run(t, s, `db.runCommand({ping: 1})`, 0)
	if texts(r.Rows[0])[0] != "ok" {
		t.Errorf("runCommand %v", r.Rows)
	}
	r = run(t, s, `show collections`, 0)
	if len(r.Rows) != 1 || *r.Rows[0][0] != "items" {
		t.Errorf("show collections %v", r.Rows)
	}

	_, err = s.Execute(context.Background(), model.ExecRequest{SQL: `db.items.find({a: })`})
	if e := apperr.From(err); e == nil || e.Position == nil || *e.Position != 18 {
		t.Errorf("syntax error %+v", e)
	}
}

func TestIntegrationCatalog(t *testing.T) {
	s := mongoSession(t)
	db := *s.CurrentSchema()
	run(t, s, `db.createCollection("people", {validator: {$jsonSchema: {required: ["name"]}}})`, 0)
	run(t, s, `db.people.insertMany([{name: "Ann", age: 30}, {name: "Bob", email: "b@x"}])`, 0)
	run(t, s, `db.people.createIndex({email: 1}, {sparse: true})`, 0)
	run(t, s, `db.createView("adults", "people", [{$match: {age: {$gte: 18}}}])`, 0)

	schemas, err := s.ListSchemas(context.Background())
	if err != nil || !slices.Contains(schemas, db) {
		t.Fatalf("schemas %v %v", schemas, err)
	}
	objects, err := s.ListObjects(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects[0] != (model.DbObject{Name: "people", Kind: "collection"}) || objects[1] != (model.DbObject{Name: "adults", Kind: "view"}) {
		t.Errorf("objects %v", objects)
	}
	cols, err := s.ListColumns(context.Background(), db, "people")
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 4 || cols[0].Name != "_id" || !cols[0].PrimaryKey || cols[2].Name != "age" || !cols[2].Nullable || cols[1].Nullable {
		t.Errorf("columns %+v", cols)
	}
	ddl, err := s.ObjectDDL(context.Background(), db, "people", "collection")
	if err != nil {
		t.Fatal(err)
	}
	want := "use " + db + "\n" +
		`db.createCollection("people", {"validator": {"$jsonSchema": {"required": ["name"]}}})` + "\n" +
		`db.people.createIndex({"email": 1}, {"name": "email_1", "sparse": true})` + "\n"
	if ddl != want {
		t.Errorf("ddl\n%s\nwant\n%s", ddl, want)
	}
	ddl, err = s.ObjectDDL(context.Background(), db, "adults", "view")
	if err != nil || !strings.Contains(ddl, `db.createView("adults", "people", [{"$match": {"age": {"$gte": 18}}}])`) {
		t.Errorf("view ddl %s %v", ddl, err)
	}
	// The DDL runs back.
	run(t, s, `db.people.drop()`, 0)
	for _, line := range strings.Split(strings.TrimSpace(strings.Split(want, "\n")[1]+"\n"+strings.Split(want, "\n")[2]), "\n") {
		run(t, s, line, 0)
	}
	r := run(t, s, `db.adults.find()`, 0)
	if r.Editable != nil {
		t.Error("view is editable")
	}
}

func TestIntegrationEdits(t *testing.T) {
	s := mongoSession(t)
	run(t, s, `db.e.insertMany([{_id: ObjectId("665f1c2a9b1e8a3d4c5b6a79"), n: 1, s: "a", d: ISODate("2024-01-01T00:00:00Z"), o: {x: 1}}, {_id: "k2", n: 2, s: "b"}])`, 0)
	r := run(t, s, `db.e.find().sort({n: 1})`, 0)
	if r.Editable == nil {
		t.Fatalf("not editable: %v", *r.ReadOnlyReason)
	}
	col := func(name string) int { return slices.Index(names(r), name) }
	req := model.ApplyRequest{Target: *r.Editable, Changes: []model.RowChange{
		{Op: model.OpUpdate, Key: []*string{r.Rows[0][0]}, Values: []model.CellValue{
			{Column: col("n"), Value: model.Str("10")},
			{Column: col("s"), Value: model.Str("123")},
			{Column: col("d"), Value: model.Str("2025-02-03T04:05:06.007Z")},
			{Column: col("o"), Value: model.Str(`{"x": 2, "y": [NumberLong(3)]}`)},
		}},
		{Op: model.OpDelete, Key: []*string{r.Rows[1][0]}},
		{Op: model.OpInsert, Values: []model.CellValue{{Column: col("_id"), Value: model.Str(`"k3"`)}, {Column: col("n"), Value: model.Str("3")}}},
	}}
	res, err := s.ApplyChanges(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 1 || res.Deleted != 1 || res.Inserted != 1 {
		t.Errorf("%+v", res)
	}
	r = run(t, s, `db.e.find().sort({n: 1})`, 0)
	if len(r.Rows) != 2 {
		t.Fatalf("rows %v", r.Rows)
	}
	if got := strings.Join(texts(r.Rows[0]), "|"); got != `k3|3|<nil>|<nil>|<nil>` {
		t.Errorf("inserted %s", got)
	}
	if got := strings.Join(texts(r.Rows[1]), "|"); got != `ObjectId("665f1c2a9b1e8a3d4c5b6a79")|10|123|2025-02-03T04:05:06.007Z|{"x": 2, "y": [NumberLong(3)]}` {
		t.Errorf("updated %s", got)
	}
	r = run(t, s, `db.e.find({s: "123", n: 10, d: {$type: "date"}})`, 0)
	if len(r.Rows) != 1 {
		t.Error("types were not kept")
	}

	// A key that no longer matches undoes the save (replica sets) or stops
	// it (standalone).
	r = run(t, s, `db.e.find().sort({n: 1})`, 0)
	req = model.ApplyRequest{Target: *r.Editable, Changes: []model.RowChange{
		{Op: model.OpUpdate, Key: []*string{r.Rows[0][0]}, Values: []model.CellValue{{Column: 1, Value: model.Str("4")}}},
		{Op: model.OpDelete, Key: []*string{model.Str("missing")}},
	}}
	_, err = s.ApplyChanges(context.Background(), req)
	if err == nil {
		t.Fatal("missing key accepted")
	}
	r = run(t, s, `db.e.findOne({_id: "k3"})`, 0)
	hello := run(t, s, `db.hello()`, 0)
	replicaSet := slices.ContainsFunc(hello.Rows, func(row model.Row) bool { return *row[0] == "setName" })
	want := "4"
	if replicaSet {
		want = "3"
	}
	if got := *r.Rows[0][1]; got != want {
		t.Errorf("after failed save n = %s, want %s (replica set %v)", got, want, replicaSet)
	}
}

func TestIntegrationStreamAndCancel(t *testing.T) {
	s := mongoSession(t)
	run(t, s, `db.big.insertMany([`+strings.Repeat(`{a: 1}, `, 1200)+`{late: true}])`, 0)
	sink := make(chan drivers.StreamEvent, 100)
	var n uint64
	var err error
	go func() {
		n, err = s.Stream(context.Background(), `db.big.find()`, sink)
		close(sink)
	}()
	var columns []model.ColumnInfo
	rows := 0
	for ev := range sink {
		if ev.Columns != nil {
			columns = ev.Columns
		}
		rows += len(ev.Rows)
	}
	if err != nil || n != 1201 || rows != 1201 {
		t.Fatalf("stream %d %d %v", n, rows, err)
	}
	if got := len(columns); got != 3 || columns[2].Name != "late" {
		t.Errorf("columns %+v", columns)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(ctx, model.ExecRequest{SQL: `db.big.find({$where: "sleep(100) || true"})`})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if apperr.From(err).Kind != apperr.Cancelled {
			t.Errorf("cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not stop the query")
	}
	// The session still works.
	run(t, s, `db.big.estimatedDocumentCount()`, 0)
}

func TestIntegrationUse(t *testing.T) {
	s := mongoSession(t)
	first := *s.CurrentSchema()
	r := run(t, s, `use lq_other_test`, 0)
	if *s.CurrentSchema() != "lq_other_test" || r.Notices[0] != "switched to db lq_other_test" {
		t.Errorf("use %v", r.Notices)
	}
	r = run(t, s, `db.getName()`, 0)
	if *r.Rows[0][0] != "lq_other_test" {
		t.Errorf("getName %v", texts(r.Rows[0]))
	}
	run(t, s, `use `+first, 0)
	r = run(t, s, `db.getSiblingDB("lq_other_test").getName()`, 0)
	if *r.Rows[0][0] != "lq_other_test" {
		t.Errorf("getSiblingDB %v", texts(r.Rows[0]))
	}
}
