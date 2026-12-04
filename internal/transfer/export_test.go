package transfer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func itoa(i int) string { return strconv.Itoa(i) }

// bom is U+FEFF in UTF-8, spelled as bytes so no editor turns it into an
// invisible character.
const bom = "\xEF\xBB\xBF"

func TestCSVQuotesOnlyWhenNeeded(t *testing.T) {
	cases := []struct {
		v    string
		d    rune
		want string
	}{
		{"plain", ',', "plain"},
		{"a,b", ',', `"a,b"`},
		{"a,b", ';', "a,b"},
		{"say \"hi\"\nbye", ';', "\"say \"\"hi\"\"\nbye\""},
	}
	for _, c := range cases {
		if got := csvField(c.v, c.d); got != c.want {
			t.Errorf("%q: %q", c.v, got)
		}
	}
}

func TestJSONKeepsTypes(t *testing.T) {
	cases := []struct {
		kind model.ValueKind
		v    *string
		want string
	}{
		{model.KindNumber, sp("12.50"), "12.50"},
		{model.KindNumber, sp("NaN"), `"NaN"`},
		{model.KindNumber, sp("01"), `"01"`},
		{model.KindBool, sp("true"), "true"},
		{model.KindBool, sp("maybe"), `"maybe"`},
		{model.KindJSON, sp(`{"a": [1, 2]}`), `{"a":[1,2]}`},
		{model.KindJSON, sp(`{bad`), `"{bad"`},
		{model.KindText, nil, "null"},
		{model.KindText, sp("<a & \"b\">\n\x01"), `"<a & \"b\">\n\u0001"`},
	}
	for _, c := range cases {
		if got := jsonValue(c.kind, c.v); got != c.want {
			t.Errorf("%s: %s, want %s", c.kind, got, c.want)
		}
	}
}

func TestTerminatorsFollowTheDDL(t *testing.T) {
	if needsTerminator("CREATE TABLE t (a int);\n") {
		t.Error("semicolon")
	}
	if needsTerminator("CREATE PROCEDURE p AS SELECT 1\nGO\n") {
		t.Error("GO")
	}
	if needsTerminator("END;\n/\n") {
		t.Error("slash")
	}
	if !needsTerminator("CREATE VIEW v AS SELECT 1") {
		t.Error("view")
	}
	if got := fileName("a/b:c", "csv"); got != "a_b_c.csv" {
		t.Error(got)
	}
	if got := comment("a\r\nb\n"); got != "-- a\n-- b\n" {
		t.Errorf("%q", got)
	}
}

func TestRequestShapesFromTheInterface(t *testing.T) {
	var req ExportRequest
	err := json.Unmarshal([]byte(`{"jobId":"j","sessionId":"s","schema":"main","objects":null,`+
		`"format":"csv-excel","content":"data","path":"p","source":"x"}`), &req)
	if err != nil || req.Objects != nil || req.Format != FormatCSVExcel || req.Content != ContentData || req.JobID != "j" {
		t.Errorf("%+v %v", req, err)
	}
	err = json.Unmarshal([]byte(`{"objects":[{"name":"t","kind":"table"}],"format":"sql","content":"all"}`), &req)
	if err != nil || req.Objects == nil || (*req.Objects)[0].Name != "t" {
		t.Errorf("%+v %v", req, err)
	}
	if err := json.Unmarshal([]byte(`{"format":"xml"}`), &req); err == nil {
		t.Error("unknown format accepted")
	}
	var imp ImportRequest
	err = json.Unmarshal([]byte(`{"jobId":"j","sessionId":"s","path":"p","options":{"delimiter":";","header":true},`+
		`"schema":"main","table":"t","replace":true}`), &imp)
	if err != nil || *imp.Options.Delimiter != ";" || !*imp.Options.Header || !imp.Replace || imp.Table != "t" {
		t.Errorf("%+v %v", imp, err)
	}
	b, _ := json.Marshal(newExportSummary())
	if string(b) != `{"objects":0,"rows":0,"files":[],"warnings":[]}` {
		t.Error(string(b))
	}
	b, _ = json.Marshal(ImportSummary{Rows: 1, SkippedColumns: []string{}})
	if string(b) != `{"rows":1,"skippedColumns":[]}` {
		t.Error(string(b))
	}
	b, _ = json.Marshal(Progress{JobID: "j", Object: "t", Step: 1, Steps: 2, Rows: 3})
	if string(b) != `{"jobId":"j","object":"t","step":1,"steps":2,"rows":3}` {
		t.Error(string(b))
	}
}

