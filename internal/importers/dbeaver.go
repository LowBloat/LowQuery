package importers

// DBeaver (Community and PRO). Each project keeps its connections in
// <workspace6>/<project>/.dbeaver/data-sources*.json; user names and saved
// passwords live next to it in credentials-config*.json, encrypted with
// DBeaver's built-in key (AES-128-CBC, the first 16 bytes are the IV).
//
// Key names follow DBeaver's DataSourceSerializerModern, RegistryConstants
// and the Oracle, SQL Server, PostgreSQL and MySQL plugin constants.

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/ojson"
)

// credentialsKey is BaseProjectImpl.LOCAL_KEY_CACHE in DBeaver.
var credentialsKey = []byte{
	0xba, 0xbb, 0x4a, 0x9f, 0x77, 0x4a, 0xb8, 0x53, 0xc9, 0x6c, 0x2d, 0x65, 0x3d, 0xfe, 0x54, 0x4a,
}

const (
	maxFileBytes = 32 * 1024 * 1024
	red          = "#dc2626"
	green        = "#16a34a"
)

// Provider properties (DBConstants.INTERNAL_PROP_PREFIX is "@dbeaver-").
const (
	oraConnectionType = "@dbeaver-connection-type@"
	oraSidService     = "@dbeaver-sid-service@"
	oraTnsPath        = "@dbeaver-tns-path@"
	oraInternalLogon  = "@dbeaver-internal-logon@"
	oraLogonAs        = "oracle.logon-as"
	oraOsAuth         = "@dbeaver-os-authentication@"
	mssqlWindowsAuth  = "@dbeaver-connection-windows-auth@"
)

// harmlessProperties are driver properties that do not change how LowQuery
// connects.
var harmlessProperties = []string{
	"allowPublicKeyRetrieval",
	"ApplicationName",
	"applicationName",
	"connectTimeout",
	"loginTimeout",
	"socketTimeout",
	"tcpKeepAlive",
	"characterEncoding",
	"useUnicode",
}

func dbeaverFiles() []source {
	seen := map[string]bool{}
	var out []source
	for _, r := range dbeaverRoots() {
		workspace := filepath.Join(r.path, "workspace6")
		if !seen[workspace] {
			seen[workspace] = true
			out = append(out, workspaceFiles(workspace, r.label)...)
		}
	}
	return out
}

// dbeaverRoots are the DBeaverData folders: %APPDATA% on Windows, ~/Library
// on macOS, $XDG_DATA_HOME or ~/.local/share on Linux, plus Snap and
// Flatpak. label is the variant shown after "DBeaver".
func dbeaverRoots() []source {
	var roots []source
	if data := dirs.data(); data != "" {
		roots = append(roots, source{"", filepath.Join(data, "DBeaverData")})
	}
	if home := dirs.home(); home != "" {
		under := func(parts ...string) string { return filepath.Join(append([]string{home}, parts...)...) }
		roots = append(roots,
			source{"", under("Library", "DBeaverData")},
			source{"", under(".local", "share", "DBeaverData")},
			source{" (Snap)", under("snap", "dbeaver-ce", "current", ".local", "share", "DBeaverData")},
			source{" (Flatpak)", under(".var", "app", "io.dbeaver.DBeaverCommunity", "data", "DBeaverData")},
		)
	}
	return roots
}

// workspaceFiles lists the data-sources*.json files of every project in a
// workspace.
func workspaceFiles(workspace, variant string) []source {
	entries, err := os.ReadDir(workspace)
	if err != nil {
		return nil
	}
	var projects []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !isDir(filepath.Join(workspace, name)) {
			continue
		}
		projects = append(projects, name)
	}
	sort.Strings(projects)
	var out []source
	for _, project := range projects {
		dot := filepath.Join(workspace, project, ".dbeaver")
		entries, err := os.ReadDir(dot)
		if err != nil {
			continue
		}
		var files []string
		for _, e := range entries {
			name := e.Name()
			if isDataSourcesName(name) && isFile(filepath.Join(dot, name)) {
				files = append(files, name)
			}
		}
		sort.Strings(files)
		several := len(files) > 1
		for _, name := range files {
			label := "DBeaver" + variant + " · " + project
			if several {
				label += " · " + name
			}
			out = append(out, source{label, filepath.Join(dot, name)})
		}
	}
	return out
}

