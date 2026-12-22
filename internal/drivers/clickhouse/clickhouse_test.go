package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func show(v *string) string {
	if v == nil {
		return "NULL"
	}
	return strconv.Quote(*v)
}

func TestDecode(t *testing.T) {
	cases := []struct{ typ, cell, want string }{
		{"Nullable(String)", `\N`, "NULL"},
		{"String", `\\N`, `"\\N"`},
		{"String", `a\tb\nc\\d\'e\0`, `"a\tb\nc\\d'e\x00"`},
		{"LowCardinality(Nullable(String))", `x`, `"x"`},
		{"FixedString(4)", `ab\0\0`, `"ab"`},
		{"String", "\xff\x00", `"0xff00"`},
		{"Array(String)", `['x\'y\t','\\N']`, `"['x\\'y\\t','\\\\N']"`},
		{"Tuple(UInt8, String)", `(1,'q')`, `"(1,'q')"`},
		{"Map(String, UInt8)", `{'k':1}`, `"{'k':1}"`},
		{"JSON", `{"a":"x\\\\y"}`, `"{\"a\":\"x\\\\y\"}"`},
		{"Variant(String, UInt8)", `b\\c`, `"b\\c"`},
		{"Variant(Array(String), UInt8)", `['a\'b']`, `"['a\\'b']"`},
		{"AggregateFunction(sum, UInt64)", `\0A`, `"0x0041"`},
		{"UInt256", "115792089237316195423570985008687907853269984665640564039457584007913129639935",
			`"115792089237316195423570985008687907853269984665640564039457584007913129639935"`},
	}
	for _, c := range cases {
		got := decoder{family: typeFamily(c.typ), preview: 64}.decode([]byte(c.cell))
		if show(got) != c.want {
			t.Errorf("%s %q: got %s, want %s", c.typ, c.cell, show(got), c.want)
		}
	}
	if got := (decoder{family: "String", preview: 2}).decode([]byte("\xff\xfe\xfd")); *got != "0xfffe…" {
		t.Errorf("preview: %s", *got)
	}
	if got := (decoder{family: "String", preview: -1}).decode([]byte("\xff\xfe")); *got != "\xff\xfe" {
		t.Errorf("full bytes: %q", *got)
	}
}

func TestColumnKind(t *testing.T) {
	for typ, want := range map[string]model.ValueKind{
		"UInt64": model.KindNumber, "Nullable(Decimal(18, 4))": model.KindNumber, "Float32": model.KindNumber,
		"LowCardinality(Nullable(String))": model.KindText, "Bool": model.KindBool,
		"DateTime64(3, 'America/Sao_Paulo')": model.KindTemporal, "Date32": model.KindTemporal,
		"SimpleAggregateFunction(max, DateTime)": model.KindTemporal, "Enum8('a' = 1, 'b)' = 2)": model.KindText,
		"Array(UInt8)": model.KindOther, "JSON": model.KindJSON, "IntervalDay": model.KindOther,
		"AggregateFunction(sum, UInt64)": model.KindBinary, "UUID": model.KindText,
	} {
		if got := ColumnKind(typ); got != want {
			t.Errorf("%s: got %v, want %v", typ, got, want)
		}
	}
}

