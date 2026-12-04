package importers

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func TestSQLDeveloperConnectionsJSON(t *testing.T) {
	p, err := parseSQLDeveloper(writeFile(t, t.TempDir(), "connections.json", sqldevJSON))
	if err != nil {
		t.Fatal(err)
	}

	cdb := find(t, p, "cdbfree CDB$ROOT")
	if cdb.Profile.Engine != model.Oracle || cdb.Profile.OracleConnectType != model.OracleSID {
		t.Fatalf("%+v", cdb.Profile)
	}
	if cdb.Profile.Host != "localhost" || cdb.Profile.Port != 1526 || cdb.Profile.Database != "FREE" || cdb.Profile.User != "sys" {
		t.Fatalf("%+v", cdb.Profile)
	}
	if cdb.Profile.OraclePrivilege != "sysdba" || deref(cdb.Folder) != "OraDBA/cdbfree" || !cdb.Profile.SavePassword || len(cdb.Warnings) != 0 {
		t.Fatalf("%+v", cdb)
	}

	erp := find(t, p, "ERP")
	if erp.Profile.OracleConnectType != model.OracleService || erp.Profile.Port != 1522 || erp.Profile.Database != "erppdb" {
		t.Fatalf("%+v", erp.Profile)
	}
	if deref(erp.Profile.Color) != "#dc2127" || erp.Profile.SavePassword || len(erp.Warnings) != 2 || !anyContains(erp.Warnings, "app_proxy") {
		t.Fatalf("%+v", erp)
	}

	tns := find(t, p, "tns")
	if tns.Profile.OracleConnectType != model.OracleTNS || tns.Profile.TnsAlias != "ERPPRD.WORLD" || !strings.Contains(tns.Warnings[0], "OS authentication") {
		t.Fatalf("%+v", tns)
	}

	adv := find(t, p, "advanced")
	if adv.Profile.OracleConnectType != model.OracleCustom || !strings.HasPrefix(adv.Profile.ConnectString, "(DESCRIPTION=") {
		t.Fatalf("%+v", adv.Profile)
	}
	urlTNS := find(t, p, "url-tns")
	if urlTNS.Profile.TnsAlias != "db_high" || deref(urlTNS.Profile.ConfigDir) != "/opt/wallet" {
		t.Fatalf("%+v", urlTNS.Profile)
	}

	if !strings.Contains(skipped(t, p, "ldap"), "LDAP") || !strings.Contains(skipped(t, p, "cloud"), "Cloud Wallet") {
		t.Fatal("ldap / cloud")
	}

	my := find(t, p, "mysql")
	if my.Profile.Engine != model.MySQL || my.Profile.Port != 3307 || my.Profile.Database != "shop" || my.Profile.SslMode != model.SslPrefer {
		t.Fatalf("%+v", my.Profile)
	}
	ms := find(t, p, "mssql")
	if ms.Profile.Engine != model.SQLServer || ms.Profile.Instance != "SQL2019" || ms.Profile.Database != "Sales" || ms.Profile.User != "sa" {
		t.Fatalf("%+v", ms.Profile)
	}
	pg := find(t, p, "pg")
	if pg.Profile.Engine != model.Postgres || pg.Profile.Port != 5433 || pg.Profile.Database != "app" {
		t.Fatalf("%+v", pg.Profile)
	}

	if got := skipped(t, p, "db2"); got != "DB2 is not supported by LowQuery." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "sybase"); got != "Sybase is not supported by LowQuery." {
		t.Fatal(got)
	}
	if !strings.Contains(skipped(t, p, "no-target"), "SID or service") {
		t.Fatal("no-target")
	}
	// The second "ERP" gets its own key.
	if got := skipped(t, p, "ERP"); got == "" {
		t.Fatal("second ERP")
	}
	if !strings.Contains(skipped(t, p, "broken"), "SID or service") {
		t.Fatal("broken")
	}
	unnamed := find(t, p, "Connection 16")
	if unnamed.Profile.Name != "Connection 16" || unnamed.Profile.Port != 1521 || unnamed.Profile.OraclePrivilege != "none" {
		t.Fatalf("%+v", unnamed.Profile)
	}

	if len(p.passwords) != 0 || len(p.notes) != 1 || !strings.Contains(p.notes[0], "db.system.id") {
		t.Fatalf("%v %v", p.passwords, p.notes)
	}
}

