package importers

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func TestDataGripProjectFileWithLocalSettings(t *testing.T) {
	home := fakeHome(t)
	dir := t.TempDir()
	path := writeFile(t, dir, "app/.idea/dataSources.xml", datagripProject)
	writeFile(t, dir, "app/.idea/dataSources.local.xml", datagripLocal)
	p, err := parseDataGrip(path)
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "app")

	pg := find(t, p, "pg-1")
	if pg.Profile.Engine != model.Postgres || pg.Profile.Host != "erp.internal" || pg.Profile.Port != 5433 {
		t.Fatalf("%+v", pg.Profile)
	}
	if pg.Profile.Database != "erp" || pg.Profile.User != "erp_app" || pg.Profile.SslMode != model.SslVerifyFull {
		t.Fatalf("%+v", pg.Profile)
	}
	if deref(pg.Folder) != "Production/ERP" || !pg.Profile.SavePassword || len(pg.Warnings) != 3 {
		t.Fatalf("%+v", pg)
	}
	ca := filepath.Join(project, "certs", "ca.pem")
	if !anyContains(pg.Warnings, "bastion.example.com") || !anyContains(pg.Warnings, "client certificate") || !anyContains(pg.Warnings, ca) {
		t.Fatalf("%v", pg.Warnings)
	}

	my := find(t, p, "my-1")
	if my.Profile.Engine != model.MySQL || my.Profile.User != "shop" || my.Profile.SavePassword || my.Profile.SslMode != model.SslPrefer {
		t.Fatalf("%+v", my.Profile)
	}
	if len(my.Warnings) != 3 || !anyContains(my.Warnings, "useCursorFetch") || anyContains(my.Warnings, "intellij") ||
		!anyContains(my.Warnings, "Read-only") || !anyContains(my.Warnings, "Manual commit") {
		t.Fatalf("%v", my.Warnings)
	}

	aurora := find(t, p, "my-2")
	if aurora.Profile.Engine != model.MySQL || aurora.Profile.Host != "aurora.example.com" {
		t.Fatalf("%+v", aurora.Profile)
	}
	if !anyContains(aurora.Warnings, "aws-iam") || !anyContains(aurora.Warnings, "Kubernetes") {
		t.Fatalf("%v", aurora.Warnings)
	}

	maria := find(t, p, "ma-1")
	if maria.Profile.Engine != model.MariaDB || maria.Profile.Port != 3306 {
		t.Fatalf("%+v", maria.Profile)
	}

	fin := find(t, p, "ms-1")
	if fin.Profile.Engine != model.SQLServer || fin.Profile.Host != "fin-sql" || fin.Profile.Instance != "REPORTING" {
		t.Fatalf("%+v", fin.Profile)
	}
	if fin.Profile.Database != "Finance" || !fin.Profile.WindowsAuth || fin.Profile.User != "" || fin.Profile.SslMode != model.SslRequire {
		t.Fatalf("%+v", fin.Profile)
	}
	legacy := find(t, p, "ms-2")
	if legacy.Profile.Instance != "SQLEXPRESS" || legacy.Profile.Database != "Legacy" {
		t.Fatalf("%+v", legacy.Profile)
	}
	if !strings.Contains(skipped(t, p, "azure-ad"), "Entra") {
		t.Fatal("azure-ad")
	}

	sid := find(t, p, "ora-1")
	if sid.Profile.Engine != model.Oracle || sid.Profile.OracleConnectType != model.OracleSID || sid.Profile.Database != "ERPPRD" {
		t.Fatalf("%+v", sid.Profile)
	}
	if sid.Profile.OraclePrivilege != "sysdba" || len(sid.Warnings) != 0 {
		t.Fatalf("%+v %v", sid.Profile, sid.Warnings)
	}
	svc := find(t, p, "ora-2")
	if svc.Profile.OracleConnectType != model.OracleService || svc.Profile.Port != 1522 || svc.Profile.Database != "erppdb" {
		t.Fatalf("%+v", svc.Profile)
	}
	if svc.Profile.User != "system" || svc.Profile.OraclePrivilege != "sysoper" {
		t.Fatalf("%+v", svc.Profile)
	}
	tns := find(t, p, "ora-3")
	if tns.Profile.OracleConnectType != model.OracleTNS || tns.Profile.TnsAlias != "ERPPRD" {
		t.Fatalf("%+v", tns.Profile)
	}
	if got := filepath.Clean(deref(tns.Profile.ConfigDir)); got != filepath.Join(home, "tns") {
		t.Fatal(got)
	}
	desc := find(t, p, "ora-4")
	if desc.Profile.OracleConnectType != model.OracleCustom || !strings.HasPrefix(desc.Profile.ConnectString, "(description=") {
		t.Fatalf("%+v", desc.Profile)
	}

	lite := find(t, p, "lite-1")
	if lite.Profile.Engine != model.SQLite || lite.Profile.Database != filepath.Join(project, "data", "app.db") || lite.Profile.SavePassword {
		t.Fatalf("%+v", lite.Profile)
	}

	redis := find(t, p, "redis-1")
	if redis.Profile.Engine != model.Redis || redis.Profile.Host != "cache.local" || redis.Profile.Port != 6380 {
		t.Fatalf("%+v", redis.Profile)
	}
	if redis.Profile.Database != "2" || redis.Profile.User != "default" || redis.Profile.SslMode != model.SslRequire || deref(redis.Folder) != "dev" {
		t.Fatalf("%+v", redis)
	}

	if got := skipped(t, p, "warehouse"); got != "Snowflake is not supported by LowQuery." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "no-url"); got != "Has no JDBC URL." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "broken"); !strings.HasPrefix(got, "Uses a JDBC URL") {
		t.Fatal(got)
	}
	if len(p.candidates) != 12 || len(p.passwords) != 0 {
		t.Fatalf("%d candidates, %d passwords", len(p.candidates), len(p.passwords))
	}
	if len(p.notes) != 1 || !strings.Contains(p.notes[0], "keychain") {
		t.Fatalf("%v", p.notes)
	}
}