func TestServerError(t *testing.T) {
	sql := "SELECT 'é', a frm b c"
	err := answerError("Code: 62. DB::Exception: Syntax error: failed at position 20 (b): b c. Expected one of: token, Comma. (SYNTAX_ERROR) (version 27.1.1.529 (official build))\n", "", sql)
	e := apperr.From(err)
	if e.Kind != apperr.Database || e.Code != "62 SYNTAX_ERROR" || e.Position == nil || *e.Position != 18 {
		t.Fatalf("%+v", e)
	}
	if e.Message != "Syntax error: failed at position 20 (b): b c." || e.Detail != "Expected one of: token, Comma." {
		t.Errorf("message %q, detail %q", e.Message, e.Detail)
	}
	if numberOf(err) != 62 {
		t.Errorf("number %d", numberOf(err))
	}
	// 20.x wording.
	old := apperr.From(answerError("Code: 60, e.displayText() = DB::Exception: Table default.x doesn't exist. (version 20.8.1.1 (official build))", "", ""))
	if old.Message != "Table default.x doesn't exist." || old.Code != "60" {
		t.Errorf("old: %+v", old)
	}
	auth := apperr.From(answerError("Code: 516. DB::Exception: x: Authentication failed. (AUTHENTICATION_FAILED) (version 1)", "", ""))
	if auth.Kind != apperr.Connection || auth.Code != authError {
		t.Errorf("auth: %+v", auth)
	}
	// Rows that were ready before the failure come first in the body.
	rows := "n\nUInt64\n1\n2\n"
	want := "Value passed to 'throwIf' function is non-zero."
	for name, body := range map[string]string{
		"plain":  rows + "Code: 395. DB::Exception: " + want + " (FUNCTION_THROW_IF_VALUE_IS_NON_ZERO) (version 25.3.1.1)\n",
		"marked": rows + block("tagtagtagtagtagt", "Code: 395. DB::Exception: "+want+" (FUNCTION_THROW_IF_VALUE_IS_NON_ZERO) (version 27.1.1.1)\n"),
	} {
		tag := ""
		if name == "marked" {
			tag = "tagtagtagtagtagt"
		}
		if got := apperr.From(answerError(body, tag, "")); got.Message != want {
			t.Errorf("%s: %q", name, got.Message)
		}
	}
	if got := apperr.From(answerError("<html>Bad gateway</html>", "", "")); got.Kind != apperr.Connection {
		t.Errorf("proxy: %+v", got)
	}
}

func block(tag, message string) string {
	return "\r\n__exception__\r\n" + tag + "\r\n" + message + fmt.Sprintf("%d %s\r\n__exception__\r\n", len(message), tag)
}

func TestInspect(t *testing.T) {
	for sql, want := range map[string]statement{
		"-- a\n/* b /* c */ d */ select 1":                   {first: "SELECT", query: true},
		"(SELECT 1) UNION ALL (SELECT 2)":                    {first: "SELECT", query: true},
		"FROM t SELECT x":                                    {first: "FROM", query: true},
		"WITH 1 AS x SELECT 'insert', x":                     {first: "WITH", query: true},
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x": {first: "WITH"},
		"INSERT INTO t SELECT 1":                             {first: "INSERT"},
		"SET max_threads = 1":                                {first: "SET", stateful: true},
		"CREATE TEMPORARY TABLE t (a UInt8)":                 {first: "CREATE", stateful: true},
		"CREATE OR REPLACE TEMPORARY TABLE t (a UInt8)":      {first: "CREATE", stateful: true},
		"CREATE DATABASE x":                                  {first: "CREATE", database: true},
		"SHOW DATABASES":                                     {first: "SHOW", database: true},
		"ALTER TABLE t UPDATE a = 1 WHERE 1":                 {first: "ALTER", mutation: true},
		"ALTER TABLE t ADD COLUMN `update` UInt8":            {first: "ALTER"},
		"# note\nDROP DATABASE x":                            {first: "DROP", database: true},
		"EXPLAIN SELECT 1":                                   {first: "EXPLAIN"},
		"":                                                   {},
	} {
		if got := inspect(sql); got != want {
			t.Errorf("%q: got %+v, want %+v", sql, got, want)
		}
	}
}

func TestUseTarget(t *testing.T) {
	for sql, want := range map[string]string{
		"use analytics": "analytics", " USE `my db` ; ": "my db", "USE \"a\"\"b\"": `a"b`, "USE DATABASE x": "x",
		"USE database": "database", "USE `a\\`b`": "a`b", "USE /* c */ x -- d": "x",
		"USE a b": "", "USER": "", "SELECT 1": "", "USE": "",
	} {
		if got, _ := useTarget(sql); got != want && want != "" {
			t.Errorf("%q: got %q, want %q", sql, got, want)
		}
		if _, ok := useTarget(sql); ok != (want != "") {
			t.Errorf("%q: ok = %v", sql, ok)
		}
	}
}

