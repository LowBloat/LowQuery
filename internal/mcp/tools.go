package mcp

// The tools agents call: definitions for tools/list and their handlers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const readOnlyText = "This connection is read-only for AI agents. Ask the user to allow changes in LowQuery (connection → AI access)."

const (
	defaultRows    = 100
	maxRows        = 1_000
	defaultMatches = 50
	maxMatches     = 200
)

var toolNames = []string{
	"list_connections",
	"list_schemas",
	"list_tables",
	"describe_table",
	"search_objects",
	"query",
	"explain",
	"execute",
}

func toolExists(name string) bool { return slices.Contains(toolNames, name) }

// ---------------------------------------------------------------------------
// Definitions

func connectionProp() obj {
	return obj{{"type", "string"}, {"description", "Connection id or name, from list_connections."}}
}

func object(properties obj, required ...string) obj {
	return obj{{"type", "object"}, {"properties", properties}, {"required", required}, {"additionalProperties", false}}
}

func str() obj { return obj{{"type", "string"}} }

func nullable(t string) obj { return obj{{"type", []string{t, "null"}}} }

func resultSchema() obj {
	return obj{
		{"type", "object"},
		{"properties", obj{
			{"columns", obj{
				{"type", "array"},
				{"items", obj{
					{"type", "object"},
					{"properties", obj{{"name", str()}, {"type", str()}}},
					{"required", []string{"name", "type"}},
				}},
			}},
			{"rows", obj{
				{"type", "array"},
				{"description", "Values as text, null for NULL; long values are cut."},
				{"items", obj{{"type", "array"}, {"items", nullable("string")}}},
			}},
			{"rowCount", obj{{"type", "integer"}, {"description", "Rows in this result."}}},
			{"truncated", obj{{"type", "boolean"}, {"description", "More rows exist than are shown."}}},
			{"elapsedMs", obj{{"type", "integer"}}},
			{"rowsAffected", nullable("integer")},
			{"notices", obj{{"type", "array"}, {"items", str()}}},
		}},
		{"required", []string{"columns", "rows", "rowCount", "truncated", "elapsedMs"}},
	}
}

func toolDef(name, title, description string, input, output obj) obj {
	write := name == "execute"
	return obj{
		{"name", name},
		{"title", title},
		{"description", description},
		{"inputSchema", input},
		{"outputSchema", output},
		{"annotations", obj{
			{"title", title},
			{"readOnlyHint", !write},
			{"destructiveHint", write},
			{"idempotentHint", !write},
			{"openWorldHint", false},
		}},
	}
}

func maxRowsProp() obj {
	return obj{{"type", "integer"}, {"minimum", 1}, {"maximum", maxRows}, {"default", defaultRows}}
}

