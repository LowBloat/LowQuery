package importers

import (
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func parseURL(t *testing.T, url string) model.ConnectionProfile {
	t.Helper()
	p := model.DefaultProfile()
	if err := applyURL(url, &p); err != nil {
		t.Fatalf("%s: %v", url, err)
	}
	return p
}

func TestJDBCPostgresAndMySQL(t *testing.T) {
	p := parseURL(t, "jdbc:postgresql://db.internal:5433/sales?sslmode=verify-full&user=ana")
	if p.Engine != model.Postgres || p.Host != "db.internal" || p.Port != 5433 {
		t.Fatalf("%+v", p)
	}
	if p.Database != "sales" || p.SslMode != model.SslVerifyFull || p.User != "ana" {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:postgresql://a,b:5432/x")
	if p.Host != "a" || p.Port != 5432 {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:mysql://[::1]:3307/shop?useSSL=false")
	if p.Engine != model.MySQL || p.Host != "::1" || p.Port != 3307 || p.SslMode != model.SslDisable {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:mariadb://m/db%20x")
	if p.Engine != model.MariaDB || p.Port != 3306 || p.Database != "db x" {
		t.Fatalf("%+v", p)
	}
}

func TestJDBCSQLServerForms(t *testing.T) {
	p := parseURL(t, `jdbc:sqlserver://fin-sql\REPORTING;databaseName=Finance;integratedSecurity=true;encrypt=true;trustServerCertificate=true`)
	if p.Engine != model.SQLServer || p.Host != "fin-sql" || p.Instance != "REPORTING" {
		t.Fatalf("%+v", p)
	}
	if p.Database != "Finance" || !p.WindowsAuth || p.SslMode != model.SslRequire {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:sqlserver://h:1500;database=d;encrypt=false")
	if p.Port != 1500 || p.Database != "d" || p.SslMode != model.SslPrefer {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:jtds:sqlserver://h:1433/db;instance=SQLEXPRESS")
	if p.Database != "db" || p.Instance != "SQLEXPRESS" {
		t.Fatalf("%+v", p)
	}
}

func TestJDBCOracleForms(t *testing.T) {
	p := parseURL(t, "jdbc:oracle:thin:@erp:1521:ERPPRD")
	if p.OracleConnectType != model.OracleSID || p.Host != "erp" || p.Port != 1521 || p.Database != "ERPPRD" {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:oracle:thin:@//erp.internal:1522/erppdb")
	if p.OracleConnectType != model.OracleService || p.Host != "erp.internal" || p.Port != 1522 || p.Database != "erppdb" {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:oracle:thin:@erp/erppdb")
	if p.Port != 1521 || p.Database != "erppdb" {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:oracle:thin:@ERPPRD")
	if p.OracleConnectType != model.OracleTNS || p.TnsAlias != "ERPPRD" {
		t.Fatalf("%+v", p)
	}
	d := "(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=h)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=s)))"
	p = parseURL(t, "jdbc:oracle:thin:@"+d)
	if p.OracleConnectType != model.OracleCustom || p.ConnectString != d {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:oracle:thin:scott/tiger@h:1521:X")
	if p.User != "scott" {
		t.Fatalf("%+v", p)
	}
}

func TestJDBCCassandraForms(t *testing.T) {
	p := parseURL(t, "jdbc:cassandra://10.0.0.1:9043,10.0.0.2/shop?localdc=dc1&user=ana")
	if p.Engine != model.Cassandra || p.Host != "10.0.0.1,10.0.0.2" || p.Port != 9043 {
		t.Fatalf("%+v", p)
	}
	if p.Database != "shop" || p.Datacenter != "dc1" || p.User != "ana" || p.SslMode != model.SslDisable {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:cassandra://a--b--c/?ssl=true&localdatacenter=eu")
	if p.Host != "a,b,c" || p.Port != 9042 || p.Database != "" || p.Datacenter != "eu" || p.SslMode != model.SslRequire {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:cassandra://[::1]:9142/ks%201")
	if p.Host != "::1" || p.Port != 9142 || p.Database != "ks 1" {
		t.Fatalf("%+v", p)
	}
	p = parseURL(t, "jdbc:cassandra://")
	if p.Host != "localhost" || p.Port != 9042 {
		t.Fatalf("%+v", p)
	}
	q := model.DefaultProfile()
	if applyURL("jdbc:cassandra:host/ks", &q) == nil {
		t.Fatal("accepted a Cassandra URL without //")
	}
}

func TestJDBCSQLiteAndUnsupported(t *testing.T) {
	p := parseURL(t, `jdbc:sqlite:C:\data\app.db`)
	if p.Engine != model.SQLite || p.Database != `C:\data\app.db` {
		t.Fatalf("%+v", p)
	}
	q := model.DefaultProfile()
	if err := applyURL("jdbc:db2://h:50000/x", &q); err == nil || !strings.Contains(err.Error(), "db2") {
		t.Fatalf("db2: %v", err)
	}
	if applyURL("jdbc:sqlite::memory:", &q) == nil {
		t.Fatal("accepted an in-memory SQLite URL")
	}
	if applyURL("postgres://h/x", &q) == nil {
		t.Fatal("accepted a non-JDBC URL")
	}
}

func TestJDBCSmallParsers(t *testing.T) {
	if h, p := splitHostPort("h:+12", 1); h != "h" || p != 12 {
		t.Fatalf("%s %d", h, p)
	}
	if h, p := splitHostPort("h:x", 7); h != "h:x" || p != 7 {
		t.Fatalf("%s %d", h, p)
	}
	if got := percentDecode("a%2"); got != "a%2" {
		t.Fatal(got)
	}
	if got := percentDecode("%41%zz"); got != "A%zz" {
		t.Fatal(got)
	}
}

func TestJDBCClickHouseForms(t *testing.T) {
	for _, c := range []struct {
		url, host, database, user string
		port                      uint16
		ssl                       model.SslMode
	}{
		{"jdbc:clickhouse://h:8123/web?user=ana", "h", "web", "ana", 8123, model.SslDisable},
		{"jdbc:ch://h", "h", "", "", 8123, model.SslDisable},
		{"jdbc:ch:https://h/web", "h", "web", "", 8443, model.SslVerifyFull},
		{"jdbc:clickhouse:http://h1,h2:9999/web", "h1", "web", "", 8123, model.SslDisable},
		{"jdbc:clickhouse://h?ssl=true&sslmode=none&database=web", "h", "web", "", 8443, model.SslRequire},
		{"jdbc:clickhouse://[::1]:18123/", "::1", "", "", 18123, model.SslDisable},
	} {
		p := parseURL(t, c.url)
		if p.Engine != model.ClickHouse || p.Host != c.host || p.Database != c.database || p.User != c.user || p.Port != c.port || p.SslMode != c.ssl {
			t.Errorf("%s: %+v", c.url, p)
		}
	}
	for _, url := range []string{"jdbc:ch:grpc://h:9100/web", "jdbc:clickhouse:h/web"} {
		q := model.DefaultProfile()
		if applyURL(url, &q) == nil {
			t.Errorf("accepted %s", url)
		}
	}
}