func TestLiteral(t *testing.T) {
	for _, c := range []struct{ typ, value, want string }{
		{"String", `it's a \ slash`, `'it\'s a \\ slash'`},
		{"String", "\xff\x00", `unhex('ff00')`},
		{"UInt64", "18446744073709551615", "18446744073709551615"},
		{"Nullable(Float64)", "nan", "nan"},
		{"Float64", "1.5e-7", "1.5e-7"},
		{"Decimal(18, 4)", "-1.5000", "-1.5000"},
		{"UInt8", "1); DROP TABLE x", `'1); DROP TABLE x'`},
		{"Bool", "true", "true"},
		{"Array(String)", `['a\'b']`, `['a\'b']`},
		{"DateTime", "2026-12-21 10:00:00", `'2026-12-21 10:00:00'`},
		{"AggregateFunction(sum, UInt64)", "\x01", `CAST(unhex('01'), 'AggregateFunction(sum, UInt64)')`},
		{"IntervalDay", "3", "3"},
	} {
		if got := Literal(c.typ, &c.value); got != c.want {
			t.Errorf("%s %q: got %s, want %s", c.typ, c.value, got, c.want)
		}
	}
	if got := Literal("String", nil); got != "NULL" {
		t.Errorf("nil: %s", got)
	}
}

// ---- a fake server ---------------------------------------------------------

type call struct {
	sql    string
	params url.Values
	header http.Header
}

type fake struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []call
	answer func(w http.ResponseWriter, r *http.Request, c call) bool
}

const probeAnswer = "a\tb\tc\td\nString\tString\tString\tString\n25.8.1.1\tana\tdefault\t0\n"

func newFake(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, c call) bool) *fake {
	t.Helper()
	f := &fake{answer: answer}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Server.Close)
	return f
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c := call{sql: string(body), params: r.URL.Query(), header: r.Header}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	w.Header().Set("X-ClickHouse-Format", resultFormat)
	if f.answer != nil && f.answer(w, r, c) {
		return
	}
	if strings.HasPrefix(c.sql, "SELECT version()") {
		_, _ = io.WriteString(w, probeAnswer)
	}
}

func (f *fake) find(prefix string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if strings.HasPrefix(c.sql, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func refuse(w http.ResponseWriter, number int, text string) bool {
	w.Header().Set("X-ClickHouse-Exception-Code", strconv.Itoa(number))
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = fmt.Fprintf(w, "Code: %d. DB::Exception: %s (NAME) (version 25.8.1.1)\n", number, text)
	return true
}

func (f *fake) profile() model.ConnectionProfile {
	u, _ := url.Parse(f.URL)
	port, _ := strconv.Atoi(u.Port())
	return model.ConnectionProfile{Engine: model.ClickHouse, Host: u.Hostname(), Port: uint16(port), User: "ana", SslMode: model.SslDisable}
}

func (f *fake) connect(t *testing.T) *Session {
	t.Helper()
	s, err := Connect(context.Background(), f.profile(), model.Str("s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func exec(t *testing.T, s *Session, sql string, limit int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: limit})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func TestExecuteLimitsOnTheServer(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if strings.HasPrefix(c.sql, "SELECT n") {
			_, _ = io.WriteString(w, "n\nUInt64\n1\n2\n3\n")
			return true
		}
		return false
	})
	s := f.connect(t)
	if s.ServerVersion() != "ClickHouse 25.8.1.1" || *s.CurrentUser() != "ana" || *s.CurrentSchema() != "default" {
		t.Errorf("%s %s %s", s.ServerVersion(), *s.CurrentUser(), *s.CurrentSchema())
	}
	r := exec(t, s, "SELECT n FROM t", 2)
	if len(r.Rows) != 2 || !r.Truncated || r.Editable != nil || r.ReadOnlyReason == nil {
		t.Errorf("%+v", r)
	}
	c := f.find("SELECT n")[0]
	if c.params.Get("limit") != "3" || c.params.Get("wait_end_of_query") != "1" || c.params.Get("session_id") != "" {
		t.Errorf("params: %v", c.params)
	}
	if c.header.Get("X-ClickHouse-User") != "ana" || c.header.Get("X-ClickHouse-Key") != "s3cret" ||
		strings.Contains(c.params.Encode(), "s3cret") {
		t.Errorf("credentials: %v %v", c.header, c.params)
	}
	if exec(t, s, "SELECT n FROM t", 3).Truncated {
		t.Error("3 of 3 rows is not truncated")
	}
}

func TestReadOnlyUserReadsWithoutLimit(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if c.params.Get("limit") != "" {
			return refuse(w, codeReadonly, "Cannot modify 'limit' setting in readonly mode.")
		}
		if strings.HasPrefix(c.sql, "SELECT n") {
			_, _ = io.WriteString(w, "n\nUInt64\n1\n2\n3\n4\n")
			return true
		}
		return false
	})
	s := f.connect(t)
	r := exec(t, s, "SELECT n FROM t", 2)
	if len(r.Rows) != 2 || !r.Truncated {
		t.Errorf("%+v", r)
	}
	if f.find("SELECT n")[0].params.Get("wait_end_of_query") != "" {
		t.Error("the server would build the whole answer first")
	}
}