func isDataSourcesName(name string) bool {
	return strings.HasPrefix(name, "data-sources") && strings.HasSuffix(name, ".json")
}

// credentialsPath: data-sources-2.json keeps its credentials in
// credentials-config-2.json (DataSourceFileStorage.configSuffix).
func credentialsPath(path string) (string, bool) {
	name := fileName(path)
	rest, ok := strings.CutPrefix(name, "data-sources")
	if !ok {
		return "", false
	}
	suffix, ok := strings.CutSuffix(rest, ".json")
	if !ok {
		return "", false
	}
	return path[:len(path)-len(name)] + "credentials-config" + suffix + ".json", true
}

func notDBeaver() error {
	return apperr.New(apperr.Invalid, "This is not a DBeaver data-sources.json file.")
}

type credState int

const (
	credsRead credState = iota
	credsMissing
	credsUnreadable
)

func parseDBeaver(path string) (*parsed, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, ioError(err)
	}
	if st.Size() > maxFileBytes {
		return nil, notDBeaver()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ioError(err)
	}
	text := strings.TrimLeft(lossy(data), bom)
	v, err := ojson.Parse([]byte(text))
	if err != nil {
		return nil, notDBeaver()
	}
	root := ojson.Obj(v)
	if root == nil || (!root.Has("connections") && !root.Has("folders")) {
		return nil, notDBeaver()
	}
	connections := root.Field("connections")
	types := root.Field("connection-types")

	out := newParsed()
	var creds *ojson.Object
	state := credsMissing
	if cp, ok := credentialsPath(path); ok && isFile(cp) {
		if creds = readCredentials(cp); creds != nil {
			state = credsRead
		} else {
			state = credsUnreadable
		}
	}
	anySaved := false
	for _, id := range connections.Keys() {
		if truthy(ojson.Obj(connections.Get(id)).Get("save-password")) {
			anySaved = true
		}
	}
	switch {
	case state == credsUnreadable && connections.Len() > 0:
		out.notes = append(out.notes, "credentials-config.json could not be decrypted (the project may be protected by a "+
			"password), so user names and passwords must be typed on first connect.")
	case state == credsMissing && anySaved:
		out.notes = append(out.notes, "DBeaver keeps the saved credentials of this project in its secure storage, so "+
			"user names and passwords must be typed on first connect.")
	}

	for _, id := range connections.Keys() {
		conn := ojson.Obj(connections.Get(id))
		if conn == nil {
			out.skip(id, "The connection entry is not readable.")
			continue
		}
		secret := creds.Field(id).Field("#connection")
		dbeaverConnection(id, conn, secret, types, out)
	}
	return out, nil
}

// readCredentials decrypts credentials-config.json: { id: { "#connection":
// { user, password, auth properties... } } }. Nil when it cannot be read.
func readCredentials(path string) *ojson.Object {
	st, err := os.Stat(path)
	if err != nil || st.Size() > maxFileBytes {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	plain := decrypt(data)
	if plain == nil || !utf8.Valid(plain) {
		return nil
	}
	v, err := ojson.Parse(plain)
	if err != nil {
		return nil
	}
	return ojson.Obj(v)
}

func decrypt(data []byte) []byte {
	if len(data) < 32 || len(data)%16 != 0 {
		return nil
	}
	block, err := aes.NewCipher(credentialsKey)
	if err != nil {
		return nil
	}
	iv, body := data[:16], data[16:]
	buf := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(buf, body)
	// PKCS#7 padding.
	pad := int(buf[len(buf)-1])
	if pad == 0 || pad > 16 || pad > len(buf) {
		return nil
	}
	for _, b := range buf[len(buf)-pad:] {
		if int(b) != pad {
			return nil
		}
	}
	return buf[:len(buf)-pad]
}

// text is a JSON scalar as text (DBeaver writes ports and flags as strings,
// older files sometimes as numbers or booleans).
func text(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case bool:
		if t {
			return "true"
		}
		return "false"
	}
	return ""
}

// raw is a string exactly as stored (passwords keep their spaces).
func raw(v any) string {
	s, _ := v.(string)
	return s
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return eqFold(strings.TrimSpace(t), "true")
	}
	return false
}

