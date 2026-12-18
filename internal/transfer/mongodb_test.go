package transfer

// Export and import against a real MongoDB server (LQ_MONGODB_HOST,
// LQ_MONGODB_PORT, LQ_MONGODB_USER, LQ_MONGODB_PASSWORD). Works in a
// database lq_transfer_<time> that it drops at the end.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/model"
)

func mongoTarget(t *testing.T) *mongodb.Session {
	t.Helper()
	host := os.Getenv("LQ_MONGODB_HOST")
	if host == "" {
		t.Skip("LQ_MONGODB_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Engine = model.MongoDB
	p.Host = host
	p.Port = 27017
	if n, err := strconv.ParseUint(os.Getenv("LQ_MONGODB_PORT"), 10, 16); err == nil {
		p.Port = uint16(n)
	}
	p.SslMode = model.SslDisable
	p.User = os.Getenv("LQ_MONGODB_USER")
	p.Database = "lq_transfer_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	var pw *string
	if v := os.Getenv("LQ_MONGODB_PASSWORD"); v != "" {
		pw = &v
	}
	s, err := mongodb.Connect(context.Background(), p, pw)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Execute(context.Background(), model.ExecRequest{SQL: "db.dropDatabase()"})
		_ = s.Close()
	})
	return s
}

func mongoRun(t *testing.T, s *mongodb.Session, cmd string) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: cmd})
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return r
}

func TestMongoExportImport(t *testing.T) {
	s := mongoTarget(t)
	db := *s.CurrentSchema()
	mongoRun(t, s, `db.items.insertMany([
		{_id: 1, name: "pen", price: NumberDecimal("1.50"), at: ISODate("2024-05-01T10:00:00Z"), tags: ["a", "b"]},
		{_id: 2, name: "book", n: NumberLong("9007199254740993"), sub: {x: 1.0}},
		{_id: ObjectId("665f1c2a9b1e8a3d4c5b6a79"), name: "mug", u: UUID("0123456789abcdef0123456789abcdef")}
	])`)
	mongoRun(t, s, `db.items.createIndex({name: 1}, {unique: true})`)
	mongoRun(t, s, `db.createView("cheap", "items", [{$match: {price: {$lt: NumberDecimal("5")}}}])`)
	dir := t.TempDir()
	ctx := context.Background()

	// A mongosh script runs back and recreates everything.
	script := filepath.Join(dir, "dump.js")
	sum, err := Export(ctx, s, ExportRequest{Schema: db, Format: FormatSQL, Content: ContentAll, Path: script, Source: "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Objects != 2 || sum.Rows != 3 {
		t.Errorf("summary %+v", sum)
	}
	text, _ := os.ReadFile(script)
	want := mongoRun(t, s, `db.items.find().sort({name: 1})`)
	mongoRun(t, s, `db.items.drop()`)
	mongoRun(t, s, `db.cheap.drop()`)
	for _, line := range splitScript(string(text)) {
		mongoRun(t, s, line)
	}
	got := mongoRun(t, s, `db.items.find().sort({name: 1})`)
	if rowsText(got) != rowsText(want) {
		t.Errorf("script round trip\n%s\nwant\n%s\nscript:\n%s", rowsText(got), rowsText(want), text)
	}
	if r := mongoRun(t, s, `db.items.getIndexes()`); len(r.Rows) != 2 {
		t.Errorf("indexes %d", len(r.Rows))
	}
	if r := mongoRun(t, s, `db.cheap.find()`); len(r.Rows) != 1 {
		t.Errorf("view %d rows", len(r.Rows))
	}

	// Extended JSON keeps every type.
	file := filepath.Join(dir, "items.json")
	items := []model.DbObject{{Name: "items", Kind: "collection"}}
	if _, err := Export(ctx, s, ExportRequest{Schema: db, Objects: &items, Format: FormatJSON, Content: ContentData, Path: file}, nil); err != nil {
		t.Fatal(err)
	}
	json, _ := os.ReadFile(file)
	if !strings.Contains(string(json), `{"$numberDecimal": "1.50"}`) || !strings.Contains(string(json), `{"$numberLong": "9007199254740993"}`) ||
		!strings.Contains(string(json), `"sub": {"x": 1.0}`) {
		t.Errorf("json %s", json)
	}
	if _, err := Import(ctx, s, ImportRequest{Path: file, Schema: db, Table: "items", Replace: true}, nil); err != nil {
		t.Fatal(err)
	}
	if got := mongoRun(t, s, `db.items.find().sort({name: 1})`); rowsText(got) != rowsText(want) {
		t.Errorf("json round trip\n%s\nwant\n%s", rowsText(got), rowsText(want))
	}

	// CSV: a column per field; values come back typed.
	csvFile := filepath.Join(dir, "items.csv")
	if _, err := Export(ctx, s, ExportRequest{Schema: db, Objects: &items, Format: FormatCSV, Content: ContentData, Path: csvFile}, nil); err != nil {
		t.Fatal(err)
	}
	csv, _ := os.ReadFile(csvFile)
	if !strings.HasPrefix(string(csv), "_id,name,price,at,tags,n,sub,u\n") {
		t.Errorf("csv %s", csv)
	}
	if err := os.WriteFile(csvFile, []byte("name;qty;price;when;ok\nA;1;1,5;31/12/2024;true\nB;2;3;15/01/2025;false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sumImp, err := Import(ctx, s, ImportRequest{Path: csvFile, Schema: db, Table: "fromcsv"}, nil)
	if err != nil || sumImp.Rows != 2 {
		t.Fatalf("%+v %v", sumImp, err)
	}
	r := mongoRun(t, s, `db.fromcsv.find({qty: {$type: "int"}, price: {$type: "double"}, when: {$type: "date"}, ok: {$type: "bool"}}, {_id: 0}).sort({name: 1})`)
	if rowsText(r) != "A|1|1.5|2024-12-31T00:00:00.000Z|true\nB|2|3|2025-01-15T00:00:00.000Z|false" {
		t.Errorf("csv import\n%s", rowsText(r))
	}
}

// splitScript splits a script the way the editor does for MongoDB: a
// command per line, longer when brackets are open.
func splitScript(text string) []string {
	var out []string
	var cur strings.Builder
	depth := 0
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if depth == 0 && (t == "" || strings.HasPrefix(t, "//")) {
			continue
		}
		cur.WriteString(line + "\n")
		for _, c := range line {
			switch c {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				depth--
			}
		}
		if depth == 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	return out
}

func rowsText(r *model.ExecResult) string {
	var lines []string
	for _, row := range r.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			if v != nil {
				cells[i] = *v
			}
		}
		lines = append(lines, strings.Join(cells, "|"))
	}
	return strings.Join(lines, "\n")
}
