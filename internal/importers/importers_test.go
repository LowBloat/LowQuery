package importers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/profiles"
)

const twoServers = `{"Servers": {
  "1": {"Name": "", "Host": "pg.local", "Port": 5432, "MaintenanceDB": "app", "Username": "app"},
  "2": {"Name": "B", "Group": "Prod", "Host": "b.local", "Port": 5433, "MaintenanceDB": "b", "Username": "b"}
}}`

func TestDetectFindsFilesOfEveryTool(t *testing.T) {
	home := fakeHome(t)
	writeFile(t, dirs.data(), "DBeaverData/workspace6/General/.dbeaver/data-sources.json", "not json")
	writeFile(t, home, "DataGripProjects/shop/.idea/dataSources.xml", datagripProject)
	writeFile(t, home, ".sqldeveloper/system23.1.0.097.1607/o.jdeveloper.db.connection/connections.json", sqldevJSON)
	pg := writeFile(t, t.TempDir(), "servers.json", twoServers)
	t.Setenv("SQLITE_PATH", pg)

	got := map[ImportTool]ImportSource{}
	for _, s := range Detect() {
		got[s.Tool] = s
	}
	if s := got[DBeaver]; s.Error == nil || !strings.Contains(*s.Error, "DBeaver") || s.Count != 0 {
		t.Fatalf("%+v", s)
	}
	if s := got[DataGrip]; s.Error != nil || s.Count != 12 || s.Label != "DataGrip · shop" {
		t.Fatalf("%+v", s)
	}
	if s := got[PgAdmin]; s.Error != nil || s.Count != 2 || s.Path != pg {
		t.Fatalf("%+v", s)
	}
	if s := got[SQLDeveloper]; s.Error != nil || s.Count == 0 || s.Label != "SQL Developer 23.1" {
		t.Fatalf("%+v", s)
	}

	data, err := json.Marshal(got[PgAdmin])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"tool":"pgadmin"`) || !strings.Contains(string(data), `"error":null`) {
		t.Fatal(string(data))
	}
	data, _ = json.Marshal(got[SQLDeveloper].Tool)
	if string(data) != `"sql-developer"` {
		t.Fatal(string(data))
	}
}

func TestPreviewShape(t *testing.T) {
	path := writeFile(t, t.TempDir(), "servers.json", twoServers)
	p, err := Preview(PgAdmin, path)
	if err != nil {
		t.Fatal(err)
	}
	// An empty name falls back to the host.
	if p.Candidates[0].Profile.Name != "pg.local" || p.Candidates[0].Profile.ID != "" {
		t.Fatalf("%+v", p.Candidates[0].Profile)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"tool", "path", "candidates", "skipped", "notes"} {
		if _, ok := doc[k]; !ok {
			t.Fatalf("missing %s: %s", k, data)
		}
	}
	if doc["skipped"] == nil {
		t.Fatal("skipped is null")
	}
	c := doc["candidates"].([]any)[0].(map[string]any)
	for _, k := range []string{"key", "profile", "folder", "hasPassword", "warnings"} {
		if _, ok := c[k]; !ok {
			t.Fatalf("missing %s: %s", k, data)
		}
	}
	if c["folder"] != nil || c["warnings"] == nil {
		t.Fatalf("%s", data)
	}

	if _, err := Preview("nope", path); apperr.From(err).Kind != apperr.Invalid {
		t.Fatal(err)
	}
	if _, err := Preview(DBeaver, path); apperr.From(err).Message != "This is not a DBeaver data-sources.json file." {
		t.Fatal(err)
	}
}

func TestApplyCreatesProfiles(t *testing.T) {
	store, err := profiles.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := writeFile(t, t.TempDir(), "servers.json", twoServers)
	// No passwords: the credential store is not touched.
	res, err := Apply(store, PgAdmin, path, []string{"server-2", "server-1"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 2 || res.Passwords != 0 {
		t.Fatalf("%+v", res)
	}
	all, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Name != "B" || all[1].Name != "pg.local" || all[0].ID == "" || all[0].Port != 5433 {
		t.Fatalf("%+v", all)
	}

	_, err = Apply(store, PgAdmin, path, []string{"server-9"}, false)
	if e := apperr.From(err); e.Kind != apperr.Invalid || e.Message != "The file changed since it was read. Open it again to import." {
		t.Fatal(err)
	}
}