func dbeaverConnection(id string, conn, secret, types *ojson.Object, out *parsed) {
	name := text(conn.Get("name"))
	display := name
	if display == "" {
		display = id
	}
	provider := lowerASCII(text(conn.Get("provider")))
	driver := text(conn.Get("driver"))
	cfg := conn.Field("configuration")
	url := text(cfg.Get("url"))
	urlMode := eqFold(text(cfg.Get("configurationType")), "URL")

	engine, reason := dbeaverEngine(provider, driver)
	if reason != "" {
		out.skip(display, reason)
		return
	}
	if engine == "" {
		// Generic or custom driver: the URL tells the database.
		probe := model.DefaultProfile()
		if urlTarget(url, &probe) != nil {
			out.skip(display, product(driver)+" is not supported by LowQuery.")
			return
		}
		engine = probe.Engine
	}

	p := model.DefaultProfile()
	p.Name = name
	p.Engine = engine
	p.Port = defaultPort(engine)
	p.SavePassword = truthy(conn.Get("save-password"))
	warnings := []string{}

	// User: the credentials file first, then a plain "user" (DBeaver #6564).
	user := text(secret.Get("user"))
	if user == "" {
		user = text(cfg.Get("user"))
	}
	password := raw(secret.Get("password"))
	if password == "" {
		password = raw(cfg.Get("password"))
	}
	p.User = user

	providerProps := cfg.Field("provider-properties")
	authProps := cfg.Field("auth-properties")
	driverProps := cfg.Field("properties")
	handlers := cfg.Field("handlers")
	var sslHandler *ojson.Object
	if h := sslHandlerID(engine); h != "" {
		sslHandler = enabledHandler(handlers, h)
	}

	oracleType := upperASCII(text(providerProps.Get(oraConnectionType)))
	var addrErr error
	if urlMode || (engine == model.Oracle && oracleType == "CUSTOM") {
		addrErr = urlTarget(url, &p)
	} else {
		manualTarget(engine, cfg, providerProps, &p)
	}
	if addrErr != nil {
		out.skip(display, fmt.Sprintf("Uses a JDBC URL LowQuery cannot read: %s.", addrErr))
		return
	}

	switch p.Engine {
	case model.Postgres:
		postgresSsl(&p, sslHandler, driverProps, urlMode)
	case model.MySQL, model.MariaDB:
		mysqlSsl(&p, sslHandler, driverProps, urlMode)
	case model.ClickHouse:
		clickhouseSsl(&p, sslHandler, driverProps, urlMode)
	case model.SQLServer:
		sqlserverOptions(&p, driver, sslHandler, driverProps, providerProps, urlMode)
	case model.Oracle:
		dbeaverOraclePrivilege(&p, secret, authProps, providerProps)
		if truthy(providerProps.Get(oraOsAuth)) {
			warnings = append(warnings, "Uses Oracle OS authentication, which LowQuery does not support.")
		}
	}

	warnings = authModelWarnings(&p, text(cfg.Get("auth-model")), warnings)
	warnings = handlerWarnings(handlers, sslHandlerID(p.Engine), warnings)
	if sslHandler != nil {
		warnings = certificateWarnings(sslHandler, warnings)
	}
	warnings = propertyWarnings(p.Engine, driverProps, warnings)
	warnings = otherWarnings(conn, cfg, warnings)

	p.Color = dbeaverColor(cfg, types)
	if strings.TrimSpace(p.Name) == "" && p.Engine == model.SQLite {
		p.Name = fileName(p.Database)
	}
	if reason := incomplete(&p); reason != "" {
		out.skip(display, reason)
		return
	}

	if password != "" {
		// DBeaver turns "save password" on when it finds one.
		p.SavePassword = true
		out.passwords[id] = password
	}
	var folder *string
	if f := text(conn.Get("folder")); f != "" {
		folder = &f
	}
	out.candidates = append(out.candidates, ImportCandidate{
		Key:      id,
		Profile:  p,
		Folder:   folder,
		Warnings: warnings,
	})
}

