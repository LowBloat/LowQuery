package importers

// JDBC URLs, the common address format of Java database tools.

import (
	"errors"
	"strings"

	"github.com/LowBloat/LowQuery/internal/model"
)

// applyURL fills engine, address, database and TLS settings of p from a
// JDBC URL. The error is a short reason when the URL is not one LowQuery
// can use.
func applyURL(url string, p *model.ConnectionProfile) error {
	url = strings.TrimSpace(url)
	rest, ok := stripPrefixFold(url, "jdbc:")
	if !ok {
		return errors.New("not a JDBC URL")
	}
	if r, ok := stripPrefixFold(rest, "postgresql:"); ok {
		return hostDB(r, model.Postgres, 5432, p, pgParams)
	}
	if r, ok := stripPrefixFold(rest, "mysql:"); ok {
		return hostDB(r, model.MySQL, 3306, p, mysqlParams)
	}
	if r, ok := stripPrefixFold(rest, "mariadb:"); ok {
		return hostDB(r, model.MariaDB, 3306, p, mysqlParams)
	}
	if r, ok := stripPrefixFold(rest, "sqlserver:"); ok {
		sqlserverURL(r, p)
		return nil
	}
	if r, ok := stripPrefixFold(rest, "jtds:sqlserver:"); ok {
		return jtdsURL(r, p)
	}
	if r, ok := stripPrefixFold(rest, "oracle:thin:"); ok {
		oracleURL(r, p)
		return nil
	}
	if r, ok := stripPrefixFold(rest, "sqlite:"); ok {
		p.Engine = model.SQLite
		path, _ := splitOr(r, "?")
		if path == "" || path == ":memory:" {
			return errors.New("in-memory SQLite databases cannot be imported")
		}
		p.Database = path
		p.Host = ""
		p.Port = 0
		return nil
	}
	if r, ok := stripPrefixFold(rest, "cassandra:"); ok {
		return cassandraURL(r, p)
	}
	for _, name := range []string{"clickhouse:", "ch:"} {
		if r, ok := stripPrefixFold(rest, name); ok {
			return clickhouseURL(r, p)
		}
	}
	scheme, _ := splitOr(rest, ":")
	return errors.New(scheme + " URLs are not supported")
}

// cassandraURL reads //host1[:port][,host2...][/keyspace][?params]
// (Cassandra JDBC wrappers also join the hosts with "--"). The contact
// points stay in Host, comma-separated; the port is the first one given.
// Cassandra's native protocol is plain text unless the URL asks for TLS.
func cassandraURL(rest string, p *model.ConnectionProfile) error {
	p.Engine = model.Cassandra
	r, ok := strings.CutPrefix(rest, "//")
	if !ok {
		return errors.New("missing //host")
	}
	main, query := splitOr(r, "?")
	hosts, keyspace := splitOr(main, "/")
	var port uint16
	var points []string
	for _, a := range strings.FieldsFunc(hosts, func(r rune) bool { return r == ',' || r == ';' }) {
		for _, h := range strings.Split(a, "--") {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			host, hp := splitHostPort(h, 0)
			if port == 0 && hp != 0 {
				port = hp
			}
			points = append(points, host)
		}
	}
	if len(points) == 0 {
		p.Host = "localhost"
	} else {
		p.Host = strings.Join(points, ",")
	}
	if port == 0 {
		port = 9042
	}
	p.Port = port
	p.Database = percentDecode(keyspace)
	p.SslMode = model.SslDisable
	forEachParam(query, func(k, v string) { cassandraParams(k, percentDecode(v), p) })
	return nil
}

func cassandraParams(k, v string, p *model.ConnectionProfile) {
	switch lowerASCII(k) {
	case "localdc", "localdatacenter", "datacenter":
		if v != "" {
			p.Datacenter = v
		}
	case "ssl", "usessl", "enablessl", "tls":
		if eqFold(v, "true") {
			p.SslMode = model.SslRequire
		}
	case "user", "username":
		if p.User == "" {
			p.User = v
		}
	}
}

// clickhouseURL reads [http:|https:]//host[:port][,host2...][/database][?params].
// LowQuery speaks the HTTP interface, as the JDBC driver does by default; the
// port is 8443 with TLS and 8123 without.
func clickhouseURL(rest string, p *model.ConnectionProfile) error {
	ssl := false
	if protocol, tail := splitOr(rest, "//"); protocol != "" && tail != "" {
		switch lowerASCII(protocol) {
		case "http:":
		case "https:":
			ssl = true
		default:
			return errors.New("only the HTTP interface is supported, not " + strings.TrimSuffix(protocol, ":"))
		}
		rest = "//" + tail
	}
	verify := true
	if err := hostDB(rest, model.ClickHouse, 0, p, func(k, v string, p *model.ConnectionProfile) {
		switch lowerASCII(k) {
		case "ssl":
			ssl = ssl || eqFold(v, "true") || v == "1"
		case "sslmode":
			verify = !eqFold(v, "none")
		case "database":
			if p.Database == "" {
				p.Database = v
			}
		case "user", "username":
			if p.User == "" {
				p.User = v
			}
		}
	}); err != nil {
		return err
	}
	clickhouseTLS(p, ssl, verify)
	return nil
}