func TestSessionOpensWhenNeeded(t *testing.T) {
	expired := false
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if expired && c.params.Get("session_check") == "1" {
			return refuse(w, codeSessionNotFound, "Session not found.")
		}
		return false
	})
	s := f.connect(t)
	exec(t, s, "SET max_threads = 1", 10)
	exec(t, s, "OPTIMIZE TABLE t", 10)
	set, next := f.find("SET")[0], f.find("OPTIMIZE")[0]
	if set.params.Get("session_id") == "" || set.params.Get("session_check") != "" {
		t.Errorf("first: %v", set.params)
	}
	if next.params.Get("session_id") != set.params.Get("session_id") || next.params.Get("session_check") != "1" {
		t.Errorf("second: %v", next.params)
	}
	expired = true
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "OPTIMIZE TABLE t"})
	if err == nil || !strings.Contains(err.Error(), "temporary tables are gone") {
		t.Errorf("expired: %v", err)
	}
	exec(t, s, "OPTIMIZE TABLE u", 10)
	if f.find("OPTIMIZE TABLE u")[0].params.Get("session_id") != "" {
		t.Error("the session is gone, and nothing needs one")
	}
}

func TestLockedSessionIsRetried(t *testing.T) {
	left := 2
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if strings.HasPrefix(c.sql, "SET") && left > 0 {
			left--
			return refuse(w, codeSessionLocked, "Session is locked by a concurrent client.")
		}
		return false
	})
	exec(t, f.connect(t), "SET x = 1", 10)
	if got := len(f.find("SET")); got != 3 {
		t.Errorf("sent %d times", got)
	}
}

func TestUseChecksTheDatabase(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if c.params.Get("database") == "nope" {
			return refuse(w, codeUnknownDatabase, "Database nope does not exist.")
		}
		return false
	})
	s := f.connect(t)
	if _, err := s.Execute(context.Background(), model.ExecRequest{SQL: "USE nope"}); err == nil {
		t.Error("USE nope passed")
	}
	if *s.CurrentSchema() != "default" {
		t.Errorf("schema %s", *s.CurrentSchema())
	}
	exec(t, s, "USE `sales data`", 10)
	exec(t, s, "OPTIMIZE TABLE t", 10)
	exec(t, s, "DROP DATABASE `sales data`", 10)
	if *s.CurrentSchema() != "sales data" || f.find("OPTIMIZE")[0].params.Get("database") != "sales data" {
		t.Error("the database is not sent")
	}
	if f.find("DROP")[0].params.Get("database") != "" {
		t.Error("DROP DATABASE must run outside it")
	}
}

func TestInsertCountsRows(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if strings.HasPrefix(c.sql, "INSERT") {
			w.Header().Set("X-ClickHouse-Summary", `{"read_rows":"0","written_rows":"42"}`)
		}
		return false
	})
	r := exec(t, f.connect(t), "INSERT INTO t VALUES (1)", 10)
	if r.RowsAffected == nil || *r.RowsAffected != 42 || r.Columns != nil {
		t.Errorf("%+v", r)
	}
}

func TestFormatClauseShowsText(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if strings.HasPrefix(c.sql, "SELECT 1 FORMAT") {
			w.Header().Set("X-ClickHouse-Format", "JSON")
			_, _ = io.WriteString(w, "{\n\t\"a\": 1\n}\n")
			return true
		}
		return false
	})
	s := f.connect(t)
	r := exec(t, s, "SELECT 1 FORMAT JSON", 10)
	if len(r.Rows) != 3 || *r.Rows[1][0] != "\t\"a\": 1" || r.Columns[0].Name != "JSON" {
		t.Errorf("%+v", r)
	}
	if _, _, err := stream(s, "SELECT 1 FORMAT JSON"); err == nil {
		t.Error("an export of another format must be refused")
	}
}