func TestDataGripClickHouseDataSource(t *testing.T) {
	fakeHome(t)
	path := writeFile(t, t.TempDir(), "app/.idea/dataSources.xml", `<?xml version="1.0" encoding="UTF-8"?>
<project version="4">
  <component name="DataSourceManagerImpl" format="xml" multifile-model="true">
    <data-source source="LOCAL" name="events" uuid="ch-1">
      <driver-ref>clickhouse</driver-ref>
      <jdbc-driver>com.clickhouse.jdbc.ClickHouseDriver</jdbc-driver>
      <jdbc-url>jdbc:clickhouse://ch.local:8123/events</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="cloud" uuid="ch-2">
      <jdbc-url>jdbc:ch:https://abc.clickhouse.cloud:8443</jdbc-url>
    </data-source>
  </component>
</project>`)
	p, err := parseDataGrip(path)
	if err != nil {
		t.Fatal(err)
	}
	c := find(t, p, "ch-1").Profile
	if c.Engine != model.ClickHouse || c.Host != "ch.local" || c.Port != 8123 || c.Database != "events" || c.SslMode != model.SslDisable {
		t.Fatalf("%+v", c)
	}
	c = find(t, p, "ch-2").Profile
	if c.Engine != model.ClickHouse || c.Host != "abc.clickhouse.cloud" || c.Port != 8443 || c.SslMode != model.SslVerifyFull {
		t.Fatalf("%+v", c)
	}
}

func TestDataGripCassandraDataSource(t *testing.T) {
	fakeHome(t)
	path := writeFile(t, t.TempDir(), "app/.idea/dataSources.xml", `<?xml version="1.0" encoding="UTF-8"?>
<project version="4">
  <component name="DataSourceManagerImpl" format="xml" multifile-model="true">
    <data-source source="LOCAL" name="events" group="dev" uuid="cass-1">
      <driver-ref>cassandra</driver-ref>
      <jdbc-driver>com.ing.data.cassandra.jdbc.CassandraDriver</jdbc-driver>
      <jdbc-url>jdbc:cassandra://n1.local:9043,n2.local/events?localdatacenter=dc1</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="bare" uuid="cass-2">
      <jdbc-url>jdbc:cassandra://n1.local</jdbc-url>
    </data-source>
  </component>
</project>`)
	p, err := parseDataGrip(path)
	if err != nil {
		t.Fatal(err)
	}
	c := find(t, p, "cass-1")
	if c.Profile.Engine != model.Cassandra || c.Profile.Host != "n1.local,n2.local" || c.Profile.Port != 9043 {
		t.Fatalf("%+v", c.Profile)
	}
	if c.Profile.Database != "events" || c.Profile.Datacenter != "dc1" || deref(c.Folder) != "dev" {
		t.Fatalf("%+v", c)
	}
	bare := find(t, p, "cass-2")
	if bare.Profile.Host != "n1.local" || bare.Profile.Port != 9042 {
		t.Fatalf("%+v", bare.Profile)
	}
	if len(p.skipped) != 0 {
		t.Fatalf("%v", p.skipped)
	}
}

