package mcp

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func profileOf(engine model.Engine) model.ConnectionProfile {
	p := model.DefaultProfile()
	p.ID = "x"
	p.Name = "X"
	p.Engine = engine
	p.Host = "db.local"
	p.Port = 5432
	p.Database = "app"
	p.User = "ann"
	return p
}

func TestLocationsNeverHoldSecrets(t *testing.T) {
	if got := location(profileOf(model.Postgres)); got != "ann@db.local:5432/app" {
		t.Error(got)
	}
	lite := profileOf(model.SQLite)
	lite.Database = `C:\data\shop.db`
	if runtime.GOOS == "windows" {
		if got := location(lite); got != "shop.db" {
			t.Error(got)
		}
	}
	lite.Database = "/data/shop.db"
	if got := location(lite); got != "shop.db" {
		t.Error(got)
	}
	ora := profileOf(model.Oracle)
	ora.OracleConnectType = model.OracleTNS
	ora.TnsAlias = "PROD"
	if got := location(ora); got != "ann@PROD" {
		t.Error(got)
	}
	ms := profileOf(model.SQLServer)
	ms.Instance = "SQLEXPRESS"
	ms.WindowsAuth = true
	if got := location(ms); got != `Windows account@db.local\SQLEXPRESS/app` {
		t.Error(got)
	}
	cass := profileOf(model.Cassandra)
	cass.Port = 9042
	if got := location(cass); got != "ann@db.local:9042/app" {
		t.Error(got)
	}
	cass.Database = ""
	if got := location(cass); got != "ann@db.local:9042" {
		t.Error(got)
	}
	redis := profileOf(model.Redis)
	redis.Database = ""
	redis.Port = 6379
	if got := location(redis); got != "ann@db.local:6379/db0" {
		t.Error(got)
	}
	if engineLabel(model.Cassandra) != "Cassandra" {
		t.Error(engineLabel(model.Cassandra))
	}
	if !strings.Contains(dialectNotes(model.Cassandra), "ALLOW FILTERING") {
		t.Error(dialectNotes(model.Cassandra))
	}
}

func TestIntegerArgumentsAreClamped(t *testing.T) {
	var args map[string]any
	dec := json.NewDecoder(strings.NewReader(`{"a": 5000, "b": "20", "c": "x", "d": 0, "e": -5, "f": 2.7, "g": true}`))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil {
		t.Fatal(err)
	}
	check := func(key string, want uint64) {
		t.Helper()
		if got, err := intArg(args, key, 100, 1000); err != nil || got != want {
			t.Errorf("%s: %d %v", key, got, err)
		}
	}
	check("a", 1000)
	check("b", 20)
	check("d", 1)
	check("e", 1)
	check("f", 2)
	check("none", 100)
	for _, key := range []string{"c", "g"} {
		if _, err := intArg(args, key, 100, 1000); err == nil || err.Error() != "Argument "+key+" must be a positive integer." {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestStringArguments(t *testing.T) {
	args := map[string]any{"a": "  ", "b": 3, "c": " x "}
	if v, err := strArg(args, "a"); v != nil || err != nil {
		t.Error(v, err)
	}
	if _, err := strArg(args, "b"); err == nil || err.Error() != "Argument b must be a string." {
		t.Error(err)
	}
	if v, _ := strArg(args, "c"); v == nil || *v != " x " {
		t.Error(v)
	}
	if _, err := requiredArg(args, "a"); err == nil || err.Error() != "Missing argument: a." {
		t.Error(err)
	}
}

func TestResultsNoteTruncation(t *testing.T) {
	res := &model.ExecResult{
		Columns:   []model.ColumnInfo{{Name: "n", TypeName: "int", Kind: model.KindNumber}},
		Rows:      []model.Row{{model.Str("1")}, {model.Str("2")}},
		Truncated: true,
	}
	r := render(res, 2, false)
	if !strings.Contains(r.text, "2 rows shown; more rows exist (max_rows 2)") {
		t.Fatal(r.text)
	}
	s := r.structured.(obj)
	if v, _ := s.get("truncated"); v != true {
		t.Fatal(s)
	}
	if v, _ := s.get("rowCount"); v != 2 {
		t.Fatal(s)
	}
	if _, ok := s.get("rowsAffected"); ok {
		t.Fatal(s)
	}

	// Wide results are cut to the text budget and say how many rows were
	// left out.
	wide := &model.ExecResult{Columns: res.Columns}
	for range 1000 {
		wide.Rows = append(wide.Rows, model.Row{model.Str(strings.Repeat("x", 900))})
	}
	r = render(wide, 1000, false)
	if len(r.text) > textCap {
		t.Fatal(len(r.text))
	}
	if !strings.Contains(r.text, "omitted to keep the reply short") {
		t.Fatal(r.text[len(r.text)-300:])
	}
	if v, _ := r.structured.(obj).get("truncated"); v != true {
		t.Fatal(v)
	}

	three := uint64(3)
	r = render(&model.ExecResult{RowsAffected: &three}, 100, true)
	if !strings.HasPrefix(r.text, "3 rows affected") {
		t.Fatal(r.text)
	}
	if v, _ := r.structured.(obj).get("rowsAffected"); v != &three {
		t.Fatal(v)
	}
	if r.rows == nil || *r.rows != 3 {
		t.Fatal(r.rows)
	}
	b, _ := marshal(r.structured)
	if want := `{"columns":[],"rows":[],"rowCount":0,"truncated":false,"elapsedMs":0,"rowsAffected":3,"notices":[]}`; string(b) != want {
		t.Fatal(string(b))
	}
}

func TestReadRefusalsNameTheAccess(t *testing.T) {
	p := profileOf(model.Postgres)
	p.AiAccess = accessRead
	if _, err := checkedSQL(p, "delete from t", false); err == nil || !strings.HasSuffix(err.Error(), readOnlyText) {
		t.Fatal(err)
	}
	p.AiAccess = accessWrite
	if _, err := checkedSQL(p, "delete from t", false); err == nil || !strings.Contains(err.Error(), "use execute") {
		t.Fatal(err)
	}
	if got, err := checkedSQL(p, "delete from t;", true); err != nil || got != "delete from t" {
		t.Fatal(got, err)
	}
	r := profileOf(model.Redis)
	r.AiAccess = accessRead
	if _, err := checkedSQL(r, "DEL k", false); err == nil || !strings.HasSuffix(err.Error(), readOnlyText) {
		t.Fatal(err)
	}
}

func TestOrderedJSON(t *testing.T) {
	b, err := marshal(obj{{"b", 1}, {"a", "<x>"}, {"c", obj{{"z", nil}}}})
	if err != nil || string(b) != `{"b":1,"a":"<x>","c":{"z":null}}` {
		t.Fatal(string(b), err)
	}
}
