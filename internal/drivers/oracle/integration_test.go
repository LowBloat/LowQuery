package oracle

// Tests against a real server. They only run with LQ_ORA_HOST set (and
// optionally LQ_ORA_PORT, LQ_ORA_SERVICE, LQ_ORA_USER, LQ_ORA_PASSWORD). They
// create objects in the test user's own schema only, and drop them.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/fixtures"
	"github.com/LowBloat/LowQuery/internal/model"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func oraProfile(t *testing.T) (model.ConnectionProfile, *string) {
	t.Helper()
	host := os.Getenv("LQ_ORA_HOST")
	if host == "" {
		t.Skip("LQ_ORA_HOST is not set")
	}
	p := model.DefaultProfile()
	p.Name = "test"
	p.Engine = model.Oracle
	p.Host = host
	p.Port = 1521
	if n, err := strconv.ParseUint(os.Getenv("LQ_ORA_PORT"), 10, 16); err == nil {
		p.Port = uint16(n)
	}
	p.User = env("LQ_ORA_USER", "system")
	p.Database = env("LQ_ORA_SERVICE", "FREEPDB1")
	p.OracleConnectType = model.OracleService
	var password *string
	if pw := os.Getenv("LQ_ORA_PASSWORD"); pw != "" {
		password = &pw
	}
	return p, password
}

func open(t *testing.T, p model.ConnectionProfile, password *string) *Session {
	t.Helper()
	s, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func oraSession(t *testing.T) *Session {
	t.Helper()
	p, pw := oraProfile(t)
	return open(t, p, pw)
}

func execMax(t *testing.T, s *Session, sql string, maxRows int) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql, MaxRows: maxRows})
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return r
}

func run(t *testing.T, s *Session, sql string) *model.ExecResult {
	t.Helper()
	return execMax(t, s, sql, 100)
}

func tryRun(s *Session, sql string) bool {
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: sql})
	return err == nil
}

func text(v *string) string {
	if v == nil {
		return "NULL"
	}
	return *v
}

func oneRow(t *testing.T, s *Session, sql string) []string {
	t.Helper()
	r := execMax(t, s, sql, 10)
	if len(r.Rows) == 0 {
		t.Fatalf("%s: no rows", sql)
	}
	out := make([]string, len(r.Rows[0]))
	for i, v := range r.Rows[0] {
		out[i] = text(v)
	}
	return out
}

func firstColumn(rows []model.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = text(r[0])
	}
	return out
}

func TestOracleTypesLimitsAndOutput(t *testing.T) {
	s := oraSession(t)
	if !strings.HasPrefix(s.ServerVersion(), "Oracle ") || len(s.ServerVersion()) < 10 {
		t.Errorf("server version %q", s.ServerVersion())
	}
	if s.CurrentUser() == nil || s.CurrentSchema() == nil {
		t.Errorf("user %v, schema %v", s.CurrentUser(), s.CurrentSchema())
	}

	r := execMax(t, s, `select 1, 1.5, 12345678901234567890.123456789, cast(null as varchar2(10)), 'texto',
                date '2024-02-29', timestamp '2024-02-29 13:45:10.25',
                hextoraw('DEADBEEF'), interval '3' day, to_clob('clob'), binary_double_infinity,
                interval '1-2' year to month, interval '-1 02:03:04.5' day to second(3),
                timestamp '2025-10-31 11:52:15.456 -06:00', cast(0.1 as binary_double),
                cast(1.5 as binary_float), -0.5, 1e30, n'olá', cast('ab' as char(5))
         from dual;`, 10)
	v := make([]string, len(r.Rows[0]))
	for i, c := range r.Rows[0] {
		v[i] = text(c)
	}
	want := map[int]string{
		0: "1", 1: "1.5", 2: "12345678901234567890.123456789", 3: "NULL", 4: "texto",
		5: "2024-02-29 00:00:00", 7: "DEADBEEF", 8: "P3DT0H0M0.000000000S", 9: "clob", 10: "Inf",
		11: "P1Y2M", 12: "P-1DT-2H-3M-4.-500000000S", 13: "2025-10-31 11:52:15.456000000 -06:00",
		14: "0.1", 15: "1.5", 16: "-0.5", 17: "1" + strings.Repeat("0", 30), 18: "olá", 19: "ab   ",
	}
	for i, w := range want {
		if v[i] != w {
			t.Errorf("column %d (%s): got %q, want %q", i+1, r.Columns[i].TypeName, v[i], w)
		}
	}
	if !strings.HasPrefix(v[6], "2024-02-29 13:45:10.25") {
		t.Errorf("timestamp: %q", v[6])
	}
	kinds := []model.ValueKind{
		model.KindNumber, model.KindNumber, model.KindNumber, model.KindText, model.KindText,
		model.KindTemporal, model.KindTemporal, model.KindBinary, model.KindTemporal, model.KindText,
		model.KindNumber, model.KindTemporal, model.KindTemporal, model.KindTemporal, model.KindNumber,
		model.KindNumber, model.KindNumber, model.KindNumber, model.KindText, model.KindText,
	}
	for i, k := range kinds {
		if r.Columns[i].Kind != k {
			t.Errorf("column %d (%s): kind %s, want %s", i+1, r.Columns[i].TypeName, r.Columns[i].Kind, k)
		}
	}
	types := map[int]string{
		0: "NUMBER", 5: "DATE", 6: "TIMESTAMP(9)", 7: "RAW(4)", 9: "CLOB", 10: "BINARY_DOUBLE",
		12: "INTERVAL DAY(2) TO SECOND(3)", 13: "TIMESTAMP(9) WITH TIME ZONE", 15: "BINARY_FLOAT",
		4: "CHAR(5)", 18: "NCHAR(3)", 19: "CHAR(5)",
	}
	for i, w := range types {
		if r.Columns[i].TypeName != w {
			t.Errorf("column %d: type %q, want %q", i+1, r.Columns[i].TypeName, w)
		}
	}

	r = execMax(t, s, "select level from dual connect by level <= 1000", 100)
	if len(r.Rows) != 100 || !r.Truncated {
		t.Errorf("limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}
	r = execMax(t, s, "select level from dual connect by level <= 100", 100)
	if len(r.Rows) != 100 || r.Truncated {
		t.Errorf("exact limit: %d rows, truncated %v", len(r.Rows), r.Truncated)
	}

	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "select * from missing_table", MaxRows: 10})
	e := apperr.From(err)
	if e == nil || e.Code != "ORA-00942" || e.Kind != apperr.Database {
		t.Fatalf("missing table: %#v", e)
	}
	if e.Position == nil || *e.Position != 14 {
		t.Errorf("position: %v", e.Position)
	}
	if strings.HasPrefix(e.Message, "ORA-") {
		t.Errorf("message keeps the code: %q", e.Message)
	}

	r = execMax(t, s, "begin dbms_output.put_line('olá'); dbms_output.put_line(null); dbms_output.put_line('mundo'); end;\n/", 0)
	if !reflect.DeepEqual(r.Notices, []string{"olá", "", "mundo"}) {
		t.Errorf("notices: %q", r.Notices)
	}
	// Many lines come back in order, in several round trips.
	r = execMax(t, s, "begin for i in 1 .. 2500 loop dbms_output.put_line('line ' || i || ' ' || rpad('x', mod(i, 50), 'y')); end loop; end;", 0)
	if len(r.Notices) != 2500 || r.Notices[0] != "line 1 x" || !strings.HasPrefix(r.Notices[2499], "line 2500 ") {
		t.Errorf("many notices: %d", len(r.Notices))
	}

	schemas, err := s.ListSchemas(context.Background())
	if err != nil || len(schemas) == 0 || schemas[0] != *s.CurrentSchema() {
		t.Errorf("schemas: %v %v", schemas, err)
	}
}

