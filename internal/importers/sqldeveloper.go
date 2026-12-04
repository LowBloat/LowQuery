package importers

// Oracle SQL Developer: connections.json (19.x and later) or the older
// connections.xml (JNDI References), both in
// system<version>/o.jdeveloper.db.connection*/ under the user folder. Saved
// passwords are encrypted with a key derived from the installation's
// db.system.id and are not imported.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/ojson"
)

// sqldeveloperFiles: %APPDATA%\SQL Developer on Windows, ~/.sqldeveloper
// on macOS and Linux, or SQLDEVELOPER_USER_DIR; one file per system*
// folder.
func sqldeveloperFiles() []source {
	var roots []string
	if d := os.Getenv("SQLDEVELOPER_USER_DIR"); d != "" {
		roots = append(roots, d)
	}
	if runtime.GOOS == "windows" {
		if d := dirs.config(); d != "" {
			roots = append(roots, filepath.Join(d, "SQL Developer"))
		}
	}
	if h := dirs.home(); h != "" {
		roots = append(roots, filepath.Join(h, ".sqldeveloper"))
	}
	return sqldeveloperFilesIn(roots)
}

func sqldeveloperFilesIn(roots []string) []source {
	seen := map[string]bool{}
	var out []source
	for _, root := range roots {
		for _, system := range subdirs(root) {
			version, ok := strings.CutPrefix(fileName(system), "system")
			if !ok {
				continue
			}
			for _, connDir := range subdirs(system) {
				if !strings.HasPrefix(fileName(connDir), "o.jdeveloper.db.connection") {
					continue
				}
				file := filepath.Join(connDir, "connections.json")
				if !isFile(file) {
					file = filepath.Join(connDir, "connections.xml")
					if !isFile(file) {
						continue
					}
				}
				id := fileID(file, true)
				if !seen[id] {
					seen[id] = true
					out = append(out, source{versionLabel(version), file})
				}
			}
		}
	}
	return out
}

// versionLabel turns "23.1.0.097.1607" into "SQL Developer 23.1" and
// "23.1.1.345.2114" into "SQL Developer 23.1.1".
func versionLabel(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) > 3 {
		parts = parts[:3]
	}
	var short string
	if len(parts) == 3 && parts[2] == "0" {
		short = parts[0] + "." + parts[1]
	} else {
		for _, p := range parts {
			if p == "" {
				return "SQL Developer"
			}
		}
		short = strings.Join(parts, ".")
	}
	return "SQL Developer " + short
}

const sqldeveloperNotOurs = "This is not a SQL Developer connections.json or connections.xml file."

type sqldevConn struct {
	name string
	info map[string]string
}

func parseSQLDeveloper(path string) (*parsed, error) {
	text, err := readText(path)
	if err != nil {
		return nil, err
	}
	var conns []sqldevConn
	switch t := strings.TrimLeftFunc(text, unicode.IsSpace); {
	case strings.HasPrefix(t, "{"):
		conns, err = sqldevFromJSON(text)
	case strings.HasPrefix(t, "<"):
		conns, err = sqldevFromXML(text)
	default:
		err = apperr.New(apperr.Invalid, sqldeveloperNotOurs)
	}
	if err != nil {
		return nil, err
	}
	out := newParsed()
	keys := map[string]bool{}
	saved := false
	for i, c := range conns {
		name := c.name
		if name == "" {
			name = fmt.Sprintf("Connection %d", i+1)
		}
		key := name
		for n := 2; keys[key]; n++ {
			key = fmt.Sprintf("%s#%d", name, n)
		}
		keys[key] = true
		if cand := sqldevConvert(key, name, c.info, out); cand != nil {
			saved = saved || cand.Profile.SavePassword
			out.candidates = append(out.candidates, *cand)
		}
	}
	if saved {
		out.notes = append(out.notes, "SQL Developer encrypts saved passwords with a key tied to its installation (db.system.id), so LowQuery does not import them: type them on first connect.")
	}
	return out, nil
}