// toolList is the tools/list result for the negotiated revision: title and
// outputSchema came in 2025-06-18, annotations in 2025-03-26.
func toolList(version string) obj {
	tools := []obj{
		toolDef(
			"list_connections",
			"List connections",
			"Lists the database connections the user opened to AI agents: id, name, engine, where it points (never passwords), access (read or write) and notes on the SQL dialect. Call this first.",
			obj{{"type", "object"}, {"additionalProperties", false}},
			obj{
				{"type", "object"},
				{"properties", obj{{"connections", obj{{"type", "array"}, {"items", obj{
					{"type", "object"},
					{"properties", obj{
						{"id", str()}, {"name", str()},
						{"engine", str()}, {"where", str()},
						{"access", obj{{"type", "string"}, {"enum", []string{"read", "write"}}}},
						{"dialect", str()},
					}},
					{"required", []string{"id", "name", "engine", "where", "access", "dialect"}},
				}}}}}},
				{"required", []string{"connections"}},
			},
		),
		toolDef(
			"list_schemas",
			"List schemas",
			"Lists the schemas (databases on MySQL, MongoDB and ClickHouse, attached databases on SQLite, keyspaces on Cassandra, db0... on Redis) of a connection, and the current one.",
			object(obj{{"connection", connectionProp()}}, "connection"),
			obj{
				{"type", "object"},
				{"properties", obj{
					{"schemas", obj{{"type", "array"}, {"items", str()}}},
					{"current", nullable("string")},
				}},
				{"required", []string{"schemas"}},
			},
		),
		toolDef(
			"list_tables",
			"List tables",
			"Lists the tables, views and other objects of a schema (default: the current schema) with their kind. For large schemas prefer search_objects.",
			object(obj{
				{"connection", connectionProp()},
				{"schema", obj{{"type", "string"}, {"description", "Schema to list; default: the current schema."}}},
			}, "connection"),
			obj{
				{"type", "object"},
				{"properties", obj{
					{"schema", str()},
					{"tables", obj{{"type", "array"}, {"items", obj{
						{"type", "object"},
						{"properties", obj{{"name", str()}, {"kind", str()}}},
						{"required", []string{"name", "kind"}},
					}}}},
					{"truncated", obj{{"type", "boolean"}}},
				}},
				{"required", []string{"schema", "tables"}},
			},
		),
		toolDef(
			"describe_table",
			"Describe table",
			"Columns of a table or view (name, type, nullable, primary key; on Cassandra the key role: partition, clustering, static or regular; on ClickHouse the primary key only orders the table, so rows may repeat it; on MongoDB the fields of a sample of the collection's documents with the types seen) and its foreign keys, both outgoing and those referencing it. Read this before writing SQL against a table.",
			object(obj{
				{"connection", connectionProp()},
				{"table", obj{{"type", "string"}, {"description", "Table or view name; schema.table also works."}}},
				{"schema", obj{{"type", "string"}, {"description", "Default: the current schema."}}},
			}, "connection", "table"),
			obj{
				{"type", "object"},
				{"properties", obj{
					{"schema", str()},
					{"table", str()},
					{"columns", obj{{"type", "array"}, {"items", obj{
						{"type", "object"},
						{"properties", obj{
							{"name", str()}, {"type", str()},
							{"nullable", obj{{"type", "boolean"}}}, {"primaryKey", obj{{"type", "boolean"}}},
							{"keyRole", nullable("string")},
						}},
						{"required", []string{"name", "type", "nullable", "primaryKey"}},
					}}}},
					{"foreignKeys", obj{{"type", "array"}, {"items", obj{{"type", "object"}}}}},
					{"referencedBy", obj{{"type", "array"}, {"items", obj{{"type", "object"}}}}},
					{"foreignKeysError", str()},
				}},
				{"required", []string{"schema", "table", "columns"}},
			},
		),
		toolDef(
			"search_objects",
			"Search objects",
			"Finds tables, views and columns whose name contains the pattern (case-insensitive) across the schemas of a connection (on Cassandra: tables, materialized views, columns and user-defined types of every keyspace; on MongoDB: collections and views of every database); exact and prefix matches first. On Redis, finds keys.",
			object(obj{
				{"connection", connectionProp()},
				{"pattern", obj{{"type", "string"}, {"description", "Part of a table or column name."}}},
				{"limit", obj{{"type", "integer"}, {"minimum", 1}, {"maximum", maxMatches}, {"default", defaultMatches}}},
			}, "connection", "pattern"),
			obj{
				{"type", "object"},
				{"properties", obj{{"matches", obj{{"type", "array"}, {"items", obj{
					{"type", "object"},
					{"properties", obj{
						{"schema", nullable("string")}, {"table", str()},
						{"kind", str()}, {"column", nullable("string")},
						{"columnType", nullable("string")},
					}},
					{"required", []string{"table", "kind"}},
				}}}}}},
				{"required", []string{"matches"}},
			},
		),
		toolDef(
			"query",
			"Run a query",
			"Runs ONE read statement (SELECT, WITH, SHOW, DESCRIBE, EXPLAIN without ANALYZE, VALUES, TABLE, reading PRAGMAs; on Cassandra SELECT and LIST; on ClickHouse also FROM and EXISTS; on MongoDB a read command such as find, aggregate without $out or $merge, countDocuments or distinct; on Redis one read command) in the connection's dialect (CQL on Cassandra) and returns the rows as a table. Rows are capped at max_rows; select only the columns you need and filter in SQL.",
			object(obj{
				{"connection", connectionProp()},
				{"sql", obj{{"type", "string"}, {"description", "One read statement; a trailing ; is fine."}}},
				{"max_rows", maxRowsProp()},
			}, "connection", "sql"),
			resultSchema(),
		),
		toolDef(
			"explain",
			"Explain a statement",
			"Shows the engine's execution plan for one statement without running it. Pass the statement itself, not EXPLAIN ...",
			object(obj{
				{"connection", connectionProp()},
				{"sql", obj{{"type", "string"}, {"description", "The statement to explain."}}},
			}, "connection", "sql"),
			obj{{"type", "object"}, {"properties", obj{{"plan", str()}}}, {"required", []string{"plan"}}},
		),
		toolDef(
			"execute",
			"Execute a change",
			"Runs ONE statement of any kind (INSERT, UPDATE, DELETE, DDL, a procedure call, a CQL BEGIN BATCH ... APPLY BATCH; on MongoDB one mongosh command such as db.orders.updateMany(...); on Redis one command) on a connection with write access, and commits it. Use only when the user asked for the change. Returns rows affected, notices and any rows. Transaction control (BEGIN, COMMIT...) is refused: each call commits on its own.",
			object(obj{
				{"connection", connectionProp()},
				{"sql", obj{{"type", "string"}, {"description", "One statement."}}},
				{"max_rows", maxRowsProp()},
			}, "connection", "sql"),
			resultSchema(),
		),
	}
	for i, t := range tools {
		if version < "2025-06-18" {
			t = t.without("title", "outputSchema")
		}
		if version < "2025-03-26" {
			t = t.without("annotations")
		}
		tools[i] = t
	}
	return obj{{"tools", tools}}
}

