package transfer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/textcodec"
)

func TestCSVWithQuotesAndLineBreaks(t *testing.T) {
	text := "id;name;note\r\n1;\"Silva; Ana\";\"line 1\nline \"\"2\"\"\"\r\n2;Bruno;\n"
	if d := detectDelimiter(text); d != ';' {
		t.Errorf("delimiter %q", d)
	}
	rows := parseCSV(text, ';')
	if len(rows) != 3 {
		t.Fatalf("%q", rows)
	}
	if want := []string{"1", "Silva; Ana", "line 1\nline \"2\""}; !reflect.DeepEqual(rows[1], want) {
		t.Errorf("%q", rows[1])
	}
	if want := []string{"2", "Bruno", ""}; !reflect.DeepEqual(rows[2], want) {
		t.Errorf("%q", rows[2])
	}
	// Blank lines are skipped; the last record needs no line break.
	if rows := parseCSV("a,b\n\n1,2", ','); !reflect.DeepEqual(rows, [][]string{{"a", "b"}, {"1", "2"}}) {
		t.Errorf("%q", rows)
	}
	if d := detectDelimiter("a\tb|c\n1\t2\n"); d != '\t' {
		t.Errorf("delimiter %q", d)
	}
}

// Decoding is textcodec.Decode (shared with read_sql_file).
func TestDecodesWindows1252AndBOM(t *testing.T) {
	if text, _ := textcodec.Decode([]byte{0xEF, 0xBB, 0xBF, 'a'}); text != "a" {
		t.Error(text)
	}
	text, enc := textcodec.Decode([]byte{'S', 0xE3, 'o', ' ', 0x80})
	if text != "São €" || enc != "Windows-1252" {
		t.Error(text, enc)
	}
}

func TestNumbersAndDatesFromSpreadsheets(t *testing.T) {
	for in, want := range map[string]string{"1.234,56": "1234.56", "1,234.56": "1234.56", "12,5": "12.5", " 7 ": "7"} {
		if got, ok := number(in); !ok || got != want {
			t.Errorf("number(%q) = %q, %v", in, got, ok)
		}
	}
	if _, ok := number("abc"); ok {
		t.Error("abc")
	}
	for in, want := range map[string]string{
		"31/12/2024":           "2024-12-31",
		"1/2/2024 08:30":       "2024-02-01 08:30:00",
		"2024-02-29T13:45:10Z": "2024-02-29 13:45:10",
	} {
		if got, ok := temporal(in); !ok || got != want {
			t.Errorf("temporal(%q) = %q, %v", in, got, ok)
		}
	}
	if _, ok := temporal("12/2024"); ok {
		t.Error("12/2024")
	}
	if got := convert(model.KindNumber, sp("  ")); got != nil {
		t.Error(*got)
	}
	if got := convert(model.KindNumber, sp("1.234,5")); got == nil || *got != "1234.5" {
		t.Error(got)
	}
}

func TestInfersColumnTypes(t *testing.T) {
	rows := func(vals ...string) []model.Row {
		out := make([]model.Row, len(vals))
		for i, v := range vals {
			out[i] = model.Row{sp(v)}
		}
		return out
	}
	cases := []struct {
		rows []model.Row
		want Inferred
	}{
		{rows("1", "22", ""), InferredInteger},
		{rows("1", "2,5"), InferredDecimal},
		{rows("01310", "22"), InferredText},
		{rows("31/12/2024", "2024-01-01 10:00"), InferredTimestamp},
		{rows("true", "false"), InferredBoolean},
		{rows("x", "1"), InferredText},
		{rows(), InferredText},
	}
	for _, c := range cases {
		if got := infer(c.rows, 0); got != c.want {
			t.Errorf("%q: %s, want %s", texts(c.rows), got, c.want)
		}
	}
}

func TestJSONArraysAndLines(t *testing.T) {
	cols, rows, err := parseJSON(`[{"a": 1, "b": "x"}, {"b": null, "c": [1]}]`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cols, []string{"a", "b", "c"}) {
		t.Errorf("%q", cols)
	}
	if got := texts(rows[1:]); !reflect.DeepEqual(got, [][]string{{"<NULL>", "<NULL>", "[1]"}}) {
		t.Errorf("%q", got)
	}
	cols, rows, err = parseJSON("{\"a\": true}\n\n{\"a\": false}\n")
	if err != nil || !reflect.DeepEqual(cols, []string{"a"}) || len(rows) != 2 {
		t.Errorf("%q %d %v", cols, len(rows), err)
	}
}

