package mcp

import (
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func one(sql string, engine model.Engine) (string, error) {
	c, err := oneStatement(sql, engine)
	if err != nil {
		return "", err
	}
	return c.sql, nil
}

func read(sql string, engine model.Engine) error {
	c, err := oneStatement(sql, engine)
	if err != nil {
		return err
	}
	return checkRead(c, engine)
}

func mustOne(t *testing.T, sql string, engine model.Engine) *checked {
	t.Helper()
	c, err := oneStatement(sql, engine)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return c
}

func TestSingleStatementWithTrailingTerminators(t *testing.T) {
	cases := []struct {
		sql    string
		engine model.Engine
		want   string
	}{
		{"select 1;", model.Postgres, "select 1"},
		{"select 1 ; ;  -- done", model.Postgres, "select 1"},
		{"select 1\n/\n", model.Oracle, "select 1"},
		{"select 1;\n/", model.Oracle, "select 1"},
	}
	for _, c := range cases {
		if got, err := one(c.sql, c.engine); err != nil || got != c.want {
			t.Errorf("%q: %q %v", c.sql, got, err)
		}
	}
	if _, err := one("  -- nothing\n ; ", model.SQLite); err == nil {
		t.Error("empty text accepted")
	}
}

func TestMultipleStatementsAreRefused(t *testing.T) {
	for _, engine := range []model.Engine{model.Postgres, model.Oracle, model.MySQL, model.SQLServer, model.SQLite} {
		for _, sql := range []string{"select 1; select 2", "select 1;delete from t"} {
			if _, err := one(sql, engine); err == nil {
				t.Errorf("%s: %s", engine, sql)
			}
		}
	}
	if _, err := one("select 1\n/\nselect 2", model.Oracle); err == nil {
		t.Error("oracle slash")
	}
	_, err := one("select 1; select 2", model.Postgres)
	if err == nil || err.Error() != "Send one statement per call; this text has 2 statements." {
		t.Errorf("message: %v", err)
	}
}

func TestSemicolonsInsideQuotesAndComments(t *testing.T) {
	cases := []struct {
		engine model.Engine
		sql    string
	}{
		{model.Postgres, "select 'a;b', \"c;d\" -- ;\n from t /* ; /* ; */ ; */"},
		{model.Postgres, "select $$a;b$$, $fn$ x; $$ ; $fn$"},
		{model.Postgres, `select E'it\'s; here'`},
		{model.Postgres, "select 'it''s; here'"},
		{model.Postgres, "select $1::int"},
		{model.Oracle, "select q'[a ; it's]' from dual"},
		{model.Oracle, "select nq'{;}' from dual"},
		{model.MySQL, "select `a;b`, 'x;y' # ;\n from t"},
		{model.MySQL, "select 'it''s;'"},
		{model.SQLServer, "select [a;]]b] from t"},
		{model.SQLServer, "select 1 /* /* ; */ ; */"},
		{model.SQLite, "select [a;b], `c;d`, \"e;f\" from t"},
	}
	for _, c := range cases {
		if _, err := one(c.sql, c.engine); err != nil {
			t.Errorf("%s: %s: %v", c.engine, c.sql, err)
		}
	}
}

func TestDialectSpecificTraps(t *testing.T) {
	refused := []struct {
		sql    string
		engine model.Engine
	}{
		// Non-nested comments end at the first */ in MySQL, Oracle and SQLite.
		{"select 1 /* /* */ ; delete from t */", model.MySQL},
		{"select 1 /* /* */ ; delete from t */", model.SQLite},
		// MySQL `--` needs a space.
		{"select 1--1; delete from t", model.MySQL},
		// Backslash escapes: one statement only if it is one either way.
		{`select 'a\'; delete from t; -- '`, model.MySQL},
		{"select 1 /*! ; delete from t */", model.MySQL},
		// Unterminated text is refused, not guessed.
		{"select 'abc", model.Postgres},
		{"select $x$ abc", model.Postgres},
		{"select 1 /* open", model.SQLServer},
	}
	for _, c := range refused {
		if _, err := one(c.sql, c.engine); err == nil {
			t.Errorf("%s: %s", c.engine, c.sql)
		}
	}
	_, err := one("select 'abc", model.Postgres)
	if err == nil || err.Error() != unterminated {
		t.Errorf("unterminated: %v", err)
	}
}

func TestRoutineBodiesAreOneStatement(t *testing.T) {
	plsql := "begin\n  update t set a = 1;\n  commit;\nend;\n/"
	if got, err := one(plsql, model.Oracle); err != nil || got != "begin\n  update t set a = 1;\n  commit;\nend;" {
		t.Errorf("plsql: %q %v", got, err)
	}
	if _, err := one("begin null; end;\n/\nselect 1 from dual", model.Oracle); err == nil {
		t.Error("plsql then select")
	}
	if _, err := one("CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END", model.MySQL); err != nil {
		t.Error(err)
	}
	if _, err := one("CREATE TRIGGER tr AFTER INSERT ON t BEGIN UPDATE u SET n = n + 1; END;", model.SQLite); err != nil {
		t.Error(err)
	}
}

func TestClassifierAcceptsReads(t *testing.T) {
	cases := []struct {
		sql    string
		engine model.Engine
	}{
		{"SELECT * FROM t", model.Postgres},
		{"(select 1) union (select 2)", model.Postgres},
		{"with x as (select 1) select * from x", model.SQLServer},
		{"select * from t for update", model.Oracle},
		{"select * from t for no key update", model.Postgres},
		{"show tables", model.MySQL},
		{"explain select 1", model.MySQL},
		{"values (1), (2)", model.SQLite},
		{"select 'insert into t'", model.Postgres},
		{"select last_update, \"delete\" from t", model.Postgres},
		{"pragma table_info('t')", model.SQLite},
		{"PRAGMA main.user_version", model.SQLite},
	}
	for _, c := range cases {
		if err := read(c.sql, c.engine); err != nil {
			t.Errorf("%s: %s: %v", c.engine, c.sql, err)
		}
	}
}

func TestClassifierRefusesWrites(t *testing.T) {
	cases := []struct {
		engine model.Engine
		sql    string
	}{
		{model.Postgres, "delete from t"},
		{model.Postgres, "with d as (delete from t returning *) select * from d"},
		{model.Postgres, "select * into t2 from t"},
		{model.Postgres, "select 1into t2"},
		{model.Postgres, "explain analyze delete from t"},
		{model.Postgres, "explain (analyze, costs off) select 1"},
		{model.Postgres, "select set_config('default_transaction_read_only', 'off', false)"},
		{model.Postgres, "select nextval('s')"},
		{model.Postgres, "copy t to stdout"},
		{model.Postgres, "call p()"},
		{model.MySQL, "select * from t into outfile '/tmp/x'"},
		{model.MySQL, "explain analyze select 1"},
		{model.MySQL, "replace into t values (1)"},
		{model.SQLServer, "select 1 delete from t"},
		{model.SQLServer, "select 1 exec sp_who"},
		{model.SQLServer, "with c as (select * from t) update c set a = 1"},
		{model.SQLServer, "select * from openquery(srv, 'delete x')"},
		{model.SQLServer, "select 1 delete from t"},
		{model.Oracle, "begin null; end;"},
		{model.Oracle, "merge into t using u on (1 = 1) when matched then update set a = 1"},
		{model.SQLite, "pragma user_version = 5"},
		{model.SQLite, "pragma query_only(0)"},
		{model.SQLite, "pragma writable_schema"},
		{model.SQLite, "attach 'x.db' as x"},
		{model.SQLite, "with x as (select 1) insert into t select * from x"},
	}
	for _, c := range cases {
		if err := read(c.sql, c.engine); err == nil {
			t.Errorf("%s: %s", c.engine, c.sql)
		}
	}
	if err := read("delete from t", model.Postgres); err == nil || err.Error() != "DELETE is not a read statement." {
		t.Errorf("message: %v", err)
	}
}

func TestWriteCheckRefusesTransactionControl(t *testing.T) {
	write := func(sql string, engine model.Engine) error {
		return checkWrite(mustOne(t, sql, engine), engine)
	}
	if err := write("update t set a = 1", model.Postgres); err != nil {
		t.Error(err)
	}
	if err := write("begin update t set a = 1; end;", model.Oracle); err != nil {
		t.Error(err)
	}
	for _, c := range []struct {
		sql    string
		engine model.Engine
	}{
		{"begin", model.Postgres},
		{"start transaction", model.MySQL},
		{"commit", model.Oracle},
		{"begin tran", model.SQLServer},
		{"set autocommit = 0", model.MySQL},
		{"set implicit_transactions on", model.SQLServer},
	} {
		if err := write(c.sql, c.engine); err == nil {
			t.Errorf("%s: %s", c.engine, c.sql)
		}
	}
}

func TestCQLStatementsAndBatches(t *testing.T) {
	cql := func(sql string) (string, error) { return one(sql, model.Cassandra) }
	if got, err := cql("select * from ks.t;"); err != nil || got != "select * from ks.t" {
		t.Errorf("%q %v", got, err)
	}
	for _, sql := range []string{
		"select 1 from t; select 2 from t",
		"select 1 from t; delete from t where k = 1;",
		"  -- nothing\n // nothing\n ; ",
	} {
		if _, err := cql(sql); err == nil {
			t.Errorf("%s", sql)
		}
	}
	batch := "BEGIN BATCH\n INSERT INTO ks.t (k) VALUES (1);\n INSERT INTO ks.t (k) VALUES (2);\nAPPLY BATCH;"
	if got, err := cql(batch); err != nil || !strings.HasSuffix(got, "APPLY BATCH") {
		t.Errorf("batch: %q %v", got, err)
	}
	for _, head := range []string{"begin unlogged batch", "BEGIN COUNTER BATCH"} {
		sql := head + " update t set c = c + 1 where k = 1; apply batch"
		if _, err := cql(sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	// Whatever follows APPLY BATCH is a second statement.
	for _, sql := range []string{batch + " select 1 from t", batch + " delete from t where k = 1;"} {
		if _, err := cql(sql); err == nil {
			t.Errorf("%s", sql)
		}
	}
	// Other BEGIN statements still split at `;`.
	if _, err := cql("begin; select 1 from t"); err == nil {
		t.Error("begin; select")
	}
}

func TestCQLLexerHidesSemicolonsAndKeywords(t *testing.T) {
	for _, sql := range []string{
		"select 'a;b', \"c;d\" from t -- ;\n where k = 1",
		"select 'it''s; here' from t // ; delete from t\n",
		"select \"we\"\"ird;\" from t /* ; /* */",
		"create function f(a int) returns null on null input returns int language java as $$ return a; $$",
		"select $$a;b$$ from t",
	} {
		if _, err := one(sql, model.Cassandra); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	// Block comments do not nest, `\` does not escape in strings.
	for _, sql := range []string{
		"select 1 /* /* */ ; delete from t */",
		`select 'a\'; delete from t; -- '`,
		"select 'abc",
		"select $$ abc",
		"select 1 /* open",
	} {
		if _, err := one(sql, model.Cassandra); err == nil {
			t.Errorf("%s", sql)
		}
	}
	// A comment hides a write word from the classifier too.
	if err := read("select a from t -- delete\n", model.Cassandra); err != nil {
		t.Error(err)
	}
}

func TestCQLClassifier(t *testing.T) {
	cql := func(sql string) error { return read(sql, model.Cassandra) }
	for _, sql := range []string{
		"SELECT * FROM ks.t WHERE k = 1 LIMIT 10",
		"select * from ks.t where c > 1 allow filtering",
		"select \"insert\", 'delete from t' from t",
		"select writetime(v), ttl(v) from t",
		"LIST ROLES",
		"list all permissions of alice",
		"LIST USERS",
	} {
		if err := cql(sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if err := cql("describe keyspaces"); err == nil || !strings.Contains(err.Error(), "cqlsh") {
		t.Errorf("describe: %v", err)
	}
	for _, sql := range []string{
		"desc table ks.t",
		"insert into t (k) values (1)",
		"update t set v = 1 where k = 1",
		"delete from t where k = 1",
		"begin batch insert into t (k) values (1); apply batch",
		"create table t (k int primary key)",
		"alter table t add c int",
		"drop table t",
		"truncate t",
		"grant select on t to bob",
		"revoke select on t from bob",
		"use ks",
		"with x as (select 1) select * from x",
		"explain select * from t",
		"select * from t where k = 1 delete from t",
		"select * into t2 from t",
	} {
		if err := cql(sql); err == nil {
			t.Errorf("%s", sql)
		}
	}
}

func TestCQLWriteCheck(t *testing.T) {
	write := func(sql string) error {
		return checkWrite(mustOne(t, sql, model.Cassandra), model.Cassandra)
	}
	for _, sql := range []string{
		"insert into ks.t (k) values (1)",
		"create table ks.t (k int primary key)",
		"begin batch insert into t (k) values (1); apply batch",
		"BEGIN UNLOGGED BATCH delete from t where k = 1; APPLY BATCH",
		"BEGIN COUNTER BATCH update t set c = c + 1; APPLY BATCH",
	} {
		if err := write(sql); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		"begin transaction",
		"commit transaction",
		"start transaction",
		"commit",
		"rollback",
		"use ks",
	} {
		if err := write(sql); err == nil {
			t.Errorf("%s", sql)
		}
	}
}

func TestExplainTakesTheStatement(t *testing.T) {
	if err := checkExplain(mustOne(t, "explain select 1", model.Postgres)); err == nil {
		t.Error("explain explain")
	}
	if err := checkExplain(mustOne(t, "update t set a = 1", model.Postgres)); err != nil {
		t.Error(err)
	}
}

func TestRedisAllowlist(t *testing.T) {
	for _, cmd := range []string{
		"GET key",
		"hgetall \"user:1\"",
		"SCAN 0 MATCH user:* COUNT 100",
		"MEMORY USAGE key",
		"OBJECT ENCODING key",
	} {
		if err := checkRedis(cmd, false); err != nil {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	for _, cmd := range []string{
		"set key 1",
		"DEL key",
		"MEMORY PURGE",
		"CONFIG GET *",
		"GET a\nDEL a",
		"",
	} {
		if err := checkRedis(cmd, false); err == nil {
			t.Errorf("%q", cmd)
		}
	}
	if err := checkRedis("KEYS *", false); err == nil || !strings.Contains(err.Error(), "SCAN") {
		t.Errorf("keys: %v", err)
	}
	// Write access lifts the allowlist but not the session commands.
	if err := checkRedis("SET key 1", true); err != nil {
		t.Error(err)
	}
	for _, cmd := range []string{"MULTI", "select 2"} {
		if err := checkRedis(cmd, true); err == nil {
			t.Errorf("%s", cmd)
		}
	}
	if err := checkRedis(`GET "open`, false); err == nil || err.Error() != "Unbalanced quotes in the command." {
		t.Errorf("quotes: %v", err)
	}
}

func TestRefusesEffectsThatOutliveARollback(t *testing.T) {
	for _, c := range []struct {
		engine model.Engine
		sql    string
	}{
		{model.SQLServer, "SELECT NEXT VALUE FOR dbo.seq"},
		{model.MariaDB, "select next value for s"},
		{model.MySQL, "SELECT GET_LOCK('x', 1)"},
		{model.Postgres, "select pg_advisory_lock(1)"},
		{model.Postgres, "select lo_creat(-1)"},
	} {
		if err := checkRead(mustOne(t, c.sql, c.engine), c.engine); err == nil {
			t.Errorf("%s", c.sql)
		}
	}
	if err := checkRead(mustOne(t, "select pg_advisory_xact_lock(1)", model.Postgres), model.Postgres); err != nil {
		t.Error(err)
	}
}