// clickhouseTLS sets the TLS mode, and the port when none was given.
func clickhouseTLS(p *model.ConnectionProfile, ssl, verify bool) {
	port := uint16(8123)
	p.SslMode = model.SslDisable
	if ssl {
		port = 8443
		p.SslMode = model.SslRequire
		if verify {
			p.SslMode = model.SslVerifyFull
		}
	}
	if p.Port == 0 {
		p.Port = port
	}
}

// forEachParam calls f with each key=value pair of a query string (the
// value is empty without '=').
func forEachParam(query string, f func(k, v string)) {
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		k, v := splitOr(pair, "=")
		f(k, v)
	}
}

// splitHostPort splits host[:port], including [ipv6]:port.
func splitHostPort(s string, defaultPort uint16) (string, uint16) {
	s = strings.TrimSpace(s)
	if r, ok := strings.CutPrefix(s, "["); ok {
		if h, tail, ok := splitOnce(r, "]"); ok {
			port := defaultPort
			if ps, ok := strings.CutPrefix(tail, ":"); ok {
				if n, ok := parseU16(ps); ok {
					port = n
				}
			}
			return h, port
		}
	}
	if h, ps, ok := rsplitOnce(s, ":"); ok && !strings.Contains(h, ":") {
		if n, ok := parseU16(ps); ok {
			return h, n
		}
	}
	return s, defaultPort
}

// hostDB reads //host[:port][,host2...][/database][?params].
func hostDB(rest string, engine model.Engine, defaultPort uint16, p *model.ConnectionProfile,
	params func(k, v string, p *model.ConnectionProfile)) error {
	p.Engine = engine
	r, ok := strings.CutPrefix(rest, "//")
	if !ok {
		return errors.New("missing //host")
	}
	main, query := splitOr(r, "?")
	hosts, db := splitOr(main, "/")
	// Failover lists keep the first host.
	first, _ := splitOr(hosts, ",")
	host, port := splitHostPort(first, defaultPort)
	if host == "" {
		host = "localhost"
	}
	p.Host = host
	p.Port = port
	p.Database = percentDecode(db)
	forEachParam(query, func(k, v string) { params(k, percentDecode(v), p) })
	return nil
}

func pgParams(k, v string, p *model.ConnectionProfile) {
	switch k {
	case "sslmode":
		if mode, ok := pgSslMode(v); ok {
			p.SslMode = mode
		}
	case "ssl":
		if eqFold(v, "true") && p.SslMode == model.SslPrefer {
			p.SslMode = model.SslRequire
		}
	case "user":
		if p.User == "" {
			p.User = v
		}
	}
}

// pgSslMode maps libpq sslmode names (also used by pgAdmin and DBeaver).
func pgSslMode(v string) (model.SslMode, bool) {
	switch lowerASCII(v) {
	case "disable", "allow":
		return model.SslDisable, true
	case "prefer":
		return model.SslPrefer, true
	case "require", "verify-ca":
		return model.SslRequire, true
	case "verify-full":
		return model.SslVerifyFull, true
	}
	return "", false
}

func mysqlParams(k, v string, p *model.ConnectionProfile) {
	switch lowerASCII(k) {
	case "sslmode":
		p.SslMode = mysqlSslMode(v)
	case "usessl":
		if eqFold(v, "true") {
			p.SslMode = model.SslRequire
		} else {
			p.SslMode = model.SslDisable
		}
	case "user":
		if p.User == "" {
			p.User = v
		}
	}
}

// mysqlSslMode maps MySQL Connector/J sslMode values.
func mysqlSslMode(v string) model.SslMode {
	switch upperASCII(v) {
	case "DISABLED":
		return model.SslDisable
	case "REQUIRED", "VERIFY_CA":
		return model.SslRequire
	case "VERIFY_IDENTITY":
		return model.SslVerifyFull
	}
	return model.SslPrefer
}

