package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func col(name string) model.ColumnInfo {
	return model.ColumnInfo{Name: name, TypeName: "text", Kind: model.KindText}
}

func TestValuesAreCutWithTheirLength(t *testing.T) {
	if cutValue("abc") != "abc" {
		t.Fatal(cutValue("abc"))
	}
	long := strings.Repeat("é", 1500)
	cut := cutValue(long)
	if !strings.HasPrefix(cut, strings.Repeat("é", 1000)) || !strings.HasSuffix(cut, "… (1500 chars)") {
		t.Fatalf("%q", cut[len(cut)-30:])
	}
	if strings.HasPrefix(cut, strings.Repeat("é", 1001)) {
		t.Fatal("kept too much")
	}
}

func TestTableIsOneLinePerRow(t *testing.T) {
	rows := []model.Row{
		{model.Str("1"), model.Str("a|b\nc")},
		{model.Str("2"), nil},
	}
	text, kept := table([]model.ColumnInfo{col("id"), col("name")}, rows, textCap)
	if want := "| id | name |\n| --- | --- |\n| 1 | a\\|b\\nc |\n| 2 | NULL |\n"; text != want {
		t.Fatalf("%q", text)
	}
	if len(kept) != 2 {
		t.Fatal(kept)
	}
}

func TestTableStopsAtTheBudget(t *testing.T) {
	rows := []model.Row{}
	for i := range 1000 {
		rows = append(rows, model.Row{model.Str(fmt.Sprintf("%0100d", i))})
	}
	text, kept := table([]model.ColumnInfo{col("v")}, rows, 5_000)
	if len(text) > 5_000 {
		t.Fatal(len(text))
	}
	if len(kept) >= 1000 || len(kept) == 0 {
		t.Fatal(len(kept))
	}
	if n := strings.Count(text, "\n"); n != len(kept)+2 {
		t.Fatal(n)
	}
}

func TestErrorsShowCodeAndPosition(t *testing.T) {
	e := apperr.New(apperr.Database, `syntax error at or near "frm"`)
	e.Code = "42601"
	pos := 16
	e.Position = &pos
	sql := "select *\n  from frm users"
	if got := errorText(e, &sql); got != "Error 42601: syntax error at or near \"frm\"\nAt line 2, column 8, near: frm users" {
		t.Fatalf("%q", got)
	}
	e = apperr.New(apperr.Cancelled, "The client cancelled the call.")
	e.Detail = "d"
	e.Hint = "h"
	if got := errorText(e, nil); got != "Cancelled: The client cancelled the call.\nDetail: d\nHint: h" {
		t.Fatalf("%q", got)
	}
	if got := errorText(apperr.New(apperr.Connection, "gone"), nil); got != "Connection error: gone" {
		t.Fatalf("%q", got)
	}
	if got := errorText(apperr.New(apperr.Invalid, "bad"), nil); got != "bad" {
		t.Fatalf("%q", got)
	}
}

func TestPlural(t *testing.T) {
	cases := map[string]string{
		plural(1, "row"):         "1 row",
		plural(3, "row"):         "3 rows",
		plural(0, "match"):       "0 matches",
		plural(2, "schema"):      "2 schemas",
		plural(2, "more object"): "2 more objects",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("%s != %s", got, want)
		}
	}
}

func TestAppendsReadsAndClears(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested")
	entry := func(i uint64) AuditEntry {
		rows := i
		return AuditEntry{
			At:             fmt.Sprintf("2026-10-20T10:00:0%dZ", i),
			Client:         "test 1.0",
			Tool:           "query",
			ConnectionID:   model.Str("c1"),
			ConnectionName: model.Str("Local"),
			Detail:         model.Str(fmt.Sprintf("select %d", i)),
			OK:             true,
			Rows:           &rows,
			ElapsedMs:      3,
		}
	}
	for i := range uint64(3) {
		appendAudit(dir, entry(i))
	}
	got, err := ReadRecent(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []AuditEntry{entry(2), entry(1)}) {
		t.Fatalf("%+v", got)
	}
	// The JSON is the AiActivity type of the app.
	data, _ := os.ReadFile(LogPath(dir))
	first := strings.SplitN(string(data), "\n", 2)[0]
	want := `{"at":"2026-10-20T10:00:00Z","client":"test 1.0","tool":"query","connectionId":"c1","connectionName":"Local","detail":"select 0","ok":true,"rows":0,"error":null,"elapsedMs":3}`
	if first != want {
		t.Fatalf("%s", first)
	}
	if err := ClearActivity(dir); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadRecent(dir, 10); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	if err := ClearActivity(dir); err != nil {
		t.Fatal(err)
	}
}

func TestAuditLogIsTrimmed(t *testing.T) {
	dir := t.TempDir()
	path := LogPath(dir)
	line := strings.Repeat("x", 1023) + "\n"
	if err := os.WriteFile(path, []byte(strings.Repeat(line, auditMaxBytes/1024+10)), 0o644); err != nil {
		t.Fatal(err)
	}
	appendAudit(dir, AuditEntry{At: "now", Client: "c", Tool: "query", OK: true})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > auditMaxBytes/2+10_000 {
		t.Fatalf("not trimmed: %d", info.Size())
	}
	got, _ := ReadRecent(dir, 5)
	if len(got) != 1 || got[0].At != "now" {
		t.Fatalf("%+v", got)
	}
}