func TestJSONNumbersKeepEveryDigit(t *testing.T) {
	_, rows, err := parseJSON(`[{"a": 123456789012345678901234567890, "b": 1.50, "c": -1e5, ` +
		`"d": "x\ny", "e": {"k": [1, true]}, "f": false}]`)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"123456789012345678901234567890", "1.50", "-1e5", "x\ny", `{"k":[1,true]}`, "false"}}
	if got := texts(rows); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	for _, bad := range []string{"[1]", "{\"a\": 1}\n[2]"} {
		_, _, err := parseJSON(bad)
		if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid || e.Message != notAnObject {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for bad, prefix := range map[string]string{
		`[{"a": 1}`:          "The JSON file is not valid: ",
		`[{"a": 1}] x`:       "The JSON file is not valid: ",
		"{\"a\": 1}\n{\"a\"": "Line 2 is not valid JSON: ",
	} {
		_, _, err := parseJSON(bad)
		if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid || !strings.HasPrefix(e.Message, prefix) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	// The last of repeated keys wins.
	cols, rows, err := parseJSON(`[{"a": 1, "a": 2}]`)
	if err != nil || len(cols) != 1 || *rows[0][0] != "2" {
		t.Errorf("%q %q %v", cols, texts(rows), err)
	}
}

func TestHeaderDetection(t *testing.T) {
	if !looksLikeHeader([]string{"id", "name"}) {
		t.Error("id, name")
	}
	if looksLikeHeader([]string{"1", "Ana"}) {
		t.Error("1, Ana")
	}
	if looksLikeHeader([]string{"a", "a"}) {
		t.Error("a, a")
	}
	if looksLikeHeader([]string{"a", " "}) {
		t.Error("blank")
	}
}

func writeFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPreviewShapesForTheInterface(t *testing.T) {
	// Windows-1252, `;`, a header and a short row.
	path := writeFile(t, "people.txt", []byte("id;nome;obs\r\n1;Jo\xe3o;x\r\n02;Ana\r\n"))
	p, err := PreviewFile(path, ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	want := `{"format":"csv","encoding":"Windows-1252","delimiter":";","header":true,` +
		`"columns":["id","nome","obs"],"rows":[["1","João","x"],["02","Ana",null]],` +
		`"totalRows":2,"inferred":["text","text","text"],"maxLengths":[2,4,1]}`
	if string(b) != want {
		t.Errorf("\n got %s\nwant %s", b, want)
	}

	// A blank name is no header; told there is one, the blank is named.
	path = writeFile(t, "blank.csv", []byte("id,nome,\n1,Ana,x\n"))
	if p, err = PreviewFile(path, ReadOptions{}); err != nil || p.Header || p.Columns[0] != "column_1" {
		t.Errorf("%+v %v", p, err)
	}
	yes := true
	p, err = PreviewFile(path, ReadOptions{Header: &yes})
	if err != nil || !reflect.DeepEqual(p.Columns, []string{"id", "nome", "column_3"}) || p.TotalRows != 1 ||
		!reflect.DeepEqual(p.Inferred, []Inferred{InferredInteger, InferredText, InferredText}) {
		t.Errorf("%+v %v", p, err)
	}

	// The options override detection.
	no, comma := false, ","
	path = writeFile(t, "people.csv", []byte("id;nome;obs\r\n1;Jo\xe3o;x\r\n02;Ana\r\n"))
	p, err = PreviewFile(path, ReadOptions{Delimiter: &comma, Header: &no})
	if err != nil || p.Header || p.Delimiter != "," || len(p.Columns) != 1 || p.TotalRows != 3 {
		t.Errorf("%+v %v", p, err)
	}
	var opts ReadOptions
	if err := json.Unmarshal([]byte(`{"delimiter": null, "header": null}`), &opts); err != nil || opts.Delimiter != nil || opts.Header != nil {
		t.Errorf("%+v %v", opts, err)
	}
	bad := "ab"
	if _, err := PreviewFile(path, ReadOptions{Delimiter: &bad}); apperr.From(err).Kind != apperr.Invalid {
		t.Errorf("%v", err)
	}

	// An empty JSON array still has lists, not nulls.
	p, err = PreviewFile(writeFile(t, "empty.json", []byte("[]")), ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(p)
	want = `{"format":"json","encoding":"UTF-8","delimiter":",","header":true,"columns":[],"rows":[],` +
		`"totalRows":0,"inferred":[],"maxLengths":[]}`
	if string(b) != want {
		t.Errorf("\n got %s\nwant %s", b, want)
	}

	if _, err := PreviewFile(filepath.Join(t.TempDir(), "missing.csv"), ReadOptions{}); apperr.From(err).Kind != apperr.Internal {
		t.Errorf("%v", err)
	}
}

func TestImportMatchesColumnsAndRollsBack(t *testing.T) {
	s := sqliteSession(t)
	mustRun(t, s, "CREATE TABLE people (id INTEGER PRIMARY KEY, full_name TEXT, born DATE, score NUMERIC)")
	mustRun(t, s, "INSERT INTO people VALUES (99, 'kept', NULL, NULL)")

	// Names match ignoring case, spaces, underscores and hyphens; values
	// are converted for the column's type; unknown columns are skipped.
	path := writeFile(t, "people.csv", []byte("ID;Full Name;born;Score;extra\n1;Ana;31/12/2024;1.234,5;x\n2;Bruno;;;\n"))
	var reports []Progress
	summary, err := Import(bg, s, ImportRequest{JobID: "job-1", Path: path, Schema: "main", Table: "people"},
		func(p Progress) { reports = append(reports, p) })
	if err != nil {
		t.Fatal(err)
	}
	if summary.Rows != 2 || !reflect.DeepEqual(summary.SkippedColumns, []string{"extra"}) {
		t.Errorf("%+v", summary)
	}
	if want := []Progress{{JobID: "job-1", Object: "people", Step: 1, Steps: 1, Rows: 2}}; !reflect.DeepEqual(reports, want) {
		t.Errorf("%+v", reports)
	}
	got := texts(mustRun(t, s, "SELECT id, full_name, born, score FROM people ORDER BY id"))
	want := [][]string{{"1", "Ana", "2024-12-31", "1234.5"}, {"2", "Bruno", "<NULL>", "<NULL>"}, {"99", "kept", "<NULL>", "<NULL>"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	if !s.TxState().Autocommit {
		t.Error("autocommit was not restored")
	}

	// A failing row undoes the whole import, the DELETE of replace included,
	// and the error names the rows of the file.
	path = writeFile(t, "dup.csv", []byte("id,full_name\n5,Eva\n1,Dup\n1,Dup\n"))
	_, err = Import(bg, s, ImportRequest{Path: path, Schema: "main", Table: "people", Replace: true}, nil)
	e := apperr.From(err)
	if e == nil || !strings.HasPrefix(e.Message, "Rows 2–4 of the file: ") {
		t.Fatalf("%v", err)
	}
	if got := texts(mustRun(t, s, "SELECT count(*) FROM people")); got[0][0] != "3" {
		t.Errorf("%q rows after a failed import", got)
	}

	path = writeFile(t, "none.json", []byte(`[{"x": 1}]`))
	_, err = Import(bg, s, ImportRequest{Path: path, Schema: "main", Table: "people"}, nil)
	if e := apperr.From(err); e == nil || e.Message != "No column of the file matches a column of people. The file has: x." {
		t.Errorf("%v", err)
	}
	_, err = Import(bg, s, ImportRequest{Path: path, Schema: "main", Table: "nobody"}, nil)
	if e := apperr.From(err); e == nil || e.Kind != apperr.NotFound || e.Message != "main.nobody was not found." {
		t.Errorf("%v", err)
	}
}

func TestImportStopsWhenCancelled(t *testing.T) {
	s := sqliteSession(t)
	mustRun(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY)")
	var content strings.Builder
	content.WriteString("id\n")
	for i := range 1000 {
		content.WriteString(itoa(i + 1))
		content.WriteByte('\n')
	}
	path := writeFile(t, "ids.csv", []byte(content.String()))
	var jobs Jobs
	ctx := jobs.Start(bg, "job", s)
	defer jobs.Finish("job")
	_, err := Import(ctx, s, ImportRequest{JobID: "job", Path: path, Schema: "main", Table: "t"}, func(p Progress) {
		if p.Rows == 200 {
			if got, ok := jobs.Cancel("job"); !ok || got != s {
				t.Error("cancel did not find the job")
			}
		}
	})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Cancelled {
		t.Fatalf("%v", err)
	}
	if got := texts(mustRun(t, s, "SELECT count(*) FROM t")); got[0][0] != "0" {
		t.Errorf("%q rows after a cancelled import", got)
	}
	if !s.TxState().Autocommit {
		t.Error("autocommit was not restored")
	}
}