// sqlserverURL reads //host[\instance][:port][;key=value...].
func sqlserverURL(rest string, p *model.ConnectionProfile) {
	p.Engine = model.SQLServer
	r := strings.TrimPrefix(rest, "//")
	parts := strings.Split(r, ";")
	server, port := splitHostPort(parts[0], 1433)
	host, instance := splitOr(server, `\`)
	if host == "" {
		host = "localhost"
	}
	p.Host = host
	p.Port = port
	p.Instance = instance
	var encrypt *bool
	trust := false
	for _, kv := range parts[1:] {
		if kv == "" {
			continue
		}
		k, v := splitOr(kv, "=")
		v = strings.TrimSpace(v)
		switch lowerASCII(strings.TrimSpace(k)) {
		case "databasename", "database":
			p.Database = v
		case "instancename":
			p.Instance = v
		case "portnumber", "port":
			if n, ok := parseU16(v); ok {
				p.Port = n
			}
		case "integratedsecurity":
			p.WindowsAuth = eqFold(v, "true")
		case "encrypt":
			on := sqlserverEncrypt(v)
			encrypt = &on
		case "trustservercertificate":
			trust = eqFold(v, "true")
		case "user":
			if p.User == "" {
				p.User = v
			}
		}
	}
	p.SslMode = sqlserverSsl(encrypt, trust)
}

// sqlserverEncrypt reads the driver's encrypt value.
func sqlserverEncrypt(v string) bool {
	switch lowerASCII(v) {
	case "true", "mandatory", "strict":
		return true
	}
	return false
}

// sqlserverSsl maps the Microsoft driver's encrypt / trustServerCertificate
// to LowQuery modes. The driver encrypts by default since version 10.
func sqlserverSsl(encrypt *bool, trustServerCertificate bool) model.SslMode {
	switch {
	case encrypt != nil && !*encrypt:
		return model.SslPrefer
	case trustServerCertificate:
		return model.SslRequire
	case encrypt != nil:
		return model.SslVerifyFull
	}
	return model.SslPrefer
}

// jtdsURL reads //host[:port][/database][;instance=x;...].
func jtdsURL(rest string, p *model.ConnectionProfile) error {
	p.Engine = model.SQLServer
	r, ok := strings.CutPrefix(rest, "//")
	if !ok {
		return errors.New("missing //host")
	}
	parts := strings.Split(r, ";")
	server, db := splitOr(parts[0], "/")
	host, port := splitHostPort(server, 1433)
	p.Host = host
	p.Port = port
	p.Database = db
	for _, kv := range parts[1:] {
		k, v := splitOr(kv, "=")
		switch lowerASCII(k) {
		case "instance":
			p.Instance = v
		case "user":
			if p.User == "" {
				p.User = v
			}
		}
	}
	return nil
}

// oracleURL reads the thin driver address after jdbc:oracle:thin::
// [user/pass]@host:port:SID, @//host:port/service, @host:port/service, a
// descriptor, an Easy Connect Plus string or a TNS alias.
func oracleURL(rest string, p *model.ConnectionProfile) {
	p.Engine = model.Oracle
	target := strings.TrimSpace(rest)
	if creds, t, ok := splitOnce(rest, "@"); ok {
		if user, _, ok := splitOnce(creds, "/"); ok && p.User == "" {
			p.User = user
		}
		target = strings.TrimSpace(t)
	}
	applyOracleTarget(target, p)
}

// applyOracleTarget sets the Oracle connect type and fields from an address
// written the way Oracle tools accept it.
func applyOracleTarget(target string, p *model.ConnectionProfile) {
	p.Engine = model.Oracle
	t := strings.TrimSpace(target)
	custom := func() {
		p.OracleConnectType = model.OracleCustom
		p.ConnectString = t
	}
	if strings.HasPrefix(t, "(") || strings.Contains(t, "://") || strings.Contains(t, "?") {
		custom()
		return
	}
	firstPart := func(s string) string {
		if i := strings.IndexAny(s, "/:"); i >= 0 {
			return s[:i]
		}
		return s
	}
	if r, ok := strings.CutPrefix(t, "//"); ok {
		// //host[:port]/service[:server][/instance]
		addr, service := splitOr(r, "/")
		host, port := splitHostPort(addr, 1521)
		p.OracleConnectType = model.OracleService
		p.Host = host
		p.Port = port
		p.Database = firstPart(service)
		return
	}
	if !strings.ContainsAny(t, ":/") {
		// A bare name is a TNS alias.
		p.OracleConnectType = model.OracleTNS
		p.TnsAlias = t
		return
	}
	if addr, service, ok := splitOnce(t, "/"); ok {
		host, port := splitHostPort(addr, 1521)
		p.OracleConnectType = model.OracleService
		p.Host = host
		p.Port = port
		p.Database = firstPart(service)
		return
	}
	// host:port:SID
	if parts := strings.Split(t, ":"); len(parts) == 3 {
		if port, ok := parseU16(parts[1]); ok {
			p.OracleConnectType = model.OracleSID
			p.Host = parts[0]
			p.Port = port
			p.Database = parts[2]
			return
		}
	}
	custom()
}

func percentDecode(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, ok := hexByte(s[i+1 : i+3]); ok {
				out = append(out, b)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return lossy(out)
}

// hexByte is u8::from_str_radix(h, 16) for a two-character h.
func hexByte(h string) (byte, bool) {
	var n byte
	digits := h
	if digits[0] == '+' {
		digits = digits[1:]
	}
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		var d byte
		switch {
		case '0' <= c && c <= '9':
			d = c - '0'
		case 'a' <= c && c <= 'f':
			d = c - 'a' + 10
		case 'A' <= c && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		n = n*16 + d
	}
	return n, true
}