// A failed answer may hold more rows than are kept of it.
func TestErrorAfterManyRows(t *testing.T) {
	const tag = "teevnzlsrwqwagkq"
	const failure = "Code: 395. DB::Exception: Value is wrong. (FUNCTION_THROW) (version 26.8.1.1)\n"
	for _, rows := range []int{0, 1, 500_000, 1 << 19, 1<<19 + 7, 1_700_000} {
		f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
			if !strings.HasPrefix(c.sql, "SELECT n") {
				return false
			}
			w.Header().Set("X-ClickHouse-Exception-Tag", tag)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, strings.Repeat("7\n", rows)+block(tag, failure))
			return true
		})
		_, err := f.connect(t).Execute(context.Background(), model.ExecRequest{SQL: "SELECT n FROM t"})
		if err == nil || apperr.From(err).Message != "Value is wrong." {
			t.Errorf("%d rows: %.200v", rows, err)
		}
	}
}

// An error midway is the server's error, not a lost connection.
func TestFormatClauseShowsTheError(t *testing.T) {
	const tag = "teevnzlsrwqwagkq"
	const failure = "Code: 395. DB::Exception: Value is wrong. (FUNCTION_THROW) (version 25.1.1.1)\n"
	for name, end := range map[string]string{tag: block(tag, failure), "": "__exception__\r\n" + failure} {
		f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
			if !strings.HasPrefix(c.sql, "SELECT 1 FORMAT") {
				return false
			}
			if name != "" {
				w.Header().Set("X-ClickHouse-Exception-Tag", name)
			}
			w.Header().Set("X-ClickHouse-Format", "CSV")
			_, _ = io.WriteString(w, "1\n2\n"+end)
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		})
		_, err := f.connect(t).Execute(context.Background(), model.ExecRequest{SQL: "SELECT 1 FORMAT CSV"})
		if err == nil || apperr.From(err).Message != "Value is wrong." {
			t.Errorf("tag %q: %v", name, err)
		}
	}
}

func TestCancelKillsTheQuery(t *testing.T) {
	started := make(chan string, 1)
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) bool {
		if strings.HasPrefix(c.sql, "SELECT sleep") {
			started <- c.params.Get("query_id")
			<-r.Context().Done()
			return true
		}
		if strings.HasPrefix(c.sql, "KILL") {
			_, _ = io.WriteString(w, "kill_status\nString\nwaiting\n")
			return true
		}
		return false
	})
	s := f.connect(t)
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT sleep(3)", MaxRows: 1})
		done <- err
	}()
	id := <-started
	_ = s.Cancel(context.Background())
	var e *apperr.Error
	if err := <-done; !errors.As(err, &e) || e.Kind != apperr.Cancelled {
		t.Errorf("got %v", err)
	}
	s.kills.Wait()
	kills := f.find("KILL")
	if len(kills) != 1 || !strings.Contains(kills[0].sql, "'"+id+"'") || kills[0].params.Get("session_id") != "" {
		t.Errorf("kills: %+v", kills)
	}
	// The session still works.
	exec(t, s, "OPTIMIZE TABLE t", 1)
}

func stream(s *Session, sql string) ([]string, uint64, error) {
	sink := make(chan drivers.StreamEvent, 4)
	var n uint64
	var err error
	go func() {
		n, err = s.Stream(context.Background(), sql, sink)
		close(sink)
	}()
	var out []string
	for ev := range sink {
		for _, r := range ev.Rows {
			out = append(out, show(r[0]))
		}
	}
	return out, n, err
}

