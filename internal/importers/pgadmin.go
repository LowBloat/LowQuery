package importers

// pgAdmin 4: the servers.json export (Tools > Import/Export Servers) and
// the desktop configuration database pgadmin4.db (server and servergroup
// tables), read without writing to it. Saved passwords are encrypted with
// the pgAdmin master password and are not imported; a passfile (pgpass
// format) set on a server is read.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/ojson"
)

// pgadminFiles: DATA_DIR of desktop mode in pgAdmin's config.py is
// %APPDATA%\pgAdmin on Windows and ~/.pgadmin elsewhere. SQLITE_PATH
// overrides the file.
func pgadminFiles() []source {
	var candidates []string
	if p := os.Getenv("SQLITE_PATH"); p != "" {
		candidates = append(candidates, p)
	}
	if runtime.GOOS == "windows" {
		if dir := dirs.config(); dir != "" {
			candidates = append(candidates, filepath.Join(dir, "pgAdmin", "pgadmin4.db"))
		}
	} else if home := dirs.home(); home != "" {
		candidates = append(candidates, filepath.Join(home, ".pgadmin", "pgadmin4.db"))
	}
	seen := map[string]bool{}
	var out []source
	for _, p := range candidates {
		if !isFile(p) {
			continue
		}
		id := fileID(p, true)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, source{"pgAdmin 4", p})
	}
	return out
}

const pgadminNotOurs = "This is not a pgAdmin 4 servers.json export or pgadmin4.db file."

func parsePgAdmin(path string) (*parsed, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ioError(err)
	}
	head := make([]byte, 16)
	n, err := io.ReadFull(f, head)
	f.Close()
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, ioError(err)
	}
	isSQLite := n == 16 && string(head) == "SQLite format 3\x00"
	var servers []pgServer
	if isSQLite {
		servers, err = readPgAdminDB(path)
	} else {
		servers, err = readServersJSON(path)
	}
	if err != nil {
		return nil, err
	}
	out := newParsed()
	for _, s := range servers {
		pgadminConvert(s, out)
	}
	if len(out.candidates) > len(out.passwords) {
		if isSQLite {
			out.notes = append(out.notes, "pgAdmin encrypts saved passwords with its master password, so LowQuery does not import them: type them on first connect.")
		} else {
			out.notes = append(out.notes, "pgAdmin exports do not include passwords: type them on first connect.")
		}
	}
	return out, nil
}

// pgServer is one server as both formats describe it. Empty strings stand
// for missing values.
type pgServer struct {
	key          string
	name         string
	group        string
	host         string
	port         *int64
	database     string
	user         string
	sharedUser   string
	role         string
	bgcolor      string
	service      string
	ssh          bool
	tunnelHost   string
	kerberos     bool
	passexec     string
	postSQL      string
	savePassword *bool
	// libpq parameters (sslmode, hostaddr, passfile, sslcert...).
	params *ojson.Object
}

func readServersJSON(path string) ([]pgServer, error) {
	text, err := readText(path)
	if err != nil {
		return nil, err
	}
	v, err := ojson.Parse([]byte(text))
	if err != nil {
		return nil, apperr.New(apperr.Invalid, pgadminNotOurs)
	}
	servers := ojson.Obj(v).Field("Servers")
	if servers == nil {
		return nil, apperr.New(apperr.Invalid, pgadminNotOurs)
	}
	var out []pgServer
	for _, id := range servers.Keys() {
		o := servers.Field(id)
		if o == nil {
			continue
		}
		txt := func(k string) string { return valueText(o.Get(k)) }
		params := o.Field("ConnectionParameters")
		if params == nil {
			params = ojson.NewObject()
		}
		// Before pgAdmin 6.0 libpq settings were top-level keys.
		for _, m := range [][2]string{
			{"SSLMode", "sslmode"},
			{"HostAddr", "hostaddr"},
			{"PassFile", "passfile"},
			{"SSLCert", "sslcert"},
			{"SSLKey", "sslkey"},
			{"SSLRootCert", "sslrootcert"},
		} {
			if v := txt(m[0]); v != "" && !params.Has(m[1]) {
				params.Set(m[1], v)
			}
		}
		out = append(out, pgServer{
			key:        "server-" + id,
			name:       txt("Name"),
			group:      txt("Group"),
			host:       txt("Host"),
			port:       valueInt(o.Get("Port")),
			database:   txt("MaintenanceDB"),
			user:       txt("Username"),
			sharedUser: txt("SharedUsername"),
			role:       txt("Role"),
			bgcolor:    txt("BGColor"),
			service:    txt("Service"),
			ssh:        pgTruthy(o.Get("UseSSHTunnel")),
			tunnelHost: txt("TunnelHost"),
			kerberos:   pgTruthy(o.Get("KerberosAuthentication")),
			passexec:   txt("PasswordExecCommand"),
			postSQL:    txt("PostConnectionSQL"),
			params:     params,
		})
	}
	return out, nil
}