// ERP tables (Protheus SA1010 and the like) have hundreds of columns, many of
// them blank in every row, so the server sends rows with repeated-column bit
// vectors and responses that span many packets.
func TestOracleWideRowsWithRepeatedValues(t *testing.T) {
	s := oraSession(t)
	const cols, rows = 200, 3000
	expr := func(c int) string {
		switch c % 4 {
		case 0:
			return "rpad(' ', 10)"
		case 1:
			return fmt.Sprintf("'V' || level || '_%d'", c)
		case 2:
			return "to_char(trunc(level / 7))"
		}
		return fmt.Sprintf("mod(level, 2) * %d", c)
	}
	expected := func(row, c int) string {
		level := row + 1
		switch c % 4 {
		case 0:
			return strings.Repeat(" ", 10)
		case 1:
			return fmt.Sprintf("V%d_%d", level, c)
		case 2:
			return strconv.Itoa(level / 7)
		}
		return strconv.Itoa((level % 2) * c)
	}
	for _, tc := range []struct {
		table string
		lob   bool
	}{{"lq_wide", false}, {"lq_wide_lob", true}} {
		tryRun(s, "drop table "+tc.table+" purge")
		var ddl, names, values []string
		for c := 0; c < cols; c++ {
			ty := "varchar2(40)"
			if c%4 == 3 {
				ty = "number"
			}
			ddl = append(ddl, fmt.Sprintf("c%d %s", c, ty))
			names = append(names, fmt.Sprintf("c%d", c))
			values = append(values, expr(c))
		}
		ddl = append(ddl, "d_e_l_e_t_ varchar2(1)", "r_e_c_n_o_ number primary key")
		if tc.lob {
			ddl = append(ddl, "memo blob")
		}
		run(t, s, "create table "+tc.table+" ("+strings.Join(ddl, ", ")+")")
		t.Cleanup(func() { tryRun(s, "drop table "+tc.table+" purge") })
		run(t, s, fmt.Sprintf("insert into %s (%s, d_e_l_e_t_, r_e_c_n_o_) select %s, ' ', level from dual connect by level <= %d",
			tc.table, strings.Join(names, ", "), strings.Join(values, ", "), rows))
		sql := "select * from " + tc.table + " order by r_e_c_n_o_"
		for _, limit := range []int{500, 500, 200, 0} {
			r := execMax(t, s, sql, limit)
			n := limit
			if limit == 0 {
				n = rows
			}
			if len(r.Rows) != n {
				t.Fatalf("%s limit %d: %d rows", tc.table, limit, len(r.Rows))
			}
			for i, row := range r.Rows {
				if text(row[cols+1]) != strconv.Itoa(i+1) {
					t.Fatalf("%s row %d: key %s", tc.table, i+1, text(row[cols+1]))
				}
				for _, c := range []int{0, 1, 2, 3, 98, 99, 101, 102, 199} {
					if got := text(row[c]); got != expected(i, c) {
						t.Fatalf("%s row %d column c%d: got %q, want %q", tc.table, i+1, c, got, expected(i, c))
					}
				}
			}
		}
		// The session is still usable afterwards.
		if got := oneRow(t, s, "select count(*) from "+tc.table)[0]; got != strconv.Itoa(rows) {
			t.Fatalf("count: %s", got)
		}
		run(t, s, "drop table "+tc.table+" purge")
	}
}