func TestDataGripGlobalFileWithoutLocalSettings(t *testing.T) {
	fakeHome(t)
	path := writeFile(t, t.TempDir(), "DataGrip2024.1/options/dataSources.xml", `<application>
  <component name="dataSourceStorage" format="xml" multifile-model="true">
    <data-source source="LOCAL" name="Prod stats db" group="Development" uuid="372584fc">
      <driver-ref>postgresql</driver-ref>
      <jdbc-url>jdbc:postgresql://127.0.0.1:25432/stats</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="Snowflake" uuid="9561d350">
      <driver-ref>snowflake</driver-ref>
      <jdbc-url>jdbc:snowflake://acme.snowflakecomputing.com/?warehouse=W</jdbc-url>
    </data-source>
    <data-source source="LOCAL" name="dup" uuid="372584fc">
      <jdbc-url>jdbc:postgresql://h/x</jdbc-url>
    </data-source>
  </component>
</application>`)
	p, err := parseDataGrip(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 1 {
		t.Fatalf("%d candidates", len(p.candidates))
	}
	c := p.candidates[0]
	if c.Profile.Name != "Prod stats db" || deref(c.Folder) != "Development" || c.Profile.User != "" {
		t.Fatalf("%+v", c)
	}
	if got := skipped(t, p, "Snowflake"); got != "Snowflake is not supported by LowQuery." {
		t.Fatal(got)
	}
	if len(p.notes) != 2 || !strings.Contains(p.notes[0], "dataSources.local.xml") {
		t.Fatalf("%v", p.notes)
	}
}

func TestDataGripPgpassPassword(t *testing.T) {
	dir := t.TempDir()
	pass := writeFile(t, dir, "pgpass.conf", "# comment\nother:5432:*:app:nope\npg.local:5432:app:app:fake-pass-1\n")
	if pw, ok := pgpassPassword(pass, "pg.local", 5432, "app", "app"); !ok || pw != "fake-pass-1" {
		t.Fatal("pgpass match")
	}
	if _, ok := pgpassPassword(pass, "pg.local", 5433, "app", "app"); ok {
		t.Fatal("pgpass matched another port")
	}

	// The pgpass auth provider reads PGPASSFILE.
	fakeHome(t)
	t.Setenv("PGPASSFILE", pass)
	path := writeFile(t, dir, "p/.idea/dataSources.xml", `<project><component name="DataSourceManagerImpl">
<data-source name="pg" uuid="u1"><jdbc-url>jdbc:postgresql://pg.local:5432/app</jdbc-url></data-source>
</component></project>`)
	writeFile(t, dir, "p/.idea/dataSources.local.xml", `<project><component name="dataSourceStorageLocal">
<data-source uuid="u1"><user-name>app</user-name><auth-provider>pgpass</auth-provider></data-source>
</component></project>`)
	p, err := parseDataGrip(path)
	if err != nil {
		t.Fatal(err)
	}
	if p.passwords["u1"] != "fake-pass-1" || !find(t, p, "u1").Profile.SavePassword || len(p.notes) != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestDataGripRejectsOtherFiles(t *testing.T) {
	fakeHome(t)
	dir := t.TempDir()
	for _, c := range [][2]string{
		{"empty.xml", ""},
		{"json.xml", `{"a": 1}`},
		{"other.xml", `<project><component name="Other"/></project>`},
		{"cut.xml", `<project><component name="DataSourceManagerImpl">`},
		{"bad.xml", "<a><b></a>"},
	} {
		_, err := parseDataGrip(writeFile(t, dir, c[0], c[1]))
		if !strings.Contains(errMessage(err), "dataSources.xml") {
			t.Fatalf("%s: %v", c[0], err)
		}
	}
	local := writeFile(t, dir, "x/dataSources.local.xml", datagripLocal)
	if _, err := parseDataGrip(local); !strings.Contains(errMessage(err), "local settings") {
		t.Fatal(err)
	}
	if _, err := parseDataGrip(filepath.Join(dir, "missing.xml")); err == nil {
		t.Fatal("parsed a missing file")
	}
	// Odd values do not panic.
	odd := writeFile(t, dir, "odd.xml", `<project><component name="DataSourceManagerImpl"><data-source><jdbc-url>jdbc:redis:</jdbc-url></data-source><data-source name=""><jdbc-url>jdbc:mysql:x</jdbc-url></data-source><data-source name="q"><jdbc-url>jdbc:sqlserver://;</jdbc-url></data-source></component></project>`)
	p, err := parseDataGrip(odd)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.skipped) != 2 {
		t.Fatalf("%v", p.skipped)
	}
	deep := writeFile(t, dir, "deep.xml", `<project><component name="DataSourceManagerImpl">`+
		strings.Repeat("<x>", 5000)+strings.Repeat("</x>", 5000)+`</component></project>`)
	p, err = parseDataGrip(deep)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 0 {
		t.Fatal("candidates in a deep file")
	}
}

func TestDataGripRecentProjectsAndLabels(t *testing.T) {
	fakeHome(t)
	dir := t.TempDir()
	file := writeFile(t, dir, "recentProjects.xml", `<application>
  <component name="RecentProjectsManager">
    <option name="additionalInfo">
      <map>
        <entry key="$USER_HOME$/work/erp"><value><RecentProjectMetaInfo opened="true"/></value></entry>
      </map>
    </option>
    <option name="lastProjectLocation" value="$USER_HOME$/work" />
    <option name="recentPaths">
      <list>
        <option value="$USER_HOME$/work/shop" />
      </list>
    </option>
  </component>
</application>`)
	projects := recentProjects(file, dir)
	if len(projects) != 2 || filepath.Clean(projects[0]) != filepath.Join(dir, "work", "erp") ||
		filepath.Clean(projects[1]) != filepath.Join(dir, "work", "shop") {
		t.Fatalf("%q", projects)
	}
	if got := productLabel("DataGrip2024.1"); got != "DataGrip 2024.1" {
		t.Fatal(got)
	}
	if got := productLabel("IntelliJIdea2026.2"); got != "IntelliJIdea 2026.2" {
		t.Fatal(got)
	}
	var f found
	ds := writeFile(t, dir, "work/erp/.idea/dataSources.xml", datagripProject)
	f.addProject("DataGrip 2024.1", filepath.Join(dir, "work", "erp"))
	f.add("again", ds)
	f.addProject("DataGrip 2024.1", filepath.Join(dir, "work", "none"))
	if len(f.files) != 1 || f.files[0].label != "DataGrip 2024.1 · erp" {
		t.Fatalf("%+v", f.files)
	}

	// Default files: the IDE folder under the fake config, its global
	// file, and a recent project.
	writeFile(t, dirs.config(), "JetBrains/DataGrip2024.1/options/dataSources.xml", "<application/>")
	writeFile(t, dirs.config(), "JetBrains/DataGrip2024.1/options/recentProjects.xml",
		`<application><component><option name="recentPaths"><list><option value="`+
			filepath.ToSlash(filepath.Join(dir, "work", "erp"))+`"/></list></option></component></application>`)
	files := datagripFiles()
	var labels []string
	for _, s := range files {
		labels = append(labels, s.label)
	}
	if strings.Join(labels, "|") != "DataGrip 2024.1 · Global|DataGrip 2024.1 · erp" {
		t.Fatalf("%q", labels)
	}
}

func TestDataGripHelpers(t *testing.T) {
	if got, _ := hexColor("#E1F5FE"); got != "#e1f5fe" {
		t.Fatal(got)
	}
	if got, _ := hexColor("f00"); got != "#ff0000" {
		t.Fatal(got)
	}
	if _, ok := hexColor("red"); ok {
		t.Fatal("red")
	}
	if u, r, ok := splitOracleRole("SYS AS SYSDBA"); !ok || u != "SYS" || r != "sysdba" {
		t.Fatal(u, r)
	}
	if u, _, ok := splitOracleRole("as x"); ok || u != "as x" {
		t.Fatal(u)
	}
	if url, dir := splitTnsAdmin("oracle:thin:@db_high?TNS_ADMIN=/w&x=1"); url != "oracle:thin:@db_high?x=1" || dir != "/w" {
		t.Fatal(url, dir)
	}
	x := parseXML(`<a k="1 &amp; 2">x &lt; y &#65;<![CDATA[<z>]]></a>`)
	if x == nil {
		t.Fatal("not parsed")
	}
	if k, _ := x.attr("k"); k != "1 & 2" {
		t.Fatal(k)
	}
	if x.text != "x < y A<z>" {
		t.Fatal(x.text)
	}
}
