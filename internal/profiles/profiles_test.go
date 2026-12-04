package profiles

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

// connections.json written by the Rust releases loads with every field, and
// fields an older file lacks get their defaults.
func TestReadsRustConnectionsFile(t *testing.T) {
	dir := t.TempDir()
	file := `[
  {
    "id": "a1",
    "name": "Local",
    "engine": "sqlite",
    "color": null,
    "host": "localhost",
    "port": 5432,
    "database": "C:\\data\\x.db",
    "user": "",
    "savePassword": true,
    "sslMode": "verify-full",
    "oracleConnectType": "tns",
    "connectString": "",
    "tnsAlias": "PROD",
    "configDir": "C:\\oracle",
    "oraclePrivilege": "sysdba",
    "instance": "",
    "windowsAuth": false,
    "createFile": true,
    "datacenter": "",
    "aiAccess": "read"
  },
  { "id": "b2", "name": "Old", "engine": "postgres" }
]`
	if err := os.WriteFile(filepath.Join(dir, "connections.json"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	all, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("got %d profiles", len(all))
	}
	a := all[0]
	if a.Engine != model.SQLite || a.SslMode != model.SslVerifyFull || a.TnsAlias != "PROD" ||
		a.ConfigDir == nil || *a.ConfigDir != `C:\oracle` || a.OraclePrivilege != "sysdba" ||
		!a.CreateFile || a.AiAccess != "read" || a.Color != nil {
		t.Fatalf("profile a = %+v", a)
	}
	b := all[1]
	want := model.DefaultProfile()
	want.ID, want.Name = "b2", "Old"
	if b != want {
		got, _ := json.Marshal(b)
		t.Fatalf("defaults not applied: %s", got)
	}
}

func TestValidate(t *testing.T) {
	p := model.DefaultProfile()
	if err := validate(&p); err == nil || err.Error() != "Enter a name for the connection." {
		t.Fatalf("err = %v", err)
	}
	p.Name = "x"
	p.Engine = model.SQLite
	if err := validate(&p); err == nil || err.Error() != "Choose the database file." {
		t.Fatalf("err = %v", err)
	}
	p.Engine = model.Oracle
	p.OracleConnectType = model.OracleTNS
	if err := validate(&p); err == nil || err.Error() != "Choose a TNS alias." {
		t.Fatalf("err = %v", err)
	}
}