// Queries returning CLOBs run again and again in one session, including
// after the server parses them again and after a failure while the LOB
// column is defined.
func TestOracleClobQueriesRunRepeatedly(t *testing.T) {
	s := oraSession(t)
	schema := *s.CurrentSchema()
	tryRun(s, "drop table lq_clob purge")
	run(t, s, "create table lq_clob (id number primary key, doc clob)")
	t.Cleanup(func() { tryRun(s, "drop table lq_clob purge") })
	// Values longer than 4000 characters, which no VARCHAR2 define can hold.
	run(t, s, `insert into lq_clob
         select level, to_clob(rpad('a', 4000, 'a')) || rpad('b', 4000, 'b') || level
         from dual connect by level <= 3`)
	longDoc := func(id int) string { return strings.Repeat("a", 4000) + strings.Repeat("b", 4000) + strconv.Itoa(id) }
	queries := []struct {
		sql   string
		limit int
		check func(rows []model.Row) error
	}{
		{"select dbms_metadata.get_ddl('TABLE', 'LQ_CLOB') from dual", 100, func(rows []model.Row) error {
			if len(rows) != 1 || !strings.Contains(text(rows[0][0]), "CREATE TABLE") || !strings.Contains(text(rows[0][0]), "LQ_CLOB") {
				return fmt.Errorf("ddl: %v", firstColumn(rows))
			}
			return nil
		}},
		{"select to_clob('LowQuery ' || level) from dual connect by level <= 3", 100, func(rows []model.Row) error {
			if got := firstColumn(rows); !reflect.DeepEqual(got, []string{"LowQuery 1", "LowQuery 2", "LowQuery 3"}) {
				return fmt.Errorf("got %q", got)
			}
			return nil
		}},
		{"select id, doc from lq_clob order by id", 100, func(rows []model.Row) error {
			if len(rows) != 3 {
				return fmt.Errorf("%d rows", len(rows))
			}
			for i, row := range rows {
				if text(row[0]) != strconv.Itoa(i+1) || text(row[1]) != longDoc(i+1) {
					return fmt.Errorf("row %d differs", i+1)
				}
			}
			return nil
		}},
		// The first row only: the cursor is closed with rows left to fetch.
		{"select doc from lq_clob order by id", 1, func(rows []model.Row) error {
			if len(rows) != 1 || text(rows[0][0]) != longDoc(1) {
				return fmt.Errorf("%d rows", len(rows))
			}
			return nil
		}},
	}
	invalidate := "begin dbms_stats.gather_table_stats(user, 'LQ_CLOB', no_invalidate => false); end;"
	for _, q := range queries {
		for attempt := 1; attempt <= 5; attempt++ {
			if attempt == 3 {
				run(t, s, invalidate)
			}
			if err := q.check(execMax(t, s, q.sql, q.limit).Rows); err != nil {
				t.Fatalf("%s: run %d: %v", q.sql, attempt, err)
			}
		}
	}
	// A query that fails while its LOB column is defined (ORA-01476 here),
	// then succeeds once the data changes.
	tryRun(s, "drop table lq_clob_flag purge")
	run(t, s, "create table lq_clob_flag (n number)")
	t.Cleanup(func() { tryRun(s, "drop table lq_clob_flag purge") })
	run(t, s, "insert into lq_clob_flag values (0)")
	flagged := "select to_clob('n=' || (select 1 / n from lq_clob_flag)) from dual"
	for attempt := 1; attempt <= 2; attempt++ {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: flagged, MaxRows: 100})
		if err == nil || !strings.Contains(err.Error(), "ORA-01476") {
			t.Fatalf("run %d: %v", attempt, err)
		}
	}
	run(t, s, "update lq_clob_flag set n = 1")
	for attempt := 3; attempt <= 5; attempt++ {
		if got := oneRow(t, s, flagged)[0]; got != "n=1" {
			t.Fatalf("run %d: %q", attempt, got)
		}
	}
	run(t, s, "drop table lq_clob_flag purge")
	// Show DDL five times in a row; the table has no comments, so one of its
	// queries fails every time.
	for attempt := 1; attempt <= 5; attempt++ {
		ddl, err := s.ObjectDDL(context.Background(), schema, "LQ_CLOB", "table")
		if err != nil || !strings.Contains(ddl, "LQ_CLOB") {
			t.Fatalf("Show DDL run %d: %v\n%s", attempt, err, ddl)
		}
	}
	if got := oneRow(t, s, "select count(*) from lq_clob")[0]; got != "3" {
		t.Fatalf("count: %s", got)
	}
	run(t, s, "drop table lq_clob purge")
}