// valueText is a JSON scalar as trimmed text; empty for anything else.
func valueText(v any) string {
	switch v.(type) {
	case string, json.Number, bool:
		return text(v)
	}
	return ""
}

func valueInt(v any) *int64 {
	switch t := v.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(t.String(), 10, 64); err == nil {
			return &n
		}
	case string:
		if n, ok := parseI64(strings.TrimSpace(t)); ok {
			return &n
		}
	}
	return nil
}

func pgTruthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case json.Number:
		n, err := strconv.ParseInt(t.String(), 10, 64)
		return err == nil && n != 0
	case string:
		s := lowerASCII(strings.TrimSpace(t))
		return s == "1" || s == "true"
	}
	return false
}

// pgadminColumns are read from server; missing ones (older schemas) read as
// NULL.
var pgadminColumns = []string{
	"id",
	"servergroup_id",
	"name",
	"host",
	"port",
	"maintenance_db",
	"username",
	"shared_username",
	"role",
	"bgcolor",
	"service",
	"use_ssh_tunnel",
	"tunnel_host",
	"kerberos_conn",
	"passexec_cmd",
	"post_connection_sql",
	"save_password",
	"connection_params",
	"is_adhoc",
	// Before connection_params (schema 30, pgAdmin 6.0).
	"ssl_mode",
	"hostaddr",
	"passfile",
	"sslcert",
	"sslkey",
	"sslrootcert",
}

func readPgAdminDB(path string) ([]pgServer, error) {
	servers, ok, err := queryPgAdminFile(path, false)
	if err != nil && isBusy(err) {
		// A running pgAdmin may hold a write lock: read the file as it is.
		servers, ok, err = queryPgAdminFile(path, true)
	}
	if err != nil {
		if errors.Is(err, sqlite3.NOTADB) {
			return nil, apperr.New(apperr.Invalid, pgadminNotOurs)
		}
		return nil, apperr.Internalf("pgAdmin's database could not be read: %v", err)
	}
	if !ok {
		return nil, apperr.New(apperr.Invalid, pgadminNotOurs)
	}
	return servers, nil
}

func isBusy(err error) bool {
	return errors.Is(err, sqlite3.BUSY) || errors.Is(err, sqlite3.LOCKED)
}

