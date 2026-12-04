package importers

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/model"
)

func TestPgAdminServersJSONExport(t *testing.T) {
	dir := t.TempDir()
	pass := writeFile(t, dir, "pgpass",
		"localhost:5432:*:postgres:fake-pass-1\nerp-db.internal:5433:erp:erp_app:fake\\:pass-2\n")
	escaped := strings.ReplaceAll(pass, `\`, `\\`)
	path := writeFile(t, dir, "servers.json", strings.ReplaceAll(pgadminServersJSON, "PASSFILE", escaped))
	p, err := parsePgAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 3 {
		t.Fatalf("%d candidates", len(p.candidates))
	}

	erp := find(t, p, "server-1")
	if erp.Profile.Engine != model.Postgres || erp.Profile.Host != "erp-db.internal" || erp.Profile.Port != 5433 {
		t.Fatalf("%+v", erp.Profile)
	}
	if erp.Profile.Database != "erp" || erp.Profile.User != "erp_app" || erp.Profile.SslMode != model.SslVerifyFull {
		t.Fatalf("%+v", erp.Profile)
	}
	if deref(erp.Profile.Color) != "#dc2626" || deref(erp.Folder) != "Production/ERP" || len(erp.Warnings) != 4 {
		t.Fatalf("%+v", erp)
	}
	for _, w := range []string{"bastion.example.com", "erp_owner", "erp-ca.pem", "post-connection"} {
		if !anyContains(erp.Warnings, w) {
			t.Fatalf("no %q: %v", w, erp.Warnings)
		}
	}
	if p.passwords["server-1"] != "fake:pass-2" {
		t.Fatal("server-1 password")
	}

	local := find(t, p, "server-2")
	if local.Profile.Port != 5432 || local.Profile.SslMode != model.SslDisable || local.Folder != nil || len(local.Warnings) != 0 {
		t.Fatalf("%+v", local)
	}
	if p.passwords["server-2"] != "fake-pass-1" {
		t.Fatal("server-2 password")
	}

	krb := find(t, p, "server-4")
	if krb.Profile.Host != "a.example.com" || krb.Profile.User != "ana" || krb.Profile.SslMode != model.SslRequire || len(krb.Warnings) != 5 {
		t.Fatalf("%+v", krb)
	}
	if _, ok := p.passwords["server-4"]; ok {
		t.Fatal("server-4 password")
	}

	if len(p.skipped) != 1 || !strings.Contains(p.skipped[0].Reason, "pg_service.conf") {
		t.Fatalf("%v", p.skipped)
	}
	if len(p.notes) != 1 || !strings.Contains(p.notes[0], "do not include passwords") {
		t.Fatalf("%v", p.notes)
	}
}

func execSQL(t *testing.T, conn *sqlite3.Conn, sql string) {
	t.Helper()
	if err := conn.Exec(sql); err != nil {
		t.Fatal(err)
	}
}

func TestPgAdmin4DB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pgadmin4.db")
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, conn, pgadminSchema)
	conn.Close()

	p, err := parsePgAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 3 {
		t.Fatalf("%d candidates", len(p.candidates))
	}
	billing := find(t, p, "server-1")
	if billing.Profile.Host != "billing.internal" || billing.Profile.Port != 5434 || billing.Profile.Database != "billing" {
		t.Fatalf("%+v", billing.Profile)
	}
	if billing.Profile.User != "bill" || billing.Profile.SslMode != model.SslRequire || deref(billing.Profile.Color) != "#16a34a" {
		t.Fatalf("%+v", billing.Profile)
	}
	if deref(billing.Folder) != "Production" || !billing.Profile.SavePassword || len(billing.Warnings) != 0 {
		t.Fatalf("%+v", billing)
	}

	dev := find(t, p, "server-2")
	if dev.Folder != nil || dev.Profile.SavePassword || len(dev.Warnings) != 2 {
		t.Fatalf("%+v", dev)
	}

	odd := find(t, p, "server-4")
	if odd.Profile.Port != 5432 || odd.Profile.Database != "postgres" || odd.Profile.Color != nil || odd.Folder != nil {
		t.Fatalf("%+v", odd)
	}

	if len(p.passwords) != 0 || len(p.notes) != 1 || !strings.Contains(p.notes[0], "master password") {
		t.Fatalf("%v %v", p.passwords, p.notes)
	}
}

func TestPgAdminLockedAndLegacyDB(t *testing.T) {
	// Characters the file: URI must escape.
	dir := filepath.Join(t.TempDir(), "pg admin #1 %20")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pgadmin4.db")
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	execSQL(t, conn, `CREATE TABLE servergroup (id INTEGER PRIMARY KEY, user_id INTEGER, name TEXT);
             CREATE TABLE server (id INTEGER PRIMARY KEY, user_id INTEGER, servergroup_id INTEGER,
                 name TEXT NOT NULL, host TEXT, port INTEGER, maintenance_db TEXT, username TEXT,
                 ssl_mode TEXT, hostaddr TEXT, sslcert TEXT, sslkey TEXT, sslrootcert TEXT);
             INSERT INTO servergroup VALUES (1, 1, 'Old servers');
             INSERT INTO server VALUES (7, 1, 1, 'Legacy', NULL, 5432, 'app', 'app', 'verify-full',
                 '10.0.0.5', '/c.crt', '/c.key', NULL);`)
	// Another connection in the middle of a write.
	execSQL(t, conn, "BEGIN EXCLUSIVE; UPDATE server SET name = 'Changing';")
	p, err := parsePgAdmin(path)
	execSQL(t, conn, "ROLLBACK")
	if err != nil {
		t.Fatal(err)
	}
	c := find(t, p, "server-7")
	if c.Profile.Name != "Legacy" || c.Profile.Host != "10.0.0.5" || c.Profile.SslMode != model.SslVerifyFull {
		t.Fatalf("%+v", c.Profile)
	}
	if deref(c.Folder) != "Old servers" || len(c.Warnings) != 1 {
		t.Fatalf("%+v", c)
	}
}

func TestPgAdminRejectsOtherFiles(t *testing.T) {
	dir := t.TempDir()
	for _, c := range [][2]string{
		{"empty.json", ""},
		{"array.json", "[1, 2]"},
		{"other.json", `{"connections": []}`},
		{"servers.txt", "Servers"},
	} {
		_, err := parsePgAdmin(writeFile(t, dir, c[0], c[1]))
		if errMessage(err) != pgadminNotOurs {
			t.Fatalf("%s: %v", c[0], err)
		}
	}
	p, err := parsePgAdmin(writeFile(t, dir, "ok.json", `{"Servers": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.candidates) != 0 || len(p.notes) != 0 {
		t.Fatalf("%+v", p)
	}

	otherDB := filepath.Join(dir, "other.db")
	conn, err := sqlite3.Open(otherDB)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, conn, "CREATE TABLE t (x INTEGER);")
	conn.Close()
	if _, err := parsePgAdmin(otherDB); errMessage(err) != pgadminNotOurs {
		t.Fatal(err)
	}
	fake := append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte{0xAB}, 4096)...)
	fakeDB := filepath.Join(dir, "fake.db")
	if err := os.WriteFile(fakeDB, fake, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := parsePgAdmin(fakeDB); err == nil {
		t.Fatal("parsed a broken database")
	}
	if _, err := parsePgAdmin(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("parsed a missing file")
	}
}

func TestPgAdminURIAndPgpassDetails(t *testing.T) {
	if got := fileURI(`C:\Users\a b\pg#1.db`, "immutable=1"); got != "file:///C:/Users/a%20b/pg%231.db?immutable=1" {
		t.Fatal(got)
	}
	if got := fileURI("/home/a/.pgadmin/pgadmin4.db", "immutable=1"); got != "file:///home/a/.pgadmin/pgadmin4.db?immutable=1" {
		t.Fatal(got)
	}
	got := pgpassFields(`h:5432:d\:x:u:p\\w`)
	if strings.Join(got, "|") != `h|5432|d:x|u|p\w` {
		t.Fatalf("%q", got)
	}

	home := fakeHome(t)
	var db string
	if filepath.Separator == '\\' {
		db = writeFile(t, dirs.config(), "pgAdmin/pgadmin4.db", "")
	} else {
		db = writeFile(t, home, ".pgadmin/pgadmin4.db", "")
	}
	t.Setenv("SQLITE_PATH", db)
	files := pgadminFiles()
	if len(files) != 1 || files[0].path != db || files[0].label != "pgAdmin 4" {
		t.Fatalf("%+v", files)
	}
}