func TestStreamNeverPassesHalfAResult(t *testing.T) {
	const tag = "teevnzlsrwqwagkq"
	const failure = "Code: 395. DB::Exception: Value is wrong. (FUNCTION_THROW) (version 25.1.1.1)\n"
	long := strings.Repeat("7\n", 100000)
	cases := map[string]func(w http.ResponseWriter){
		"tagged block": func(w http.ResponseWriter) {
			w.Header().Set("X-ClickHouse-Exception-Tag", tag)
			_, _ = io.WriteString(w, "n\nUInt64\n"+long+block(tag, failure))
		},
		"tagged block after half a row": func(w http.ResponseWriter) {
			w.Header().Set("X-ClickHouse-Exception-Tag", tag)
			_, _ = io.WriteString(w, "n\nUInt64\n"+long+"7"+block(tag, failure))
		},
		"block without a tag": func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, "n\nUInt64\n"+long+"__exception__\r\n"+failure)
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		},
		"block without a tag after half a row": func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, "n\nUInt64\n"+long+"7__exception__\r\n"+failure)
		},
		"block without a tag, as the tagged one": func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, "n\nUInt64\n"+long+"\r\n__exception__\r\n"+failure)
		},
		"bare text": func(w http.ResponseWriter) { _, _ = io.WriteString(w, "n\nUInt64\n"+long+failure) },
		"bare text after half a row": func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, "n\tm\nUInt64\tUInt64\n1\t2\n3"+failure)
		},
		"half a row": func(w http.ResponseWriter) { _, _ = io.WriteString(w, "n\nUInt64\n"+long+"7") },
	}
	for name, answer := range cases {
		f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
			if strings.HasPrefix(c.sql, "SELECT n") {
				answer(w)
				return true
			}
			return false
		})
		_, _, err := stream(f.connect(t), "SELECT n FROM t")
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if name != "half a row" && apperr.From(err).Message != "Value is wrong." {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStreamKeepsEveryRow(t *testing.T) {
	var body strings.Builder
	want := []string{}
	for i := range 1203 {
		fmt.Fprintf(&body, "%d\n", i)
		want = append(want, strconv.Quote(strconv.Itoa(i)))
	}
	// Text that quotes an error is a value, unless it is the last line of a
	// server that does not mark its errors.
	for _, tag := range []string{"", "teevnzlsrwqwagkq"} {
		f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
			if !strings.HasPrefix(c.sql, "SELECT n") {
				return false
			}
			if tag != "" {
				w.Header().Set("X-ClickHouse-Exception-Tag", tag)
			}
			_, _ = io.WriteString(w, "n\nString\nCode: 1. DB::Exception: x (A) (version 1)\n"+body.String())
			return true
		})
		got, n, err := stream(f.connect(t), "SELECT n FROM t")
		if err != nil || n != 1204 || !reflect.DeepEqual(got[1:], want) {
			t.Errorf("tag %q: %d rows, %v", tag, n, err)
		}
	}
}

func TestSignIn(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ call) bool {
		w.Header().Set("X-ClickHouse-Exception-Code", "516")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "Code: 516. DB::Exception: ana: Authentication failed. (AUTHENTICATION_FAILED) (version 25.8.1.1)")
		return true
	})
	_, err := Connect(context.Background(), f.profile(), nil)
	if e := apperr.From(err); e.Kind != apperr.Connection || e.Code != authError {
		t.Errorf("%+v", e)
	}
	// prefer: a server without TLS is reached in plain text.
	plain := newFake(t, nil)
	p := plain.profile()
	p.SslMode = model.SslPrefer
	s, err := Connect(context.Background(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.base, "http://") {
		t.Error(s.base)
	}
	_ = s.Close()
	p.SslMode = model.SslRequire
	if _, err := Connect(context.Background(), p, nil); err == nil {
		t.Error("require accepted a server without TLS")
	}
}

func TestVerifyFullChecksTheCertificate(t *testing.T) {
	f := &fake{}
	f.Server = httptest.NewTLSServer(f)
	defer f.Server.Close()
	p := f.profile()
	p.SslMode = model.SslRequire
	s, err := Connect(context.Background(), p, model.Str("x"))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	p.SslMode = model.SslVerifyFull
	f.calls = nil
	if _, err := Connect(context.Background(), p, model.Str("x")); err == nil || len(f.calls) > 0 {
		t.Errorf("a self-signed certificate passed: %v", err)
	}
}

