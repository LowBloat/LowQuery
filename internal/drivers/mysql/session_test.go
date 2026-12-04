package mysql

// Session tests against the scripted server in fake_test.go: the real
// go-sql-driver handshake, the takeover of its connection and the command
// phase, with and without CLIENT_DEPRECATE_EOF.

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func fakeProfile(port uint16) model.ConnectionProfile {
	p := model.DefaultProfile()
	p.Engine = model.MySQL
	p.Host = "127.0.0.1"
	p.Port = port
	p.User = "root"
	p.Database = "app"
	p.SslMode = model.SslPrefer
	return p
}

func connectFake(t *testing.T, srv *fakeServer) *Session {
	t.Helper()
	s, err := Connect(context.Background(), fakeProfile(srv.port()), nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// cells shows a row with NULL as "NULL".
func cells(row model.Row) []string {
	out := make([]string, len(row))
	for i, v := range row {
		if v == nil {
			out[i] = "NULL"
		} else {
			out[i] = *v
		}
	}
	return out
}

func sameCommands(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("commands:\n got %q\nwant %q", got, want)
	}
}

const sessionSQL = "SELECT VERSION(), CURRENT_USER(), DATABASE(), CONNECTION_ID()"

func answerSession(c *fakeConn) {
	c.result([]fakeCol{expr("VERSION()", typeVarString), expr("CURRENT_USER()", typeVarString),
		expr("DATABASE()", typeVarString), expr("CONNECTION_ID()", typeLongLong)},
		[][]string{{"8.4.2", "root@%", "app", "7"}}, 0, false)
}

func TestSessionOverFakeServer(t *testing.T) {
	t.Run("deprecate-eof", func(t *testing.T) { sessionScenario(t, true, false) })
	t.Run("eof", func(t *testing.T) { sessionScenario(t, false, false) })
	t.Run("mariadb", func(t *testing.T) { sessionScenario(t, true, true) })
}

func sessionScenario(t *testing.T, deprecateEOF, mariadb bool) {
	blob := fakeCol{schema: "app", table: "t", orgTable: "t", name: "b", orgName: "b", typ: typeBlob, charset: 63}
	big := strings.Repeat("\xab", 40000)
	var srv *fakeServer
	srv = newFakeServer(t, deprecateEOF, func(c *fakeConn, sql string) {
		ok := func() { c.ok(0, "", false) }
		switch {
		case sql == sessionSQL && mariadb:
			c.result([]fakeCol{expr("VERSION()", typeVarString), expr("CURRENT_USER()", typeVarString),
				expr("DATABASE()", typeVarString), expr("CONNECTION_ID()", typeLongLong)},
				[][]string{{"11.4.2-MariaDB-ubu2404", "root@%", "app", "7"}}, 0, false)
		case sql == sessionSQL:
			answerSession(c)
		case strings.HasPrefix(sql, "SET SESSION sql_select_limit"), sql == "DO 0":
			ok()
		case sql == "SELECT id, name, id * 2 AS dbl, b FROM t":
			c.result([]fakeCol{tcol("id", "id", typeLong), tcol("name", "name", typeVarString),
				expr("dbl", typeLongLong), blob},
				[][]string{{"1", "a", "2", "\x00\xff"}, {"2", nullValue, "4", ""}, {"3", "c", "6", "x"}}, 1, false)
		case sql == "SHOW WARNINGS LIMIT 100":
			c.result([]fakeCol{expr("Level", typeVarString), expr("Code", typeLong), expr("Message", typeVarString)},
				[][]string{{"Warning", "1292", "Truncated incorrect value"}}, 0, false)
		case sql == catalogSQL("app", "t"):
			c.result([]fakeCol{expr("TABLE_TYPE", typeVarString)}, [][]string{{"BASE TABLE"}}, 0, true)
			c.result([]fakeCol{expr("COLUMN_NAME", typeVarString), expr("COLUMN_TYPE", typeBlob),
				expr("IS_NULLABLE", typeVarString), expr("EXTRA", typeVarString)},
				[][]string{{"id", "int", "NO", "auto_increment"}, {"name", "varchar(20)", "YES", ""},
					{"b", "blob", "YES", ""}}, 0, true)
			c.result([]fakeCol{expr("INDEX_NAME", typeVarString), expr("COLUMN_NAME", typeVarString)},
				[][]string{{"PRIMARY", "id"}}, 0, false)
		case sql == "UPDATE t SET name = name; SELECT 1":
			c.ok(3, "Rows matched: 3  Changed: 0  Warnings: 0", true)
			c.result([]fakeCol{expr("1", typeLongLong)}, [][]string{{"1"}}, 0, false)
		case sql == "SELECT *\nFROMM x":
			c.fail(1064, "42000", "You have an error in your SQL syntax; check the manual that corresponds "+
				"to your MySQL server version for the right syntax to use near 'FROMM x' at line 2")
		case sql == "SET autocommit = 0":
			c.status = 0
			ok()
		case sql == "SET autocommit = 1":
			c.status = statusAutocommit
			ok()
		case sql == "INSERT INTO t VALUES (9)":
			c.status |= statusInTrans
			c.ok(1, "", false)
		case sql == "START TRANSACTION":
			c.status |= statusInTrans
			ok()
		case sql == "ROLLBACK", sql == "COMMIT":
			c.status &^= statusInTrans
			ok()
		case sql == "EXECUTE UPDATE `app`.`t` SET `name` = ? WHERE `id` = ? [\"a\", \"1\"]":
			c.ok(0, "Rows matched: 1  Changed: 0  Warnings: 0", false)
		case sql == "EXECUTE UPDATE `app`.`t` SET `name` = ? WHERE `id` = ? [\"z\", \"5\"]":
			c.ok(0, "", false)
		case sql == "EXECUTE SELECT COUNT(*) FROM `app`.`t` WHERE `id` = ? [\"5\"]":
			c.countResult(0)
		case sql == "SELECT n, b FROM big":
			rows := make([][]string, 1234)
			for i := range rows {
				rows[i] = []string{"1", nullValue}
			}
			rows[1][1] = big
			c.result([]fakeCol{expr("n", typeLong), blob}, rows, 0, false)
		case sql == "SELECT DATABASE()":
			c.result([]fakeCol{expr("DATABASE()", typeVarString)}, [][]string{{"app"}}, 0, false)
		case sql == "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA":
			c.result([]fakeCol{expr("SCHEMA_NAME", typeVarString)},
				[][]string{{"mysql"}, {"zeta"}, {"app"}, {"Alpha"}, {"sys"}}, 0, false)
		case strings.Contains(sql, "FROM information_schema.COLUMNS") &&
			strings.Contains(sql, "TABLE_SCHEMA = "+stringLiteral("app")+" AND TABLE_NAME = "+stringLiteral("t")):
			c.result([]fakeCol{expr("COLUMN_NAME", typeVarString), expr("COLUMN_TYPE", typeBlob),
				expr("IS_NULLABLE", typeVarString), expr("COLUMN_KEY", typeVarString),
				expr("COLUMN_DEFAULT IS NULL", typeLongLong), expr("COLUMN_DEFAULT", typeBlob),
				expr("EXTRA", typeVarString)},
				[][]string{{"id", "int", "NO", "PRI", "1", nullValue, "auto_increment"},
					{"name", "varchar(20)", "YES", "", "0", "x", ""}}, 0, false)
		case sql == "SHOW CREATE PROCEDURE `app`.`p`":
			c.result([]fakeCol{expr("Procedure", typeVarString), expr("sql_mode", typeVarString),
				expr("Create Procedure", typeBlob)},
				[][]string{{"p", "", "CREATE PROCEDURE `p`()\nSELECT 1"}}, 0, false)
		default:
			srv.t.Errorf("unexpected statement %q", sql)
			c.fail(1064, "42000", "unexpected statement")
		}
	})

	srv.mariadb.Store(mariadb)
	profile := fakeProfile(srv.port())
	version, defaultX := "MySQL 8.4.2", "'x'"
	if mariadb {
		profile.Engine = model.MariaDB
		// MariaDB writes COLUMN_DEFAULT as SQL already.
		version, defaultX = "MariaDB 11.4.2", "x"
	}
	s, err := Connect(context.Background(), profile, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = s.Close() }()
	if s.w.cacheMetadata != mariadb || s.w.deprecateEOF != deprecateEOF {
		t.Fatalf("capabilities: cache metadata %v, deprecate EOF %v", s.w.cacheMetadata, s.w.deprecateEOF)
	}
	ctx := context.Background()
	sameCommands(t, srv.take(), sessionSQL)
	if s.ServerVersion() != version || *s.CurrentUser() != "root@%" || *s.CurrentSchema() != "app" {
		t.Errorf("session: %q %q %q", s.ServerVersion(), *s.CurrentUser(), *s.CurrentSchema())
	}
	if s.TxState() != (model.TxState{Autocommit: true}) || s.Engine() != profile.Engine || s.connectionID != 7 {
		t.Errorf("state %+v, engine %s, id %d", s.TxState(), s.Engine(), s.connectionID)
	}

	// Row limit, warnings, values and the editable target.
	query := "SELECT id, name, id * 2 AS dbl, b FROM t"
	r, err := s.Execute(ctx, model.ExecRequest{SQL: query + " ;\n", MaxRows: 2})
	if err != nil {
		t.Fatal(err)
	}
	sameCommands(t, srv.take(), "SET SESSION sql_select_limit = 3", query, "SHOW WARNINGS LIMIT 100",
		"SET SESSION sql_select_limit = DEFAULT", catalogSQL("app", "t"))
	if len(r.Rows) != 2 || !r.Truncated || r.RowsAffected != nil {
		t.Fatalf("rows %d, truncated %v, affected %v", len(r.Rows), r.Truncated, r.RowsAffected)
	}
	if got := cells(r.Rows[0]); !reflect.DeepEqual(got, []string{"1", "a", "2", "0x00FF"}) {
		t.Errorf("row 1: %q", got)
	}
	if got := cells(r.Rows[1]); !reflect.DeepEqual(got, []string{"2", "NULL", "4", "0x"}) {
		t.Errorf("row 2: %q", got)
	}
	wantCols := []model.ColumnInfo{
		{Name: "id", TypeName: "INT", Kind: model.KindNumber},
		{Name: "name", TypeName: "VARCHAR", Kind: model.KindText},
		{Name: "dbl", TypeName: "BIGINT", Kind: model.KindNumber},
		{Name: "b", TypeName: "BLOB", Kind: model.KindBinary},
	}
	if !reflect.DeepEqual(r.Columns, wantCols) {
		t.Errorf("columns: %+v", r.Columns)
	}
	if !reflect.DeepEqual(r.Notices, []string{"Warning 1292: Truncated incorrect value"}) {
		t.Errorf("notices: %q", r.Notices)
	}
	target := r.Editable
	if target == nil {
		t.Fatalf("not editable: %v", strOrNil(r.ReadOnlyReason))
	}
	if *target.Schema != "app" || target.Table != "t" || !reflect.DeepEqual(target.Key, []int{0}) ||
		target.Columns[2] != nil || target.Columns[3].TypeName != "blob" {
		t.Errorf("target: %+v", target)
	}
	// The catalog is cached.
	if _, err := s.Execute(ctx, model.ExecRequest{SQL: query}); err != nil {
		t.Fatal(err)
	}
	sameCommands(t, srv.take(), query, "SHOW WARNINGS LIMIT 100")

	// Several results: affected rows of the statements without rows.
	r, err = s.Execute(ctx, model.ExecRequest{SQL: "UPDATE t SET name = name; SELECT 1", MaxRows: 10})
	if err != nil {
		t.Fatal(err)
	}
	if r.RowsAffected == nil || *r.RowsAffected != 3 || len(r.Rows) != 1 || *r.Rows[0][0] != "1" ||
		strOrNil(r.ReadOnlyReason) != notATable || len(r.Notices) != 0 {
		t.Errorf("multi: %+v", r)
	}
	srv.take()

	// Errors keep their code and position; the state is read again.
	_, err = s.Execute(ctx, model.ExecRequest{SQL: "SELECT *\nFROMM x;"})
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Database || e.Code != "1064 (42000)" || e.Position == nil || *e.Position != 9 {
		t.Fatalf("error: %+v", e)
	}
	sameCommands(t, srv.take(), "SELECT *\nFROMM x", "DO 0")

	// Manual transactions follow the server status flags.
	st, err := s.SetAutocommit(ctx, false)
	if err != nil || st != (model.TxState{}) {
		t.Fatalf("autocommit off: %+v %v", st, err)
	}
	r, err = s.Execute(ctx, model.ExecRequest{SQL: "INSERT INTO t VALUES (9)", MaxRows: 10})
	if err != nil || !r.InTransaction || *r.RowsAffected != 1 || r.Columns != nil || r.ReadOnlyReason != nil {
		t.Fatalf("insert: %+v %v", r, err)
	}
	if st, err := s.EndTransaction(ctx, false); err != nil || st.InTransaction {
		t.Fatalf("rollback: %+v %v", st, err)
	}
	if st, err := s.SetAutocommit(ctx, true); err != nil || st != (model.TxState{Autocommit: true}) {
		t.Fatalf("autocommit on: %+v %v", st, err)
	}
	srv.take()

	// Grid edits run as prepared statements in their own transaction.
	res, err := s.ApplyChanges(ctx, model.ApplyRequest{Target: *target, Changes: []model.RowChange{
		{Op: model.OpUpdate, Key: []*string{sp("1")}, Values: []model.CellValue{cv(1, sp("a"))}},
	}})
	if err != nil || res.Updated != 1 || res.InTransaction {
		t.Fatalf("apply: %+v %v", res, err)
	}
	sameCommands(t, srv.take(), "START TRANSACTION", "PREPARE UPDATE `app`.`t` SET `name` = ? WHERE `id` = ?",
		`EXECUTE "a", "1"`, "CLOSE 1", "COMMIT")
	_, err = s.ApplyChanges(ctx, model.ApplyRequest{Target: *target, Changes: []model.RowChange{
		{Op: model.OpUpdate, Key: []*string{sp("5")}, Values: []model.CellValue{cv(1, sp("z"))}},
	}})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Database ||
		e.Message != "Row 1 was not saved: 0 rows matched its key (changed or removed by someone else)." {
		t.Fatalf("apply without a match: %+v", e)
	}
	sameCommands(t, srv.take(), "START TRANSACTION", "PREPARE UPDATE `app`.`t` SET `name` = ? WHERE `id` = ?",
		`EXECUTE "z", "5"`, "CLOSE 2", "PREPARE SELECT COUNT(*) FROM `app`.`t` WHERE `id` = ?", `EXECUTE "5"`,
		"CLOSE 3", "ROLLBACK")
	if s.TxState().InTransaction {
		t.Error("transaction left open")
	}

	// Stream: columns, then batches with values in full.
	sink := make(chan drivers.StreamEvent, 10)
	total, err := s.Stream(ctx, "SELECT n, b FROM big", sink)
	close(sink)
	if err != nil || total != 1234 {
		t.Fatalf("stream: %d %v", total, err)
	}
	var events []drivers.StreamEvent
	for ev := range sink {
		events = append(events, ev)
	}
	if len(events) != 4 || len(events[0].Columns) != 2 || len(events[1].Rows) != drivers.StreamBatch ||
		len(events[3].Rows) != 234 {
		t.Fatalf("events: %d", len(events))
	}
	if v := *events[1].Rows[1][1]; len(v) != 2+80000 || strings.Contains(v, "…") {
		t.Errorf("binary value not in full: %d characters", len(v))
	}
	srv.take()

	// Metadata.
	schemas, err := s.ListSchemas(ctx)
	if err != nil || !reflect.DeepEqual(schemas, []string{"app", "Alpha", "zeta", "mysql", "sys"}) {
		t.Errorf("schemas: %q %v", schemas, err)
	}
	cols, err := s.ListColumns(ctx, "app", "t")
	if err != nil || len(cols) != 2 || !cols[0].PrimaryKey || cols[0].Nullable || cols[0].DefaultValue != nil ||
		!cols[1].Nullable || strOrNil(cols[1].DefaultValue) != defaultX {
		t.Errorf("columns: %+v %v", cols, err)
	}
	ddl, err := s.ObjectDDL(ctx, "app", "p", "procedure")
	if err != nil || ddl != "DELIMITER $$\nCREATE PROCEDURE `p`()\nSELECT 1$$\nDELIMITER ;\n" {
		t.Errorf("ddl: %q %v", ddl, err)
	}
	if _, err := s.ObjectDDL(ctx, "app", "x", "package"); kindOf(err) != apperr.Invalid {
		t.Errorf("package: %v", err)
	}
	srv.take()

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, srv.quit, "COM_QUIT")
}