func TestSQLDeveloperConnectionsXML(t *testing.T) {
	p, err := parseSQLDeveloper(writeFile(t, t.TempDir(), "connections.xml", sqldevXML))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 2 {
		t.Fatalf("%d candidates", len(p.candidates))
	}
	tns := find(t, p, "SMDEV1")
	if tns.Profile.OracleConnectType != model.OracleTNS || tns.Profile.TnsAlias != "SMDEV1" || tns.Profile.User != "plateau" || tns.Profile.SavePassword {
		t.Fatalf("%+v", tns.Profile)
	}
	orcl := find(t, p, "Orcl")
	if orcl.Profile.OracleConnectType != model.OracleSID || orcl.Profile.Host != "db & co" || orcl.Profile.OraclePrivilege != "sysoper" {
		t.Fatalf("%+v", orcl.Profile)
	}
	if len(p.passwords) != 0 || len(p.notes) != 1 {
		t.Fatalf("%v %v", p.passwords, p.notes)
	}
}

func TestSQLDeveloperRejectsOtherFiles(t *testing.T) {
	dir := t.TempDir()
	for _, c := range [][2]string{
		{"empty.json", ""},
		{"other.json", `{"Servers": {}}`},
		{"list.json", `{"connections": 3}`},
		{"cut.json", `{"connections": [`},
		{"other.xml", "<project/>"},
		{"cut.xml", "<References><Reference>"},
		{"text.txt", "hello"},
	} {
		_, err := parseSQLDeveloper(writeFile(t, dir, c[0], c[1]))
		if errMessage(err) != sqldeveloperNotOurs {
			t.Fatalf("%s: %v", c[0], err)
		}
	}
	p, err := parseSQLDeveloper(writeFile(t, dir, "ok.json", `{"connections": []}`))
	if err != nil || len(p.candidates) != 0 {
		t.Fatal(err)
	}
}

func TestSQLDeveloperLabelsAndColors(t *testing.T) {
	for in, want := range map[string]string{
		"23.1.0.097.1607": "SQL Developer 23.1",
		"23.1.1.345.2114": "SQL Developer 23.1.1",
		"x.x":             "SQL Developer x.x",
		"":                "SQL Developer",
	} {
		if got := versionLabel(in); got != want {
			t.Fatalf("%q: %q", in, got)
		}
	}
	for in, want := range map[string]string{"-3750202": "#c6c6c6", "-65536": "#ff0000", "red": ""} {
		if got, _ := javaColor(in); got != want {
			t.Fatalf("%q: %q", in, got)
		}
	}
}

func TestSQLDeveloperFindsEveryVersion(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "system23.1.0.097.1607/o.jdeveloper.db.connection/connections.json", `{"connections": []}`)
	writeFile(t, dir, "system17.3.0.271.2323/o.jdeveloper.db.connection.17.3.0.271.2323/connections.xml", sqldevXML)
	writeFile(t, dir, "system4.1.5.21.78/o.sqldeveloper/product-preferences.xml", "<x/>")
	files := sqldeveloperFilesIn([]string{dir, filepath.Join(dir, "missing")})
	var labels []string
	for _, f := range files {
		labels = append(labels, f.label)
	}
	if strings.Join(labels, "|") != "SQL Developer 17.3|SQL Developer 23.1" {
		t.Fatalf("%q", labels)
	}

	// The same folder through SQLDEVELOPER_USER_DIR and the home folder is
	// listed once.
	home := fakeHome(t)
	writeFile(t, home, ".sqldeveloper/system23.1.0.097.1607/o.jdeveloper.db.connection/connections.json", `{"connections": []}`)
	t.Setenv("SQLDEVELOPER_USER_DIR", filepath.Join(home, ".sqldeveloper"))
	if files := sqldeveloperFiles(); len(files) != 1 {
		t.Fatalf("%+v", files)
	}
}