// ---------------------------------------------------------------------------
// Arguments

// strArg is a string argument; nil when it is missing, null or blank.
func strArg(args map[string]any, key string) (*string, error) {
	switch v := args[key].(type) {
	case nil:
		return nil, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		return &v, nil
	}
	return nil, fmt.Errorf("Argument %s must be a string.", key)
}

func requiredArg(args map[string]any, key string) (string, error) {
	v, err := strArg(args, key)
	if err != nil {
		return "", err
	}
	if v == nil {
		return "", fmt.Errorf("Missing argument: %s.", key)
	}
	return *v, nil
}

// intArg is an integer argument (a numeric string also works), clamped to
// 1..max.
func intArg(args map[string]any, key string, def, limit uint64) (uint64, error) {
	var n uint64
	ok := false
	switch v := args[key].(type) {
	case nil:
		return def, nil
	case json.Number:
		if u, err := strconv.ParseUint(string(v), 10, 64); err == nil {
			n, ok = u, true
		} else if f, err := strconv.ParseFloat(string(v), 64); err == nil {
			n, ok = floatToUint(f), true
		}
	case float64:
		n, ok = floatToUint(v), true
	case string:
		if u, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			n, ok = u, true
		}
	}
	if !ok {
		return 0, fmt.Errorf("Argument %s must be a positive integer.", key)
	}
	return min(max(n, 1), limit), nil
}

// floatToUint converts as Rust's `f.max(0.0) as u64`: saturating, NaN is 0.
func floatToUint(f float64) uint64 {
	switch {
	case math.IsNaN(f) || f <= 0:
		return 0
	case f >= math.MaxUint64:
		return math.MaxUint64
	}
	return uint64(f)
}

// ---------------------------------------------------------------------------
// Connections

func engineLabel(engine model.Engine) string {
	switch engine {
	case model.Postgres:
		return "PostgreSQL"
	case model.Oracle:
		return "Oracle"
	case model.MySQL:
		return "MySQL"
	case model.MariaDB:
		return "MariaDB"
	case model.SQLServer:
		return "SQL Server"
	case model.SQLite:
		return "SQLite"
	case model.Redis:
		return "Redis"
	case model.Cassandra:
		return "Cassandra"
	case model.MongoDB:
		return "MongoDB"
	case model.ClickHouse:
		return "ClickHouse"
	}
	return string(engine)
}

func dialectNotes(engine model.Engine) string {
	switch engine {
	case model.Postgres:
		return "PostgreSQL: LIMIT n; double-quote mixed-case names; ILIKE for case-insensitive matches; schema.table names."
	case model.Oracle:
		return "Oracle: use FETCH FIRST n ROWS ONLY (no LIMIT); unquoted names are stored uppercase; FROM dual for expressions; DATE 'YYYY-MM-DD' literals; no trailing ; needed."
	case model.MySQL:
		return "MySQL: LIMIT n; backtick-quote names; databases are the schemas."
	case model.MariaDB:
		return "MariaDB: LIMIT n; backtick-quote names; databases are the schemas."
	case model.SQLServer:
		return "SQL Server (T-SQL): SELECT TOP (n) or ORDER BY ... OFFSET 0 ROWS FETCH NEXT n ROWS ONLY; [bracket] names; schema.table names (dbo.x)."
	case model.SQLite:
		return "SQLite: LIMIT n; flexible column types; schemas are attached databases (main)."
	case model.Cassandra:
		return "Cassandra (CQL): no joins or subqueries; filter on the partition key (other columns need an index or ALLOW FILTERING); LIMIT n; keyspaces are the schemas (write keyspace.table); names are lowercase unless double-quoted; text literals use single quotes."
	case model.MongoDB:
		return `MongoDB: not SQL; pass one mongosh command, such as db.orders.find({status: "open"}, {name: 1}).sort({at: -1}).limit(20), db.orders.aggregate([...]), db.orders.countDocuments({...}) or show collections. Databases are the schemas; name another one with db.getSiblingDB("name").coll.find() (use is refused). Arguments are JavaScript literals with ObjectId("..."), ISODate("..."), NumberLong(...), NumberDecimal("..."); no variables, functions or loops. describe_table lists the fields of a sample of documents.`
	case model.ClickHouse:
		return "ClickHouse: columnar, for aggregating many rows; read only the columns you need and filter on the ORDER BY key; LIMIT n, or LIMIT n BY col for the first n of each group; names and functions are case-sensitive; backtick-quote names; databases are the schemas (write database.table). The primary key does not make rows unique. count(), uniq(x), quantile(0.95)(x), countIf(cond), toStartOfHour(ts), arrayJoin(arr) are native functions. There are no transactions or foreign keys: change rows with ALTER TABLE t UPDATE c = v WHERE ... or DELETE FROM t WHERE ..., and insert many rows per INSERT."
	case model.Redis:
		return "Redis: not SQL; pass one redis-cli command, such as GET key, HGETALL key or SCAN 0 MATCH user:* COUNT 100 (KEYS is refused)."
	}
	return ""
}

