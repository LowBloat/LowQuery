package redis

import (
	"reflect"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func args(t *testing.T, line string) []string {
	t.Helper()
	raw, err := SplitArgs(line)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	out := make([]string, len(raw))
	for i, a := range raw {
		out[i] = string(a)
	}
	return out
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func splitErr(t *testing.T, line string) *apperr.Error {
	t.Helper()
	_, err := SplitArgs(line)
	if err == nil {
		t.Fatalf("%s: no error", line)
	}
	return apperr.From(err)
}

func TestSplitsLikeRedisCli(t *testing.T) {
	eq(t, args(t, "  HGETALL   user:1 "), []string{"HGETALL", "user:1"})
	eq(t, args(t, `SET k "a b\n"`), []string{"SET", "k", "a b\n"})
	eq(t, args(t, `SET "q\"x\\" 'it\'s' "\t\r\a\b"`),
		[]string{"SET", "q\"x\\", "it's", "\t\r\x07\x08"})
	// Single quotes keep backslashes except before a quote.
	eq(t, args(t, `ECHO 'a\nb'`), []string{"ECHO", `a\nb`})
	// Quotes inside a bare word join it.
	eq(t, args(t, `ECHO ab"c d"`), []string{"ECHO", "abc d"})
	eq(t, args(t, `ECHO ""`), []string{"ECHO", ""})
	eq(t, args(t, "ECHO ação"), []string{"ECHO", "ação"})
	eq(t, args(t, "   \n "), []string{})

	raw, err := SplitArgs(`SET k "\xff\x41\xZZ"`)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, raw[2], []byte("\xffAxZZ"))

	e := splitErr(t, `GET "abc`)
	eq(t, e.Kind, apperr.Invalid)
	eq(t, *e.Position, 4)
	eq(t, splitErr(t, "GET 'abc").Kind, apperr.Invalid)
	eq(t, splitErr(t, `GET "a\`).Kind, apperr.Invalid)
	e = splitErr(t, `GET "a"b`)
	eq(t, e.Kind, apperr.Invalid)
	eq(t, *e.Position, 6)
	// Positions count characters, not bytes.
	e = splitErr(t, `ECHO ação "x`)
	eq(t, *e.Position, 10)
}

func resp(t *testing.T, raw string) value {
	t.Helper()
	v, err := parseReply([]byte(raw))
	if err != nil {
		t.Fatalf("%q: %v", raw, err)
	}
	return v
}

type table struct {
	cols []model.ColumnInfo
	rows []model.Row
	grid *grid
}

func tab(t *testing.T, name, line string, v value, maxRows int) table {
	t.Helper()
	a, err := SplitArgs(line)
	if err != nil {
		t.Fatal(err)
	}
	g := tabulate(name, a, v, maxRows)
	c, r := g.finish()
	return table{c, r, g}
}

func (tb table) names() []string {
	out := make([]string, len(tb.cols))
	for i, c := range tb.cols {
		out[i] = c.Name
	}
	return out
}

// row shows a row with NULL as "<nil>".
func (tb table) row(i int) []string {
	out := make([]string, len(tb.rows[i]))
	for j, v := range tb.rows[i] {
		if v == nil {
			out[j] = "<nil>"
		} else {
			out[j] = *v
		}
	}
	return out
}

func TestFormatsScalars(t *testing.T) {
	tb := tab(t, "GET", "GET k", bulk("a b\n"), 0)
	eq(t, tb.names(), []string{"value"})
	eq(t, tb.cols[0].Kind, model.KindText)
	eq(t, tb.row(0), []string{"a b\n"})

	tb = tab(t, "INCR", "INCR k", integer(42), 0)
	eq(t, tb.cols[0].Kind, model.KindNumber)
	eq(t, tb.cols[0].TypeName, "integer")
	eq(t, tb.row(0), []string{"42"})

	tb = tab(t, "ZSCORE", "ZSCORE z m", resp(t, ",1.5\r\n"), 0)
	eq(t, tb.cols[0].Kind, model.KindNumber)
	eq(t, tb.row(0), []string{"1.5"})
	eq(t, doubleText(3.0), "3")
	eq(t, doubleText(resp(t, ",inf\r\n").f), "inf")
	eq(t, doubleText(1e300), "1e300")
	eq(t, doubleText(1.5e-30), "1.5e-30")
	eq(t, doubleText(0.1), "0.1")

	tb = tab(t, "X", "X", resp(t, "#t\r\n"), 0)
	eq(t, tb.cols[0].Kind, model.KindBool)
	eq(t, tb.row(0), []string{"true"})

	tb = tab(t, "GET", "GET k", resp(t, "$-1\r\n"), 0)
	eq(t, tb.row(0), []string{"<nil>"})
	tb = tab(t, "GET", "GET k", resp(t, "_\r\n"), 0)
	eq(t, tb.row(0), []string{"<nil>"})
	tb = tab(t, "SET", "SET k v", resp(t, "+OK\r\n"), 0)
	eq(t, tb.row(0), []string{"OK"})
	tb = tab(t, "X", "X", resp(t, "(3492890328409238509324850943850943825024385\r\n"), 0)
	eq(t, tb.row(0), []string{"3492890328409238509324850943850943825024385"})
	tb = tab(t, "X", "X", resp(t, "=15\r\ntxt:Some string\r\n"), 0)
	eq(t, tb.row(0), []string{"Some string"})
	// An attribute is dropped, the reply it describes kept.
	tb = tab(t, "GET", "GET k", resp(t, "|1\r\n+ttl\r\n:3600\r\n$1\r\nv\r\n"), 0)
	eq(t, tb.row(0), []string{"v"})
}

func TestEscapesBinaryStrings(t *testing.T) {
	eq(t, text([]byte("\xff\x00a\"\\")), `"\xff\x00a\"\\"`)
	eq(t, text([]byte("ação\n")), "ação\n")
	eq(t, text([]byte("a\x00b")), `"a\x00b"`)
	eq(t, repr([]byte("\x07\x08\t\r\n ")), `"\a\b\t\r\n "`)
	tb := tab(t, "GET", "GET k", value{typ: vBulk, s: []byte{0xff, 'a'}}, 0)
	eq(t, tb.row(0), []string{`"\xffa"`})
}

func TestFormatsMapsAndArrays(t *testing.T) {
	// RESP3 HGETALL.
	m := resp(t, "%2\r\n$2\r\nf1\r\n$2\r\nv1\r\n$2\r\nf2\r\n:7\r\n")
	tb := tab(t, "HGETALL", "HGETALL h", m, 0)
	eq(t, tb.names(), []string{"field", "value"})
	eq(t, tb.cols[1].TypeName, "mixed")
	eq(t, tb.row(1), []string{"f2", "7"})
	tb = tab(t, "HGETALL", "HGETALL h", m, 1)
	eq(t, len(tb.rows), 1)
	eq(t, tb.grid.truncated, true)

	// RESP2 HGETALL: a flat list.
	flat := resp(t, "*4\r\n$1\r\na\r\n$1\r\n1\r\n$1\r\nb\r\n$1\r\n2\r\n")
	tb = tab(t, "HGETALL", "HGETALL h", flat, 0)
	eq(t, tb.names(), []string{"field", "value"})
	eq(t, tb.row(0), []string{"a", "1"})
	// Other commands: index and value.
	tb = tab(t, "LRANGE", "LRANGE l 0 -1", flat, 3)
	eq(t, tb.names(), []string{"#", "value"})
	eq(t, tb.cols[0].Kind, model.KindNumber)
	eq(t, tb.row(2), []string{"3", "b"})
	eq(t, tb.grid.truncated, true)

	// RESP3 ZRANGE WITHSCORES: [member, score] pairs.
	z := resp(t, "*2\r\n*2\r\n$1\r\na\r\n,1\r\n*2\r\n$1\r\nb\r\n,2.5\r\n")
	tb = tab(t, "ZRANGE", "ZRANGE z 0 -1 WITHSCORES", z, 0)
	eq(t, tb.names(), []string{"member", "score"})
	eq(t, tb.cols[1].Kind, model.KindNumber)
	eq(t, tb.row(1), []string{"b", "2.5"})
	tb = tab(t, "LMPOP", "X", z, 0)
	eq(t, tb.names(), []string{"1", "2"})
	// RESP2 ZRANGE WITHSCORES: flat, scores as strings.
	flat = resp(t, "*2\r\n$1\r\na\r\n$1\r\n1\r\n")
	tb = tab(t, "ZRANGE", "ZRANGE z 0 -1 withscores", flat, 0)
	eq(t, tb.names(), []string{"member", "score"})
	eq(t, tb.cols[1].Kind, model.KindNumber)
	eq(t, tb.row(0), []string{"a", "1"})

	// Nested values: compact JSON-like text.
	nested := resp(t, "*2\r\n*2\r\n$3\r\n1-0\r\n*2\r\n$1\r\nf\r\n$3\r\na\"b\r\n$1\r\nx\r\n")
	tb = tab(t, "XRANGE", "XRANGE s - +", nested, 0)
	eq(t, tb.names(), []string{"#", "value"})
	eq(t, tb.cols[1].Kind, model.KindText)
	eq(t, tb.row(0), []string{"1", `["1-0",["f","a\"b"]]`})
	deep := resp(t, "*1\r\n%1\r\n$1\r\nk\r\n~2\r\n_\r\n$1\r\n\xff\r\n")
	tb = tab(t, "X", "X", deep, 0)
	eq(t, tb.cols[1].Kind, model.KindJSON)
	eq(t, tb.row(0)[1], `{"k":[null,"\xff"]}`)
	// Map keys that are not strings become JSON strings; doubles that are
	// not finite are quoted.
	odd := resp(t, "*1\r\n%2\r\n:1\r\n,inf\r\n$1\r\n\x01\r\n#f\r\n")
	tb = tab(t, "X", "X", odd, 0)
	eq(t, tb.row(0)[1], `{"1":"inf","\u0001":false}`)

	// EXEC with an error inside.
	exec := resp(t, "*2\r\n+OK\r\n-WRONGTYPE Operation against a key\r\n")
	tb = tab(t, "EXEC", "EXEC", exec, 0)
	eq(t, tb.row(1), []string{"2", "(error) WRONGTYPE Operation against a key"})

	// Empty list.
	tb = tab(t, "KEYS", "KEYS x*", array([]value{}), 0)
	eq(t, tb.names(), []string{"#", "value"})
	eq(t, len(tb.rows), 0)

	// Map order is the server's.
	ordered := resp(t, "%3\r\n$1\r\nz\r\n:1\r\n$1\r\na\r\n:2\r\n$1\r\nm\r\n:3\r\n")
	tb = tab(t, "HGETALL", "HGETALL h", ordered, 0)
	eq(t, []string{tb.row(0)[0], tb.row(1)[0], tb.row(2)[0]}, []string{"z", "a", "m"})
}

func TestScanRepliesShowTheCursor(t *testing.T) {
	v := resp(t, "*2\r\n$2\r\n17\r\n*4\r\n$1\r\nf\r\n$1\r\nv\r\n$1\r\ng\r\n$1\r\nw\r\n")
	tb := tab(t, "HSCAN", "HSCAN h 0", v, 0)
	eq(t, tb.names(), []string{"field", "value"})
	eq(t, len(tb.rows), 2)
	eq(t, tb.grid.notices, []string{"Next cursor: 17"})
	tb = tab(t, "SSCAN", "SSCAN s 0", v, 0)
	eq(t, tb.names(), []string{"#", "value"})
	eq(t, len(tb.rows), 4)
	done := resp(t, "*2\r\n$1\r\n0\r\n*0\r\n")
	tb = tab(t, "SCAN", "SCAN 0", done, 0)
	eq(t, tb.grid.notices, []string{"Next cursor: 0 (the scan is complete)."})
}

func TestParsesInfo(t *testing.T) {
	info := "# Server\r\nredis_version:7.4.1\r\nredis_mode:standalone\r\n\r\n# Keyspace\r\ndb0:keys=3,expires=0,avg_ttl=0\r\n"
	tb := tab(t, "INFO", "INFO", bulk(info), 0)
	eq(t, tb.names(), []string{"section", "key", "value"})
	eq(t, len(tb.rows), 3)
	eq(t, tb.row(0), []string{"Server", "redis_version", "7.4.1"})
	eq(t, tb.row(2), []string{"Keyspace", "db0", "keys=3,expires=0,avg_ttl=0"})
	tb = tab(t, "INFO", "INFO", bulk(info), 2)
	eq(t, len(tb.rows), 2)
	eq(t, tb.grid.truncated, true)
	// RESP3 sends INFO as a verbatim string.
	tb = tab(t, "INFO", "INFO", resp(t, "=19\r\ntxt:# A\r\nk:v\r\nx:1:2\r\n"), 0)
	eq(t, tb.row(1), []string{"A", "x", "1:2"})

	eq(t, productVersion(info), "Redis 7.4.1")
	eq(t, productVersion("redis_version:7.2.4\r\nserver_name:valkey\r\nvalkey_version:8.1.0\r\n"), "Valkey 8.1.0")
	eq(t, productVersion("dragonfly_version:df-v1.27.1\r\n"), "Dragonfly 1.27.1")
	eq(t, productVersion(""), "Redis")
}

func TestMapsErrorsAndKinds(t *testing.T) {
	err := serverError(resp(t, "-WRONGTYPE Operation against a key\r\n"))
	eq(t, err.Kind, apperr.Database)
	eq(t, err.Code, "WRONGTYPE")
	eq(t, err.Message, "Operation against a key")
	err = serverError(resp(t, "-MOVED 3999 127.0.0.1:6381\r\n"))
	eq(t, err.Code, "MOVED")
	eq(t, err.Message, "The key is served by another node (3999 127.0.0.1:6381). Redis Cluster is not supported yet.")
	err = serverError(resp(t, "-UNBLOCKED client unblocked via CLIENT UNBLOCK\r\n"))
	eq(t, err.Kind, apperr.Cancelled)
	err = serverError(resp(t, "-ERR\r\n"))
	eq(t, err.Message, "ERR")
	err = serverError(resp(t, "!21\r\nSYNTAX invalid syntax\r\n"))
	eq(t, err.Code, "SYNTAX")
	eq(t, err.Message, "invalid syntax")

	eq(t, keyKind("ReJSON-RL"), "json")
	eq(t, keyKind("zset"), "zset")
	eq(t, keyKind("TSDB-TYPE"), "tsdb-type")
	eq(t, keyKind("none"), "")

	db := func(s string) any {
		n, ok := parseDB(s)
		if !ok {
			return nil
		}
		return n
	}
	eq(t, db(""), int64(0))
	eq(t, db(" 3 "), int64(3))
	eq(t, db("db12"), int64(12))
	eq(t, db("DB2"), int64(2))
	eq(t, db("x"), nil)
	eq(t, db("-1"), nil)
}

func TestTracksMulti(t *testing.T) {
	var st state
	a := func(l string) [][]byte {
		v, err := SplitArgs(l)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	ok := resp(t, "+OK\r\n")
	trackState(&st, "MULTI", a("MULTI"), ok, nil)
	eq(t, st.inMulti, true)
	trackState(&st, "SELECT", a("SELECT 4"), simple("QUEUED"), nil)
	eq(t, st.db, int64(0))
	eq(t, *st.queuedSelect, int64(4))
	errReply := resp(t, "-ERR unknown command\r\n")
	trackState(&st, "NOPE", a("NOPE"), errReply, nil)
	eq(t, st.inMulti, true)
	trackState(&st, "EXEC", a("EXEC"), array([]value{ok}), nil)
	eq(t, st.inMulti, false)
	eq(t, st.db, int64(4))
	trackState(&st, "MULTI", a("MULTI"), ok, nil)
	trackState(&st, "EXEC", a("EXEC"), resp(t, "-EXECABORT Transaction discarded\r\n"), nil)
	eq(t, st.inMulti, false)
	trackState(&st, "SELECT", a("SELECT 2"), ok, nil)
	eq(t, st.db, int64(2))
	trackState(&st, "SELECT", a("SELECT 99"), errReply, nil)
	eq(t, st.db, int64(2))
	// A lost connection ends the transaction.
	trackState(&st, "MULTI", a("MULTI"), ok, nil)
	trackState(&st, "GET", a("GET k"), value{}, apperr.New(apperr.Connection, "gone"))
	eq(t, st.inMulti, false)
	trackState(&st, "RESET", a("RESET"), simple("RESET"), nil)
	eq(t, st.db, int64(0))
}

func TestParsesReplies(t *testing.T) {
	for _, bad := range []string{"", "$5\r\nab\r\n", "*2\r\n:1\r\n", "?x\r\n", ":x\r\n"} {
		if _, err := parseReply([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	v := resp(t, "*-1\r\n")
	eq(t, v.typ, vNil)
	v = resp(t, ">2\r\n+message\r\n:1\r\n")
	eq(t, v.typ, vPush)
	eq(t, typeName(v), "array")
	v = resp(t, "$4\r\na\r\nb\r\n")
	eq(t, v.s, []byte("a\r\nb"))
}