// sqldevFromJSON reads {"connections": [{"name", "type", "info": {...}}]}.
func sqldevFromJSON(doc string) ([]sqldevConn, error) {
	v, err := ojson.Parse([]byte(doc))
	if err != nil {
		return nil, apperr.New(apperr.Invalid, sqldeveloperNotOurs)
	}
	list, ok := ojson.Obj(v).Get("connections").([]any)
	if !ok {
		return nil, apperr.New(apperr.Invalid, sqldeveloperNotOurs)
	}
	var out []sqldevConn
	for _, item := range list {
		c := ojson.Obj(item)
		info := map[string]string{}
		m := c.Field("info")
		for _, k := range m.Keys() {
			switch t := m.Get(k).(type) {
			case string:
				info[k] = t
			case json.Number:
				info[k] = t.String()
			case bool:
				info[k] = text(t)
			}
		}
		if t, ok := c.Get("type").(string); ok {
			info["type"] = t
		}
		name, ok := c.Get("name").(string)
		if !ok {
			name = info["ConnName"]
		}
		out = append(out, sqldevConn{strings.TrimSpace(name), info})
	}
	return out, nil
}

// sqldevFromXML reads <References><Reference name><RefAddresses>
// <StringRefAddr addrType><Contents>.
func sqldevFromXML(text string) ([]sqldevConn, error) {
	root := parseXML(text)
	if root == nil || root.name != "References" {
		return nil, apperr.New(apperr.Invalid, sqldeveloperNotOurs)
	}
	var out []sqldevConn
	for _, r := range root.all("Reference") {
		info := map[string]string{}
		for _, addrs := range r.all("RefAddresses") {
			for _, a := range addrs.children {
				k, ok := a.attr("addrType")
				if !ok {
					continue
				}
				v := ""
				if c := a.child("Contents"); c != nil {
					v = strings.TrimSpace(c.text)
				}
				info[k] = v
			}
		}
		name, ok := r.attr("name")
		if !ok {
			name = info["ConnName"]
		}
		out = append(out, sqldevConn{strings.TrimSpace(name), info})
	}
	return out, nil
}