func TestAddress(t *testing.T) {
	for _, c := range []struct {
		host  string
		port  uint16
		want  string
		https bool
	}{
		{"db", 0, "db:8123", false}, {" db ", 9000, "db:9000", false}, {"https://db", 0, "db:8443", true},
		{"https://db.cloud:443/x?y", 8123, "db.cloud:443", true}, {"::1", 8123, "[::1]:8123", false}, {"", 1, "", false},
	} {
		if got, https := address(c.host, c.port); got != c.want || https != c.https {
			t.Errorf("%q: %s %v", c.host, got, https)
		}
	}
}

func TestCatalog(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		switch {
		case strings.Contains(c.sql, "system.databases"):
			_, _ = io.WriteString(w, "name\nString\nINFORMATION_SCHEMA\nana\nsystem\nzoo\n")
		case strings.Contains(c.sql, "system.tables"):
			_, _ = io.WriteString(w, "name\tengine\nString\tString\nd\tDictionary\nmv\tMaterializedView\nt\tReplicatedMergeTree\nv\tView\n")
		case strings.Contains(c.sql, "system.columns"):
			_, _ = io.WriteString(w, "a\tb\tc\td\te\nString\tString\tString\tString\tUInt8\n"+
				"id\tUInt64\t\t\t1\nat\tDateTime64(3, \\'UTC\\')\tDEFAULT\tnow()\t0\nup\tNullable(String)\tMATERIALIZED\tupper(x)\t0\n")
		case strings.HasPrefix(c.sql, "SHOW CREATE"):
			_, _ = io.WriteString(w, "statement\nString\nCREATE TABLE a.t\\n(\\n    `x` String\\n)\n")
		default:
			return false
		}
		return true
	})
	s := f.connect(t)
	ctx := context.Background()
	if got, err := s.ListSchemas(ctx); err != nil || !reflect.DeepEqual(got, []string{"ana", "zoo", "INFORMATION_SCHEMA", "system"}) {
		t.Errorf("%v %v", got, err)
	}
	if got, err := s.ListObjects(ctx, "a'b"); err != nil || !reflect.DeepEqual(got, []model.DbObject{
		{Name: "t", Kind: "table"}, {Name: "v", Kind: "view"}, {Name: "mv", Kind: "matview"}, {Name: "d", Kind: "dictionary"},
	}) {
		t.Errorf("%v %v", got, err)
	}
	if !strings.Contains(f.find("SELECT name, engine")[0].sql, `'a\'b'`) {
		t.Error("the schema is not escaped")
	}
	cols, err := s.ListColumns(ctx, "a", "t")
	if err != nil || len(cols) != 3 || !cols[0].PrimaryKey || cols[0].Nullable || cols[1].TypeName != "DateTime64(3, 'UTC')" ||
		*cols[1].DefaultValue != "now()" || *cols[2].DefaultValue != "MATERIALIZED upper(x)" || !cols[2].Nullable {
		t.Errorf("%+v %v", cols, err)
	}
	ddl, err := s.ObjectDDL(ctx, "a", "t`x", "table")
	if err != nil || ddl != "CREATE TABLE a.t\n(\n    `x` String\n);\n" {
		t.Errorf("%q %v", ddl, err)
	}
	if f.find("SHOW CREATE")[0].sql != "SHOW CREATE TABLE `a`.`t\\`x`" {
		t.Error(f.find("SHOW CREATE")[0].sql)
	}
}

func TestReadOnlyIsSentToTheServer(t *testing.T) {
	f := newFake(t, nil)
	s := f.connect(t)
	s.SetReadOnly()
	exec(t, s, "OPTIMIZE TABLE t", 1)
	if f.find("OPTIMIZE")[0].params.Get("readonly") != "1" {
		t.Error("readonly was not sent")
	}
}

func TestCloseStopsTheRunningCall(t *testing.T) {
	started := make(chan struct{}, 1)
	f := newFake(t, func(_ http.ResponseWriter, r *http.Request, c call) bool {
		if strings.HasPrefix(c.sql, "SELECT sleep") {
			started <- struct{}{}
			<-r.Context().Done()
			return true
		}
		return false
	})
	s := f.connect(t)
	go func() { _, _ = s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT sleep(3)"}) }()
	<-started
	at := time.Now()
	_ = s.Close()
	if time.Since(at) > 2*killTimeout {
		t.Errorf("took %s", time.Since(at))
	}
	if _, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT 1"}); err == nil {
		t.Error("a closed session ran a statement")
	}
}