func withPort(host string, port uint16) string {
	if port == 0 {
		return strings.TrimSpace(host)
	}
	return fmt.Sprintf("%s:%d", strings.TrimSpace(host), port)
}

// fileName is the last element of a path, as Rust's Path::file_name.
func fileName(path string) (string, bool) {
	trimmed := strings.TrimRight(path, `/`+string(filepath.Separator))
	if trimmed == "" {
		return "", false
	}
	base := filepath.Base(trimmed)
	if base == "." || base == ".." || base == string(filepath.Separator) || strings.HasSuffix(base, ":") {
		return "", false
	}
	return base, true
}

// location says where the connection points, without secrets.
func location(p model.ConnectionProfile) string {
	user := strings.TrimSpace(p.User)
	at := func(rest string) string {
		if user == "" {
			return rest
		}
		return user + "@" + rest
	}
	db := strings.TrimSpace(p.Database)
	switch p.Engine {
	case model.SQLite:
		if name, ok := fileName(db); ok {
			return name
		}
		return db
	case model.Oracle:
		switch p.OracleConnectType {
		case model.OracleTNS:
			return at(strings.TrimSpace(p.TnsAlias))
		case model.OracleCustom:
			return at("(custom connect descriptor)")
		}
		return at(withPort(p.Host, p.Port) + "/" + db)
	case model.SQLServer:
		host := strings.TrimSpace(p.Host)
		if instance := strings.TrimSpace(p.Instance); instance != "" {
			host = host + `\` + instance
		} else if p.Port != 0 {
			host = withPort(host, p.Port)
		}
		target := host + "/" + db
		if p.WindowsAuth {
			return "Windows account@" + target
		}
		return at(target)
	case model.Redis:
		n := db
		if n == "" {
			n = "0"
		}
		return at(withPort(p.Host, p.Port) + "/db" + n)
	case model.Cassandra, model.ClickHouse:
		if db == "" {
			return at(withPort(p.Host, p.Port))
		}
	case model.MongoDB:
		if strings.TrimSpace(p.ConnectString) != "" {
			return at("(connection string)")
		}
		if db == "" {
			db = "test"
		}
	}
	return at(withPort(p.Host, p.Port) + "/" + db)
}

func accessLabel(p model.ConnectionProfile) string {
	if p.AiAccess == accessWrite {
		return "write"
	}
	return "read"
}

// keyLabel is the key cell of describe_table: PK, and on Cassandra the role
// of the column in the key.
func keyLabel(c model.DbColumn) string {
	role := ""
	if c.KeyRole != nil {
		role = *c.KeyRole
	}
	switch {
	case role == "partition":
		return "PK (partition)"
	case role == "clustering":
		return "PK (clustering)"
	case role == "static":
		return "static"
	case c.PrimaryKey:
		return "PK"
	}
	return ""
}

// resolve finds a connection by id or by name (case-insensitive).
func resolve(s *server, key string, info *callInfo) (model.ConnectionProfile, error) {
	all, err := s.agentProfiles()
	if err != nil {
		return model.ConnectionProfile{}, err
	}
	key = strings.TrimSpace(key)
	var found *model.ConnectionProfile
	for i := range all {
		if equalFoldASCII(all[i].ID, key) {
			found = &all[i]
			break
		}
	}
	if found == nil {
		lower := strings.ToLower(key)
		named := []model.ConnectionProfile{}
		for _, p := range all {
			if strings.ToLower(strings.TrimSpace(p.Name)) == lower {
				named = append(named, p)
			}
		}
		switch len(named) {
		case 0:
			return model.ConnectionProfile{}, fmt.Errorf("Unknown connection: %s. Use list_connections to see the connections open to agents.", key)
		case 1:
			found = &named[0]
		default:
			ids := make([]string, len(named))
			for i, p := range named {
				ids[i] = fmt.Sprintf("%s (%s, %s)", p.ID, engineLabel(p.Engine), location(p))
			}
			return model.ConnectionProfile{}, fmt.Errorf("Several connections are named %s; pass one of these ids instead: %s.", key, strings.Join(ids, "; "))
		}
	}
	info.connectionID = model.Str(found.ID)
	info.connectionName = model.Str(found.Name)
	return *found, nil
}

// toolError is the text of a failed call.
type toolError string

func (e toolError) Error() string { return string(e) }

func dbError(err error, sql *string) error {
	return toolError(errorText(err, sql))
}

// ---------------------------------------------------------------------------
// Handlers

func runTool(s *server, name string, args map[string]any, c *callCancel, info *callInfo) *reply {
	var r *reply
	var err error
	switch name {
	case "list_connections":
		r, err = listConnections(s)
	case "list_schemas":
		r, err = listSchemas(s, args, c, info)
	case "list_tables":
		r, err = listTables(s, args, c, info)
	case "describe_table":
		r, err = describeTable(s, args, c, info)
	case "search_objects":
		r, err = searchObjects(s, args, c, info)
	case "query":
		r, err = queryTool(s, args, c, info)
	case "explain":
		r, err = explainTool(s, args, c, info)
	case "execute":
		r, err = executeTool(s, args, c, info)
	default:
		err = fmt.Errorf("Unknown tool: %s", name)
	}
	if err != nil {
		return errReply(err.Error())
	}
	return r
}

func listConnections(s *server) (*reply, error) {
	all, err := s.agentProfiles()
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return okReply(
			"No connections are open to AI agents. Ask the user to turn on AI access for a connection in LowQuery (connection → AI access).",
			obj{{"connections", []obj{}}},
		).withRows(0), nil
	}
	var text strings.Builder
	items := []obj{}
	for _, p := range all {
		items = append(items, obj{
			{"id", p.ID},
			{"name", p.Name},
			{"engine", engineLabel(p.Engine)},
			{"where", location(p)},
			{"access", accessLabel(p)},
			{"dialect", dialectNotes(p.Engine)},
		})
		fmt.Fprintf(&text, "- %s (id %s): %s, %s, %s access. %s\n",
			p.Name, p.ID, engineLabel(p.Engine), location(p), accessLabel(p), dialectNotes(p.Engine))
	}
	return okReply(text.String(), obj{{"connections", items}}).withRows(len(all)), nil
}

func listSchemas(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	var schemas []string
	var current *string
	err = s.run(p, kindRead, c, func(ctx context.Context, session drivers.Session) error {
		var err error
		if schemas, err = session.ListSchemas(ctx); err != nil {
			return err
		}
		current = session.CurrentSchema()
		return nil
	})
	if err != nil {
		return nil, dbError(err, nil)
	}
	if schemas == nil {
		schemas = []string{}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s in %s:\n", plural(len(schemas), "schema"), p.Name)
	for _, sc := range schemas {
		fmt.Fprintf(&text, "- %s\n", sc)
	}
	if current != nil {
		fmt.Fprintf(&text, "Current schema: %s\n", *current)
	}
	return okReply(text.String(), obj{{"schemas", schemas}, {"current", current}}).withRows(len(schemas)), nil
}

func noCurrentSchema() error {
	return apperr.New(apperr.Invalid, "This connection has no current schema; pass schema (see list_schemas).")
}

func listTables(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	schemaArg, err := strArg(args, "schema")
	if err != nil {
		return nil, err
	}
	info.detail = schemaArg
	var schema string
	var objects []model.DbObject
	err = s.run(p, kindRead, c, func(ctx context.Context, session drivers.Session) error {
		switch {
		case schemaArg != nil:
			schema = strings.TrimSpace(*schemaArg)
		case session.CurrentSchema() != nil:
			schema = *session.CurrentSchema()
		default:
			return noCurrentSchema()
		}
		var err error
		objects, err = session.ListObjects(ctx, schema)
		return err
	})
	if err != nil {
		return nil, dbError(err, nil)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s in %s:\n", plural(len(objects), "object"), schema)
	kept := []obj{}
	for _, o := range objects {
		line := fmt.Sprintf("- %s (%s)\n", o.Name, o.Kind)
		if text.Len()+len(line) > textCap-200 {
			break
		}
		text.WriteString(line)
		kept = append(kept, obj{{"name", o.Name}, {"kind", o.Kind}})
	}
	omitted := len(objects) - len(kept)
	if omitted > 0 {
		fmt.Fprintf(&text, "%s not shown; use search_objects to find the ones you need.\n", plural(omitted, "more object"))
	}
	return okReply(text.String(), obj{{"schema", schema}, {"tables", kept}, {"truncated", omitted > 0}}).withRows(len(kept)), nil
}

func describeTable(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	table, err := requiredArg(args, "table")
	if err != nil {
		return nil, err
	}
	table = strings.TrimSpace(table)
	schemaArg, err := strArg(args, "schema")
	if err != nil {
		return nil, err
	}
	if schemaArg != nil {
		trimmed := strings.TrimSpace(*schemaArg)
		schemaArg = &trimmed
	} else if sc, t, ok := strings.Cut(table, "."); ok && !strings.Contains(t, ".") && sc != "" && t != "" {
		schemaArg = &sc
		table = t
	}
	if schemaArg != nil {
		info.detail = model.Str(*schemaArg + "." + table)
	} else {
		info.detail = model.Str(table)
	}
	if p.Engine == model.Redis {
		return nil, errors.New("Redis keys have no columns. Use query with TYPE key, then GET, HGETALL, LRANGE, SMEMBERS or ZRANGE to read it.")
	}
	var (
		schema, name string
		columns      []model.DbColumn
		outgoing     []foreignKey
		incoming     []incomingKey
		fkErr        error
	)
	err = s.run(p, kindRead, c, func(ctx context.Context, session drivers.Session) error {
		switch {
		case schemaArg != nil:
			schema = *schemaArg
		case session.CurrentSchema() != nil:
			schema = *session.CurrentSchema()
		default:
			return noCurrentSchema()
		}
		name = table
		var err error
		if columns, err = session.ListColumns(ctx, schema, name); err != nil {
			return err
		}
		if len(columns) == 0 {
			// employees for EMPLOYEES on Oracle, and similar.
			if objects, err := session.ListObjects(ctx, schema); err == nil {
				for _, o := range objects {
					if equalFoldASCII(o.Name, table) {
						name = o.Name
						if columns, err = session.ListColumns(ctx, schema, name); err != nil {
							return err
						}
						break
					}
				}
			}
		}
		if len(columns) == 0 {
			return apperr.Newf(apperr.NotFound, "Table %s.%s was not found (or has no columns). Use list_tables or search_objects.", schema, table)
		}
		outgoing, incoming, fkErr = foreignKeys(ctx, session, &schema, name)
		return nil
	})
	if err != nil {
		return nil, dbError(err, nil)
	}

	var text strings.Builder
	fmt.Fprintf(&text, "Table %s.%s (%s):\n| column | type | nullable | key |\n| --- | --- | --- | --- |\n",
		schema, name, plural(len(columns), "column"))
	cols := []obj{}
	for _, col := range columns {
		nullableText := "no"
		if col.Nullable {
			nullableText = "yes"
		}
		fmt.Fprintf(&text, "| %s | %s | %s | %s |\n", col.Name, col.TypeName, nullableText, keyLabel(col))
		item := obj{
			{"name", col.Name},
			{"type", col.TypeName},
			{"nullable", col.Nullable},
			{"primaryKey", col.PrimaryKey},
		}
		if col.KeyRole != nil {
			item.set("keyRole", *col.KeyRole)
		}
		cols = append(cols, item)
	}
	structured := obj{{"schema", schema}, {"table", name}, {"columns", cols}}
	if fkErr == nil {
		if len(outgoing) > 0 {
			text.WriteString("Foreign keys:\n")
		}
		for _, fk := range outgoing {
			target := fk.RefTable
			if fk.RefSchema != nil {
				target = *fk.RefSchema + "." + fk.RefTable
			}
			named := ""
			if fk.Name != nil {
				named = *fk.Name + ": "
			}
			fmt.Fprintf(&text, "- %s(%s) → %s(%s)\n", named, strings.Join(fk.Columns, ", "), target, strings.Join(fk.RefColumns, ", "))
		}
		if len(incoming) > 0 {
			text.WriteString("Referenced by:\n")
		}
		by := []obj{}
		for _, in := range incoming {
			source := in.Table
			if in.Schema != nil {
				source = *in.Schema + "." + in.Table
			}
			named := ""
			if in.Key.Name != nil {
				named = " [" + *in.Key.Name + "]"
			}
			fmt.Fprintf(&text, "- %s(%s) → (%s)%s\n", source, strings.Join(in.Key.Columns, ", "), strings.Join(in.Key.RefColumns, ", "), named)
			by = append(by, obj{
				{"schema", in.Schema}, {"table", in.Table}, {"name", in.Key.Name},
				{"columns", in.Key.Columns}, {"refColumns", in.Key.RefColumns},
			})
		}
		if outgoing == nil {
			outgoing = []foreignKey{}
		}
		structured.set("foreignKeys", outgoing)
		structured.set("referencedBy", by)
	} else {
		message := apperr.From(fkErr).Message
		fmt.Fprintf(&text, "Foreign keys unavailable: %s\n", message)
		structured.set("foreignKeysError", message)
	}
	return okReply(text.String(), structured).withRows(len(columns)), nil
}

func searchObjects(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	pattern, err := requiredArg(args, "pattern")
	if err != nil {
		return nil, err
	}
	limit, err := intArg(args, "limit", defaultMatches, maxMatches)
	if err != nil {
		return nil, err
	}
	info.detail = model.Str(pattern)
	var matches []objectMatch
	err = s.run(p, kindRead, c, func(ctx context.Context, session drivers.Session) error {
		var err error
		matches, err = search(ctx, session, pattern, int(limit))
		return err
	})
	if err != nil {
		return nil, dbError(err, nil)
	}
	if matches == nil {
		matches = []objectMatch{}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s for \"%s\":\n", plural(len(matches), "match"), pattern)
	for _, m := range matches {
		table := m.Table
		if m.Schema != nil {
			table = *m.Schema + "." + m.Table
		}
		if m.Column != nil {
			ty := ""
			if m.ColumnType != nil {
				ty = " " + *m.ColumnType
			}
			fmt.Fprintf(&text, "- column %s.%s%s (%s)\n", table, *m.Column, ty, m.Kind)
		} else {
			fmt.Fprintf(&text, "- %s (%s)\n", table, m.Kind)
		}
	}
	if len(matches) >= int(limit) {
		text.WriteString("More may exist; use a longer pattern or raise limit.\n")
	}
	return okReply(text.String(), obj{{"matches", matches}}).withRows(len(matches)), nil
}

// checkedSQL is the text to send after the checks of query (read) or
// execute.
func checkedSQL(p model.ConnectionProfile, sql string, write bool) (string, error) {
	refusal := func(why error) error {
		switch {
		case write:
			return why
		case p.AiAccess == accessRead:
			return fmt.Errorf("%s %s", why, readOnlyText)
		}
		return fmt.Errorf("%s query runs read statements only; use execute for changes.", why)
	}
	if p.Engine == model.Redis {
		if err := checkRedis(sql, write); err != nil {
			return "", refusal(err)
		}
		return strings.TrimSpace(sql), nil
	}
	if p.Engine == model.MongoDB {
		if err := checkMongo(sql, write); err != nil {
			return "", refusal(err)
		}
		return strings.TrimSpace(sql), nil
	}
	stmt, err := oneStatement(sql, p.Engine)
	if err != nil {
		return "", err
	}
	if write {
		if err := checkWrite(stmt, p.Engine); err != nil {
			return "", err
		}
	} else if err := checkRead(stmt, p.Engine); err != nil {
		return "", refusal(err)
	}
	return stmt.sql, nil
}

func render(res *model.ExecResult, maxRowsArg int, write bool) *reply {
	var text strings.Builder
	structured := obj{}
	count := 0
	if res.RowsAffected != nil {
		count = int(*res.RowsAffected)
	}
	if res.Columns != nil {
		table, kept := table(res.Columns, res.Rows, textCap-2_000)
		text.WriteString(table)
		omitted := len(res.Rows) - len(kept)
		shown := len(kept)
		switch {
		case omitted > 0:
			fmt.Fprintf(&text, "Showing %d of %s fetched; %s omitted to keep the reply short. Narrow the query (fewer columns, a WHERE clause) to see the rest.\n",
				shown, plural(len(res.Rows), "row"), plural(omitted, "row"))
		case res.Truncated:
			fmt.Fprintf(&text, "%s shown; more rows exist (max_rows %d). Narrow the query, aggregate, or raise max_rows (at most %d).\n",
				plural(shown, "row"), maxRowsArg, maxRows)
		default:
			fmt.Fprintf(&text, "%s (%d ms).\n", plural(shown, "row"), res.ElapsedMs)
		}
		if !write || res.RowsAffected == nil {
			count = shown
		}
		columns := make([]obj, len(res.Columns))
		for i, col := range res.Columns {
			columns[i] = obj{{"name", col.Name}, {"type", col.TypeName}}
		}
		structured.set("columns", columns)
		structured.set("rowCount", shown)
		structured.set("truncated", res.Truncated || omitted > 0)
		structured.set("rows", kept)
	} else {
		if res.RowsAffected != nil {
			fmt.Fprintf(&text, "%s affected (%d ms).\n", plural(int(*res.RowsAffected), "row"), res.ElapsedMs)
		} else {
			fmt.Fprintf(&text, "Done (%d ms).\n", res.ElapsedMs)
		}
		structured.set("columns", []obj{})
		structured.set("rows", [][]*string{})
		structured.set("rowCount", 0)
		structured.set("truncated", false)
	}
	if res.RowsAffected != nil && res.Columns != nil {
		fmt.Fprintf(&text, "%s affected.\n", plural(int(*res.RowsAffected), "row"))
	}
	notices := make([]string, len(res.Notices))
	if len(res.Notices) > 0 {
		text.WriteString("Notices:\n")
		for i, n := range res.Notices {
			notices[i] = cutValue(n)
			fmt.Fprintf(&text, "- %s\n", notices[i])
		}
	}
	structured.set("elapsedMs", res.ElapsedMs)
	if write {
		structured.set("rowsAffected", res.RowsAffected)
	}
	structured.set("notices", notices)
	return okReply(text.String(), structured).withRows(count)
}

func queryTool(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	sql, err := requiredArg(args, "sql")
	if err != nil {
		return nil, err
	}
	info.detail = model.Str(sql)
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	limit, err := intArg(args, "max_rows", defaultRows, maxRows)
	if err != nil {
		return nil, err
	}
	send, err := checkedSQL(p, sql, false)
	if err != nil {
		return nil, err
	}
	var res *model.ExecResult
	err = s.run(p, kindRead, c, func(ctx context.Context, session drivers.Session) error {
		var err error
		res, err = session.Execute(ctx, model.ExecRequest{SQL: send, MaxRows: int(limit)})
		return err
	})
	if err != nil {
		return nil, dbError(err, &send)
	}
	return render(res, int(limit), false), nil
}

func explainTool(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	sql, err := requiredArg(args, "sql")
	if err != nil {
		return nil, err
	}
	info.detail = model.Str(sql)
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	var send string
	if p.Engine == model.Redis || p.Engine == model.MongoDB {
		send = strings.TrimSpace(sql)
	} else {
		stmt, err := oneStatement(sql, p.Engine)
		if err != nil {
			return nil, err
		}
		if err := checkExplain(stmt); err != nil {
			return nil, err
		}
		send = stmt.sql
	}
	var plan string
	err = s.run(p, kindExplain, c, func(ctx context.Context, session drivers.Session) error {
		var err error
		plan, err = explainPlan(ctx, session, send)
		return err
	})
	if err != nil {
		text := errorText(err, &send)
		if p.Engine == model.Oracle && strings.Contains(send, ":") {
			text += "\nIf the statement has :name placeholders, write literal values in their place for explain."
		}
		return nil, toolError(text)
	}
	text := plan
	if len(text) > textCap {
		text = fmt.Sprintf("%s\n… (plan cut; %d chars in all)", firstChars(plan, textCap), utf8.RuneCountInString(plan))
	}
	return okReply(text, obj{{"plan", text}}).withRows(countLines(plan)), nil
}

// countLines counts lines as Rust's str::lines: a final newline does not
// start another line.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func executeTool(s *server, args map[string]any, c *callCancel, info *callInfo) (*reply, error) {
	sql, err := requiredArg(args, "sql")
	if err != nil {
		return nil, err
	}
	info.detail = model.Str(sql)
	key, err := requiredArg(args, "connection")
	if err != nil {
		return nil, err
	}
	p, err := resolve(s, key, info)
	if err != nil {
		return nil, err
	}
	if p.AiAccess != accessWrite {
		return nil, fmt.Errorf("%s Use query for read statements.", readOnlyText)
	}
	limit, err := intArg(args, "max_rows", defaultRows, maxRows)
	if err != nil {
		return nil, err
	}
	send, err := checkedSQL(p, sql, true)
	if err != nil {
		return nil, err
	}
	var res *model.ExecResult
	err = s.run(p, kindWrite, c, func(ctx context.Context, session drivers.Session) error {
		var err error
		res, err = session.Execute(ctx, model.ExecRequest{SQL: send, MaxRows: int(limit)})
		return err
	})
	if err != nil {
		return nil, dbError(err, &send)
	}
	return render(res, int(limit), true), nil
}
