package redis

// Tests against a real server. They only run with LQ_REDIS_HOST set (and
// optionally LQ_REDIS_PORT, default 6379, and LQ_REDIS_PASSWORD).

import (
	"context"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func redisProfile(t *testing.T) (model.ConnectionProfile, *string) {
	t.Helper()
	host := os.Getenv("LQ_REDIS_HOST")
	if host == "" {
		t.Skip("LQ_REDIS_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Name = "test"
	p.Engine = model.Redis
	p.Host = host
	p.Port = defaultPort
	if port, err := strconv.ParseUint(os.Getenv("LQ_REDIS_PORT"), 10, 16); err == nil {
		p.Port = uint16(port)
	}
	p.SslMode = model.SslDisable
	var password *string
	if pw := os.Getenv("LQ_REDIS_PASSWORD"); pw != "" {
		password = &pw
	}
	return p, password
}

func redisSession(t *testing.T) *Session {
	t.Helper()
	p, password := redisProfile(t)
	s, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func execRows(t *testing.T, s *Session, line string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: line, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return r
}

func columnNames(r *model.ExecResult) []string {
	out := make([]string, len(r.Columns))
	for i, c := range r.Columns {
		out[i] = c.Name
	}
	return out
}

// rowTexts shows a row with NULL as "<nil>".
func rowTexts(row model.Row) []string {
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

func TestRedisConnectsAndReportsVersion(t *testing.T) {
	s := redisSession(t)
	v := s.ServerVersion()
	if !strings.HasPrefix(v, "Redis ") && !strings.HasPrefix(v, "Valkey ") {
		t.Fatalf("version: %s", v)
	}
	eq(t, *s.CurrentSchema(), "db0")
	if s.CurrentUser() == nil {
		t.Fatal("no current user")
	}
	eq(t, s.TxState(), model.TxState{Autocommit: true})
	if run(t, s, "# comment").Columns != nil || run(t, s, "// comment").Columns != nil {
		t.Fatal("a comment returned columns")
	}
	eq(t, first(run(t, s, "PING")), "PONG")

	// prefer falls back to plain TCP on a server without TLS.
	p, password := redisProfile(t)
	p.SslMode = model.SslPrefer
	p.Database = "2"
	started := time.Now()
	ps, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("prefer: %v", err)
	}
	defer ps.Close()
	if time.Since(started) > 10*time.Second {
		t.Fatalf("prefer took %v", time.Since(started))
	}
	eq(t, *ps.CurrentSchema(), "db2")

	// ACL user: right and wrong password.
	run(t, s, "ACL SETUSER lq_test on >lq-secret ~* &* +@all")
	defer run(t, s, "ACL DELUSER lq_test")
	p.SslMode = model.SslDisable
	p.User = "lq_test"
	u, err := Connect(context.Background(), p, model.Str("lq-secret"))
	if err != nil {
		t.Fatalf("acl user: %v", err)
	}
	defer u.Close()
	eq(t, *u.CurrentUser(), "lq_test")
	_, err = Connect(context.Background(), p, model.Str("wrong"))
	if err == nil {
		t.Fatal("connected with a wrong password")
	}
	e := apperr.From(err)
	eq(t, e.Kind, apperr.Connection)
	eq(t, e.Code, "WRONGPASS")
}

func TestRedisSetsAndGetsStrings(t *testing.T) {
	s := redisSession(t)
	eq(t, first(run(t, s, `SET "lq:t:str key" "a b\n"`)), "OK")
	r := run(t, s, `GET "lq:t:str key"`)
	eq(t, first(r), "a b\n")
	eq(t, r.Columns[0].Name, "value")
	run(t, s, `SET lq:t:bin "\xff\x00ok"`)
	eq(t, first(run(t, s, "GET lq:t:bin")), `"\xff\x00ok"`)
	eq(t, first(run(t, s, "GET lq:t:missing")), "<nil>")
	r = run(t, s, "INCRBY lq:t:n 5")
	eq(t, r.Columns[0].Kind, model.KindNumber)
	run(t, s, `DEL lq:t:n "lq:t:str key" lq:t:bin`)

	eq(t, runErr(t, s, `GET "abc`).Kind, apperr.Invalid)
}

func TestRedisHashesAndSortedSetsHaveColumns(t *testing.T) {
	s := redisSession(t)
	run(t, s, "DEL lq:t:h lq:t:z")
	run(t, s, `HSET lq:t:h f1 v1 f2 "v 2"`)
	r := run(t, s, "HGETALL lq:t:h")
	eq(t, columnNames(r), []string{"field", "value"})
	rows := make([][]string, len(r.Rows))
	for i, row := range r.Rows {
		rows[i] = rowTexts(row)
	}
	slices.SortFunc(rows, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	eq(t, rows[1], []string{"f2", "v 2"})

	run(t, s, "ZADD lq:t:z 1 a 2.5 b")
	r = run(t, s, "ZRANGE lq:t:z 0 -1 WITHSCORES")
	eq(t, columnNames(r), []string{"member", "score"})
	eq(t, r.Columns[1].Kind, model.KindNumber)
	eq(t, rowTexts(r.Rows[1]), []string{"b", "2.5"})

	e := runErr(t, s, "LPUSH lq:t:h x")
	eq(t, e.Kind, apperr.Database)
	eq(t, e.Code, "WRONGTYPE")
	run(t, s, "DEL lq:t:h lq:t:z")
}

func TestRedisLimitsRowsAndParsesInfo(t *testing.T) {
	s := redisSession(t)
	run(t, s, "DEL lq:t:list")
	values := make([]string, 50)
	for i := range values {
		values[i] = strconv.Itoa(i + 1)
	}
	run(t, s, "RPUSH lq:t:list "+strings.Join(values, " "))
	r := execRows(t, s, "LRANGE lq:t:list 0 -1", 10)
	eq(t, len(r.Rows), 10)
	eq(t, r.Truncated, true)
	eq(t, rowTexts(r.Rows[9]), []string{"10", "10"})
	r = execRows(t, s, "LRANGE lq:t:list 0 -1", 0)
	eq(t, len(r.Rows), 50)
	eq(t, r.Truncated, false)
	run(t, s, "DEL lq:t:list")

	r = run(t, s, "INFO server")
	eq(t, columnNames(r), []string{"section", "key", "value"})
	found := slices.ContainsFunc(r.Rows, func(row model.Row) bool {
		texts := rowTexts(row)
		return texts[0] == "Server" && texts[1] == "redis_version"
	})
	if !found {
		t.Fatal("INFO server has no redis_version row")
	}
}

func TestRedisListsDatabasesAndKeys(t *testing.T) {
	s := redisSession(t)
	run(t, s, "SET lq:t:home here")
	run(t, s, "SELECT 9")
	for _, line := range []string{
		"DEL lq:obj:str lq:obj:hash lq:obj:list lq:obj:set lq:obj:zset lq:obj:stream",
		"SET lq:obj:str v",
		"HSET lq:obj:hash f v",
		"RPUSH lq:obj:list a",
		"SADD lq:obj:set a",
		"ZADD lq:obj:zset 1 a",
		"XADD lq:obj:stream * f v",
	} {
		run(t, s, line)
	}
	schemas, err := s.ListSchemas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, schemas[0], "db9")
	run(t, s, "SELECT 0")
	schemas, err = s.ListSchemas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, schemas[0], "db0")

	objects, err := s.ListObjects(context.Background(), "db9")
	if err != nil {
		t.Fatal(err)
	}
	kind := func(name string) string {
		for _, o := range objects {
			if o.Name == name {
				return o.Kind
			}
		}
		return ""
	}
	eq(t, kind("lq:obj:str"), "string")
	eq(t, kind("lq:obj:hash"), "hash")
	eq(t, kind("lq:obj:list"), "list")
	eq(t, kind("lq:obj:set"), "set")
	eq(t, kind("lq:obj:zset"), "zset")
	eq(t, kind("lq:obj:stream"), "stream")
	sorted := slices.IsSortedFunc(objects, func(a, b model.DbObject) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	if !sorted {
		t.Fatal("objects are not sorted by kind and name")
	}
	// The session is back on its own database.
	eq(t, first(run(t, s, "GET lq:t:home")), "here")
	cols, err := s.ListColumns(context.Background(), "db9", "lq:obj:str")
	if err != nil || len(cols) != 0 {
		t.Fatalf("list columns: %v %v", cols, err)
	}
	run(t, s, "DEL lq:t:home")
}

func TestRedisTracksTransactions(t *testing.T) {
	s := redisSession(t)
	ctx := context.Background()
	_, err := s.SetAutocommit(ctx, false)
	eq(t, apperr.From(err).Kind, apperr.Invalid)
	st, err := s.SetAutocommit(ctx, true)
	if err != nil || !st.Autocommit {
		t.Fatalf("autocommit on: %v %v", st, err)
	}

	eq(t, run(t, s, "MULTI").InTransaction, true)
	r := run(t, s, "SET lq:t:tx 1")
	eq(t, first(r), "QUEUED")
	eq(t, r.InTransaction && s.TxState().InTransaction, true)
	r = run(t, s, "EXEC")
	eq(t, r.InTransaction || s.TxState().InTransaction, false)
	eq(t, *r.Rows[0][1], "OK")

	run(t, s, "MULTI")
	run(t, s, "SET lq:t:tx 2")
	st, err = s.EndTransaction(ctx, false)
	if err != nil || st.InTransaction {
		t.Fatalf("discard: %v %v", st, err)
	}
	eq(t, first(run(t, s, "GET lq:t:tx")), "1")

	run(t, s, "MULTI")
	e := runErr(t, s, "NOSUCHCOMMAND")
	eq(t, e.Code, "ERR")
	eq(t, s.TxState().InTransaction, true)
	_, err = s.EndTransaction(ctx, true)
	eq(t, apperr.From(err).Code, "EXECABORT")
	eq(t, s.TxState().InTransaction, false)
	run(t, s, "DEL lq:t:tx")
}

func TestRedisCancelsABlockingCommand(t *testing.T) {
	s := redisSession(t)
	started := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "BLPOP lq:never 30", MaxRows: 10})
		done <- err
	}()
	time.Sleep(time.Second)
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := apperr.From(<-done)
	eq(t, e.Kind, apperr.Cancelled)
	eq(t, e.Code, "UNBLOCKED")
	if time.Since(started) > 15*time.Second {
		t.Fatalf("cancel took %v", time.Since(started))
	}
	eq(t, first(run(t, s, "PING")), "PONG")
	// Nothing running: nothing to do.
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Cancelling the context interrupts the command too.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, err := s.Execute(ctx, model.ExecRequest{SQL: "BLPOP lq:never 30", MaxRows: 10})
		done <- err
	}()
	time.Sleep(time.Second)
	cancel()
	e = apperr.From(<-done)
	eq(t, e.Kind, apperr.Cancelled)
	eq(t, first(run(t, s, "PING")), "PONG")
}
