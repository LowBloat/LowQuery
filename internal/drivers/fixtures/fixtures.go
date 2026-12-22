// Package fixtures runs the SQL the interface writes against a real
// database, from the JSON fixtures the frontend tests keep in step with the
// code that writes it:
//
//   - src/lib/view.fixtures.json: grid sort and filter on a result that hit
//     the row limit (src/lib/view.ts).
//   - src/lib/sql/ddl.fixtures.json: tree menus and the table designer
//     (src/lib/sql/ddl.ts), plus a round trip of the DDL each driver reads
//     from its catalog (drop the object, run its DDL, compare the columns).
//
// Dialects are named as in the frontend: postgres, oracle, mysql, sqlserver,
// sqlite, cassandra, clickhouse.
package fixtures

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func repoFile(t *testing.T, rel string) []byte {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(here), "..", "..", "..")
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

func run(ctx context.Context, s drivers.Session, sql string) (*model.ExecResult, error) {
	return s.Execute(ctx, model.ExecRequest{SQL: sql, MaxRows: 100})
}

func firstColumn(r *model.ExecResult) []string {
	out := make([]string, 0, len(r.Rows))
	for _, row := range r.Rows {
		if len(row) > 0 && row[0] != nil {
			out = append(out, *row[0])
		} else {
			out = append(out, "")
		}
	}
	return out
}

// CheckView runs every view fixture of dialect and compares the ids in the
// first column.
func CheckView(t *testing.T, s drivers.Session, dialect string) {
	t.Helper()
	var f struct {
		Dialects map[string]struct {
			Cases []struct {
				Label string   `json:"label"`
				SQL   string   `json:"sql"`
				IDs   []string `json:"ids"`
			} `json:"cases"`
		} `json:"dialects"`
	}
	if err := json.Unmarshal(repoFile(t, "src/lib/view.fixtures.json"), &f); err != nil {
		t.Fatal(err)
	}
	cases := f.Dialects[dialect].Cases
	if len(cases) == 0 {
		t.Fatalf("no view fixtures for %s", dialect)
	}
	ctx := context.Background()
	for _, c := range cases {
		r, err := run(ctx, s, c.SQL)
		if err != nil {
			t.Fatalf("%s, %s: %v\n%s", dialect, c.Label, err, c.SQL)
		}
		if got := firstColumn(r); !reflect.DeepEqual(got, c.IDs) {
			t.Errorf("%s, %s: got %q, want %q\n%s", dialect, c.Label, got, c.IDs, c.SQL)
		}
	}
}

// Statements splits a DDL script: lines ending in `;` close a statement (the
// fixtures hold no routine bodies), SQL Server batches end at GO. Parts that
// are only comments are left out.
func Statements(ddl, dialect string) []string {
	var out []string
	var current strings.Builder
	for _, line := range strings.Split(strings.ReplaceAll(ddl, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if dialect == "sqlserver" {
			if strings.EqualFold(trimmed, "GO") {
				out = append(out, current.String())
				current.Reset()
			} else {
				current.WriteString(line)
				current.WriteByte('\n')
			}
			continue
		}
		current.WriteString(line)
		current.WriteByte('\n')
		if strings.HasSuffix(trimmed, ";") {
			out = append(out, strings.TrimSuffix(strings.TrimSpace(current.String()), ";"))
			current.Reset()
		}
	}
	out = append(out, current.String())
	kept := out[:0]
	for _, stmt := range out {
		for _, l := range strings.Split(stmt, "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "--") {
				kept = append(kept, stmt)
				break
			}
		}
	}
	return kept
}

// CheckDDL runs the DDL scenario of dialect; schema replaces the fixtures'
// placeholder schema.
func CheckDDL(t *testing.T, s drivers.Session, dialect, schema string) {
	t.Helper()
	type objectRef struct {
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		Drop     string `json:"drop"`
		Contains string `json:"contains"`
	}
	var f struct {
		Dialects map[string]struct {
			Schema  string   `json:"schema"`
			Cleanup []string `json:"cleanup"`
			Steps   []struct {
				Label     string     `json:"label"`
				SQL       string     `json:"sql"`
				Rows      []string   `json:"rows"`
				RoundTrip *objectRef `json:"roundTrip"`
				DDL       *objectRef `json:"ddl"`
			} `json:"steps"`
		} `json:"dialects"`
	}
	if err := json.Unmarshal(repoFile(t, "src/lib/sql/ddl.fixtures.json"), &f); err != nil {
		t.Fatal(err)
	}
	d, ok := f.Dialects[dialect]
	if !ok {
		t.Fatalf("no ddl fixtures for %s", dialect)
	}
	sqlOf := func(sql string) string { return strings.ReplaceAll(sql, d.Schema, schema) }
	ctx := context.Background()
	cleanup := func() {
		for _, sql := range d.Cleanup {
			_, _ = run(ctx, s, sqlOf(sql))
		}
	}
	cleanup()
	defer cleanup()

	columns := func(label, name string) string {
		cols, err := s.ListColumns(ctx, schema, name)
		if err != nil {
			t.Fatalf("%s, %s: columns: %v", dialect, label, err)
		}
		b, _ := json.Marshal(cols)
		return string(b)
	}

	for _, step := range d.Steps {
		switch {
		case step.RoundTrip != nil:
			rt := step.RoundTrip
			ddl, err := s.ObjectDDL(ctx, schema, rt.Name, rt.Kind)
			if err != nil {
				t.Fatalf("%s, %s: %v", dialect, step.Label, err)
			}
			before := columns(step.Label, rt.Name)
			if _, err := run(ctx, s, sqlOf(rt.Drop)); err != nil {
				t.Fatalf("%s, %s: %v\n%s", dialect, step.Label, err, sqlOf(rt.Drop))
			}
			for _, stmt := range Statements(ddl, dialect) {
				if _, err := run(ctx, s, stmt); err != nil {
					t.Fatalf("%s, %s: %v\n%s\n\nfrom:\n%s", dialect, step.Label, err, stmt, ddl)
				}
			}
			if after := columns(step.Label, rt.Name); after != before {
				t.Fatalf("%s, %s: columns changed\nbefore: %s\nafter:  %s\n%s", dialect, step.Label, before, after, ddl)
			}
		case step.DDL != nil:
			ddl, err := s.ObjectDDL(ctx, schema, step.DDL.Name, step.DDL.Kind)
			if err != nil {
				t.Fatalf("%s, %s: %v", dialect, step.Label, err)
			}
			if !strings.Contains(strings.ToLower(ddl), step.DDL.Contains) {
				t.Fatalf("%s, %s: %q not in\n%s", dialect, step.Label, step.DDL.Contains, ddl)
			}
		default:
			sql := sqlOf(step.SQL)
			r, err := run(ctx, s, sql)
			if err != nil {
				t.Fatalf("%s, %s: %v\n%s", dialect, step.Label, err, sql)
			}
			if step.Rows != nil {
				if got := firstColumn(r); !reflect.DeepEqual(got, step.Rows) {
					t.Fatalf("%s, %s: got %q, want %q\n%s", dialect, step.Label, got, step.Rows, sql)
				}
			}
		}
	}
}