func TestCancelOverFakeServer(t *testing.T) {
	started := make(chan struct{}, 2)
	var srv *fakeServer
	srv = newFakeServer(t, true, func(c *fakeConn, sql string) {
		switch sql {
		case sessionSQL:
			answerSession(c)
		case "SET SESSION sql_select_limit = 11", "SET SESSION sql_select_limit = DEFAULT":
			c.ok(0, "", false)
		case "SELECT SLEEP(30)":
			started <- struct{}{}
			// Interrupted, SLEEP returns 1 instead of an error.
			if !signalled(srv.killed) {
				srv.t.Error("timed out waiting for KILL QUERY")
			}
			c.result([]fakeCol{expr("SLEEP(30)", typeLongLong)}, [][]string{{"1"}}, 0, false)
		case "SELECT 2":
			c.result([]fakeCol{expr("2", typeLongLong)}, [][]string{{"2"}}, 0, false)
		default:
			srv.t.Errorf("unexpected statement %q", sql)
			c.fail(1064, "42000", "unexpected statement")
		}
	})
	s := connectFake(t, srv)
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatalf("cancel while idle: %v", err)
	}

	check := func(err error) {
		t.Helper()
		e := apperr.From(err)
		if e == nil || e.Kind != apperr.Cancelled || e.Code != "1317 (70100)" {
			t.Fatalf("error %+v", e)
		}
		r, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT 2", MaxRows: 10})
		if err != nil || *r.Rows[0][0] != "2" {
			t.Fatalf("after cancel: %v", err)
		}
	}

	// Cancel from another goroutine.
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT SLEEP(30)", MaxRows: 10})
		done <- err
	}()
	waitFor(t, started, "the query")
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		check(err)
	case <-time.After(10 * time.Second):
		t.Fatal("the query was not cancelled")
	}

	// Cancel through the context.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	srv.take()
	_, err := s.Execute(ctx, model.ExecRequest{SQL: "SELECT SLEEP(30)", MaxRows: 10})
	check(err)
	got := srv.take()
	if !contains(got, "KILL QUERY 7") {
		t.Errorf("commands: %q", got)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func TestConnectionErrors(t *testing.T) {
	srv := newFakeServer(t, true, func(c *fakeConn, sql string) { c.fail(1064, "42000", "x") })
	srv.authError.Store(true)
	_, err := Connect(context.Background(), fakeProfile(srv.port()), model.Str("wrong"))
	if e := apperr.From(err); e == nil || e.Kind != apperr.Connection || e.Code != "1045 (28000)" {
		t.Errorf("wrong password: %+v", e)
	}

	// require needs TLS, which this server does not offer.
	srv.authError.Store(false)
	p := fakeProfile(srv.port())
	p.SslMode = model.SslRequire
	if _, err := Connect(context.Background(), p, nil); kindOf(err) != apperr.Connection {
		t.Errorf("require without TLS: %v", err)
	}
}

func TestRefusedConnectionsFailFast(t *testing.T) {
	p := fakeProfile(1)
	p.User, p.Database = "x", "x"
	started := time.Now()
	_, err := Connect(context.Background(), p, model.Str("x"))
	if kindOf(err) != apperr.Connection {
		t.Errorf("error %v", err)
	}
	if time.Since(started) > 20*time.Second {
		t.Error("took too long")
	}
}

func TestLostConnection(t *testing.T) {
	srv := newFakeServer(t, true, func(c *fakeConn, sql string) {
		if sql == sessionSQL {
			answerSession(c)
			return
		}
		_ = c.nc.Close()
	})
	s := connectFake(t, srv)
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "SELECT 1"})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Connection || e.Message != closedMessage {
		t.Errorf("first error: %+v", e)
	}
	_, err = s.ListSchemas(context.Background())
	if e := apperr.From(err); e == nil || e.Message != closedMessage {
		t.Errorf("after: %+v", e)
	}
	if err := s.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}