func TestSchemaExportsAndProgress(t *testing.T) {
	s := sqliteSession(t)
	mustRun(t, s, "CREATE TABLE parent (id INTEGER PRIMARY KEY, name TEXT)")
	mustRun(t, s, "CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER REFERENCES parent(id), \"a:b\" TEXT)")
	mustRun(t, s, "CREATE VIEW v AS SELECT name FROM parent")
	mustRun(t, s, "INSERT INTO parent VALUES (1, 'Ana'), (2, 'it''s, \"x\"')")
	mustRun(t, s, "INSERT INTO child VALUES (10, 1, 'é')")
	dir := t.TempDir()

	// The whole schema as CSV: one file per table, parents first.
	var reports []Progress
	summary, err := Export(bg, s, ExportRequest{JobID: "j", Schema: "main", Format: FormatCSVExcel,
		Content: ContentAll, Path: filepath.Join(dir, "csv")}, func(p Progress) { reports = append(reports, p) })
	if err != nil {
		t.Fatal(err)
	}
	if summary.Objects != 2 || summary.Rows != 3 || len(summary.Files) != 2 ||
		filepath.Base(summary.Files[0]) != "parent.csv" || filepath.Base(summary.Files[1]) != "child.csv" {
		t.Errorf("%+v", summary)
	}
	want := []Progress{{"j", "parent", 1, 2, 2}, {"j", "child", 2, 2, 1}}
	if !reflect.DeepEqual(reports, want) {
		t.Errorf("%+v", reports)
	}
	b, _ := os.ReadFile(summary.Files[0])
	if string(b) != bom+"id;name\r\n1;Ana\r\n2;\"it's, \"\"x\"\"\"\r\n" {
		t.Errorf("%q", b)
	}

	// A view picked alone exports its rows to the file given.
	path := filepath.Join(dir, "v.json")
	objects := []model.DbObject{{Name: "v", Kind: "view"}}
	summary, err = Export(bg, s, ExportRequest{Schema: "main", Objects: &objects, Format: FormatJSON,
		Content: ContentAll, Path: path}, nil)
	if err != nil || summary.Files[0] != path {
		t.Fatalf("%+v %v", summary, err)
	}
	b, _ = os.ReadFile(path)
	if string(b) != "[\n  {\"name\": \"Ana\"},\n  {\"name\": \"it's, \\\"x\\\"\"}\n]\n" {
		t.Errorf("%q", b)
	}

	// Structure only scripts every object, in creation order.
	path = filepath.Join(dir, "schema.sql")
	summary, err = Export(bg, s, ExportRequest{Schema: "main", Format: FormatSQL, Content: ContentStructure,
		Path: path, Source: "LowQuery test\nSource: x"}, nil)
	if err != nil || summary.Objects != 3 || summary.Rows != 0 {
		t.Fatalf("%+v %v", summary, err)
	}
	b, _ = os.ReadFile(path)
	script := string(b)
	if !strings.HasPrefix(script, "-- LowQuery test\n-- Source: x\n\n-- table parent\n") ||
		strings.Index(script, "-- table child") > strings.Index(script, "-- view v") ||
		strings.Contains(script, "INSERT") {
		t.Errorf("%s", script)
	}
	if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
		t.Error("the .part file was left")
	}

	// Nothing to export.
	objects = []model.DbObject{{Name: "x", Kind: "index"}}
	_, err = Export(bg, s, ExportRequest{Schema: "main", Objects: &objects, Format: FormatCSV, Path: filepath.Join(dir, "none")}, nil)
	if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid || e.Message != "There are no tables to export." {
		t.Errorf("%v", err)
	}
}

func TestCancelledExportLeavesNoFile(t *testing.T) {
	s := sqliteSession(t)
	mustRun(t, s, "CREATE TABLE big (id INTEGER PRIMARY KEY, v TEXT)")
	mustRun(t, s, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 5000) "+
		"INSERT INTO big SELECT x, 'value ' || x FROM c")
	dir := t.TempDir()
	for _, format := range []ExportFormat{FormatSQL, FormatCSV} {
		var jobs Jobs
		ctx := jobs.Start(bg, "job", s)
		path := filepath.Join(dir, "big."+string(format))
		objects := []model.DbObject{{Name: "big", Kind: "table"}}
		_, err := Export(ctx, s, ExportRequest{JobID: "job", Schema: "main", Objects: &objects, Format: format,
			Content: ContentData, Path: path}, func(p Progress) {
			if p.Rows > 0 {
				jobs.Cancel("job")
			}
		})
		jobs.Finish("job")
		if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
			t.Fatalf("%s: %v", format, err)
		}
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Errorf("%s: files left: %v", format, entries)
		}
		// The session is still usable.
		mustRun(t, s, "SELECT count(*) FROM big")
	}
}

func TestJobs(t *testing.T) {
	var jobs Jobs
	if _, ok := jobs.Cancel("none"); ok {
		t.Error("unknown job cancelled")
	}
	s := sqliteSession(t)
	ctx := jobs.Start(bg, "a", s)
	if got, ok := jobs.Cancel("a"); !ok || got != s {
		t.Error("session not returned")
	}
	if ctx.Err() == nil {
		t.Error("context not cancelled")
	}
	jobs.Finish("a")
	if _, ok := jobs.Cancel("a"); ok {
		t.Error("finished job still listed")
	}
	ctx = jobs.Start(bg, "b", s)
	jobs.Finish("b")
	if ctx.Err() == nil {
		t.Error("finish did not release the context")
	}
}