func queryPgAdminFile(path string, immutable bool) ([]pgServer, bool, error) {
	name := path
	if immutable {
		name = fileURI(path, "immutable=1")
		// The Go VFS opens the URI path as it is: "/C:/x" is not a Windows
		// path, "C:/x" is.
		if rest, ok := strings.CutPrefix(name, "file:///"); ok && runtime.GOOS == "windows" &&
			len(rest) >= 2 && rest[1] == ':' {
			name = "file:" + rest
		}
	}
	conn, err := sqlite3.OpenFlags(name, sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close()
	if err := conn.BusyTimeout(500 * time.Millisecond); err != nil {
		return nil, false, err
	}
	return queryPgAdmin(conn)
}

// fileURI is a file: URI for SQLite with the reserved characters escaped.
func fileURI(path, query string) string {
	var b strings.Builder
	b.WriteString("file:")
	p := strings.ReplaceAll(path, `\`, "/")
	if strings.HasPrefix(p, "/") {
		b.WriteString("//")
	} else {
		b.WriteString("///")
	}
	for _, c := range p {
		switch c {
		case '%':
			b.WriteString("%25")
		case '?':
			b.WriteString("%3f")
		case '#':
			b.WriteString("%23")
		case ' ':
			b.WriteString("%20")
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('?')
	b.WriteString(query)
	return b.String()
}

// sqlValue is one column value: nil, int64, float64, string or []byte.
type sqlValue any

func readValue(st *sqlite3.Stmt, i int) sqlValue {
	switch st.ColumnType(i) {
	case sqlite3.INTEGER:
		return st.ColumnInt64(i)
	case sqlite3.FLOAT:
		return st.ColumnFloat(i)
	case sqlite3.TEXT:
		return st.ColumnText(i)
	case sqlite3.BLOB:
		return append([]byte(nil), st.ColumnRawBlob(i)...)
	}
	return nil
}

// queryRows runs sql and calls row for each result row.
func queryRows(conn *sqlite3.Conn, sql string, row func(*sqlite3.Stmt)) error {
	st, _, err := conn.Prepare(sql)
	if err != nil {
		return err
	}
	defer st.Close()
	for st.Step() {
		row(st)
	}
	return st.Err()
}

// queryPgAdmin reads the servers; ok is false when the database has no
// pgAdmin server table.
func queryPgAdmin(conn *sqlite3.Conn) ([]pgServer, bool, error) {
	present := map[string]bool{}
	err := queryRows(conn, "SELECT name FROM pragma_table_info('server')", func(st *sqlite3.Stmt) {
		present[st.ColumnText(0)] = true
	})
	if err != nil {
		return nil, false, err
	}
	if !present["name"] || !present["id"] {
		return nil, false, nil
	}
	groups := map[int64]string{}
	hasGroups := false
	err = queryRows(conn, "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'servergroup'",
		func(*sqlite3.Stmt) { hasGroups = true })
	if err != nil {
		return nil, false, err
	}
	if hasGroups {
		err = queryRows(conn, "SELECT id, name FROM servergroup", func(st *sqlite3.Stmt) {
			id, ok := sqlInt(readValue(st, 0))
			name := sqlText(readValue(st, 1))
			if ok && name != "" {
				groups[id] = name
			}
		})
		if err != nil {
			return nil, false, err
		}
	}
	cols := make([]string, len(pgadminColumns))
	index := map[string]int{}
	for i, c := range pgadminColumns {
		index[c] = i
		if present[c] {
			cols[i] = `"` + c + `"`
		} else {
			cols[i] = "NULL"
		}
	}
	var out []pgServer
	err = queryRows(conn, "SELECT "+strings.Join(cols, ", ")+" FROM server ORDER BY id", func(st *sqlite3.Stmt) {
		row := make([]sqlValue, len(pgadminColumns))
		for i := range row {
			row[i] = readValue(st, i)
		}
		col := func(name string) sqlValue { return row[index[name]] }
		txt := func(name string) string { return sqlText(col(name)) }
		flag := func(name string) bool {
			if n, ok := sqlInt(col(name)); ok && n != 0 {
				return true
			}
			return eqFold(txt(name), "true")
		}
		// Ad hoc servers come from the Workspace and are not in the tree.
		if flag("is_adhoc") {
			return
		}
		id, ok := sqlInt(col("id"))
		if !ok {
			return
		}
		var params *ojson.Object
		if t := txt("connection_params"); t != "" {
			if v, err := ojson.Parse([]byte(t)); err == nil {
				params = ojson.Obj(v)
			}
		}
		if params == nil {
			params = ojson.NewObject()
		}
		for _, m := range [][2]string{
			{"ssl_mode", "sslmode"},
			{"hostaddr", "hostaddr"},
			{"passfile", "passfile"},
			{"sslcert", "sslcert"},
			{"sslkey", "sslkey"},
			{"sslrootcert", "sslrootcert"},
		} {
			if v := txt(m[0]); v != "" && !params.Has(m[1]) {
				params.Set(m[1], v)
			}
		}
		var port *int64
		if n, ok := sqlInt(col("port")); ok {
			port = &n
		}
		group := ""
		if g, ok := sqlInt(col("servergroup_id")); ok {
			group = groups[g]
		}
		save := flag("save_password")
		out = append(out, pgServer{
			key:          fmt.Sprintf("server-%d", id),
			name:         txt("name"),
			group:        group,
			host:         txt("host"),
			port:         port,
			database:     txt("maintenance_db"),
			user:         txt("username"),
			sharedUser:   txt("shared_username"),
			role:         txt("role"),
			bgcolor:      txt("bgcolor"),
			service:      txt("service"),
			ssh:          flag("use_ssh_tunnel"),
			tunnelHost:   txt("tunnel_host"),
			kerberos:     flag("kerberos_conn"),
			passexec:     txt("passexec_cmd"),
			postSQL:      txt("post_connection_sql"),
			savePassword: &save,
			params:       params,
		})
	})
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func sqlText(v sqlValue) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case []byte:
		return strings.TrimSpace(lossy(t))
	}
	return ""
}

func sqlInt(v sqlValue) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case float64:
		return int64(t), true
	case string:
		return parseI64(strings.TrimSpace(t))
	}
	return 0, false
}

func pgParam(s pgServer, k string) string { return valueText(s.params.Get(k)) }

func pgadminConvert(s pgServer, out *parsed) {
	name := s.name
	if name == "" {
		name = s.host
		if name == "" {
			name = s.key
		}
	}
	hosts := s.host
	if hosts == "" {
		hosts = pgParam(s, "hostaddr")
	}
	if hosts == "" {
		if s.service != "" {
			out.skip(name, fmt.Sprintf("Uses the pg_service.conf service %s, which LowQuery cannot read.", s.service))
		} else {
			out.skip(name, "Has no host.")
		}
		return
	}
	warnings := []string{}
	// libpq accepts a comma-separated list of hosts and ports.
	first, _ := splitOr(hosts, ",")
	host := strings.TrimSpace(first)
	if strings.Contains(hosts, ",") {
		warnings = append(warnings, fmt.Sprintf("Only the first host (%s) is used.", host))
	}
	var port uint16 = 5432
	if s.port != nil && *s.port > 0 && *s.port <= 65535 {
		port = uint16(*s.port)
	}
	p := model.DefaultProfile()
	p.Name = name
	p.Engine = model.Postgres
	p.Host = host
	p.Port = port
	p.Database = s.database
	if p.Database == "" {
		p.Database = "postgres"
	}
	p.User = s.user
	if p.User == "" {
		p.User = s.sharedUser
	}
	if c, ok := hexColor(s.bgcolor); ok && s.bgcolor != "" {
		p.Color = &c
	}
	if mode, ok := pgSslMode(pgParam(s, "sslmode")); ok {
		p.SslMode = mode
	}
	if s.savePassword != nil {
		p.SavePassword = *s.savePassword
	}

	if s.service != "" {
		warnings = append(warnings, fmt.Sprintf("The pg_service.conf service %s is not used.", s.service))
	}
	if s.ssh {
		if s.tunnelHost != "" {
			warnings = append(warnings, fmt.Sprintf("The SSH tunnel through %s is not carried over.", s.tunnelHost))
		} else {
			warnings = append(warnings, "The SSH tunnel is not carried over.")
		}
	}
	if s.kerberos {
		warnings = append(warnings, "Kerberos authentication is not carried over.")
	}
	if s.passexec != "" {
		warnings = append(warnings, "The password exec command is not carried over.")
	}
	if s.postSQL != "" {
		warnings = append(warnings, "The post-connection SQL is not carried over.")
	}
	if s.role != "" {
		warnings = append(warnings, fmt.Sprintf("The role %s is not set after connecting.", s.role))
	}
	if pgParam(s, "sslcert") != "" || pgParam(s, "sslkey") != "" {
		warnings = append(warnings, "The SSL client certificate is not carried over.")
	}
	if ca := pgParam(s, "sslrootcert"); ca != "" {
		warnings = append(warnings, fmt.Sprintf("The CA certificate %s is not carried over.", ca))
	}
	if options := pgParam(s, "options"); options != "" {
		warnings = append(warnings, fmt.Sprintf("The connection options %s are not carried over.", options))
	}
	if file := pgParam(s, "passfile"); file != "" && filepath.IsAbs(file) {
		if pw, ok := pgpassPassword(file, p.Host, p.Port, p.Database, p.User); ok {
			out.passwords[s.key] = pw
		}
	}
	if reason := invalidReason(&p); reason != "" {
		delete(out.passwords, s.key)
		out.skip(name, reason)
		return
	}
	var folder *string
	if s.group != "" && s.group != "Servers" {
		folder = model.Str(s.group)
	}
	out.candidates = append(out.candidates, ImportCandidate{
		Key:      s.key,
		Profile:  p,
		Folder:   folder,
		Warnings: warnings,
	})
}

// defaultPgpass is the libpq password file: PGPASSFILE, else
// %APPDATA%\postgresql\pgpass.conf on Windows and ~/.pgpass elsewhere.
// Empty when unknown.
func defaultPgpass() string {
	if p := os.Getenv("PGPASSFILE"); p != "" {
		return p
	}
	if runtime.GOOS == "windows" {
		if d := dirs.config(); d != "" {
			return filepath.Join(d, "postgresql", "pgpass.conf")
		}
		return ""
	}
	if h := dirs.home(); h != "" {
		return filepath.Join(h, ".pgpass")
	}
	return ""
}

// pgpassPassword returns the password of the first
// hostname:port:database:username:password line of a pgpass file that
// matches (* matches anything, \ escapes : and \).
func pgpassPassword(file, host string, port uint16, database, user string) (string, bool) {
	if user == "" {
		return "", false
	}
	b, err := readBytes(file)
	if err != nil {
		return "", false
	}
	ps := strconv.Itoa(int(port))
	for _, line := range strings.Split(lossy(b), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		f := pgpassFields(line)
		if len(f) < 5 {
			continue
		}
		m := func(pattern, value string) bool { return pattern == "*" || pattern == value }
		if m(f[0], host) && m(f[1], ps) && m(f[2], database) && m(f[3], user) {
			return f[4], f[4] != ""
		}
	}
	return "", false
}

func pgpassFields(line string) []string {
	fields := []string{""}
	escaped := false
	for _, c := range line {
		switch {
		case escaped:
			fields[len(fields)-1] += string(c)
			escaped = false
		case c == '\\':
			escaped = true
		case c == ':':
			fields = append(fields, "")
		default:
			fields[len(fields)-1] += string(c)
		}
	}
	return fields
}
