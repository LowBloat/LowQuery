package sqlserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"runtime"
	"testing"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func str(s string) *string { return &s }

func TestRowLimitOnlyForPlainQueries(t *testing.T) {
	limited := []string{
		"select * from t",
		"-- x\nWITH c AS (SELECT 1 a) SELECT * FROM c",
		"SELECT 'insert into' AS x, [update] FROM t",
		"SELECT N'set' FROM t /* delete */",
		"SELECT * FROM t ORDER BY 1 OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY",
	}
	for _, sql := range limited {
		if !rowLimitApplies(sql) {
			t.Errorf("should be limited: %s", sql)
		}
	}
	notLimited := []string{
		"SELECT * INTO #t FROM s",
		"SELECT 1 UPDATE t SET a = 1",
		"WITH c AS (SELECT 1 a) DELETE FROM t WHERE a IN (SELECT a FROM c)",
		"UPDATE t SET a = 1",
		"EXEC sp_who",
		"SELECT 1; EXEC p",
	}
	for _, sql := range notLimited {
		if rowLimitApplies(sql) {
			t.Errorf("should not be limited: %s", sql)
		}
	}
}

func TestWordsSkipLiteralsAndComments(t *testing.T) {
	got := sqlWords("select 'it''s' /* a /* b */ c */ [x]] y] \"q\" -- z\n from @v")
	if want := []string{"SELECT", "FROM", "@V"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
	got = sqlWords("SELECT ação, #tmp, x$1 FROM t")
	if want := []string{"SELECT", "AÇÃO", "#TMP", "X$1", "FROM", "T"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestLineOffsetsAreInChars(t *testing.T) {
	sql := "SELECT 'ã';\nSELECT x\nFROM t"
	cases := []struct {
		line int
		pos  int
		ok   bool
	}{{1, 0, true}, {2, 12, true}, {3, 21, true}, {4, 0, false}, {0, 0, false}}
	for _, c := range cases {
		pos, ok := lineStart(sql, c.line)
		if pos != c.pos || ok != c.ok {
			t.Errorf("line %d: %d %v", c.line, pos, ok)
		}
	}
}

func TestServerErrorsKeepCodeAndLine(t *testing.T) {
	e := serverError(208, 16, 1, "Invalid object name 'x'.", "", 2, "SELECT 1;\nSELECT * FROM x", true)
	if e.Code != "Msg 208, Level 16, State 1" || e.Position == nil || *e.Position != 10 ||
		e.Kind != apperr.Database || e.Detail != "Line 2" {
		t.Errorf("%+v", e)
	}
	e = serverError(50000, 16, 1, "boom", "dbo.p", 7, "EXEC dbo.p", true)
	if e.Position != nil || e.Detail != "Procedure dbo.p, Line 7" {
		t.Errorf("%+v", e)
	}
	e = serverError(18456, 14, 1, "Login failed for user 'x'.", "", 1, "", false)
	if e.Kind != apperr.Connection || e.Code != "Msg 18456, Level 14, State 1" {
		t.Errorf("%+v", e)
	}
	e = serverError(4060, 11, 1, "Cannot open database.", "", 1, "", false)
	if e.Kind != apperr.Connection {
		t.Errorf("%+v", e)
	}
	e = serverError(9001, 21, 1, "log not available\n", "", 1, "", false)
	if e.Kind != apperr.Connection || e.Message != "log not available" {
		t.Errorf("%+v", e)
	}
}

func TestMapsDriverErrors(t *testing.T) {
	// A login failure as the driver returns it.
	login := mssql.Error{Number: 18456, Class: 14, State: 1, Message: "login error: Login failed for user 'sa'."}
	e := mapError(fmt.Errorf("wrapped: %w", login), "", false)
	if e.Code != "Msg 18456, Level 14, State 1" || e.Message != "Login failed for user 'sa'." || e.Kind != apperr.Connection {
		t.Errorf("%+v", e)
	}
	// The first of several errors is reported, as SSMS shows it first.
	all := mssql.Error{Number: 2, Class: 16, State: 1, Message: "second", LineNo: 1,
		All: []mssql.Error{{Number: 1, Class: 16, State: 1, Message: "first", LineNo: 1}, {Number: 2, Class: 16, State: 1, Message: "second", LineNo: 1}}}
	if e := mapError(all, "x", true); e.Message != "first" || e.Code != "Msg 1, Level 16, State 1" {
		t.Errorf("%+v", e)
	}
	if e := mapError(io.EOF, "", false); e.Kind != apperr.Connection || e.Message != "The connection to the server was closed." {
		t.Errorf("%+v", e)
	}
	if e := mapError(context.Canceled, "", false); e.Kind != apperr.Cancelled {
		t.Errorf("%+v", e)
	}
	if e := mapError(mssql.StreamError{InnerError: errors.New("bad token")}, "", false); e.Kind != apperr.Connection ||
		e.Message != "Protocol error: bad token" {
		t.Errorf("%+v", e)
	}
	if !isServerError(fmt.Errorf("x: %w", login)) || isServerError(io.EOF) || !isCancel(context.DeadlineExceeded) {
		t.Error("error classes")
	}
}

func TestLiteralsAndLabels(t *testing.T) {
	if got := nstr("o'neil"); got != "N'o''neil'" {
		t.Errorf("nstr: %s", got)
	}
	if got := serverLabel("16.0.4135.4", 3); got != "SQL Server 16.0.4135.4" {
		t.Errorf("label: %s", got)
	}
	if got := serverLabel("12.0.2000.8", 5); got != "Azure SQL 12.0.2000.8" {
		t.Errorf("label: %s", got)
	}
	if got := objectID("dbo", "a'b"); got != "OBJECT_ID(QUOTENAME(N'dbo') + N'.' + QUOTENAME(N'a''b'))" {
		t.Errorf("object id: %s", got)
	}
}

func TestIdentifiersAreBracketQuoted(t *testing.T) {
	if got := quoteIdent("a]b"); got != "[a]]b]" {
		t.Errorf("%s", got)
	}
	if got := qualified(str("Sales Dept"), "Order Items"); got != "[Sales Dept].[Order Items]" {
		t.Errorf("%s", got)
	}
	if got := qualified(nil, "t"); got != "[t]" {
		t.Errorf("%s", got)
	}
}

func parseDSN(t *testing.T, p model.ConnectionProfile, password *string, mode model.SslMode) msdsn.Config {
	t.Helper()
	dsn, err := buildDSN(p, password, mode)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := msdsn.Parse(dsn)
	if err != nil {
		t.Fatalf("%s: %v", dsn, err)
	}
	return cfg
}

func TestConnectionSettings(t *testing.T) {
	p := model.DefaultProfile()
	p.Engine = model.SQLServer
	p.Host = " db.example.com "
	p.Port = 1433
	p.User = "sa"
	p.Database = "Sales DB"
	cfg := parseDSN(t, p, str("p@ss;w:rd/ü"), model.SslRequire)
	if cfg.Host != "db.example.com" || cfg.Port != 1433 || cfg.Instance != "" || cfg.User != "sa" ||
		cfg.Password != "p@ss;w:rd/ü" || cfg.Database != "Sales DB" || cfg.AppName != "LowQuery" {
		t.Errorf("%+v", cfg)
	}
	if cfg.Parameters["authenticator"] != sqlLogin || cfg.DialTimeout != connectTimeout {
		t.Errorf("authenticator %q, dial timeout %v", cfg.Parameters["authenticator"], cfg.DialTimeout)
	}

	// TLS per sslmode.
	tlsCases := []struct {
		mode    model.SslMode
		encrypt msdsn.Encryption
		trust   bool
	}{
		{model.SslDisable, msdsn.EncryptionOff, true},
		{model.SslPrefer, msdsn.EncryptionRequired, true},
		{model.SslRequire, msdsn.EncryptionRequired, true},
		{model.SslVerifyFull, msdsn.EncryptionRequired, false},
	}
	for _, c := range tlsCases {
		cfg := parseDSN(t, p, str("x"), c.mode)
		if cfg.Encryption != c.encrypt || cfg.TrustServerCertificate != c.trust ||
			cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify != c.trust {
			t.Errorf("%s: encryption %v, trust %v", c.mode, cfg.Encryption, cfg.TrustServerCertificate)
		}
	}

	// A named instance on the default port is resolved by SQL Browser.
	p.Instance = "SQLEXPRESS"
	cfg = parseDSN(t, p, str("x"), model.SslPrefer)
	if cfg.Host != "db.example.com" || cfg.Instance != "SQLEXPRESS" || cfg.Port != 0 {
		t.Errorf("browser: %+v", cfg)
	}
	p.Port = 0
	if cfg = parseDSN(t, p, str("x"), model.SslPrefer); cfg.Port != 0 {
		t.Errorf("browser with port 0: %d", cfg.Port)
	}
	// An explicit port wins.
	p.Port = 50123
	if cfg = parseDSN(t, p, str("x"), model.SslPrefer); cfg.Port != 50123 || cfg.Instance != "SQLEXPRESS" {
		t.Errorf("explicit port: %+v", cfg)
	}
	// No instance, port 0: the default port.
	p.Instance = ""
	p.Port = 0
	if cfg = parseDSN(t, p, str("x"), model.SslPrefer); cfg.Port != 1433 {
		t.Errorf("default port: %d", cfg.Port)
	}
}

func TestWindowsAuthentication(t *testing.T) {
	p := model.DefaultProfile()
	p.Host = "localhost"
	p.Port = 1433
	p.User = "ignored"
	p.WindowsAuth = true
	dsn, err := buildDSN(p, nil, model.SslPrefer)
	if runtime.GOOS != "windows" {
		if e := apperr.From(err); e == nil || e.Kind != apperr.Invalid {
			t.Errorf("error %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if u.User != nil || u.Query().Get("authenticator") != "winsspi" {
		t.Errorf("dsn %s", dsn)
	}
}

func TestRefusedConnectionsFailFast(t *testing.T) {
	p := model.DefaultProfile()
	p.Engine = model.SQLServer
	p.Host = "127.0.0.1"
	p.Port = 1
	p.User = "x"
	p.Database = "x"
	started := time.Now()
	s, err := Connect(context.Background(), p, str("x"))
	if err == nil {
		_ = s.Close()
		t.Fatal("connected to a closed port")
	}
	t.Log(err)
	if e := apperr.From(err); e.Kind != apperr.Connection {
		t.Errorf("kind %q: %v", e.Kind, err)
	}
	if time.Since(started) > 20*time.Second {
		t.Errorf("took %v", time.Since(started))
	}
}

func TestReadsDriverState(t *testing.T) {
	// atColumns reads an unexported field of the driver's rows; this fails
	// if a driver update renames it.
	if atColumns(&mssql.Rowsq{}) {
		t.Error("empty rows at columns")
	}
	if got := keepBatch("sp_who"); got != "sp_who\n" {
		t.Errorf("%q", got)
	}
	if got := keepBatch("SELECT 1\nFROM t"); got != "SELECT 1\nFROM t" {
		t.Errorf("%q", got)
	}
	if text, ok := notice(mssql.Error{Number: 0, Message: "hello"}); !ok || text != "hello" {
		t.Errorf("%q %v", text, ok)
	}
	if _, ok := notice(mssql.Error{Number: 5701, Message: "Changed database context to 'x'."}); ok {
		t.Error("database change kept")
	}
}