func TestOracleConnectsThroughTNSAlias(t *testing.T) {
	base, pw := oraProfile(t)
	// A Latin-1 tnsnames.ora with a domain-qualified alias, as corporate files
	// often are.
	dir := t.TempDir()
	file := []byte("# Produ\xe7\xe3o\n")
	file = append(file, fmt.Sprintf("LQTEST.WORLD =\n  (DESCRIPTION =\n    (ADDRESS = (PROTOCOL = TCP)(HOST = %s)(PORT = %d))\n    (CONNECT_DATA = (SERVICE_NAME = %s))\n  )\n",
		base.Host, base.Port, base.Database)...)
	if err := os.WriteFile(filepath.Join(dir, "tnsnames.ora"), file, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sqlnet.ora"), []byte("NAMES.DEFAULT_DOMAIN = WORLD\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Folder chosen in the profile.
	p := base
	p.OracleConnectType = model.OracleTNS
	p.TnsAlias = "lqtest"
	p.ConfigDir = &dir
	s := open(t, p, pw)
	if got := oneRow(t, s, "select 1 from dual")[0]; got != "1" {
		t.Fatalf("got %q", got)
	}

	// Automatic discovery through TNS_ADMIN.
	t.Setenv("TNS_ADMIN", dir)
	auto := p
	auto.ConfigDir = nil
	s = open(t, auto, pw)
	if got := oneRow(t, s, "select 2 from dual")[0]; got != "2" {
		t.Fatalf("got %q", got)
	}

	// A custom connect string: an alias, an Easy Connect string and a
	// descriptor.
	custom := base
	custom.OracleConnectType = model.OracleCustom
	for _, cs := range []string{
		"lqtest",
		fmt.Sprintf("%s:%d/%s", base.Host, base.Port, base.Database),
		fmt.Sprintf("tcp://%s:%d/%s", base.Host, base.Port, base.Database),
		fmt.Sprintf("(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=%s)(PORT=%d))(CONNECT_DATA=(SERVICE_NAME=%s)))", base.Host, base.Port, base.Database),
	} {
		custom.ConnectString = cs
		s = open(t, custom, pw)
		if got := oneRow(t, s, "select 3 from dual")[0]; got != "3" {
			t.Fatalf("%s: got %q", cs, got)
		}
	}

	// Unknown alias names the files that were searched.
	missing := auto
	missing.TnsAlias = "nope"
	_, err := Connect(context.Background(), missing, pw)
	if err == nil || !strings.Contains(apperr.From(err).Message, "tnsnames.ora") {
		t.Fatalf("unknown alias: %v", err)
	}
}

func TestOracleWrongPasswordIsAConnectionError(t *testing.T) {
	p, _ := oraProfile(t)
	wrong := "definitely-not-the-password"
	_, err := Connect(context.Background(), p, &wrong)
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Connection || e.Code != "ORA-01017" {
		t.Fatalf("got %#v", e)
	}
}

func TestOracleResultViewSQL(t *testing.T) {
	fixtures.CheckView(t, oraSession(t), "oracle")
}

func TestOracleDDLSQL(t *testing.T) {
	s := oraSession(t)
	fixtures.CheckDDL(t, s, "oracle", *s.CurrentSchema())
}

func TestOracleCatalog(t *testing.T) {
	s := oraSession(t)
	ctx := context.Background()
	schema := *s.CurrentSchema()
	tryRun(s, "drop table lq_cat purge")
	run(t, s, "create table lq_cat (id number(10) primary key, name varchar2(30) default 'x' not null, price number(8,2), raw_v raw(16))")
	t.Cleanup(func() { tryRun(s, "drop table lq_cat purge") })
	objects, err := s.ListObjects(ctx, schema)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range objects {
		if o.Name == "LQ_CAT" && o.Kind == "table" {
			found = true
		}
	}
	if !found {
		t.Fatalf("LQ_CAT not listed: %v", objects)
	}
	cols, err := s.ListColumns(ctx, schema, "LQ_CAT")
	if err != nil {
		t.Fatal(err)
	}
	want := []model.DbColumn{
		{Name: "ID", TypeName: "NUMBER(10)", PrimaryKey: true},
		{Name: "NAME", TypeName: "VARCHAR2(30)", DefaultValue: model.Str("'x'")},
		{Name: "PRICE", TypeName: "NUMBER(8,2)", Nullable: true},
		{Name: "RAW_V", TypeName: "RAW(16)", Nullable: true},
	}
	if !reflect.DeepEqual(cols, want) {
		t.Fatalf("columns:\n%+v\nwant\n%+v", cols, want)
	}
	if _, err := s.ObjectDDL(ctx, schema, "LQ_CAT", "index"); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("index DDL: %v", err)
	}
}

func TestOracleTransactions(t *testing.T) {
	s := oraSession(t)
	p, pw := oraProfile(t)
	other := open(t, p, pw)
	tryRun(s, "drop table lq_tx purge")
	run(t, s, "create table lq_tx (id number primary key, v varchar2(10))")
	t.Cleanup(func() { tryRun(s, "drop table lq_tx purge") })

	// Autocommit: other sessions see DML at once.
	r := run(t, s, "insert into lq_tx values (1, 'a')")
	if r.RowsAffected == nil || *r.RowsAffected != 1 || r.InTransaction {
		t.Fatalf("insert: %+v", r)
	}
	if got := firstColumn(run(t, other, "select v from lq_tx").Rows); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("other session: %v", got)
	}

	// Manual mode keeps the transaction open until COMMIT or ROLLBACK.
	if st, err := s.SetAutocommit(context.Background(), false); err != nil || st.Autocommit {
		t.Fatalf("set autocommit: %+v %v", st, err)
	}
	if r := run(t, s, "update lq_tx set v = 'b'"); !r.InTransaction {
		t.Fatal("update did not open a transaction")
	}
	if got := firstColumn(run(t, other, "select v from lq_tx").Rows); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("uncommitted change visible: %v", got)
	}
	if st, err := s.EndTransaction(context.Background(), false); err != nil || st.InTransaction {
		t.Fatalf("rollback: %+v %v", st, err)
	}
	if got := firstColumn(run(t, s, "select v from lq_tx").Rows); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("rollback kept the change: %v", got)
	}
	run(t, s, "begin update lq_tx set v = 'c'; end;")
	if !s.TxState().InTransaction {
		t.Fatal("PL/SQL did not open a transaction")
	}
	if r := run(t, s, "commit"); r.InTransaction {
		t.Fatal("COMMIT left the transaction open")
	}
	if got := firstColumn(run(t, other, "select v from lq_tx").Rows); !reflect.DeepEqual(got, []string{"c"}) {
		t.Fatalf("commit not visible: %v", got)
	}
	// Turning autocommit back on commits pending work.
	run(t, s, "update lq_tx set v = 'd'")
	if st, err := s.SetAutocommit(context.Background(), true); err != nil || st.InTransaction || !st.Autocommit {
		t.Fatalf("autocommit on: %+v %v", st, err)
	}
	if got := firstColumn(run(t, other, "select v from lq_tx").Rows); !reflect.DeepEqual(got, []string{"d"}) {
		t.Fatalf("pending work not committed: %v", got)
	}
}