// dbeaverEngine is the engine of a DBeaver provider and driver. An empty
// engine and reason means a generic or custom driver whose URL decides; a
// reason means the database is not supported.
func dbeaverEngine(provider, driver string) (model.Engine, string) {
	d := lowerASCII(driver)
	unsupported := func(what string) (model.Engine, string) {
		return "", what + " is not supported by LowQuery."
	}
	if provider == "redis" || strings.Contains(d, "redis") {
		return model.Redis, ""
	}
	// DBeaver ships Cassandra through commercial and third-party drivers;
	// what they have in common is the id and the jdbc:cassandra: URL.
	if strings.Contains(provider, "cassandra") || strings.Contains(d, "cassandra") {
		return model.Cassandra, ""
	}
	if strings.Contains(provider, "clickhouse") || strings.Contains(d, "clickhouse") {
		return model.ClickHouse, ""
	}
	switch provider {
	case "postgresql", "greenplum":
		for _, v := range [][2]string{
			{"redshift", "Amazon Redshift"},
			{"cockroach", "CockroachDB"},
			{"materialize", "Materialize"},
			{"risingwave", "RisingWave"},
			{"cratedb", "CrateDB"},
			{"yellowbrick", "Yellowbrick"},
			{"gcloud", "The Google Cloud SQL connector"},
		} {
			if strings.Contains(d, v[0]) {
				return unsupported(v[1])
			}
		}
		return model.Postgres, ""
	case "oracle":
		return model.Oracle, ""
	case "mysql":
		switch d {
		case "mariadb":
			return model.MariaDB, ""
		case "starrocks":
			return unsupported("StarRocks")
		}
		return model.MySQL, ""
	case "mariadb":
		return model.MariaDB, ""
	case "sqlserver", "mssql":
		if strings.Contains(d, "sybase") || strings.Contains(d, "sypase") {
			return unsupported("Sybase")
		}
		return model.SQLServer, ""
	case "sqlite":
		if strings.Contains(d, "libsql") {
			return unsupported("libSQL")
		}
		return model.SQLite, ""
	case "generic":
		switch d {
		case "sqlite_jdbc":
			return model.SQLite, ""
		case "postgresql", "postgresql_generic":
			return model.Postgres, ""
		case "mysql3":
			return model.MySQL, ""
		case "mssql", "mssql_ms":
			return model.SQLServer, ""
		case "oracle":
			return model.Oracle, ""
		}
		return "", ""
	case "":
		return "", "The connection has no DBeaver driver."
	}
	return unsupported(product(provider))
}

var productNames = [][2]string{
	{"db2", "DB2"},
	{"snowflake", "Snowflake"},
	{"mongo", "MongoDB"},
	{"hana", "SAP HANA"},
	{"vertica", "Vertica"},
	{"exasol", "Exasol"},
	{"firebird", "Firebird"},
	{"duckdb", "DuckDB"},
	{"bigquery", "Google BigQuery"},
	{"redshift", "Amazon Redshift"},
	{"athena", "Amazon Athena"},
	{"databricks", "Databricks"},
	{"teradata", "Teradata"},
	{"informix", "Informix"},
	{"sybase", "Sybase"},
	{"hive", "Apache Hive"},
	{"elastic", "Elasticsearch"},
	{"dynamo", "DynamoDB"},
	{"couchbase", "Couchbase"},
	{"neo4j", "Neo4j"},
	{"trino", "Trino"},
	{"presto", "Presto"},
	{"derby", "Apache Derby"},
	{"hsqldb", "HSQLDB"},
	{"access", "Microsoft Access"},
	{"csv", "CSV files"},
}

// product is the product name for a DBeaver provider or driver id.
func product(id string) string {
	l := lowerASCII(id)
	if l == "h2" || strings.HasPrefix(l, "h2_") {
		return "H2"
	}
	for _, n := range productNames {
		if strings.Contains(l, n[0]) {
			return n[1]
		}
	}
	if id == "" {
		return "This driver"
	}
	return `The DBeaver driver "` + id + `"`
}

func defaultPort(engine model.Engine) uint16 {
	switch engine {
	case model.Postgres:
		return 5432
	case model.Oracle:
		return 1521
	case model.MySQL, model.MariaDB:
		return 3306
	case model.SQLServer:
		return 1433
	case model.Redis:
		return 6379
	case model.Cassandra:
		return 9042
	}
	return 0
}

func portOr(s string, def uint16) uint16 {
	if n, ok := parseU16(strings.TrimSpace(s)); ok && n > 0 {
		return n
	}
	return def
}

type reasonError string

func (e reasonError) Error() string { return string(e) }

