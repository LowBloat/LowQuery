package oracle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const sampleTNS = `
# Produção — comentário com acento
ERP, ERP.WORLD =
  (DESCRIPTION =
    (ADDRESS = (PROTOCOL = TCP)(HOST = erp-db.example)(PORT = 1521)) # inline comment
    (CONNECT_DATA = (SERVER = DEDICATED) (SERVICE_NAME = erppdb))
  )

legacy=(DESCRIPTION=(ADDRESS=(PROTOCOL=tcps)(HOST=old)(PORT=2484))(CONNECT_DATA=(SID=ORCL)))
EZ = db.example:1521/sales
`

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseTNSAliasesDescriptorsAndFields(t *testing.T) {
	var entries []TNSEntry
	for _, p := range parseTNS(sampleTNS) {
		for _, k := range p.keys {
			entries = append(entries, tnsEntry(k, p.value))
		}
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Alias)
	}
	if strings.Join(names, ",") != "ERP,ERP.WORLD,legacy,EZ" {
		t.Fatalf("aliases: %v", names)
	}
	erp := entries[0]
	if text(erp.Host) != "erp-db.example" || erp.Port == nil || *erp.Port != 1521 || text(erp.ServiceName) != "erppdb" ||
		text(erp.Protocol) != "TCP" || erp.SID != nil {
		t.Fatalf("ERP: %+v", erp)
	}
	if strings.Contains(erp.Descriptor, "inline comment") || !strings.HasPrefix(erp.Descriptor, "(DESCRIPTION = (ADDRESS") {
		t.Fatalf("descriptor: %q", erp.Descriptor)
	}
	if text(entries[2].SID) != "ORCL" || text(entries[2].Protocol) != "TCPS" || *entries[2].Port != 2484 {
		t.Fatalf("legacy: %+v", entries[2])
	}
	if entries[3].Descriptor != "db.example:1521/sales" || entries[3].Host != nil {
		t.Fatalf("EZ: %+v", entries[3])
	}
}

func TestDecodeLatin1Files(t *testing.T) {
	text := decodeText([]byte("# Produ\xe7\xe3o\nA=(DESCRIPTION=(ADDRESS=(HOST=h)(PORT=1)))\n"))
	if !strings.Contains(text, "Produção") || len(parseTNS(text)) != 1 {
		t.Fatalf("decoded %q", text)
	}
	if got := decodeText([]byte("\xEF\xBB\xBFA=(x)")); got != "A=(x)" {
		t.Fatalf("BOM: %q", got)
	}
}

func TestTNSFoldersWithIFileAndDefaultDomain(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "tnsnames.ora",
		"IFILE = extra.ora\nSALES.WORLD=(DESCRIPTION=(ADDRESS=(HOST=a)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=s)))\n")
	writeFile(t, dir, "extra.ora", "HR = (DESCRIPTION=(ADDRESS=(HOST=b)(PORT=1522)))\nsales.world=(DESCRIPTION=(ADDRESS=(HOST=old)))\n")
	writeFile(t, dir, "sqlnet.ora", "NAMES.DEFAULT_DOMAIN = WORLD\n")

	src, err := TNSFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range src.Entries {
		names = append(names, e.Alias)
	}
	// The later SALES.WORLD replaces the one from the IFILE, keeping its place.
	if strings.Join(names, ",") != "HR,SALES.WORLD" || src.Error != nil || src.Origin != "Selected folder" {
		t.Fatalf("source: %v %v", names, src.Error)
	}

	descriptor, found, err := ResolveTNS("sales", dir)
	if err != nil || !strings.Contains(descriptor, "SERVICE_NAME=s") || pathKey(found) != pathKey(dir) {
		t.Fatalf("sales: %q %q %v", descriptor, found, err)
	}
	if hr, _, err := ResolveTNS("hr", dir); err != nil || !strings.Contains(hr, "HOST=b") {
		t.Fatalf("hr: %q %v", hr, err)
	}
	if _, _, err := ResolveTNS("missing", dir); err == nil || !strings.Contains(err.Error(), "tnsnames.ora") {
		t.Fatalf("missing: %v", err)
	}
	if _, _, err := ResolveTNS(" ", dir); err == nil {
		t.Fatal("empty alias accepted")
	}

	// The Oracle home / Instant Client folder works too, and the file itself.
	home := filepath.Join(dir, "home")
	writeFile(t, filepath.Join(home, "network", "admin"), "tnsnames.ora", "X=(DESCRIPTION=(ADDRESS=(HOST=x)))")
	if src, err := TNSFolder(home); err != nil || src.Entries[0].Alias != "X" {
		t.Fatalf("home: %+v %v", src, err)
	}
	if src, err := TNSFolder(filepath.Join(dir, "tnsnames.ora")); err != nil || pathKey(src.Dir) != pathKey(dir) {
		t.Fatalf("file: %+v %v", src, err)
	}
	if _, err := TNSFolder(filepath.Join(dir, "nowhere")); err == nil {
		t.Fatal("folder without tnsnames.ora accepted")
	}
}