func TestOracleCancel(t *testing.T) {
	s := oraSession(t)
	slow := "select count(*) from all_objects a, all_objects b, all_objects c"
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"execute", slow},
		// The first rows come at once, then slowly, so the cancel arrives
		// while fetching.
		{"fetch", `select n, case when n > 2500 then (select count(*) from all_objects o where o.object_id > n) end c
		             from (select level n from dual connect by level <= 100000)`},
		{"plsql", "begin loop null; end loop; end;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			started := time.Now()
			go func() {
				_, err := s.Execute(context.Background(), model.ExecRequest{SQL: tc.sql, MaxRows: 0})
				done <- err
			}()
			time.Sleep(1500 * time.Millisecond)
			if err := s.Cancel(context.Background()); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if apperr.From(err).Kind != apperr.Cancelled {
					t.Fatalf("got %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the statement was not interrupted")
			}
			if elapsed := time.Since(started); elapsed > 20*time.Second {
				t.Errorf("cancel took %v", elapsed)
			}
			// The session is still usable.
			if got := oneRow(t, s, "select 'ok' from dual")[0]; got != "ok" {
				t.Fatalf("after cancel: %q", got)
			}
		})
	}

	// A context that ends stops the statement too.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := s.Execute(ctx, model.ExecRequest{SQL: slow})
	if apperr.From(err).Kind != apperr.Cancelled {
		t.Fatalf("deadline: %v", err)
	}
	if got := oneRow(t, s, "select 'ok' from dual")[0]; got != "ok" {
		t.Fatalf("after deadline: %q", got)
	}
}

func TestOracleStream(t *testing.T) {
	s := oraSession(t)
	// A BLOB larger than the preview, built in PL/SQL: SQL caps RAW values.
	tryRun(s, "drop table lq_stream purge")
	run(t, s, "create table lq_stream (b blob)")
	t.Cleanup(func() { tryRun(s, "drop table lq_stream purge") })
	run(t, s, `declare
                 b blob;
               begin
                 dbms_lob.createtemporary(b, true);
                 for i in 1 .. 20 loop
                   dbms_lob.writeappend(b, 2000, utl_raw.copies(hextoraw('AB'), 2000));
                 end loop;
                 insert into lq_stream values (b);
               end;`)
	sink := make(chan drivers.StreamEvent, 4)
	var columns []model.ColumnInfo
	var rows []model.Row
	done := make(chan struct{})
	go func() {
		for ev := range sink {
			if ev.Columns != nil {
				columns = ev.Columns
			}
			if len(ev.Rows) > drivers.StreamBatch {
				t.Errorf("batch of %d rows", len(ev.Rows))
			}
			rows = append(rows, ev.Rows...)
		}
		close(done)
	}()
	n, err := s.Stream(context.Background(),
		`select n, 'row ' || n l, case when n = 1 then s.b end b
		   from lq_stream s cross join (select level n from dual connect by level <= 1234)
		  order by n;`, sink)
	close(sink)
	<-done
	if err != nil || n != 1234 || len(rows) != 1234 {
		t.Fatalf("stream: %d rows, %v", n, err)
	}
	if len(columns) != 3 || columns[2].Kind != model.KindBinary || columns[2].TypeName != "BLOB" {
		t.Fatalf("columns: %+v", columns)
	}
	// Values are in full: binary values are not cut to the preview.
	if got := text(rows[0][2]); len(got) != 80000 || strings.Contains(got, "…") {
		t.Fatalf("blob: %d characters", len(got))
	}
	if text(rows[1233][0]) != "1234" || text(rows[1233][1]) != "row 1234" || rows[1233][2] != nil {
		t.Fatalf("last row: %v", text(rows[1233][0]))
	}

	// A stopped receiver ends the stream.
	ctx, cancel := context.WithCancel(context.Background())
	sink = make(chan drivers.StreamEvent)
	go func() {
		<-sink
		cancel()
	}()
	_, err = s.Stream(ctx, "select level from dual connect by level <= 100000", sink)
	if apperr.From(err).Kind != apperr.Cancelled {
		t.Fatalf("stopped stream: %v", err)
	}
	if got := oneRow(t, s, "select 'ok' from dual")[0]; got != "ok" {
		t.Fatalf("after stream: %q", got)
	}
}

// --- Editable results ---

func targetOf(t *testing.T, r *model.ExecResult) *model.EditTarget {
	t.Helper()
	if r.Editable == nil {
		t.Fatalf("read-only: %v", text(r.ReadOnlyReason))
	}
	return r.Editable
}

func reasonOf(t *testing.T, r *model.ExecResult) string {
	t.Helper()
	if r.Editable != nil {
		t.Fatalf("editable: %+v", r.Editable)
	}
	if r.ReadOnlyReason == nil {
		t.Fatal("no read-only reason")
	}
	return *r.ReadOnlyReason
}

func apply(s *Session, target *model.EditTarget, changes ...model.RowChange) (*model.ApplyResult, error) {
	return s.ApplyChanges(context.Background(), model.ApplyRequest{Target: *target, Changes: changes})
}

func cv(column int, value *string) model.CellValue {
	return model.CellValue{Column: column, Value: value}
}