func sqldevConvert(key, name string, info map[string]string, out *parsed) *ImportCandidate {
	get := func(k string) string { return strings.TrimSpace(info[k]) }
	flag := func(k string) bool { return eqFold(get(k), "true") }
	p := model.DefaultProfile()
	p.Name = name
	p.SavePassword = flag("SavePassword")
	warnings := []string{}
	url := get("customUrl")
	jdbcURL := ""
	if _, ok := stripPrefixFold(url, "jdbc:"); ok {
		jdbcURL = url
	}
	raptor := get("RaptorConnectionType")
	if raptor == "" {
		raptor = "Oracle"
	}
	skip := func(reason string) *ImportCandidate {
		out.skip(name, reason)
		return nil
	}
	urlReason := func(e *urlError) string {
		if e.unsupported != "" {
			return e.unsupported + " is not supported by LowQuery."
		}
		return "Uses a JDBC URL LowQuery cannot read: " + e.invalid + "."
	}

	if eqFold(raptor, "Oracle") {
		p.Engine = model.Oracle
		p.Port = 1521
		kind := upperASCII(get("OracleConnectionType"))
		if kind == "" {
			kind = "BASIC"
		}
		target := get("sid")
		if target == "" {
			target = get("serviceName")
		}
		switch {
		case kind == "BASIC":
			switch {
			case get("hostname") != "" && target != "":
				p.Host = get("hostname")
				p.Port = 1521
				if n, ok := parseU16(get("port")); ok {
					p.Port = n
				}
				p.Database = target
				if get("sid") != "" {
					p.OracleConnectType = model.OracleSID
				} else {
					p.OracleConnectType = model.OracleService
				}
			case jdbcURL != "":
				if e := applyJDBC(jdbcURL, &p); e != nil {
					return skip(urlReason(e))
				}
			default:
				return skip("Has no host and SID or service name.")
			}
		case kind == "TNS":
			// The alias is stored in customUrl.
			switch {
			case jdbcURL != "":
				if e := applyJDBC(jdbcURL, &p); e != nil {
					return skip(urlReason(e))
				}
			case url != "":
				p.OracleConnectType = model.OracleTNS
				p.TnsAlias = url
			default:
				return skip("Has no TNS alias.")
			}
		case kind == "LDAP":
			return skip("LDAP naming is not supported by LowQuery.")
		case strings.Contains(kind, "WALLET") || strings.Contains(kind, "CLOUD"):
			return skip("Cloud Wallet connections are not supported by LowQuery.")
		default:
			// ADVANCED is the Custom JDBC URL type.
			if jdbcURL == "" {
				return skip(fmt.Sprintf("The %s connection type is not supported by LowQuery.", kind))
			}
			if e := applyJDBC(jdbcURL, &p); e != nil {
				return skip(urlReason(e))
			}
		}
		if p.Engine != model.Oracle {
			return skip("Uses a JDBC URL that is not Oracle's.")
		}
		if privilege, ok := oraclePrivilege(get("role")); ok {
			p.OraclePrivilege = privilege
		}
		if flag("OS_AUTHENTICATION") {
			warnings = append(warnings, "OS authentication is not carried over: LowQuery signs in with a user and password.")
		}
		if flag("KERBEROS_AUTHENTICATION") {
			warnings = append(warnings, "Kerberos authentication is not carried over.")
		}
		if flag("IS_PROXY") {
			if u := get("PROXY_USER_NAME"); u != "" {
				warnings = append(warnings, fmt.Sprintf("Proxy authentication as %s is not carried over.", u))
			} else {
				warnings = append(warnings, "Proxy authentication is not carried over.")
			}
		}
	} else {
		lower := lowerASCII(raptor)
		if strings.Contains(lower, "sybase") {
			return skip("Sybase is not supported by LowQuery.")
		}
		if jdbcURL != "" {
			if e := applyJDBC(jdbcURL, &p); e != nil {
				return skip(urlReason(e))
			}
		} else {
			var engine model.Engine
			var port uint16
			switch {
			case strings.Contains(lower, "mysql"):
				engine, port = model.MySQL, 3306
			case strings.Contains(lower, "postgres"):
				engine, port = model.Postgres, 5432
			case strings.Contains(lower, "sqlserver") || strings.Contains(lower, "jtds"):
				engine, port = model.SQLServer, 1433
			default:
				return skip(raptor + " is not supported by LowQuery.")
			}
			host := get("hostname")
			if host == "" {
				return skip("Has no host.")
			}
			p.Engine = engine
			p.Host = host
			p.Port = port
			if n, ok := parseU16(get("port")); ok {
				p.Port = n
			}
			p.Database = get("databaseName")
			if p.Database == "" {
				p.Database = get("database")
			}
		}
	}

	if u := get("user"); u != "" {
		p.User = u
	}
	if c, ok := javaColor(get("Connection-Color-For-Editors")); ok {
		p.Color = &c
	}
	if reason := invalidReason(&p); reason != "" {
		return skip(reason)
	}
	var folder *string
	if f := get("NAV_FOLDER"); f != "" {
		folder = &f
	}
	return &ImportCandidate{Key: key, Profile: p, Folder: folder, Warnings: warnings}
}

// javaColor reads Java's Color.getRGB() (signed ARGB) as #rrggbb.
func javaColor(v string) (string, bool) {
	n, ok := parseI64(strings.TrimSpace(v))
	if !ok {
		return "", false
	}
	return fmt.Sprintf("#%06x", uint32(n)&0x00ffffff), true
}