func TestTNSIFileCycleIsReported(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "tnsnames.ora", "A=(DESCRIPTION=(ADDRESS=(HOST=a)))\nIFILE=loop.ora\n")
	writeFile(t, dir, "loop.ora", "IFILE=tnsnames.ora\n")
	src, err := TNSFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	if src.Error == nil || !strings.Contains(*src.Error, "IFILE cycle") || len(src.Entries) != 1 {
		t.Fatalf("source: %+v", src)
	}
}

func TestTNSSourceJSON(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "tnsnames.ora", "A=(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=h)(PORT=1)))\n")
	src, err := TNSFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"dir", "label", "origin", "entries", "error"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing %s in %s", k, data)
		}
	}
	entry := got["entries"].([]any)[0].(map[string]any)
	for _, k := range []string{"alias", "descriptor", "host", "port", "serviceName", "sid", "protocol"} {
		if _, ok := entry[k]; !ok {
			t.Errorf("missing %s in %s", k, data)
		}
	}
	if entry["port"] != float64(1) || entry["serviceName"] != nil {
		t.Errorf("entry: %v", entry)
	}

	empty, _ := json.Marshal(readSource(filepath.Join(dir, "none"), "x", "y"))
	if !strings.Contains(string(empty), `"entries":[]`) {
		t.Errorf("entries of an unreadable folder: %s", empty)
	}
}

func TestTNSCandidatesFromTheEnvironment(t *testing.T) {
	root := t.TempDir()
	instant := filepath.Join(root, "instantclient_23_5")
	lib := "libclntsh.so.23.1"
	if runtime.GOOS == "windows" {
		lib = "oci.dll"
	}
	writeFile(t, instant, lib, "")
	admin := filepath.Join(root, "admin")
	env := func(name string) string {
		switch name {
		case "TNS_ADMIN":
			return admin
		case "ORACLE_HOME":
			return filepath.Join(root, "product")
		case "PATH":
			return filepath.Join(root, "empty") + string(os.PathListSeparator) + instant
		}
		return ""
	}
	found := tnsCandidates(env)
	if found[0].origin != "TNS_ADMIN" || found[0].dir != admin {
		t.Fatalf("first: %+v", found[0])
	}
	if found[1].origin != "ORACLE_HOME" || found[1].dir != filepath.Join(root, "product", "network", "admin") {
		t.Fatalf("second: %+v", found[1])
	}
	var instantFound, homeFound bool
	for _, c := range found {
		if c.origin == "Instant Client on PATH" && c.dir == filepath.Join(instant, "network", "admin") {
			instantFound = true
		}
		if c.origin == "Oracle client on PATH" && c.dir == filepath.Join(root, "network", "admin") {
			homeFound = true
		}
		if strings.Contains(c.dir, "empty") {
			t.Errorf("folder without a client library: %+v", c)
		}
	}
	if !instantFound || !homeFound {
		t.Fatalf("PATH folders missing: %+v", found)
	}
}

func TestTNSSourcesFollowTNSAdmin(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "tnsnames.ora", "LQ_ONLY_HERE=(DESCRIPTION=(ADDRESS=(HOST=h)))\n")
	t.Setenv("TNS_ADMIN", dir)
	sources := TNSSources()
	if len(sources) == 0 || pathKey(sources[0].Dir) != pathKey(dir) || sources[0].Origin != "TNS_ADMIN" {
		t.Fatalf("sources: %+v", sources)
	}
	if descriptor, _, err := ResolveTNS("lq_only_here", ""); err != nil || !strings.Contains(descriptor, "HOST=h") {
		t.Fatalf("resolve: %q %v", descriptor, err)
	}
	if defaultTNSDir() != sources[0].Dir {
		t.Fatalf("default folder: %q", defaultTNSDir())
	}
}