func TestOracleEditDetection(t *testing.T) {
	s := oraSession(t)
	tables := []string{"lq_edit_t", "lq_edit_nokey", "lq_edit_uk"}
	for _, tb := range tables {
		tryRun(s, "drop table "+tb+" purge")
	}
	t.Cleanup(func() {
		for _, tb := range tables {
			tryRun(s, "drop table "+tb+" purge")
		}
	})
	run(t, s, "create table lq_edit_t (id number(10) primary key, name varchar2(50), qty number(10,2))")
	run(t, s, "create table lq_edit_nokey (a number, b varchar2(10))")
	run(t, s, "create table lq_edit_uk (code varchar2(10) not null, v number, constraint lq_edit_uk_u unique (code))")

	tg := targetOf(t, run(t, s, "select id, name, qty * 2 as dbl from lq_edit_t"))
	if tg.Table != "LQ_EDIT_T" || *tg.Schema != *s.CurrentSchema() || !reflect.DeepEqual(tg.Key, []int{0}) ||
		tg.Columns[1].Name != "NAME" || tg.Columns[2] != nil {
		t.Fatalf("target: %+v", tg)
	}
	if k := targetOf(t, run(t, s, "select name, e.id from lq_edit_t e where id > 0 order by id")).Key; !reflect.DeepEqual(k, []int{1}) {
		t.Fatalf("key: %v", k)
	}
	tg = targetOf(t, run(t, s, "select * from lq_edit_t"))
	if !reflect.DeepEqual(tg.Key, []int{0}) || tg.Columns[2].TypeName != "NUMBER(10,2)" {
		t.Fatalf("star: %+v", tg)
	}
	if r := reasonOf(t, run(t, s, "select a.id, b.name from lq_edit_t a join lq_edit_t b on a.id = b.id")); !strings.Contains(r, "several tables") {
		t.Fatal(r)
	}
	if r := reasonOf(t, run(t, s, "select * from lq_edit_nokey")); !strings.Contains(r, "no primary key") {
		t.Fatal(r)
	}
	if r := reasonOf(t, run(t, s, "select name from lq_edit_t")); !strings.Contains(r, "(ID)") {
		t.Fatal(r)
	}
	if k := targetOf(t, run(t, s, "select v, code from lq_edit_uk")).Key; !reflect.DeepEqual(k, []int{1}) {
		t.Fatalf("unique key: %v", k)
	}
	reasonOf(t, run(t, s, "select name, count(*) from lq_edit_t group by name"))
	reasonOf(t, run(t, s, "select sysdate from dual"))
	if r := run(t, s, "insert into lq_edit_t (id) values (1)"); r.Editable != nil || r.ReadOnlyReason != nil {
		t.Fatalf("insert: %+v", r)
	}

	// Synonyms and views, when the test user may create them.
	if tryRun(s, "create or replace synonym lq_edit_syn for lq_edit_t") {
		if tb := targetOf(t, run(t, s, "select * from lq_edit_syn")).Table; tb != "LQ_EDIT_T" {
			t.Fatalf("synonym: %s", tb)
		}
		tryRun(s, "drop synonym lq_edit_syn")
	}
	if tryRun(s, "create or replace view lq_edit_v as select * from lq_edit_t") {
		if r := reasonOf(t, run(t, s, "select * from lq_edit_v")); !strings.Contains(r, "view") {
			t.Fatal(r)
		}
		tryRun(s, "drop view lq_edit_v")
	}
}

