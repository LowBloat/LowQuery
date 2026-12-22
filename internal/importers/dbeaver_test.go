package importers

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func encryptCredentials(plain []byte) []byte {
	iv := bytes.Repeat([]byte{7}, 16)
	pad := 16 - len(plain)%16
	buf := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(credentialsKey)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(buf, buf)
	return append(iv, buf...)
}

// dbeaverProject writes a project's .dbeaver folder and returns the path of
// data-sources.json.
func dbeaverProject(t *testing.T, dir, data string, creds []byte) string {
	t.Helper()
	path := writeFile(t, dir, ".dbeaver/data-sources.json", data)
	if creds != nil {
		if err := os.WriteFile(filepath.Join(dir, ".dbeaver", "credentials-config.json"), creds, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestDBeaverFullProject(t *testing.T) {
	path := dbeaverProject(t, t.TempDir(), dbeaverDataSources, encryptCredentials([]byte(dbeaverCredentials)))
	p, err := parse(DBeaver, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.notes) != 0 {
		t.Fatalf("notes: %v", p.notes)
	}

	pg := find(t, p, "postgres-jdbc-18c2f0a1b2c-6d1e4f")
	if pg.Profile.Engine != model.Postgres || pg.Profile.Host != "pg.internal" || pg.Profile.Port != 5433 || pg.Profile.Database != "sales" {
		t.Fatalf("%+v", pg.Profile)
	}
	if pg.Profile.User != "sales_app" || pg.Profile.SslMode != model.SslRequire || deref(pg.Profile.Color) != red {
		t.Fatalf("%+v", pg.Profile)
	}
	if deref(pg.Folder) != "Production/ERP" || !pg.HasPassword || !pg.Profile.SavePassword {
		t.Fatalf("%+v", pg)
	}
	for _, w := range []string{"SSH tunnel", "CA certificate", "bootstrap"} {
		if !anyContains(pg.Warnings, w) {
			t.Fatalf("no %q warning: %v", w, pg.Warnings)
		}
	}
	if p.passwords[pg.Key] != "fake-pass-1" {
		t.Fatal("postgres password")
	}

	sid := find(t, p, "oracle_thin-1a2b")
	if sid.Profile.Engine != model.Oracle || sid.Profile.OracleConnectType != model.OracleSID {
		t.Fatalf("%+v", sid.Profile)
	}
	if sid.Profile.Host != "erp-db" || sid.Profile.Port != 1521 || sid.Profile.Database != "ERPPRD" || sid.Profile.User != "erp" {
		t.Fatalf("%+v", sid.Profile)
	}
	if sid.Profile.Color != nil || len(sid.Warnings) != 0 {
		t.Fatalf("%+v %v", sid.Profile, sid.Warnings)
	}

	svc := find(t, p, "oracle_thin-3c4d")
	if svc.Profile.OracleConnectType != model.OracleService || svc.Profile.Port != 1522 || svc.Profile.Database != "erppdb" {
		t.Fatalf("%+v", svc.Profile)
	}
	if svc.Profile.OraclePrivilege != "sysdba" || deref(svc.Profile.Color) != "#ffc800" || svc.Folder != nil {
		t.Fatalf("%+v", svc)
	}

	tns := find(t, p, "oracle_thin-5e6f")
	if tns.Profile.OracleConnectType != model.OracleTNS || tns.Profile.TnsAlias != "ERP_TNS" {
		t.Fatalf("%+v", tns.Profile)
	}
	if deref(tns.Profile.ConfigDir) != `C:\oracle\network\admin` || tns.Profile.OraclePrivilege != "sysoper" {
		t.Fatalf("%+v", tns.Profile)
	}
	if deref(tns.Profile.Color) != red || tns.Profile.SavePassword || tns.HasPassword {
		t.Fatalf("%+v", tns)
	}

	custom := find(t, p, "oracle_thin-7a8b")
	if custom.Profile.OracleConnectType != model.OracleCustom || !strings.HasPrefix(custom.Profile.ConnectString, "(DESCRIPTION=") {
		t.Fatalf("%+v", custom.Profile)
	}
	if custom.Profile.User != "scott" || custom.Profile.OraclePrivilege != "sysdba" {
		t.Fatalf("%+v", custom.Profile)
	}

	fin := find(t, p, "microsoft-9c0d")
	if fin.Profile.Engine != model.SQLServer || fin.Profile.Host != "fin-sql" || fin.Profile.Instance != "REPORTING" {
		t.Fatalf("%+v", fin.Profile)
	}
	if !fin.Profile.WindowsAuth || fin.Profile.SslMode != model.SslRequire || deref(fin.Profile.Color) != "#0080ff" || fin.Profile.SavePassword {
		t.Fatalf("%+v", fin.Profile)
	}
	if !anyContains(fin.Warnings, "selectMethod") {
		t.Fatalf("%v", fin.Warnings)
	}

	azure := find(t, p, "mssql_jdbc_azure-1e2f")
	if azure.Profile.SslMode != model.SslVerifyFull || azure.Profile.Port != 1433 || deref(azure.Profile.Color) != green {
		t.Fatalf("%+v", azure.Profile)
	}
	if !anyContains(azure.Warnings, "Entra") || p.passwords[azure.Key] != "fake-pass-4" {
		t.Fatalf("%v", azure.Warnings)
	}

	jtds := find(t, p, "jtds-3a4b")
	if jtds.Profile.Host != "old-sql" || jtds.Profile.Port != 1500 || jtds.Profile.Database != "Legacy" || jtds.Profile.Instance != "SQLEXPRESS" {
		t.Fatalf("%+v", jtds.Profile)
	}

	gen := find(t, p, "microsoft-5c6d")
	if gen.Profile.Host != "bi-sql" || gen.Profile.Instance != "OLAP" || gen.Profile.Port != 1500 || gen.Profile.Database != "Cube" {
		t.Fatalf("%+v", gen.Profile)
	}

	shop := find(t, p, "mysql8-7e8f")
	if shop.Profile.Engine != model.MySQL || shop.Profile.Port != 3307 || shop.Profile.User != "shop" || shop.Profile.SslMode != model.SslDisable {
		t.Fatalf("%+v", shop.Profile)
	}
	if shop.HasPassword || !shop.Profile.SavePassword {
		t.Fatalf("%+v", shop)
	}
	if len(shop.Warnings) != 1 || !strings.Contains(shop.Warnings[0], "read-only") {
		t.Fatalf("%v", shop.Warnings)
	}

	maria := find(t, p, "mariaDB-9a0b")
	if maria.Profile.Engine != model.MariaDB || maria.Profile.Port != 3306 || maria.Profile.SslMode != model.SslVerifyFull {
		t.Fatalf("%+v", maria.Profile)
	}

	lite := find(t, p, "sqlite_jdbc-1c2d")
	if lite.Profile.Engine != model.SQLite || lite.Profile.Database != `C:\data\app.db` || lite.Profile.Host != "" || lite.Profile.Name == "" {
		t.Fatalf("%+v", lite.Profile)
	}

	redis := find(t, p, "redis-3e4f")
	if redis.Profile.Engine != model.Redis || redis.Profile.Port != 6379 || redis.Profile.Database != "2" {
		t.Fatalf("%+v", redis.Profile)
	}

	cass := find(t, p, "cassandra-2b3c")
	if cass.Profile.Engine != model.Cassandra || cass.Profile.Host != "n1,n2" || cass.Profile.Port != 9042 || cass.Profile.Database != "events" {
		t.Fatalf("%+v", cass.Profile)
	}
	cassURL := find(t, p, "cassandra-url-4d5e")
	if cassURL.Profile.Engine != model.Cassandra || cassURL.Profile.Host != "c1,c2" || cassURL.Profile.Port != 9043 {
		t.Fatalf("%+v", cassURL.Profile)
	}
	if cassURL.Profile.Database != "shop" || cassURL.Profile.Datacenter != "dc1" {
		t.Fatalf("%+v", cassURL.Profile)
	}

	ch := find(t, p, "com_clickhouse-6e7f")
	if ch.Profile.Engine != model.ClickHouse || ch.Profile.Host != "ch" || ch.Profile.Port != 8443 || ch.Profile.Database != "web" {
		t.Fatalf("%+v", ch.Profile)
	}
	if ch.Profile.SslMode != model.SslRequire || len(ch.Warnings) != 0 {
		t.Fatalf("%+v", ch)
	}
	chURL := find(t, p, "yandex_clickhouse-7f80")
	if chURL.Profile.Engine != model.ClickHouse || chURL.Profile.Host != "ch2" || chURL.Profile.Port != 8443 || chURL.Profile.SslMode != model.SslVerifyFull {
		t.Fatalf("%+v", chURL.Profile)
	}

	customPG := find(t, p, "custom-pg-1a1a")
	if customPG.Profile.Engine != model.Postgres || customPG.Profile.Host != "custom" || customPG.Profile.Port != 6543 {
		t.Fatalf("%+v", customPG.Profile)
	}

	for name, want := range map[string]string{
		"Mainframe": "DB2 is not supported by LowQuery.",
		"Warehouse": "Amazon Redshift is not supported by LowQuery.",
		"Local H2":  "H2 is not supported by LowQuery.",
		"No host":   "No host is set.",
	} {
		if got := skipped(t, p, name); got != want {
			t.Fatalf("%s: %q", name, got)
		}
	}
	if len(p.candidates) != 18 || len(p.passwords) != 4 {
		t.Fatalf("%d candidates, %d passwords", len(p.candidates), len(p.passwords))
	}
	// Tunnel credentials are not connection passwords.
	for _, v := range p.passwords {
		if v == "fake-pass-5" {
			t.Fatal("tunnel password imported")
		}
	}
	// Passwords never leak into messages.
	for _, c := range p.candidates {
		if anyContains(c.Warnings, "fake-pass") {
			t.Fatalf("%v", c.Warnings)
		}
	}
	// Candidates keep the file order.
	if p.candidates[0].Key != "postgres-jdbc-18c2f0a1b2c-6d1e4f" || p.candidates[1].Key != "oracle_thin-1a2b" {
		t.Fatalf("order: %s, %s", p.candidates[0].Key, p.candidates[1].Key)
	}
}

func TestDBeaverCredentialsMissingOrBroken(t *testing.T) {
	data := `{"folders":{},"connections":{"postgres-jdbc-1":{"provider":"postgresql","driver":"postgres-jdbc","name":"A","save-password":true,"configuration":{"host":"a","port":"5432","database":"x","configurationType":"MANUAL"}}}}`

	p, err := parseDBeaver(dbeaverProject(t, t.TempDir(), data, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 1 || p.candidates[0].Profile.User != "" || len(p.passwords) != 0 {
		t.Fatalf("%+v", p)
	}
	if len(p.notes) != 1 || !strings.Contains(p.notes[0], "secure storage") {
		t.Fatalf("%v", p.notes)
	}

	p, err = parseDBeaver(dbeaverProject(t, t.TempDir(), data, []byte("not encrypted at all, 32 bytes!!")))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 1 || len(p.notes) != 1 || !strings.Contains(p.notes[0], "could not be decrypted") {
		t.Fatalf("%+v", p)
	}

	// Decrypts but is not JSON.
	p, err = parseDBeaver(dbeaverProject(t, t.TempDir(), data, encryptCredentials([]byte("garbage"))))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.notes) == 0 || !strings.Contains(p.notes[0], "could not be decrypted") {
		t.Fatalf("%v", p.notes)
	}

	// Nothing saved: no note.
	p, err = parseDBeaver(dbeaverProject(t, t.TempDir(), strings.ReplaceAll(data, "true", "false"), nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.notes) != 0 {
		t.Fatalf("%v", p.notes)
	}
}

func TestDBeaverPlainPasswordInConfiguration(t *testing.T) {
	data := `{"connections":{"c1":{"provider":"postgresql","driver":"postgres-jdbc","name":"Old","configuration":{"host":"h","user":"u","password":"fake-pass-6"}}}}`
	p, err := parseDBeaver(dbeaverProject(t, t.TempDir(), data, nil))
	if err != nil {
		t.Fatal(err)
	}
	if p.candidates[0].Profile.User != "u" || !p.candidates[0].Profile.SavePassword || p.passwords["c1"] != "fake-pass-6" {
		t.Fatalf("%+v", p)
	}
}

func TestDBeaverMalformedInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data-sources.json")
	for _, bad := range []string{"", "   ", "not json", "[1,2]", "{}", `{"other": 1}`, `"x"`} {
		if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := parseDBeaver(path)
		if !strings.Contains(errMessage(err), "DBeaver") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// Odd types inside a valid file never panic.
	odd := `{"connections": {
            "a": 5,
            "b": {"name": "", "configuration": "x"},
            "c": {"provider": "postgresql", "driver": "postgres-jdbc", "configuration": {"host": 7, "port": "99999", "handlers": [1], "properties": "x", "bootstrap": {"initQueries": "x"}}},
            "d": {"provider": "oracle", "configuration": {"provider-properties": {"@dbeaver-connection-type@": "TNS"}}},
            "e": {"provider": "sqlite", "configuration": {}},
            "f": {"provider": "sqlserver", "configuration": {"configurationType": "URL", "url": "jdbc:sqlserver://{host}"}},
            "g": {"provider": "mysql", "configuration": {"configurationType": "URL", "url": "jdbc:db2://x/y"}}
        }, "folders": []}`
	if err := os.WriteFile(path, []byte(odd), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := parseDBeaver(path)
	if err != nil {
		t.Fatal(err)
	}
	c := find(t, p, "c")
	if c.Profile.Host != "7" || c.Profile.Port != 5432 {
		t.Fatalf("%+v", c.Profile)
	}
	if got := skipped(t, p, "a"); got != "The connection entry is not readable." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "b"); got != "The connection has no DBeaver driver." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "d"); got != "No TNS alias is set." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "e"); got != "No database file is set." {
		t.Fatal(got)
	}
	if got := skipped(t, p, "f"); !strings.Contains(got, "template") {
		t.Fatal(got)
	}
	if got := skipped(t, p, "g"); !strings.HasPrefix(got, "Uses a JDBC URL LowQuery cannot read") {
		t.Fatal(got)
	}
	if len(p.candidates) != 1 {
		t.Fatalf("%d candidates", len(p.candidates))
	}
	if _, err := parseDBeaver(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("parsed a missing file")
	}
}

func TestDBeaverWorkspaceLayout(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace6")
	writeFile(t, ws, "General/.dbeaver/data-sources.json", "{}")
	writeFile(t, ws, "General/.dbeaver/credentials-config.json", "x")
	writeFile(t, ws, "Clients/.dbeaver/data-sources.json", "{}")
	writeFile(t, ws, "Clients/.dbeaver/data-sources-2.json", "{}")
	writeFile(t, ws, ".metadata/.dbeaver/data-sources.json", "{}")
	if err := os.MkdirAll(filepath.Join(ws, "Empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	files := workspaceFiles(ws, " (Snap)")
	var labels []string
	for _, f := range files {
		labels = append(labels, f.label)
	}
	want := []string{
		"DBeaver (Snap) · Clients · data-sources-2.json",
		"DBeaver (Snap) · Clients · data-sources.json",
		"DBeaver (Snap) · General",
	}
	if strings.Join(labels, "|") != strings.Join(want, "|") {
		t.Fatalf("%q", labels)
	}
	if len(workspaceFiles(filepath.Join(dir, "nope"), "")) != 0 {
		t.Fatal("files in a missing workspace")
	}

	// default files under a fake data folder.
	fakeHome(t)
	writeFile(t, dirs.data(), "DBeaverData/workspace6/General/.dbeaver/data-sources.json", "{}")
	found := dbeaverFiles()
	if len(found) != 1 || found[0].label != "DBeaver · General" {
		t.Fatalf("%+v", found)
	}
}

func TestDBeaverCredentialsFileNames(t *testing.T) {
	p := filepath.Join("x", ".dbeaver", "data-sources-2.json")
	got, ok := credentialsPath(p)
	if !ok || fileName(got) != "credentials-config-2.json" || filepath.Dir(got) != filepath.Dir(p) {
		t.Fatal(got)
	}
	if got, ok := credentialsPath("data-sources.json"); !ok || got != "credentials-config.json" {
		t.Fatal(got)
	}
	if _, ok := credentialsPath("other.json"); ok {
		t.Fatal("other.json has credentials")
	}
}

func TestDBeaverColors(t *testing.T) {
	for in, want := range map[string]string{
		"255,0,0":     "#ff0000",
		"#00FF00":     "#00ff00",
		"255,255,255": "",
		"1,2":         "",
		"red":         "",
	} {
		if got, _ := rgb(in); got != want {
			t.Fatalf("%s: %q", in, got)
		}
	}
	if got := tnsDir("/opt/oracle/tnsnames.ora"); got != "/opt/oracle" {
		t.Fatal(got)
	}
}

func TestDBeaverDecryptsKnownKey(t *testing.T) {
	data := encryptCredentials([]byte(`{"a":{"#connection":{"user":"u"}}}`))
	plain := decrypt(data)
	if !bytes.HasPrefix(plain, []byte(`{"a"`)) {
		t.Fatalf("%q", plain)
	}
	if decrypt(data[:20]) != nil {
		t.Fatal("decrypted a cut file")
	}
}