// urlTarget reads the address from a JDBC URL (configurationType URL and
// Oracle "Custom").
func urlTarget(url string, p *model.ConnectionProfile) error {
	url = strings.TrimSpace(url)
	if url == "" {
		return reasonError("the URL is empty")
	}
	if strings.Contains(url, "{") {
		return reasonError("the URL is a DBeaver template")
	}
	// The OCI driver takes the same addresses as the thin one.
	thin := url
	if tail, ok := stripPrefixFold(url, "jdbc:oracle:oci:"); ok {
		thin = "jdbc:oracle:thin:" + tail
	}
	if err := applyURL(thin, p); err != nil {
		return err
	}
	if p.Engine == model.SQLServer {
		// DBeaver writes jdbc:sqlserver://;serverName=host\inst;port=...
		for _, kv := range strings.Split(url, ";")[1:] {
			k, v, ok := splitOnce(kv, "=")
			if !ok {
				continue
			}
			v = strings.TrimSpace(v)
			if eqFold(strings.TrimSpace(k), "servername") && v != "" {
				host, instance := splitInstance(v)
				p.Host = host
				if instance != "" {
					p.Instance = instance
				}
			}
		}
	}
	return nil
}

func splitInstance(server string) (string, string) {
	if h, i, ok := splitOnce(server, `\`); ok {
		return strings.TrimSpace(h), strings.TrimSpace(i)
	}
	return server, ""
}

// manualTarget reads the address from the host, port and database fields.
func manualTarget(engine model.Engine, cfg, providerProps *ojson.Object, p *model.ConnectionProfile) {
	host := text(cfg.Get("host"))
	port := text(cfg.Get("port"))
	database := text(cfg.Get("database"))
	switch engine {
	case model.SQLite:
		p.Host = ""
		p.Port = 0
		p.Database = database
		if p.Database == "" {
			probe := model.DefaultProfile()
			if applyURL(text(cfg.Get("url")), &probe) == nil && probe.Engine == model.SQLite {
				p.Database = probe.Database
			}
		}
	case model.Oracle:
		if upperASCII(text(providerProps.Get(oraConnectionType))) == "TNS" {
			p.OracleConnectType = model.OracleTNS
			p.TnsAlias = database
			if tns := text(providerProps.Get(oraTnsPath)); tns != "" {
				dir := tnsDir(tns)
				p.ConfigDir = &dir
			}
			if host != "" {
				p.Host = host
			}
		} else {
			if eqFold(text(providerProps.Get(oraSidService)), "SID") {
				p.OracleConnectType = model.OracleSID
			} else {
				p.OracleConnectType = model.OracleService
			}
			p.Host = host
			p.Port = portOr(port, p.Port)
			p.Database = database
		}
	case model.SQLServer:
		// A named instance is typed as host\INSTANCE.
		p.Host, p.Instance = splitInstance(host)
		p.Port = portOr(port, p.Port)
		p.Database = database
	case model.Redis:
		p.Host = host
		p.Port = portOr(port, p.Port)
		p.Database = ""
		if parseU32(database) {
			p.Database = database
		}
	case model.Postgres, model.MySQL, model.MariaDB, model.ClickHouse:
		p.Host = host
		p.Port = portOr(port, p.Port)
		p.Database = database
	case model.Cassandra:
		// The database field holds the keyspace; contact points may be a
		// comma-separated list.
		points := strings.Split(strings.ReplaceAll(host, ";", ","), ",")
		for i := range points {
			points[i] = strings.TrimSpace(points[i])
		}
		p.Host = strings.Join(points, ",")
		p.Port = portOr(port, p.Port)
		p.Database = database
	}
}

// tnsDir: DBeaver's TNS path is the folder of tnsnames.ora; accept the file
// too.
func tnsDir(path string) string {
	if eqFold(fileName(path), "tnsnames.ora") {
		if parent, ok := parentDir(path); ok {
			return parent
		}
	}
	return path
}

func sslHandlerID(engine model.Engine) string {
	switch engine {
	case model.Postgres:
		return "postgre_ssl"
	case model.MySQL, model.MariaDB:
		return "mysql_ssl"
	case model.SQLServer:
		return "mssql_ssl"
	case model.ClickHouse:
		return "clickhouse-ssl"
	}
	return ""
}

func enabledHandler(handlers *ojson.Object, id string) *ojson.Object {
	h := handlers.Field(id)
	if h != nil && truthy(h.Get("enabled")) {
		return h
	}
	return nil
}

func handlerProp(h *ojson.Object, key string) string {
	return text(h.Field("properties").Get(key))
}

// prop finds a property ignoring ASCII case; ok is false when missing.
func prop(props *ojson.Object, key string) (any, bool) {
	for _, k := range props.Keys() {
		if eqFold(k, key) {
			return props.Get(k), true
		}
	}
	return nil, false
}

// postgresSsl follows PostgreDataSource.initServerSSL: the handler sets
// ssl=true (pgjdbc then verifies the certificate) unless it names an
// sslMode.
func postgresSsl(p *model.ConnectionProfile, handler, props *ojson.Object, urlMode bool) {
	if handler != nil {
		if mode, ok := pgSslMode(handlerProp(handler, "sslMode")); ok {
			p.SslMode = mode
		} else {
			p.SslMode = model.SslVerifyFull
		}
		return
	}
	if urlMode {
		return
	}
	if v, ok := prop(props, "sslmode"); ok {
		if mode, ok := pgSslMode(text(v)); ok {
			p.SslMode = mode
			return
		}
	}
	if v, ok := prop(props, "ssl"); ok && truthy(v) {
		p.SslMode = model.SslVerifyFull
	}
}

// mysqlSsl follows MySQLDataSource: without the SSL handler DBeaver sends
// useSSL=false.
func mysqlSsl(p *model.ConnectionProfile, handler, props *ojson.Object, urlMode bool) {
	if handler != nil {
		if eqFold(handlerProp(handler, "ssl.verify.server"), "true") {
			p.SslMode = model.SslVerifyFull
		} else {
			p.SslMode = model.SslRequire
		}
		return
	}
	if urlMode {
		return
	}
	p.SslMode = model.SslDisable
	if v, ok := prop(props, "sslMode"); ok {
		p.SslMode = mysqlSslMode(text(v))
	} else if v, ok := prop(props, "useSSL"); ok && truthy(v) {
		p.SslMode = model.SslRequire
	}
}

// clickhouseSsl: the SSL handler verifies the certificate unless its mode is
// NONE, as does the driver's own ssl property.
func clickhouseSsl(p *model.ConnectionProfile, handler, props *ojson.Object, urlMode bool) {
	if handler != nil {
		clickhouseTLS(p, true, !eqFold(handlerProp(handler, "ssl.mode"), "NONE"))
		return
	}
	if urlMode {
		return
	}
	ssl, _ := prop(props, "ssl")
	mode, _ := prop(props, "sslmode")
	clickhouseTLS(p, truthy(ssl), !eqFold(text(mode), "none"))
}

func sqlserverOptions(p *model.ConnectionProfile, driver string, handler, props, providerProps *ojson.Object, urlMode bool) {
	var encrypt *bool
	if v, ok := prop(props, "encrypt"); ok {
		on := sqlserverEncrypt(text(v))
		encrypt = &on
	}
	trustV, _ := prop(props, "trustServerCertificate")
	trust := truthy(trustV)
	if handler != nil {
		on := true
		encrypt = &on
		trust = trust || eqFold(handlerProp(handler, "sslTrustServerCertificate"), "true")
	}
	// The Azure driver template adds encrypt=true.
	if encrypt == nil && strings.Contains(lowerASCII(driver), "azure") {
		on := true
		encrypt = &on
	}
	if !urlMode || encrypt != nil || trust {
		p.SslMode = sqlserverSsl(encrypt, trust)
	}
	integrated, _ := prop(props, "integratedSecurity")
	if truthy(integrated) || truthy(providerProps.Get(mssqlWindowsAuth)) {
		p.WindowsAuth = true
	}
}

// dbeaverOraclePrivilege reads "Logon as" from the auth properties (kept in
// the credentials file), the older provider properties, or a "user AS
// SYSDBA" user name.
func dbeaverOraclePrivilege(p *model.ConnectionProfile, secret, auth, provider *ojson.Object) {
	for _, v := range []any{
		secret.Get(oraLogonAs),
		auth.Get(oraLogonAs),
		provider.Get(oraLogonAs),
		provider.Get(oraInternalLogon),
	} {
		if r, ok := oraclePrivilege(text(v)); ok {
			p.OraclePrivilege = r
			break
		}
	}
	if user, r, ok := splitOracleRole(p.User); ok {
		p.User = user
		p.OraclePrivilege = r
	}
}

func authModelWarnings(p *model.ConnectionProfile, m string, warnings []string) []string {
	switch {
	case m == "" || m == "native" || m == "oracle_native" || m == "sqlserver_database":
	case m == "sqlserver_windows":
		p.WindowsAuth = true
	case m == "sqlserver_ntlm":
		p.WindowsAuth = true
		warnings = append(warnings, "Uses NTLM with a named account; LowQuery signs in as the current Windows user.")
	case m == "oracle_os":
		warnings = append(warnings, "Uses Oracle OS authentication, which LowQuery does not support.")
	case m == "postgres_pgpass":
		warnings = append(warnings, "Reads its password from .pgpass in DBeaver; LowQuery asks for it on first connect.")
	case strings.HasPrefix(m, "sqlserver_ad") || m == "sqlserver_msi" || m == "sqlserver_mfa":
		warnings = append(warnings, "Uses Microsoft Entra ID (Azure AD) sign-in, which LowQuery does not support.")
	default:
		warnings = append(warnings, `Uses the DBeaver sign-in method "`+m+`", which is not carried over.`)
	}
	return warnings
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// handlerWarnings reports enabled network handlers other than the engine's
// SSL handler.
func handlerWarnings(handlers *ojson.Object, ssl string, warnings []string) []string {
	for _, id := range handlers.Keys() {
		h := handlers.Field(id)
		if h == nil || !truthy(h.Get("enabled")) || (ssl != "" && id == ssl) {
			continue
		}
		kind := upperASCII(text(h.Get("type")))
		var message string
		switch {
		case strings.Contains(id, "ssh") || kind == "TUNNEL":
			message = "Uses an SSH tunnel, which LowQuery does not support; open the tunnel yourself and " +
				"point the connection at it."
		case strings.Contains(id, "proxy") || kind == "PROXY":
			message = "Connects through a proxy, which LowQuery does not support."
		case strings.Contains(id, "ssl"):
			message = "Uses SSL settings LowQuery does not read for this database."
		default:
			message = `Uses the DBeaver network handler "` + id + `", which is not carried over.`
		}
		if !contains(warnings, message) {
			warnings = append(warnings, message)
		}
	}
	return warnings
}

// certificateWarnings reports certificates in the SSL handler
// (SSLHandlerTrustStoreImpl and the older per-driver keys).
func certificateWarnings(h *ojson.Object, warnings []string) []string {
	anyOf := func(keys ...string) bool {
		for _, k := range keys {
			if handlerProp(h, k) != "" {
				return true
			}
		}
		return false
	}
	if anyOf("ssl.client.cert", "clientCert", "ssl.keystore") {
		warnings = append(warnings, "Uses a client certificate, which is not carried over.")
	}
	if anyOf("ssl.ca.cert", "rootCert") {
		warnings = append(warnings, "Trusts a custom CA certificate; LowQuery checks the server against the system "+
			"certificates.")
	}
	return warnings
}

func propertyWarnings(engine model.Engine, props *ojson.Object, warnings []string) []string {
	var used []string
	switch engine {
	case model.Postgres:
		used = []string{"sslmode", "ssl", "user"}
	case model.MySQL, model.MariaDB:
		used = []string{"sslMode", "useSSL", "user"}
	case model.SQLServer:
		used = []string{"encrypt", "trustServerCertificate", "integratedSecurity", "user"}
	case model.ClickHouse:
		used = []string{"ssl", "sslmode", "user"}
	}
	kerberos, entra := false, false
	var others []string
	for _, k := range props.Keys() {
		skip := false
		for _, u := range append(append([]string{}, used...), harmlessProperties...) {
			if eqFold(u, k) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		value := text(props.Get(k))
		if engine == model.SQLServer && eqFold(k, "authenticationScheme") {
			kerberos = kerberos || eqFold(value, "JavaKerberos")
			continue
		}
		if engine == model.SQLServer && eqFold(k, "authentication") {
			entra = entra || strings.HasPrefix(lowerASCII(value), "activedirectory")
			continue
		}
		others = append(others, k)
	}
	if kerberos {
		warnings = append(warnings, "Uses Kerberos authentication, which LowQuery does not support.")
	}
	if entra {
		warnings = append(warnings, "Uses Microsoft Entra ID (Azure AD) sign-in, which LowQuery does not support.")
	}
	if len(others) > 0 {
		shown := others
		more := ""
		if len(shown) > 5 {
			shown = shown[:5]
			more = ", ..."
		}
		warnings = append(warnings, fmt.Sprintf("Driver properties are not carried over: %s%s.", strings.Join(shown, ", "), more))
	}
	return warnings
}

func otherWarnings(conn, cfg *ojson.Object, warnings []string) []string {
	if truthy(conn.Get("read-only")) {
		warnings = append(warnings, "Is read-only in DBeaver; LowQuery does not enforce that.")
	}
	if b := cfg.Field("bootstrap"); b != nil {
		q := b.Get("initQueries")
		if !b.Has("initQueries") {
			q = b.Get("query")
		}
		if list, ok := q.([]any); ok && len(list) > 0 {
			warnings = append(warnings, "Runs SQL on connect (bootstrap queries), which is not carried over.")
		}
		if text(b.Get("defaultCatalog")) != "" || text(b.Get("defaultSchema")) != "" {
			warnings = append(warnings, "Opens a default catalog or schema, which is not carried over.")
		}
		if v, ok := b.Get("autocommit").(bool); ok && !v {
			warnings = append(warnings, "Turns auto-commit off on connect, which is not carried over.")
		}
	}
	events := cfg.Field("events")
	for _, k := range events.Keys() {
		if truthy(events.Field(k).Get("enabled")) {
			warnings = append(warnings, "Runs shell commands on connection events, which are not carried over.")
			break
		}
	}
	return warnings
}

// dbeaverColor: production is red; otherwise the connection's own color,
// then the connection type's.
func dbeaverColor(cfg, types *ojson.Object) *string {
	kind := text(cfg.Get("type"))
	if eqFold(kind, "prod") {
		return model.Str(red)
	}
	if c, ok := rgb(text(cfg.Get("color"))); ok {
		return &c
	}
	other := lowerASCII(kind)
	switch other {
	case "", "dev":
		return nil
	case "test":
		return model.Str(green)
	}
	t := types.Field(other)
	if t == nil {
		t = types.Field(kind)
	}
	if t == nil {
		return nil
	}
	name := lowerASCII(text(t.Get("name")))
	if strings.Contains(other, "prod") || strings.Contains(name, "prod") {
		return model.Str(red)
	}
	if c, ok := rgb(text(t.Get("color"))); ok {
		return &c
	}
	return nil
}

// rgb reads "r,g,b" (DBeaver's format) or "#rrggbb"; white means no color.
func rgb(s string) (string, bool) {
	s = strings.TrimSpace(s)
	var hex string
	if h, ok := strings.CutPrefix(s, "#"); ok {
		if len(h) != 6 || !isHex(h) {
			return "", false
		}
		hex = lowerASCII(h)
	} else {
		parts := strings.Split(s, ",")
		if len(parts) != 3 {
			// Rust collects every part first: a bad part fails either way.
			return "", false
		}
		var v [3]uint8
		for i, part := range parts {
			n, ok := parseU8(strings.TrimSpace(part))
			if !ok {
				return "", false
			}
			v[i] = n
		}
		hex = fmt.Sprintf("%02x%02x%02x", v[0], v[1], v[2])
	}
	if hex == "ffffff" {
		return "", false
	}
	return "#" + hex, true
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// incomplete is the check profiles.validate makes, as a skip reason.
func incomplete(p *model.ConnectionProfile) string {
	switch {
	case p.Engine == model.Oracle && p.OracleConnectType == model.OracleCustom:
		if strings.TrimSpace(p.ConnectString) == "" {
			return "The Oracle connect string is empty."
		}
		return ""
	case p.Engine == model.Oracle && p.OracleConnectType == model.OracleTNS:
		if strings.TrimSpace(p.TnsAlias) == "" {
			return "No TNS alias is set."
		}
		return ""
	case p.Engine == model.SQLite:
		if strings.TrimSpace(p.Database) == "" {
			return "No database file is set."
		}
		return ""
	case strings.TrimSpace(p.Host) == "":
		return "No host is set."
	}
	return ""
}