func TestOracleEditRoundTripTypes(t *testing.T) {
	s := oraSession(t)
	tryRun(s, "drop table lq_edit_types purge")
	run(t, s, `create table lq_edit_types (
               id number(10) primary key, n number(20,5), big number, i number(10),
               f binary_float, d binary_double, dt date, ts timestamp(6), ts9 timestamp(9),
               tz timestamp(3) with time zone, c varchar2(100), ch char(5), nc nvarchar2(20),
               cl clob, r raw(16), bl blob)`)
	t.Cleanup(func() { tryRun(s, "drop table lq_edit_types purge") })
	run(t, s, `insert into lq_edit_types (id, n, big, i, f, d, dt, ts, ts9, tz, c, ch, nc, cl, r, bl)
             values (10, 12345.678, 1e30, 1000, 1.5, 0.1, timestamp '2024-02-29 13:45:10',
                     timestamp '2024-02-29 13:45:10.123456', timestamp '2024-02-29 13:45:10.123456789',
                     timestamp '2024-02-29 13:45:10.250 -03:00', 'it''s' || chr(10) || 'two "lines"',
                     'ab', 'olá', to_clob('long text' || chr(10) || 'x'), hextoraw('DEADBEEF'),
                     hextoraw('00FF10'))`)
	run(t, s, "insert into lq_edit_types (id) values (20)")
	run(t, s, "insert into lq_edit_types (id, n, f) values (7, -0.5, -2.25)")

	sql := "select * from lq_edit_types order by id"
	before := run(t, s, sql)
	tg := targetOf(t, before)
	if !reflect.DeepEqual(tg.Key, []int{0}) {
		t.Fatalf("key: %v", tg.Key)
	}
	for i, c := range tg.Columns {
		if c == nil {
			t.Fatalf("column %d is read-only", i)
		}
	}
	row10 := before.Rows[1]
	for i, w := range map[int]string{0: "10", 2: "1" + strings.Repeat("0", 30), 6: "2024-02-29 13:45:10",
		9: "2024-02-29 13:45:10.250 -03:00", 11: "ab   "} {
		if got := text(row10[i]); got != w {
			t.Errorf("column %d: got %q, want %q", i, got, w)
		}
	}

	// Every column written back with its own displayed text.
	var changes []model.RowChange
	for _, row := range before.Rows {
		var values []model.CellValue
		for i := 1; i < len(row); i++ {
			values = append(values, cv(i, row[i]))
		}
		changes = append(changes, model.RowChange{Op: model.OpUpdate, Key: []*string{row[0]}, Values: values})
	}
	res, err := apply(s, tg, changes...)
	if err != nil || res.Updated != 3 || res.InTransaction {
		t.Fatalf("write back: %+v %v", res, err)
	}
	after := run(t, s, sql)
	if !reflect.DeepEqual(after.Rows, before.Rows) {
		t.Fatalf("values changed:\n%v\n%v", texts(before.Rows), texts(after.Rows))
	}

	// New values in the display format.
	res, err = apply(s, tg, model.RowChange{Op: model.OpUpdate, Key: []*string{model.Str("10")}, Values: []model.CellValue{
		cv(1, model.Str("-0.00001")),
		cv(4, model.Str("Inf")),
		cv(5, model.Str("-1.25")),
		cv(6, model.Str("2023-01-02 03:04:05")),
		cv(7, model.Str("2023-01-02 03:04:05.000001")),
		cv(9, model.Str("2023-01-02 03:04:05.5 +05:30")),
		cv(10, model.Str(`x'y"z`)),
		cv(12, nil),
		cv(14, model.Str("0a0b")),
	}})
	if err != nil || res.Updated != 1 {
		t.Fatalf("update: %+v %v", res, err)
	}
	row := run(t, s, "select * from lq_edit_types where id = 10").Rows[0]
	for i, w := range map[int]string{1: "-0.00001", 4: "Inf", 5: "-1.25", 6: "2023-01-02 03:04:05",
		7: "2023-01-02 03:04:05.000001", 9: "2023-01-02 03:04:05.500 +05:30", 10: `x'y"z`, 12: "NULL", 14: "0A0B"} {
		if got := text(row[i]); got != w {
			t.Errorf("column %d: got %q, want %q", i, got, w)
		}
	}

	// Insert a copy of a row under a new key, then delete it.
	source := after.Rows[1]
	var values []model.CellValue
	for i := 1; i < len(source); i++ {
		values = append(values, cv(i, source[i]))
	}
	values = append(values, cv(0, model.Str("30")))
	if res, err := apply(s, tg, model.RowChange{Op: model.OpInsert, Values: values}); err != nil || res.Inserted != 1 {
		t.Fatalf("insert: %+v %v", res, err)
	}
	copied := run(t, s, "select * from lq_edit_types where id = 30").Rows[0]
	if !reflect.DeepEqual(copied[1:], source[1:]) {
		t.Fatalf("copy differs:\n%v\n%v", texts([]model.Row{copied}), texts([]model.Row{source}))
	}
	if res, err := apply(s, tg, model.RowChange{Op: model.OpDelete, Key: []*string{model.Str("30")}}); err != nil || res.Deleted != 1 {
		t.Fatalf("delete: %+v %v", res, err)
	}
	if n := len(run(t, s, "select * from lq_edit_types where id = 30").Rows); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

func texts(rows []model.Row) [][]string {
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = make([]string, len(r))
		for j, v := range r {
			out[i][j] = text(v)
		}
	}
	return out
}

func TestOracleEditDateKeysAndBooleans(t *testing.T) {
	s := oraSession(t)
	tryRun(s, "drop table lq_edit_dk purge")
	run(t, s, "create table lq_edit_dk (d date, ts timestamp(6), v varchar2(10), primary key (d, ts))")
	t.Cleanup(func() { tryRun(s, "drop table lq_edit_dk purge") })
	run(t, s, "insert into lq_edit_dk values (timestamp '2024-01-02 03:04:05', timestamp '2024-01-02 03:04:05.000007', 'a')")
	r := run(t, s, "select v, d, ts from lq_edit_dk")
	tg := targetOf(t, r)
	if !reflect.DeepEqual(tg.Key, []int{1, 2}) {
		t.Fatalf("key: %v", tg.Key)
	}
	res, err := apply(s, tg, model.RowChange{Op: model.OpUpdate, Key: []*string{r.Rows[0][1], r.Rows[0][2]},
		Values: []model.CellValue{cv(0, model.Str("b"))}})
	if err != nil || res.Updated != 1 {
		t.Fatalf("update by date key: %+v %v", res, err)
	}
	run(t, s, "drop table lq_edit_dk purge")

	// BOOLEAN columns exist from 23ai on.
	tryRun(s, "drop table lq_edit_bool purge")
	if !tryRun(s, "create table lq_edit_bool (id number primary key, b boolean)") {
		return
	}
	t.Cleanup(func() { tryRun(s, "drop table lq_edit_bool purge") })
	run(t, s, "insert into lq_edit_bool values (1, true)")
	r = run(t, s, "select * from lq_edit_bool")
	tg = targetOf(t, r)
	if got := text(r.Rows[0][1]); got != "TRUE" || r.Columns[1].Kind != model.KindBool {
		t.Fatalf("boolean: %q %s", got, r.Columns[1].Kind)
	}
	if _, err := apply(s, tg, model.RowChange{Op: model.OpUpdate, Key: []*string{model.Str("1")},
		Values: []model.CellValue{cv(1, model.Str("FALSE"))}}); err != nil {
		t.Fatal(err)
	}
	if got := oneRow(t, s, "select b from lq_edit_bool")[0]; got != "FALSE" {
		t.Fatalf("after update: %q", got)
	}
}

