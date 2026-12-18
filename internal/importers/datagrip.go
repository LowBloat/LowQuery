package importers

// DataGrip and other JetBrains IDEs: dataSources.xml (global, in the IDE
// config folder, or per project in .idea) with user names and SSH/SSL
// settings in dataSources.local.xml next to it. Passwords live in the OS
// keychain or KeePass and are not imported.
//
// Also holds the small XML reader and checks shared by the pgAdmin and SQL
// Developer importers.

import (
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

func datagripFiles() []source {
	var f found
	home := dirs.home()
	for _, pd := range productDirs(home) {
		options := filepath.Join(pd.path, "options")
		f.add(pd.label+" · Global", filepath.Join(options, "dataSources.xml"))
		for _, project := range subdirs(filepath.Join(pd.path, "projects")) {
			f.addProject(pd.label, project)
		}
		for _, project := range recentProjects(filepath.Join(options, "recentProjects.xml"), home) {
			f.addProject(pd.label, project)
		}
	}
	if home != "" {
		for _, project := range subdirs(filepath.Join(home, "DataGripProjects")) {
			f.addProject("DataGrip", project)
		}
	}
	return f.files
}

type found struct {
	files []source
	seen  map[string]bool
}

func (f *found) add(label, path string) {
	if !isFile(path) {
		return
	}
	id := fileID(path, runtime.GOOS == "windows" || runtime.GOOS == "darwin")
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	if !f.seen[id] {
		f.seen[id] = true
		f.files = append(f.files, source{label, path})
	}
}

func (f *found) addProject(product, project string) {
	name := fileName(project)
	if name == "" {
		name = project
	}
	f.add(product+" · "+name, filepath.Join(project, ".idea", "dataSources.xml"))
}

// productDirs lists the IDE config folders as (label, folder holding
// options).
func productDirs(home string) []source {
	var bases []string
	if dir := dirs.config(); dir != "" {
		bases = append(bases, filepath.Join(dir, "JetBrains"))
	}
	if home != "" && runtime.GOOS == "linux" {
		// Flatpak builds keep their own XDG config folder.
		for _, app := range subdirs(filepath.Join(home, ".var", "app")) {
			bases = append(bases, filepath.Join(app, "config", "JetBrains"))
		}
	}
	var out []source
	for _, base := range bases {
		for _, dir := range subdirs(base) {
			if isDir(filepath.Join(dir, "options")) {
				out = append(out, source{productLabel(fileName(dir)), dir})
			}
		}
	}
	// Before 2020.1: ~/.DataGrip2019.3/config (Windows, Linux) and
	// ~/Library/Preferences/DataGrip2019.3 (macOS).
	if home != "" {
		for _, dir := range subdirs(home) {
			name := fileName(dir)
			if product, ok := strings.CutPrefix(name, "."); ok {
				config := filepath.Join(dir, "config")
				if isDir(filepath.Join(config, "options")) && strings.ContainsAny(product, "0123456789") {
					out = append(out, source{productLabel(product), config})
				}
			}
		}
		if runtime.GOOS == "darwin" {
			for _, dir := range subdirs(filepath.Join(home, "Library", "Preferences")) {
				if isFile(filepath.Join(dir, "options", "dataSources.xml")) {
					out = append(out, source{productLabel(fileName(dir)), dir})
				}
			}
		}
	}
	return out
}

// productLabel turns "DataGrip2024.1" into "DataGrip 2024.1".
func productLabel(name string) string {
	if i := strings.IndexAny(name, "0123456789"); i > 0 {
		return name[:i] + " " + name[i:]
	}
	return name
}

// subdirs lists the subfolders sorted by name; empty when the folder cannot
// be read. Links to folders are not followed.
func subdirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// recentProjects lists the project folders in the IDE's recentProjects.xml.
func recentProjects(file, home string) []string {
	text, err := readText(file)
	if err != nil {
		return nil
	}
	root := parseXML(text)
	if root == nil {
		return nil
	}
	var paths []string
	collectRecent(root, false, &paths)
	var out []string
	for _, p := range paths {
		if home != "" {
			p = strings.ReplaceAll(p, "$USER_HOME$", home)
		}
		if filepath.IsAbs(p) {
			out = append(out, p)
		}
	}
	return out
}

func collectRecent(node *xmlNode, inRecentPaths bool, out *[]string) {
	for _, child := range node.children {
		switch child.name {
		case "entry":
			// additionalInfo map: <entry key="$USER_HOME$/project">.
			if k, ok := child.attr("key"); ok && k != "" {
				*out = append(*out, k)
			}
		case "option":
			// recentPaths list: <option value="$USER_HOME$/project"/>.
			if v, ok := child.attr("value"); ok && v != "" && inRecentPaths {
				*out = append(*out, v)
			}
		}
		name, _ := child.attr("name")
		collectRecent(child, inRecentPaths || name == "recentPaths", out)
	}
}

// local holds user-level settings from dataSources.local.xml.
type local struct {
	user          *string
	secretStorage *string
	authProvider  *string
	product       *string
	// SSH tunnel on, with its host when written inline.
	ssh     bool
	sshHost *string
	ssl     *sslConfig
}

type sslConfig struct {
	mode       *string
	caCert     *string
	clientCert bool
}

// ctx is where the file sits, to expand path macros.
type ctx struct {
	projectDir string
	home       string
}

func (c ctx) expand(s string) string {
	if c.projectDir != "" {
		s = strings.ReplaceAll(s, "$PROJECT_DIR$", c.projectDir)
		s = strings.ReplaceAll(s, "$ProjectFileDir$", c.projectDir)
	}
	if c.home != "" {
		s = strings.ReplaceAll(s, "$USER_HOME$", c.home)
	}
	return s
}

func optEq(s *string, v string) bool { return s != nil && *s == v }

func parseDataGrip(path string) (*parsed, error) {
	notOurs := func() error {
		return apperr.New(apperr.Invalid, "This is not a DataGrip or JetBrains dataSources.xml file.")
	}
	text, err := readText(path)
	if err != nil {
		return nil, err
	}
	root := parseXML(text)
	if root == nil || (root.name != "project" && root.name != "application") {
		return nil, notOurs()
	}
	var component *xmlNode
	for _, c := range root.all("component") {
		if n, _ := c.attr("name"); n == "DataSourceManagerImpl" || n == "dataSourceStorage" {
			component = c
			break
		}
	}
	if component == nil {
		for _, c := range root.all("component") {
			if n, _ := c.attr("name"); n == "dataSourceStorageLocal" {
				return nil, apperr.New(apperr.Invalid,
					"This is DataGrip's local settings file. Open dataSources.xml next to it.")
			}
		}
		return nil, notOurs()
	}

	parent, hasParent := parentDir(path)
	var c ctx
	if hasParent && fileName(parent) == ".idea" {
		if dir, ok := parentDir(parent); ok {
			c.projectDir = dir
		}
	}
	c.home = dirs.home()
	var locals map[string]*local
	if hasParent {
		locals = readLocals(joinRaw(parent, "dataSources.local.xml"))
	}

	out := newParsed()
	keys := map[string]bool{}
	keychain := false
	empty := &local{}
	for i, ds := range component.all("data-source") {
		uuid, _ := ds.attr("uuid")
		l := empty
		if found, ok := locals[uuid]; ok {
			l = found
		}
		cand := datagripConvert(ds, i, l, c, out)
		if cand == nil {
			continue
		}
		if keys[cand.Key] {
			continue
		}
		keys[cand.Key] = true
		noAuth := optEq(l.authProvider, "no-auth")
		if _, ok := out.passwords[cand.Key]; !noAuth && !ok {
			keychain = true
		}
		out.candidates = append(out.candidates, *cand)
	}
	if len(out.candidates) == 0 {
		return out, nil
	}
	if locals == nil {
		out.notes = append(out.notes,
			"dataSources.local.xml was not found or could not be read next to this file, so user names are empty.")
	}
	if keychain {
		out.notes = append(out.notes,
			"DataGrip keeps passwords in the system keychain or KeePass, which LowQuery does not read: type them on first connect.")
	}
	return out, nil
}

func optText(n *xmlNode, name string) *string {
	if t, ok := n.childText(name); ok {
		return &t
	}
	return nil
}

// readLocals reads the settings by data source uuid; nil when the file is
// missing or broken.
func readLocals(path string) map[string]*local {
	text, err := readText(path)
	if err != nil {
		return nil
	}
	root := parseXML(text)
	if root == nil {
		return nil
	}
	var component *xmlNode
	for _, c := range root.all("component") {
		if n, _ := c.attr("name"); n == "dataSourceStorageLocal" {
			component = c
			break
		}
	}
	if component == nil {
		return nil
	}
	out := map[string]*local{}
	for _, ds := range component.all("data-source") {
		uuid, ok := ds.attr("uuid")
		if !ok {
			continue
		}
		l := &local{
			user:          optText(ds, "user-name"),
			secretStorage: optText(ds, "secret-storage"),
			authProvider:  optText(ds, "auth-provider"),
		}
		if s := ds.child("ssh-properties"); s != nil {
			if t, _ := s.childText("enabled"); t == "true" {
				l.ssh = true
				l.sshHost = optText(s, "proxy-host")
			}
		}
		if s := ds.child("ssl-config"); s != nil {
			if t, _ := s.childText("enabled"); t == "true" {
				_, cert := s.childText("client-cert")
				_, key := s.childText("client-key")
				l.ssl = &sslConfig{
					mode:       optText(s, "mode"),
					caCert:     optText(s, "ca-cert"),
					clientCert: cert || key,
				}
			}
		}
		if d := ds.child("database-info"); d != nil {
			if p, ok := d.attr("product"); ok && strings.TrimSpace(p) != "" {
				l.product = &p
			}
		}
		out[uuid] = l
	}
	return out
}

func datagripConvert(ds *xmlNode, index int, l *local, c ctx, out *parsed) *ImportCandidate {
	name, _ := ds.attr("name")
	name = strings.TrimSpace(name)
	if name == "" {
		name = fmt.Sprintf("Data source %d", index+1)
	}
	key, _ := ds.attr("uuid")
	if strings.TrimSpace(key) == "" {
		key = fmt.Sprintf("data-source-%d", index)
	}
	rawURL, ok := ds.childText("jdbc-url")
	if !ok {
		out.skip(name, "Has no JDBC URL.")
		return nil
	}
	url := c.expand(rawURL)
	p := model.DefaultProfile()
	p.Name = name
	if err := applyJDBC(url, &p); err != nil {
		if err.unsupported != "" {
			product := err.unsupported
			if l.product != nil {
				product = *l.product
			}
			out.skip(name, product+" is not supported by LowQuery.")
		} else {
			out.skip(name, "Uses a JDBC URL LowQuery cannot read: "+err.invalid+".")
		}
		return nil
	}
	if p.Engine == model.SQLServer && hasEntraAuth(url) {
		out.skip(name, "Uses Microsoft Entra ID authentication, which LowQuery does not support.")
		return nil
	}

	if p.ConfigDir != nil {
		p.ConfigDir = model.Str(nativePath(*p.ConfigDir))
	}
	warnings := []string{}
	if l.user != nil {
		p.User = *l.user
	}
	if p.Engine == model.Oracle {
		if user, privilege, ok := splitOracleRole(p.User); ok {
			p.User = user
			p.OraclePrivilege = privilege
		}
	}
	if p.Engine == model.SQLite {
		if !filepath.IsAbs(p.Database) && c.projectDir != "" {
			p.Database = joinRaw(c.projectDir, p.Database)
		}
		p.Database = nativePath(p.Database)
	}

	// Driver properties LowQuery understands; the rest is reported.
	var ignored []string
	if props := ds.child("driver-properties"); props != nil {
		for _, prop := range props.all("property") {
			pname, _ := prop.attr("name")
			if pname == "" {
				continue
			}
			value, _ := prop.attr("value")
			value = strings.TrimSpace(value)
			switch {
			case p.Engine == model.Oracle && pname == "internal_logon":
				if privilege, ok := oraclePrivilege(value); ok {
					p.OraclePrivilege = privilege
				}
			case p.Engine == model.Oracle && pname == "oracle.net.tns_admin" && value != "":
				p.ConfigDir = model.Str(nativePath(c.expand(value)))
			case p.Engine == model.Postgres && pname == "sslmode":
				if mode, ok := pgSslMode(value); ok {
					p.SslMode = mode
				}
			case p.Engine == model.SQLServer && pname == "integratedSecurity":
				p.WindowsAuth = eqFold(value, "true")
			case isCosmeticProperty(pname):
			default:
				ignored = append(ignored, pname)
			}
		}
	}

	switch {
	case l.authProvider == nil || *l.authProvider == "no-auth":
	case *l.authProvider == "ms-sso" && p.Engine == model.SQLServer:
		p.WindowsAuth = true
	case *l.authProvider == "pgpass" && p.Engine == model.Postgres:
		db := p.Database
		if db == "" {
			db = p.User
		}
		if file := defaultPgpass(); file != "" {
			if pw, ok := pgpassPassword(file, p.Host, p.Port, db, p.User); ok {
				out.passwords[key] = pw
			}
		}
	default:
		warnings = append(warnings, fmt.Sprintf(
			"The %s authentication is not carried over: LowQuery signs in with a user and password.", *l.authProvider))
	}
	if p.WindowsAuth {
		p.User = ""
	}

	if l.ssl != nil {
		if p.Engine != model.SQLite {
			mode := ""
			if l.ssl.mode != nil {
				mode = upperASCII(*l.ssl.mode)
			}
			switch mode {
			case "VERIFY_FULL":
				p.SslMode = model.SslVerifyFull
			case "PREFER":
				p.SslMode = model.SslPrefer
			case "DISABLE":
				p.SslMode = model.SslDisable
			default:
				p.SslMode = model.SslRequire
			}
		}
		if l.ssl.caCert != nil {
			warnings = append(warnings, fmt.Sprintf("The CA certificate %s is not carried over.",
				nativePath(c.expand(*l.ssl.caCert))))
		}
		if l.ssl.clientCert {
			warnings = append(warnings, "The SSL client certificate is not carried over.")
		}
	} else if p.Engine == model.Redis && !strings.HasPrefix(lowerASCII(url), "jdbc:rediss:") {
		p.SslMode = model.SslDisable
	}
	if l.ssh {
		if l.sshHost != nil {
			warnings = append(warnings, fmt.Sprintf("The SSH tunnel through %s is not carried over.", *l.sshHost))
		} else {
			warnings = append(warnings, "The SSH tunnel is not carried over.")
		}
	}
	if ro, _ := ds.attr("read-only"); ro == "true" {
		warnings = append(warnings, "Read-only mode is not carried over.")
	}
	if ac, _ := ds.childText("auto-commit"); ac == "false" {
		warnings = append(warnings, "Manual commit mode is not carried over.")
	}
	if extra := ds.child("jdbc-additional-properties"); extra != nil {
		for _, prop := range extra.all("property") {
			n, _ := prop.attr("name")
			v, _ := prop.attr("value")
			if n == "com.intellij.clouds.kubernetes.db.enabled" && v == "true" {
				warnings = append(warnings, "Kubernetes port forwarding is not carried over.")
				break
			}
		}
	}
	if len(ignored) > 0 {
		warnings = append(warnings, fmt.Sprintf("Driver properties are not carried over: %s.", strings.Join(ignored, ", ")))
	}

	p.SavePassword = !optEq(l.secretStorage, "forget") && !optEq(l.authProvider, "no-auth")
	if reason := invalidReason(&p); reason != "" {
		delete(out.passwords, key)
		out.skip(name, reason)
		return nil
	}
	var folder *string
	if g, ok := ds.attr("group"); ok && strings.TrimSpace(g) != "" {
		folder = model.Str(strings.TrimSpace(g))
	}
	return &ImportCandidate{Key: key, Profile: p, Folder: folder, Warnings: warnings}
}

// isCosmeticProperty: driver properties that do not change how LowQuery
// connects.
func isCosmeticProperty(name string) bool {
	if strings.HasPrefix(name, "com.intellij.") {
		return true
	}
	switch name {
	case "applicationName", "ApplicationName", "v$session.program", "defaultRowFetchSize",
		"oracle.jdbc.fetchSizeTuning", "connectTimeout", "loginTimeout", "socketTimeout":
		return true
	}
	return false
}

// nativePath uses the platform separator in a path built from macros
// ($PROJECT_DIR$/x).
func nativePath(s string) string {
	if runtime.GOOS == "windows" {
		return strings.ReplaceAll(s, "/", `\`)
	}
	return s
}

func hasEntraAuth(url string) bool {
	return strings.Contains(lowerASCII(url), "authentication=activedirectory")
}

// splitOracleRole turns "sys as sysdba" into ("sys", SYSDBA); ok is false
// when the name has no known role.
func splitOracleRole(user string) (string, model.OraclePrivilege, bool) {
	lower := lowerASCII(user)
	if i := strings.LastIndex(lower, " as "); i >= 0 {
		if privilege, ok := oraclePrivilege(user[i+4:]); ok {
			return strings.TrimSpace(user[:i]), privilege, true
		}
	}
	return user, "", false
}

// oraclePrivilege reads SYSDBA, SYSOPER... (the JDBC internal_logon values
// and SQL Developer roles); ok is false for an empty or unknown value.
func oraclePrivilege(v string) (model.OraclePrivilege, bool) {
	switch upperASCII(strings.TrimSpace(v)) {
	case "SYSDBA", "SYSOPER", "SYSBACKUP", "SYSDG", "SYSKM", "SYSRAC", "SYSASM":
		return model.OraclePrivilege(lowerASCII(strings.TrimSpace(v))), true
	}
	return "", false
}

// urlError says why a JDBC URL cannot be used: a database LowQuery does not
// support (by display name) or an address it cannot read.
type urlError struct {
	unsupported string
	invalid     string
}

// applyJDBC fills p from a JDBC URL, including the driver variants Java
// tools use (AWS wrapper, MySQL load balancing, Oracle OCI, Redis).
func applyJDBC(url string, p *model.ConnectionProfile) *urlError {
	url = strings.TrimSpace(url)
	rest, ok := stripPrefixFold(url, "jdbc:")
	if !ok {
		return &urlError{invalid: "not a JDBC URL"}
	}
	rest, _ = stripPrefixFold(rest, "aws-wrapper:")
	scheme, _ := splitOr(rest, ":")
	scheme = lowerASCII(scheme)
	switch scheme {
	case "redis", "rediss":
		return redisURL(rest, p)
	case "mysql":
		// jdbc:mysql:aws://, jdbc:mysql:loadbalance://...
		after := ""
		if len(rest) >= 6 {
			after = rest[6:]
		}
		if v, tail, ok := splitOnce(after, ":"); ok && v != "" && !strings.Contains(v, "/") && strings.HasPrefix(tail, "//") {
			rest = "mysql:" + tail
		}
	case "oracle":
		for _, driver := range []string{"oracle:oci8:", "oracle:oci:"} {
			if tail, ok := stripPrefixFold(rest, driver); ok {
				rest = "oracle:thin:" + tail
				break
			}
		}
		clean, tnsAdmin := splitTnsAdmin(rest)
		rest = clean
		if tnsAdmin != "" {
			p.ConfigDir = model.Str(tnsAdmin)
		}
	case "jtds":
		if _, ok := stripPrefixFold(rest, "jtds:sybase:"); ok {
			return &urlError{unsupported: "Sybase"}
		}
	case "postgresql", "mariadb", "sqlserver", "sqlite", "cassandra", "clickhouse", "ch":
	default:
		return &urlError{unsupported: productName(scheme)}
	}
	if err := applyURL("jdbc:"+rest, p); err != nil {
		return &urlError{invalid: err.Error()}
	}
	return nil
}

// splitTnsAdmin moves TNS_ADMIN=dir out of an Oracle URL query
// (@alias?TNS_ADMIN=...).
func splitTnsAdmin(url string) (string, string) {
	base, query, ok := splitOnce(url, "?")
	if !ok {
		return url, ""
	}
	dir := ""
	var kept []string
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		if k, v, ok := splitOnce(pair, "="); ok && eqFold(k, "TNS_ADMIN") && v != "" {
			dir = v
			continue
		}
		kept = append(kept, pair)
	}
	if dir == "" {
		return url, ""
	}
	if len(kept) == 0 {
		return base, dir
	}
	return base + "?" + strings.Join(kept, "&"), dir
}

// redisURL reads redis://[user[:password]@]host[:port][/db].
func redisURL(rest string, p *model.ConnectionProfile) *urlError {
	scheme, tail := splitOr(rest, ":")
	tail, ok := strings.CutPrefix(tail, "//")
	if !ok {
		return &urlError{invalid: "missing //host"}
	}
	main, _ := splitOr(tail, "?")
	authority, db := splitOr(main, "/")
	address := authority
	if creds, addr, ok := rsplitOnce(authority, "@"); ok {
		user, _ := splitOr(creds, ":")
		if user != "" {
			p.User = user
		}
		address = addr
	}
	host, port := splitHostPort(address, 6379)
	p.Engine = model.Redis
	if host == "" {
		host = "localhost"
	}
	p.Host = host
	p.Port = port
	db = strings.TrimSpace(db)
	if db == "" {
		db = "0"
	}
	p.Database = db
	if eqFold(scheme, "rediss") {
		p.SslMode = model.SslRequire
	} else {
		p.SslMode = model.SslDisable
	}
	return nil
}

// productName is the display name of a JDBC subprotocol LowQuery does not
// support.
func productName(scheme string) string {
	switch scheme {
	case "db2", "as400":
		return "DB2"
	case "clickhouse", "ch":
		return "ClickHouse"
	case "h2":
		return "H2"
	case "hsqldb":
		return "HSQLDB"
	case "derby":
		return "Apache Derby"
	case "snowflake":
		return "Snowflake"
	case "redshift":
		return "Amazon Redshift"
	case "bigquery":
		return "BigQuery"
	case "mongodb", "mongo":
		return "MongoDB"
	case "hive2":
		return "Apache Hive"
	case "sap":
		return "SAP HANA"
	case "exa":
		return "Exasol"
	case "vertica":
		return "Vertica"
	case "trino":
		return "Trino"
	case "presto":
		return "Presto"
	case "firebirdsql", "firebird":
		return "Firebird"
	case "informix-sqli":
		return "Informix"
	case "sybase":
		return "Sybase"
	case "databricks", "spark":
		return "Databricks"
	case "duckdb":
		return "DuckDB"
	case "teradata":
		return "Teradata"
	case "awsathena", "athena":
		return "Amazon Athena"
	case "dynamodb":
		return "DynamoDB"
	case "elasticsearch", "es", "opensearch":
		return "Elasticsearch"
	case "neo4j":
		return "Neo4j"
	case "":
		return "This database"
	}
	return scheme
}

// invalidReason says why profiles.Store.Save would refuse the profile.
func invalidReason(p *model.ConnectionProfile) string {
	if strings.TrimSpace(p.Name) == "" {
		return "Has no name."
	}
	if p.Engine == model.Oracle {
		switch p.OracleConnectType {
		case model.OracleCustom:
			if strings.TrimSpace(p.ConnectString) == "" {
				return "Has no connect descriptor."
			}
			return ""
		case model.OracleTNS:
			if strings.TrimSpace(p.TnsAlias) == "" {
				return "Has no TNS alias."
			}
			return ""
		}
	}
	if p.Engine == model.SQLite {
		if strings.TrimSpace(p.Database) == "" {
			return "Has no database file."
		}
		return ""
	}
	if strings.TrimSpace(p.Host) == "" {
		return "Has no host."
	}
	return ""
}

// hexColor reads #rgb or #rrggbb (with or without #) as #rrggbb.
func hexColor(s string) (string, bool) {
	h := strings.TrimLeft(strings.TrimSpace(s), "#")
	if !isHex(h) {
		return "", false
	}
	switch len(h) {
	case 6:
		return "#" + lowerASCII(h), true
	case 3:
		var b strings.Builder
		b.WriteByte('#')
		for i := 0; i < 3; i++ {
			c := lowerASCII(h[i : i+1])
			b.WriteString(c + c)
		}
		return b.String(), true
	}
	return "", false
}

// maxFile: larger files are not connection lists.
const maxFile = 32 << 20

// readText reads a text file of at most maxFile bytes, dropping a BOM.
func readText(path string) (string, error) {
	b, err := readBytes(path)
	if err != nil {
		return "", err
	}
	return strings.TrimLeft(lossy(b), bom), nil
}

func readBytes(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, ioError(err)
	}
	if st.Size() > maxFile {
		return nil, apperr.New(apperr.Invalid, "The file is too large to be a connection list.")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, ioError(err)
	}
	return b, nil
}

// xmlNode is an XML element with its text (entities resolved) and children.
type xmlNode struct {
	name     string
	attrs    []xml.Attr
	text     string
	children []*xmlNode
}

func (n *xmlNode) attr(name string) (string, bool) {
	for _, a := range n.attrs {
		if a.Name.Local == name {
			return a.Value, true
		}
	}
	return "", false
}

func (n *xmlNode) child(name string) *xmlNode {
	for _, c := range n.children {
		if c.name == name {
			return c
		}
	}
	return nil
}

func (n *xmlNode) all(name string) []*xmlNode {
	var out []*xmlNode
	for _, c := range n.children {
		if c.name == name {
			out = append(out, c)
		}
	}
	return out
}

// childText is the trimmed text of the first name child, when not empty.
func (n *xmlNode) childText(name string) (string, bool) {
	c := n.child(name)
	if c == nil {
		return "", false
	}
	t := strings.TrimSpace(c.text)
	return t, t != ""
}

// maxDepth: deeper elements are dropped (connection files are shallow).
const maxDepth = 64

// parseXML returns the root element, or nil when the text is not
// well-formed XML. The encoding declaration is ignored: the text is already
// UTF-8.
func parseXML(text string) *xmlNode {
	d := xml.NewDecoder(strings.NewReader(text))
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	var stack []*xmlNode
	tooDeep := 0
	for {
		tok, err := d.Token()
		if err != nil {
			return nil
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if tooDeep > 0 || len(stack) >= maxDepth {
				tooDeep++
				continue
			}
			attrs := make([]xml.Attr, len(t.Attr))
			for i, a := range t.Attr {
				a.Value = strings.Map(func(r rune) rune {
					if r == '\t' || r == '\n' || r == '\r' {
						return ' '
					}
					return r
				}, a.Value)
				attrs[i] = a
			}
			stack = append(stack, &xmlNode{name: t.Name.Local, attrs: attrs})
		case xml.EndElement:
			if tooDeep > 0 {
				tooDeep--
				continue
			}
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return n
			}
			parent := stack[len(stack)-1]
			parent.children = append(parent.children, n)
		case xml.CharData:
			if tooDeep == 0 && len(stack) > 0 {
				stack[len(stack)-1].text += string(t)
			}
		}
	}
}