func TestOracleEditTransactions(t *testing.T) {
	s := oraSession(t)
	p, pw := oraProfile(t)
	other := open(t, p, pw)
	tryRun(s, "drop table lq_edit_tx purge")
	run(t, s, "create table lq_edit_tx (id number primary key, v varchar2(10))")
	t.Cleanup(func() { tryRun(s, "drop table lq_edit_tx purge") })
	run(t, s, "insert into lq_edit_tx values (1, 'a')")
	run(t, s, "insert into lq_edit_tx values (2, 'b')")
	tg := targetOf(t, run(t, s, "select id, v from lq_edit_tx"))
	set := func(id, v string) model.RowChange {
		return model.RowChange{Op: model.OpUpdate, Key: []*string{model.Str(id)}, Values: []model.CellValue{cv(1, model.Str(v))}}
	}
	values := func(s *Session) []string { return firstColumn(run(t, s, "select v from lq_edit_tx order by id").Rows) }

	// A key that matches nothing undoes the whole batch.
	_, err := apply(s, tg, set("1", "x"), set("99", "y"))
	e := apperr.From(err)
	if e == nil || e.Kind != apperr.Database || !strings.HasPrefix(e.Message, "Row 2 was not saved: 0 rows") {
		t.Fatalf("got %v", err)
	}
	if got := values(s); !reflect.DeepEqual(got, []string{"a", "b"}) || s.TxState().InTransaction {
		t.Fatalf("after failure: %v", got)
	}

	// Autocommit: other sessions see the change at once.
	if res, err := apply(s, tg, set("1", "x")); err != nil || res.InTransaction {
		t.Fatalf("%+v %v", res, err)
	}
	if got := values(other); !reflect.DeepEqual(got, []string{"x", "b"}) {
		t.Fatalf("other: %v", got)
	}

	// Manual mode: the change joins the open transaction.
	if _, err := s.SetAutocommit(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if res, err := apply(s, tg, set("2", "z")); err != nil || !res.InTransaction || !s.TxState().InTransaction {
		t.Fatalf("%+v %v", res, err)
	}
	if got := values(s); !reflect.DeepEqual(got, []string{"x", "z"}) {
		t.Fatalf("own: %v", got)
	}
	if got := values(other); !reflect.DeepEqual(got, []string{"x", "b"}) {
		t.Fatalf("other: %v", got)
	}
	if _, err := s.EndTransaction(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := values(s); !reflect.DeepEqual(got, []string{"x", "b"}) {
		t.Fatalf("after rollback: %v", got)
	}

	// A failure in manual mode keeps the earlier work of the transaction.
	run(t, s, "update lq_edit_tx set v = 'm' where id = 1")
	_, err = apply(s, tg, set("2", "q"), model.RowChange{Op: model.OpDelete, Key: []*string{model.Str("99")}})
	if err == nil || !strings.HasPrefix(apperr.From(err).Message, "Row 2") {
		t.Fatalf("got %v", err)
	}
	if !s.TxState().InTransaction {
		t.Fatal("transaction closed")
	}
	if got := values(s); !reflect.DeepEqual(got, []string{"m", "b"}) {
		t.Fatalf("after failure: %v", got)
	}
	if _, err := s.EndTransaction(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAutocommit(context.Background(), true); err != nil {
		t.Fatal(err)
	}

	// Bad input is refused before anything runs.
	_, err = apply(s, tg, model.RowChange{Op: model.OpDelete, Key: []*string{model.Str("abc")}})
	if apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("got %v", err)
	}
	if got := values(s); !reflect.DeepEqual(got, []string{"x", "b"}) {
		t.Fatalf("after bad input: %v", got)
	}
}

func TestOracleEditQuotedNames(t *testing.T) {
	s := oraSession(t)
	tryRun(s, `drop table "lq_edit Mixed" purge`)
	run(t, s, `create table "lq_edit Mixed" ("Id Key" number primary key, "Some Value" varchar2(20), "lower" date)`)
	t.Cleanup(func() { tryRun(s, `drop table "lq_edit Mixed" purge`) })
	run(t, s, `insert into "lq_edit Mixed" values (1, 'one', date '2024-01-01')`)

	tg := targetOf(t, run(t, s, `select m."Some Value" sv, m."Id Key", "lower" from "lq_edit Mixed" m`))
	if tg.Table != "lq_edit Mixed" || !reflect.DeepEqual(tg.Key, []int{1}) || tg.Columns[0].Name != "Some Value" {
		t.Fatalf("target: %+v", tg)
	}
	res, err := apply(s, tg,
		model.RowChange{Op: model.OpUpdate, Key: []*string{model.Str("1")},
			Values: []model.CellValue{cv(0, model.Str("uno")), cv(2, model.Str("2024-12-31 23:59:59"))}},
		model.RowChange{Op: model.OpInsert, Values: []model.CellValue{cv(1, model.Str("2")), cv(0, model.Str("two"))}})
	if err != nil || res.Updated != 1 || res.Inserted != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	r := run(t, s, `select "Id Key", "Some Value", "lower" from "lq_edit Mixed" order by 1`)
	got := texts(r.Rows)
	if got[0][1] != "uno" || got[0][2] != "2024-12-31 23:59:59" || got[1][1] != "two" {
		t.Fatalf("rows: %v", got)
	}
	if res, err := apply(s, targetOf(t, r), model.RowChange{Op: model.OpDelete, Key: []*string{model.Str("2")}}); err != nil || res.Deleted != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestOracleClosedSession(t *testing.T) {
	s := oraSession(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "select 1 from dual"})
	if e := apperr.From(err); e == nil || e.Kind != apperr.Connection {
		t.Fatalf("got %v", err)
	}
	if !errors.Is(s.Close(), nil) {
		t.Fatal("second close failed")
	}
}
