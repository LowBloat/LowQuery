package mcp

// Catalog queries for agents, per engine: finding tables and columns by
// name, foreign keys of a table and execution plans.
//
// Everything runs through Session.Execute, which has no bind parameters, so
// every value that comes from the agent is embedded as a literal built by
// literal for the engine's dialect. Nothing here writes: the queries only
// read the catalogs, and explain asks for the plan without running the
// statement. The server runs these functions on its read-only sessions, so
// they also work inside a read-only transaction (see explain for Oracle and
// SQL Server).

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/clickhouse"
	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/drivers/oracle"
	"github.com/LowBloat/LowQuery/internal/model"
)

// objectMatch is a table, view or column whose name matches a search.
type objectMatch struct {
	Schema *string `json:"schema"`
	Table  string  `json:"table"`
	// "table", "view", "materialized view"... as the engine names it.
	Kind string `json:"kind"`
	// Set when the match is a column of Table.
	Column     *string `json:"column"`
	ColumnType *string `json:"columnType"`
}

// foreignKey is a foreign key from a table to another table.
type foreignKey struct {
	Name       *string  `json:"name"`
	Columns    []string `json:"columns"`
	RefSchema  *string  `json:"refSchema"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
}

// incomingKey is a foreign key that references the table, with the schema
// and table that declare it.
type incomingKey struct {
	Schema *string
	Table  string
	Key    foreignKey
}

const (
	// maxPattern is the longest search pattern accepted.
	maxPattern = 128
	// esc is the LIKE escape character: not special in any dialect's string
	// literals.
	esc = '!'
	// fkRows: rows read for the foreign keys of one table.
	fkRows = 10_000
	// planRows: plan lines read.
	planRows = 5_000
	// Redis: keys examined per SCAN call and SCAN calls per search.
	scanCount  = 1_000
	scanRounds = 200
)

// oracleSystemOwners are the owners of Oracle-supplied objects, for servers
// before 12c (no ALL_USERS.ORACLE_MAINTAINED).
var oracleSystemOwners = []string{
	"ANONYMOUS",
	"APEX_PUBLIC_USER",
	"APPQOSSYS",
	"AUDSYS",
	"CTXSYS",
	"DBSNMP",
	"DIP",
	"DVSYS",
	"EXFSYS",
	"FLOWS_FILES",
	"GSMADMIN_INTERNAL",
	"LBACSYS",
	"MDDATA",
	"MDSYS",
	"MGMT_VIEW",
	"OJVMSYS",
	"OLAPSYS",
	"ORACLE_OCM",
	"ORDDATA",
	"ORDPLUGINS",
	"ORDSYS",
	"OUTLN",
	"OWBSYS",
	"SI_INFORMTN_SCHEMA",
	"SPATIAL_CSW_ADMIN_USR",
	"SPATIAL_WFS_ADMIN_USR",
	"SYS",
	"SYSMAN",
	"SYSTEM",
	"WMSYS",
	"XDB",
	"XS$NULL",
}

// ---------------------------------------------------------------------------
// Public API (of the package)

// search finds tables, views and columns whose name contains pattern (case
// insensitive), across the schemas the user can see, at most limit. Table
// matches come first, then column matches; within each, exact names, then
// prefixes, then the current schema. System schemas are left out.
func search(ctx context.Context, s drivers.Session, pattern string, limit int) ([]objectMatch, error) {
	pattern, err := normalizePattern(pattern)
	if err != nil {
		return nil, err
	}
	limit = max(limit, 1)
	current := s.CurrentSchema()
	var found []objectMatch
	switch engine := s.Engine(); engine {
	case model.Redis:
		return redisSearch(ctx, s, pattern, limit)
	case model.Cassandra:
		if found, err = cassandraSearch(ctx, s, pattern); err != nil {
			return nil, err
		}
	case model.MongoDB:
		if found, err = mongoSearch(ctx, s, pattern); err != nil {
			return nil, err
		}
	case model.ClickHouse:
		tables, columns := clickhouseSearchSQL(pattern, current)
		t, err := query(ctx, s, tables, limit)
		if err != nil {
			return nil, err
		}
		c, err := query(ctx, s, columns, limit)
		if err != nil {
			return nil, err
		}
		found = append(tablesOf(t), columnsOf(c)...)
	case model.SQLite:
		if found, err = sqliteSearch(ctx, s, pattern, limit); err != nil {
			return nil, err
		}
	case model.Oracle:
		tables, columns, err := oracleSearchSQL(pattern, current, true)
		if err != nil {
			return nil, err
		}
		t, err := query(ctx, s, tables, limit)
		if err != nil {
			// ORACLE_MAINTAINED is missing before 12c.
			if apperr.From(err).Code != "ORA-00904" {
				return nil, err
			}
			if tables, columns, err = oracleSearchSQL(pattern, current, false); err != nil {
				return nil, err
			}
			if t, err = query(ctx, s, tables, limit); err != nil {
				return nil, err
			}
		}
		c, err := query(ctx, s, columns, limit)
		if err != nil {
			return nil, err
		}
		found = append(tablesOf(t), columnsOf(c)...)
	default:
		tables, columns, err := searchSQL(catalogDialect(engine), pattern, current)
		if err != nil {
			return nil, err
		}
		t, err := query(ctx, s, tables, limit)
		if err != nil {
			return nil, err
		}
		c, err := query(ctx, s, columns, limit)
		if err != nil {
			return nil, err
		}
		found = append(tablesOf(t), columnsOf(c)...)
	}
	rankMatches(found, pattern, current)
	if len(found) > limit {
		found = found[:limit]
	}
	return found, nil
}

// foreignKeys returns the foreign keys declared on table (outgoing) and
// those referencing it (incoming, with the schema and table that declares
// them). schema defaults to the session's current schema; names are exact.
func foreignKeys(ctx context.Context, s drivers.Session, schema *string, table string) ([]foreignKey, []incomingKey, error) {
	engine := s.Engine()
	// Neither Redis, CQL, MongoDB nor ClickHouse has foreign keys.
	if engine == model.Redis || engine == model.Cassandra || engine == model.MongoDB || engine == model.ClickHouse {
		return []foreignKey{}, []incomingKey{}, nil
	}
	if table == "" {
		return nil, nil, apperr.New(apperr.Invalid, "Give the name of the table.")
	}
	var sc string
	switch {
	case schema != nil && *schema != "":
		sc = *schema
	case s.CurrentSchema() != nil:
		sc = *s.CurrentSchema()
	default:
		return nil, nil, apperr.New(apperr.Invalid, "Give the schema of the table.")
	}
	if engine == model.SQLite {
		return sqliteForeignKeys(ctx, s, sc, table)
	}
	sql, err := fkSQL(catalogDialect(engine), sc, table)
	if err != nil {
		return nil, nil, err
	}
	r, err := query(ctx, s, sql, fkRows)
	if err != nil {
		return nil, nil, err
	}
	out, in := groupForeignKeys(r)
	return out, in, nil
}

// explainPlan returns the engine's execution plan for sql, as text, without
// running it. Only queries and DML can be explained.
func explainPlan(ctx context.Context, s drivers.Session, sql string) (string, error) {
	engine := s.Engine()
	if engine == model.Redis {
		return "", apperr.New(apperr.Invalid, "Redis has no execution plans: each command runs as it is.")
	}
	if engine == model.MongoDB {
		return mongoExplain(ctx, s, sql)
	}
	if engine == model.Cassandra {
		return "", apperr.New(apperr.Invalid, "CQL has no EXPLAIN: Cassandra does not report execution plans. Filter on the partition key (and clustering columns in order) so the query reads one partition.")
	}
	if err := checkText(sql); err != nil {
		return "", err
	}
	if engine == model.Oracle {
		sql = oracle.PrepareSQL(sql)
	} else {
		sql = stripTerminator(sql)
	}
	if err := checkExplainable(engine, sql); err != nil {
		return "", err
	}
	switch engine {
	case model.Postgres:
		const prefix = "EXPLAIN (FORMAT TEXT) "
		r, err := query(ctx, s, prefix+sql, planRows)
		if err != nil {
			return "", shifted(err, prefix)
		}
		return lines(r, 0), nil
	case model.MySQL, model.MariaDB:
		return mysqlExplain(ctx, s, sql)
	case model.Oracle:
		return oracleExplain(ctx, s, sql)
	case model.SQLServer:
		return sqlserverExplain(ctx, s, sql)
	case model.SQLite:
		const prefix = "EXPLAIN QUERY PLAN "
		r, err := query(ctx, s, prefix+sql, planRows)
		if err != nil {
			return "", shifted(err, prefix)
		}
		rows := make([]planRow, 0, len(r.Rows))
		for _, row := range r.Rows {
			num := func(i int) int64 {
				n, _ := strconv.ParseInt(cellText(row, i), 10, 64)
				return n
			}
			rows = append(rows, planRow{num(0), num(1), cellText(row, 3)})
		}
		return sqlitePlanTree(rows), nil
	case model.ClickHouse:
		// indexes = 1 adds how many parts and granules each index leaves to
		// read.
		const prefix = "EXPLAIN indexes = 1 "
		r, err := query(ctx, s, prefix+sql, planRows)
		if err != nil {
			return "", shifted(err, prefix)
		}
		return lines(r, 0), nil
	}
	return "", apperr.Internalf("No execution plans for %s.", engine)
}

// ---------------------------------------------------------------------------
// Literals

// litDialect says how string literals are written.
type litDialect int

const (
	lPostgres litDialect = iota
	lOracle
	lMysql
	lSQLServer
	lSqlite
)

func catalogDialect(engine model.Engine) litDialect {
	switch engine {
	case model.Postgres:
		return lPostgres
	case model.Oracle:
		return lOracle
	case model.MySQL, model.MariaDB:
		return lMysql
	case model.SQLServer:
		return lSQLServer
	}
	// CQL strings are quoted like SQLite's: '..' with '' inside, no
	// backslash escapes. Redis, Cassandra and ClickHouse never reach the SQL
	// builders.
	return lSqlite
}

func checkText(s string) error {
	if strings.ContainsRune(s, 0) {
		return apperr.New(apperr.Invalid, "The text contains a NUL character.")
	}
	return nil
}

// literal writes s as a string literal that means exactly s whatever the
// session settings: PostgreSQL uses E'...' when there are backslashes (immune
// to standard_conforming_strings), MySQL a hex literal (immune to
// NO_BACKSLASH_ESCAPES and the connection charset), SQL Server N'...'.
func literal(d litDialect, s string) (string, error) {
	if err := checkText(s); err != nil {
		return "", err
	}
	doubled := strings.ReplaceAll(s, "'", "''")
	switch d {
	case lPostgres:
		if strings.Contains(s, `\`) {
			return "E'" + strings.ReplaceAll(doubled, `\`, `\\`) + "'", nil
		}
		return "'" + doubled + "'", nil
	case lSQLServer:
		return "N'" + doubled + "'", nil
	case lMysql:
		return fmt.Sprintf("_utf8mb4 X'%X'", []byte(s)), nil
	}
	return "'" + doubled + "'", nil
}

// likeEscape escapes the LIKE wildcards and the escape character with esc.
func likeEscape(d litDialect, s string) string {
	var b strings.Builder
	for _, c := range s {
		if c == esc || c == '%' || c == '_' || (d == lSQLServer && c == '[') {
			b.WriteRune(esc)
		}
		b.WriteRune(c)
	}
	return b.String()
}

// nameTest holds the case-insensitive name tests for one pattern: the
// filter (contains) and a rank (0 exact, 1 prefix, 2 contains).
type nameTest struct {
	exact, prefix, contains string
}

func newNameTest(d litDialect, pattern string) (*nameTest, error) {
	escaped := likeEscape(d, pattern)
	exact, err := literal(d, pattern)
	if err != nil {
		return nil, err
	}
	prefix, err := literal(d, escaped+"%")
	if err != nil {
		return nil, err
	}
	contains, err := literal(d, "%"+escaped+"%")
	if err != nil {
		return nil, err
	}
	return &nameTest{exact, prefix, contains}, nil
}

func (t *nameTest) filter(expr string) string {
	return fmt.Sprintf("LOWER(%s) LIKE LOWER(%s) ESCAPE '%c'", expr, t.contains, esc)
}

func (t *nameTest) rank(expr string) string {
	return fmt.Sprintf("CASE WHEN LOWER(%s) = LOWER(%s) THEN 0 "+
		"WHEN LOWER(%s) LIKE LOWER(%s) ESCAPE '%c' THEN 1 ELSE 2 END",
		expr, t.exact, expr, t.prefix, esc)
}

// schemaRank sorts the current schema first, when there is one.
func schemaRank(d litDialect, expr string, current *string) (string, error) {
	if current == nil {
		return "1", nil
	}
	l, err := literal(d, *current)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("CASE WHEN %s = %s THEN 0 ELSE 1 END", expr, l), nil
}

// normalizePattern trims the pattern and the % or * an agent may wrap it in
// ("contains" is implied).
func normalizePattern(pattern string) (string, error) {
	if err := checkText(pattern); err != nil {
		return "", err
	}
	p := strings.TrimSpace(pattern)
	p = strings.Trim(p, "%*")
	p = strings.TrimSpace(p)
	if p == "" {
		return "", apperr.New(apperr.Invalid, "Give a name or part of one to search for.")
	}
	if utf8.RuneCountInString(p) > maxPattern {
		return "", apperr.Newf(apperr.Invalid, "The search pattern is too long (at most %d characters).", maxPattern)
	}
	return p, nil
}

// ---------------------------------------------------------------------------
// Search SQL. Table queries return (schema, table, kind); column queries
// (schema, table, kind, column, type).

// searchSQL builds the table and column queries for PostgreSQL,
// MySQL/MariaDB and SQL Server.
func searchSQL(d litDialect, pattern string, current *string) (string, string, error) {
	t, err := newNameTest(d, pattern)
	if err != nil {
		return "", "", err
	}
	switch d {
	case lPostgres:
		from := "FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace"
		kind := "CASE c.relkind WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' " +
			"WHEN 'f' THEN 'foreign table' ELSE 'table' END"
		schemas := "c.relkind IN ('r', 'p', 'v', 'm', 'f') AND NOT c.relispartition " +
			"AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg!_%' ESCAPE '!'"
		inSchema, err := schemaRank(d, "n.nspname::text", current)
		if err != nil {
			return "", "", err
		}
		tables := fmt.Sprintf("SELECT n.nspname::text, c.relname::text, %s %s "+
			"WHERE %s AND %s ORDER BY %s, %s, 1, 2",
			kind, from, schemas, t.filter("c.relname::text"), t.rank("c.relname::text"), inSchema)
		columns := fmt.Sprintf("SELECT n.nspname::text, c.relname::text, %s, a.attname::text, "+
			"format_type(a.atttypid, a.atttypmod) "+
			"FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid "+
			"JOIN pg_namespace n ON n.oid = c.relnamespace "+
			"WHERE a.attnum > 0 AND NOT a.attisdropped AND %s AND %s "+
			"ORDER BY %s, %s, 1, 2, a.attnum",
			kind, schemas, t.filter("a.attname::text"), t.rank("a.attname::text"), inSchema)
		return tables, columns, nil
	case lMysql:
		kind := func(col string) string {
			return fmt.Sprintf("CASE %s WHEN 'VIEW' THEN 'view' WHEN 'SYSTEM VIEW' THEN 'view' "+
				"WHEN 'SEQUENCE' THEN 'sequence' ELSE 'table' END", col)
		}
		visible := func(col string) (string, error) {
			const system = "('mysql', 'information_schema', 'performance_schema', 'sys')"
			if current == nil {
				return fmt.Sprintf("%s NOT IN %s", col, system), nil
			}
			l, err := literal(d, *current)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("(%s = %s OR %s NOT IN %s)", col, l, col, system), nil
		}
		vt, err := visible("TABLE_SCHEMA")
		if err != nil {
			return "", "", err
		}
		rt, err := schemaRank(d, "TABLE_SCHEMA", current)
		if err != nil {
			return "", "", err
		}
		vc, err := visible("c.TABLE_SCHEMA")
		if err != nil {
			return "", "", err
		}
		rc, err := schemaRank(d, "c.TABLE_SCHEMA", current)
		if err != nil {
			return "", "", err
		}
		tables := fmt.Sprintf("SELECT TABLE_SCHEMA, TABLE_NAME, %s FROM information_schema.TABLES "+
			"WHERE %s AND %s ORDER BY %s, %s, TABLE_SCHEMA, TABLE_NAME",
			kind("TABLE_TYPE"), vt, t.filter("TABLE_NAME"), t.rank("TABLE_NAME"), rt)
		columns := fmt.Sprintf("SELECT c.TABLE_SCHEMA, c.TABLE_NAME, %s, c.COLUMN_NAME, c.COLUMN_TYPE "+
			"FROM information_schema.COLUMNS c JOIN information_schema.TABLES t "+
			"ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME "+
			"WHERE %s AND %s "+
			"ORDER BY %s, %s, c.TABLE_SCHEMA, c.TABLE_NAME, c.ORDINAL_POSITION",
			kind("t.TABLE_TYPE"), vc, t.filter("c.COLUMN_NAME"), t.rank("c.COLUMN_NAME"), rc)
		return tables, columns, nil
	case lSQLServer:
		const base = "FROM sys.objects o JOIN sys.schemas s ON s.schema_id = o.schema_id"
		const kind = "CASE o.type WHEN 'V' THEN 'view' ELSE 'table' END"
		const user = "o.type IN ('U', 'V') AND o.is_ms_shipped = 0"
		inSchema, err := schemaRank(d, "s.name", current)
		if err != nil {
			return "", "", err
		}
		tables := fmt.Sprintf("SELECT s.name, o.name, %s %s WHERE %s AND %s "+
			"ORDER BY %s, %s, s.name, o.name",
			kind, base, user, t.filter("o.name"), t.rank("o.name"), inSchema)
		columns := fmt.Sprintf("SELECT s.name, o.name, %s, c.name, %s "+
			"%s JOIN sys.columns c ON c.object_id = o.object_id "+
			"JOIN sys.types t ON t.user_type_id = c.user_type_id "+
			"WHERE %s AND %s ORDER BY %s, %s, s.name, o.name, c.column_id",
			kind, sqlserverType, base, user, t.filter("c.name"), t.rank("c.name"), inSchema)
		return tables, columns, nil
	}
	return "", "", apperr.Internalf("Use the engine's own search.")
}

// sqlserverType is the column type as in DDL (nvarchar(40), decimal(10,2)).
const sqlserverType = "CASE WHEN t.is_user_defined = 1 THEN t.name " +
	"WHEN t.name IN ('varchar', 'char', 'varbinary', 'binary') " +
	"THEN t.name + '(' + CASE WHEN c.max_length = -1 THEN 'max' " +
	"ELSE CAST(c.max_length AS varchar(10)) END + ')' " +
	"WHEN t.name IN ('nvarchar', 'nchar') " +
	"THEN t.name + '(' + CASE WHEN c.max_length = -1 THEN 'max' " +
	"ELSE CAST(c.max_length / 2 AS varchar(10)) END + ')' " +
	"WHEN t.name IN ('decimal', 'numeric') " +
	"THEN t.name + '(' + CAST(c.precision AS varchar(10)) + ',' " +
	"+ CAST(c.scale AS varchar(10)) + ')' " +
	"WHEN t.name IN ('datetime2', 'time', 'datetimeoffset') " +
	"THEN t.name + '(' + CAST(c.scale AS varchar(10)) + ')' " +
	"ELSE t.name END"

// oracleSearchSQL builds the Oracle table and column queries. modern
// filters Oracle-maintained owners through ALL_USERS.ORACLE_MAINTAINED (12c
// on); otherwise a fixed list is used.
func oracleSearchSQL(pattern string, current *string, modern bool) (string, string, error) {
	d := lOracle
	t, err := newNameTest(d, pattern)
	if err != nil {
		return "", "", err
	}
	const objects = "with objs as (" +
		"select t.owner, t.table_name name, 'table' kind from all_tables t " +
		"where t.nested = 'NO' and t.secondary = 'N' and t.dropped = 'NO' " +
		"and (t.iot_type is null or t.iot_type = 'IOT') " +
		"and not exists (select 1 from all_mviews m " +
		"where m.owner = t.owner and m.mview_name = t.table_name) " +
		"union all select v.owner, v.view_name, 'view' from all_views v " +
		"union all select m.owner, m.mview_name, 'materialized view' from all_mviews m)"
	var system string
	if modern {
		system = "o.owner not in (select username from all_users where oracle_maintained = 'Y')"
	} else {
		list := make([]string, len(oracleSystemOwners))
		for i, o := range oracleSystemOwners {
			list[i] = "'" + o + "'"
		}
		system = fmt.Sprintf("o.owner not in (%s) and o.owner not like 'APEX!_%%' escape '!'",
			strings.Join(list, ", "))
	}
	visible := system
	if current != nil {
		l, err := literal(d, *current)
		if err != nil {
			return "", "", err
		}
		visible = fmt.Sprintf("(o.owner = %s or %s)", l, system)
	}
	inSchema, err := schemaRank(d, "o.owner", current)
	if err != nil {
		return "", "", err
	}
	const ty = "case " +
		"when c.data_type in ('VARCHAR2','NVARCHAR2','CHAR','NCHAR','RAW') " +
		"then c.data_type || '(' || case when c.char_length > 0 then c.char_length else c.data_length end || ')' " +
		"when c.data_type = 'NUMBER' and c.data_precision is not null " +
		"then 'NUMBER(' || c.data_precision || " +
		"case when c.data_scale > 0 then ',' || c.data_scale end || ')' " +
		"else c.data_type end"
	tables := fmt.Sprintf("%s select o.owner, o.name, o.kind from objs o "+
		"where %s and %s and o.name not like 'BIN$%%' "+
		"order by %s, %s, o.owner, o.name",
		objects, visible, t.filter("o.name"), t.rank("o.name"), inSchema)
	columns := fmt.Sprintf("%s select o.owner, o.name, o.kind, c.column_name, %s "+
		"from all_tab_columns c join objs o on o.owner = c.owner and o.name = c.table_name "+
		"where %s and %s and o.name not like 'BIN$%%' "+
		"order by %s, %s, o.owner, o.name, c.column_id",
		objects, ty, visible, t.filter("c.column_name"), t.rank("c.column_name"), inSchema)
	return tables, columns, nil
}

// sqliteIdent is a SQLite double-quoted identifier.
func sqliteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// sqliteSearchSQL builds the SQLite table and column queries for one
// attached schema.
func sqliteSearchSQL(schema, pattern string) (string, string, error) {
	d := lSqlite
	t, err := newNameTest(d, pattern)
	if err != nil {
		return "", "", err
	}
	s, err := literal(d, schema)
	if err != nil {
		return "", "", err
	}
	master := sqliteIdent(schema) + ".sqlite_schema"
	const user = "m.type IN ('table', 'view') AND m.name NOT LIKE 'sqlite!_%' ESCAPE '!'"
	tables := fmt.Sprintf("SELECT %s, m.name, m.type FROM %s m WHERE %s AND %s ORDER BY %s, m.name",
		s, master, user, t.filter("m.name"), t.rank("m.name"))
	columns := fmt.Sprintf("SELECT %s, m.name, m.type, p.name, p.type FROM %s m "+
		"JOIN pragma_table_info(m.name, %s) p WHERE %s AND %s "+
		"ORDER BY %s, m.name, p.cid",
		s, master, s, user, t.filter("p.name"), t.rank("p.name"))
	return tables, columns, nil
}

func sqliteSearch(ctx context.Context, s drivers.Session, pattern string, limit int) ([]objectMatch, error) {
	schemas, err := s.ListSchemas(ctx)
	if err != nil {
		return nil, err
	}
	tables := []objectMatch{}
	columns := []objectMatch{}
	for _, schema := range schemas {
		t, c, err := sqliteSearchSQL(schema, pattern)
		if err != nil {
			return nil, err
		}
		rt, err := query(ctx, s, t, limit)
		if err != nil {
			return nil, err
		}
		tables = append(tables, tablesOf(rt)...)
		rc, err := query(ctx, s, c, limit)
		if err != nil {
			return nil, err
		}
		columns = append(columns, columnsOf(rc)...)
	}
	return append(tables, columns...), nil
}

// clickhouseSearchSQL builds the ClickHouse table and column queries. The
// tables a materialized view keeps its rows in (.inner...) are left out, as
// in the tree.
func clickhouseSearchSQL(pattern string, current *string) (string, string) {
	p := "lowerUTF8(" + clickhouse.QuoteText(pattern) + ")"
	system := make([]string, len(clickhouse.SystemDatabases))
	for i, name := range clickhouse.SystemDatabases {
		system[i] = clickhouse.QuoteText(name)
	}
	const kind = "multiIf(t.engine LIKE '%MaterializedView', 'materialized view', t.engine LIKE '%View', 'view', " +
		"t.engine = 'Dictionary', 'dictionary', 'table')"
	visible := "t.database NOT IN (" + strings.Join(system, ", ") + ") AND NOT startsWith(t.name, '.inner')"
	inSchema := "1"
	if current != nil {
		l := clickhouse.QuoteText(*current)
		visible = "(t.database = " + l + " OR t.database NOT IN (" + strings.Join(system, ", ") + ")) AND NOT startsWith(t.name, '.inner')"
		inSchema = "t.database != " + l
	}
	filter := func(name string) string { return "position(lowerUTF8(" + name + "), " + p + ") > 0" }
	rank := func(name string) string {
		return "multiIf(lowerUTF8(" + name + ") = " + p + ", 0, startsWith(lowerUTF8(" + name + "), " + p + "), 1, 2)"
	}
	tables := fmt.Sprintf("SELECT t.database, t.name, %s FROM system.tables AS t WHERE %s AND %s ORDER BY %s, %s, t.database, t.name",
		kind, visible, filter("t.name"), rank("t.name"), inSchema)
	columns := fmt.Sprintf("SELECT t.database, t.name, %s, c.name, c.type FROM system.columns AS c "+
		"INNER JOIN system.tables AS t ON t.database = c.database AND t.name = c.table "+
		"WHERE %s AND %s ORDER BY %s, %s, t.database, t.name, c.position",
		kind, visible, filter("c.name"), rank("c.name"), inSchema)
	return tables, columns
}

// ---------------------------------------------------------------------------
// Cassandra

// cassandraSystem are the keyspaces of the server itself, left out of
// searches.
var cassandraSystem = []string{
	"system",
	"system_schema",
	"system_auth",
	"system_distributed",
	"system_traces",
	"system_views",
	"system_virtual_schema",
}

// cassandraRows: rows read from one system_schema table for one keyspace.
const cassandraRows = 100_000

// cassandraKeyspace is what system_schema holds about one keyspace.
type cassandraKeyspace struct {
	tables, views, types []string
	// (table or view, column, CQL type)
	columns [][3]string
}

// cassandraMatches returns the matches of pattern in one keyspace: tables,
// materialized views and types by name, columns by name. system_schema
// tables only filter on their partition key, so the contains test happens
// here.
func cassandraMatches(keyspace string, k *cassandraKeyspace, pattern string) []objectMatch {
	p := strings.ToLower(pattern)
	hit := func(name string) bool { return strings.Contains(strings.ToLower(name), p) }
	out := []objectMatch{}
	add := func(names []string, kind string) {
		for _, n := range names {
			if hit(n) {
				out = append(out, objectMatch{Schema: model.Str(keyspace), Table: n, Kind: kind})
			}
		}
	}
	add(k.tables, "table")
	add(k.views, "materialized view")
	add(k.types, "type")
	for _, c := range k.columns {
		relation, column, ty := c[0], c[1], c[2]
		if hit(column) {
			kind := "table"
			if slices.Contains(k.views, relation) {
				kind = "materialized view"
			}
			out = append(out, objectMatch{
				Schema:     model.Str(keyspace),
				Table:      relation,
				Kind:       kind,
				Column:     model.Str(column),
				ColumnType: model.Str(ty),
			})
		}
	}
	return out
}

func cassandraSearch(ctx context.Context, s drivers.Session, pattern string) ([]objectMatch, error) {
	keyspaces, err := s.ListSchemas(ctx)
	if err != nil {
		return nil, err
	}
	found := []objectMatch{}
	for _, keyspace := range keyspaces {
		if slices.Contains(cassandraSystem, keyspace) {
			continue
		}
		ks, err := literal(lSqlite, keyspace)
		if err != nil {
			return nil, err
		}
		names := func(sql string) ([]string, error) {
			r, err := query(ctx, s, sql, cassandraRows)
			if err != nil {
				return nil, err
			}
			out := make([]string, len(r.Rows))
			for i, row := range r.Rows {
				out[i] = cellText(row, 0)
			}
			return out, nil
		}
		var k cassandraKeyspace
		if k.tables, err = names("SELECT table_name FROM system_schema.tables WHERE keyspace_name = " + ks); err != nil {
			return nil, err
		}
		if k.views, err = names("SELECT view_name FROM system_schema.views WHERE keyspace_name = " + ks); err != nil {
			return nil, err
		}
		if k.types, err = names("SELECT type_name FROM system_schema.types WHERE keyspace_name = " + ks); err != nil {
			return nil, err
		}
		r, err := query(ctx, s, "SELECT table_name, column_name, type FROM system_schema.columns "+
			"WHERE keyspace_name = "+ks, cassandraRows)
		if err != nil {
			return nil, err
		}
		for _, row := range r.Rows {
			k.columns = append(k.columns, [3]string{cellText(row, 0), cellText(row, 1), cellText(row, 2)})
		}
		found = append(found, cassandraMatches(keyspace, &k, pattern)...)
	}
	return found, nil
}

func tablesOf(r *model.ExecResult) []objectMatch {
	out := make([]objectMatch, 0, len(r.Rows))
	for _, row := range r.Rows {
		out = append(out, objectMatch{
			Schema: cellPtr(row, 0),
			Table:  cellText(row, 1),
			Kind:   cellText(row, 2),
		})
	}
	return out
}

func columnsOf(r *model.ExecResult) []objectMatch {
	out := make([]objectMatch, 0, len(r.Rows))
	for _, row := range r.Rows {
		out = append(out, objectMatch{
			Schema:     cellPtr(row, 0),
			Table:      cellText(row, 1),
			Kind:       cellText(row, 2),
			Column:     model.Str(cellText(row, 3)),
			ColumnType: cellPtr(row, 4),
		})
	}
	return out
}

// rankMatches sorts tables before columns; then exact names, prefixes, the
// rest; then the current schema first. Stable, so the engine's order stays
// within ties.
func rankMatches(found []objectMatch, pattern string, current *string) {
	p := strings.ToLower(pattern)
	type key struct {
		column    bool
		quality   int
		elsewhere bool
	}
	keyOf := func(m objectMatch) key {
		name := m.Table
		if m.Column != nil {
			name = *m.Column
		}
		name = strings.ToLower(name)
		quality := 2
		if name == p {
			quality = 0
		} else if strings.HasPrefix(name, p) {
			quality = 1
		}
		elsewhere := current != nil && (m.Schema == nil || *m.Schema != *current)
		return key{m.Column != nil, quality, elsewhere}
	}
	keys := make([]key, len(found))
	for i, m := range found {
		keys[i] = keyOf(m)
	}
	idx := make([]int, len(found))
	for i := range idx {
		idx[i] = i
	}
	less := func(a, b key) bool {
		if a.column != b.column {
			return !a.column
		}
		if a.quality != b.quality {
			return a.quality < b.quality
		}
		return !a.elsewhere && b.elsewhere
	}
	sort.SliceStable(idx, func(i, j int) bool { return less(keys[idx[i]], keys[idx[j]]) })
	sorted := make([]objectMatch, len(found))
	for i, j := range idx {
		sorted[i] = found[j]
	}
	copy(found, sorted)
}

// ---------------------------------------------------------------------------
// Redis

// redisGlob is the glob for keys containing pattern, ASCII letters in either
// case.
func redisGlob(pattern string) string {
	var g strings.Builder
	g.WriteString("*")
	for _, c := range pattern {
		switch {
		case c == '*' || c == '?' || c == '[' || c == ']' || c == '\\':
			g.WriteRune('\\')
			g.WriteRune(c)
		case c < 0x80 && isASCIIAlpha(byte(c)):
			g.WriteRune('[')
			g.WriteRune(unicode.ToLower(c))
			g.WriteRune(unicode.ToUpper(c))
			g.WriteRune(']')
		default:
			g.WriteRune(c)
		}
	}
	g.WriteString("*")
	return g.String()
}

// redisQuote writes one argument for the Redis command line parser
// (redis-cli rules).
func redisQuote(arg string) string {
	var out strings.Builder
	out.WriteString(`"`)
	for _, c := range arg {
		switch {
		case c == '\\':
			out.WriteString(`\\`)
		case c == '"':
			out.WriteString(`\"`)
		case c < 0x80 && isASCIIControl(byte(c)):
			fmt.Fprintf(&out, `\x%02x`, c)
		default:
			out.WriteRune(c)
		}
	}
	out.WriteString(`"`)
	return out.String()
}

// nextCursor reads the cursor in the driver's "Next cursor: N" notice.
func nextCursor(notices []string) (string, bool) {
	for _, n := range notices {
		rest, ok := strings.CutPrefix(n, "Next cursor: ")
		if !ok {
			continue
		}
		end := 0
		for end < len(rest) && isASCIIDigit(rest[end]) {
			end++
		}
		if end > 0 {
			return rest[:end], true
		}
	}
	return "", false
}

func redisSearch(ctx context.Context, s drivers.Session, pattern string, limit int) ([]objectMatch, error) {
	if s.TxState().InTransaction {
		return nil, apperr.New(apperr.Invalid, "Finish the transaction with EXEC or DISCARD first.")
	}
	glob := redisQuote(redisGlob(pattern))
	keys := []string{}
	cursor := "0"
	for range scanRounds {
		r, err := query(ctx, s, fmt.Sprintf("SCAN %s MATCH %s COUNT %d", cursor, glob, scanCount), 0)
		if err != nil {
			return nil, err
		}
		for _, row := range r.Rows {
			keys = append(keys, cellText(row, 1))
		}
		next, ok := nextCursor(r.Notices)
		if !ok {
			return nil, apperr.Internalf("Unexpected SCAN reply.")
		}
		cursor = next
		if cursor == "0" || len(keys) >= limit {
			break
		}
	}
	// The exact key first, even when the scan stopped before reaching it.
	if !slices.Contains(keys, pattern) {
		r, err := query(ctx, s, "EXISTS "+redisQuote(pattern), 0)
		if err != nil {
			return nil, err
		}
		if len(r.Rows) > 0 && cellText(r.Rows[0], 0) == "1" {
			keys = append(keys, pattern)
		}
	}
	sort.Strings(keys)
	keys = slices.Compact(keys)
	schema := s.CurrentSchema()
	found := make([]objectMatch, 0, len(keys))
	for _, k := range keys {
		found = append(found, objectMatch{Schema: schema, Table: k, Kind: "key"})
	}
	rankMatches(found, pattern, nil)
	if len(found) > limit {
		found = found[:limit]
	}
	return found, nil
}

// ---------------------------------------------------------------------------
// Foreign keys. Rows: direction ('out'/'in'), constraint, schema, table,
// referenced schema, referenced table, position, column, referenced column;
// sorted so each constraint's rows are together, outgoing first.

func fkSQL(d litDialect, schema, table string) (string, error) {
	s, err := literal(d, schema)
	if err != nil {
		return "", err
	}
	t, err := literal(d, table)
	if err != nil {
		return "", err
	}
	switch d {
	case lPostgres:
		return fmt.Sprintf("WITH t AS (SELECT c.oid FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace "+
			"WHERE n.nspname = %s AND c.relname = %s), "+
			"fk AS (SELECT 'out' AS dir, con.oid FROM pg_constraint con "+
			"WHERE con.contype = 'f' AND con.conrelid IN (SELECT oid FROM t) "+
			"UNION ALL "+
			"SELECT 'in', con.oid FROM pg_constraint con "+
			"WHERE con.contype = 'f' AND con.confrelid IN (SELECT oid FROM t)) "+
			"SELECT fk.dir, con.conname::text, sn.nspname::text, sc.relname::text, "+
			"rn.nspname::text, rc.relname::text, k.ord, sa.attname::text, ra.attname::text "+
			"FROM fk JOIN pg_constraint con ON con.oid = fk.oid "+
			"JOIN pg_class sc ON sc.oid = con.conrelid "+
			"JOIN pg_namespace sn ON sn.oid = sc.relnamespace "+
			"JOIN pg_class rc ON rc.oid = con.confrelid "+
			"JOIN pg_namespace rn ON rn.oid = rc.relnamespace "+
			"CROSS JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS k(src, ref, ord) "+
			"JOIN pg_attribute sa ON sa.attrelid = con.conrelid AND sa.attnum = k.src "+
			"JOIN pg_attribute ra ON ra.attrelid = con.confrelid AND ra.attnum = k.ref "+
			"ORDER BY 1 DESC, 3, 4, 2, k.ord", s, t), nil
	case lOracle:
		part := func(dir, owner, name string) string {
			return fmt.Sprintf("select '%s' dir, c.constraint_name, c.owner, c.table_name, r.owner r_owner, "+
				"r.table_name r_table, cc.position, cc.column_name, rc.column_name r_column "+
				"from all_constraints c "+
				"join all_constraints r on r.owner = c.r_owner "+
				"and r.constraint_name = c.r_constraint_name "+
				"join all_cons_columns cc on cc.owner = c.owner "+
				"and cc.constraint_name = c.constraint_name "+
				"join all_cons_columns rc on rc.owner = r.owner "+
				"and rc.constraint_name = r.constraint_name and rc.position = cc.position "+
				"where c.constraint_type = 'R' and %s = %s and %s = %s", dir, owner, s, name, t)
		}
		return fmt.Sprintf("%s union all %s order by 1 desc, 3, 4, 2, 7",
			part("out", "c.owner", "c.table_name"),
			part("in", "r.owner", "r.table_name")), nil
	case lMysql:
		part := func(dir, owner, name string) string {
			return fmt.Sprintf("SELECT '%s', CONSTRAINT_NAME, TABLE_SCHEMA, TABLE_NAME, "+
				"REFERENCED_TABLE_SCHEMA, REFERENCED_TABLE_NAME, ORDINAL_POSITION, "+
				"COLUMN_NAME, REFERENCED_COLUMN_NAME "+
				"FROM information_schema.KEY_COLUMN_USAGE "+
				"WHERE REFERENCED_TABLE_NAME IS NOT NULL AND %s = %s AND %s = %s", dir, owner, s, name, t)
		}
		return fmt.Sprintf("%s UNION ALL %s ORDER BY 1 DESC, 3, 4, 2, 7",
			part("out", "TABLE_SCHEMA", "TABLE_NAME"),
			part("in", "REFERENCED_TABLE_SCHEMA", "REFERENCED_TABLE_NAME")), nil
	case lSQLServer:
		id := fmt.Sprintf("OBJECT_ID(QUOTENAME(%s) + N'.' + QUOTENAME(%s))", s, t)
		return fmt.Sprintf("SELECT x.dir, fk.name, ss.name, st.name, rs.name, rt.name, "+
			"fkc.constraint_column_id, sc.name, rc.name "+
			"FROM (SELECT 'out' AS dir, f.object_id FROM sys.foreign_keys f "+
			"WHERE f.parent_object_id = %s "+
			"UNION ALL "+
			"SELECT 'in', f.object_id FROM sys.foreign_keys f "+
			"WHERE f.referenced_object_id = %s) x "+
			"JOIN sys.foreign_keys fk ON fk.object_id = x.object_id "+
			"JOIN sys.objects st ON st.object_id = fk.parent_object_id "+
			"JOIN sys.schemas ss ON ss.schema_id = st.schema_id "+
			"JOIN sys.objects rt ON rt.object_id = fk.referenced_object_id "+
			"JOIN sys.schemas rs ON rs.schema_id = rt.schema_id "+
			"JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id "+
			"JOIN sys.columns sc ON sc.object_id = fkc.parent_object_id "+
			"AND sc.column_id = fkc.parent_column_id "+
			"JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id "+
			"AND rc.column_id = fkc.referenced_column_id "+
			"ORDER BY x.dir DESC, ss.name, st.name, fk.name, fkc.constraint_column_id", id, id), nil
	}
	return "", apperr.Internalf("Use the SQLite pragmas.")
}

// optText is a nullable value that can be compared.
type optText struct {
	set bool
	v   string
}

// groupForeignKeys groups the rows of fkSQL into constraints.
func groupForeignKeys(r *model.ExecResult) ([]foreignKey, []incomingKey) {
	outgoing := []foreignKey{}
	incoming := []incomingKey{}
	var last *[6]optText
	for _, row := range r.Rows {
		var key [6]optText
		for i := range key {
			if v := cellPtr(row, i); v != nil {
				key[i] = optText{true, *v}
			}
		}
		column := cellText(row, 7)
		refColumn := cellText(row, 8)
		out := cellText(row, 0) == "out"
		if last != nil && *last == key {
			var fk *foreignKey
			if out && len(outgoing) > 0 {
				fk = &outgoing[len(outgoing)-1]
			} else if !out && len(incoming) > 0 {
				fk = &incoming[len(incoming)-1].Key
			}
			if fk != nil {
				fk.Columns = append(fk.Columns, column)
				fk.RefColumns = append(fk.RefColumns, refColumn)
				continue
			}
		}
		fk := foreignKey{
			Name:       cellPtr(row, 1),
			Columns:    []string{column},
			RefSchema:  cellPtr(row, 4),
			RefTable:   cellText(row, 5),
			RefColumns: []string{refColumn},
		}
		if out {
			outgoing = append(outgoing, fk)
		} else {
			incoming = append(incoming, incomingKey{cellPtr(row, 2), cellText(row, 3), fk})
		}
		last = &key
	}
	return outgoing, incoming
}

// sqliteForeignKeys reads pragma_foreign_key_list of the table, and of every
// table of the schema for the incoming ones. A key without target columns
// references the primary key.
func sqliteForeignKeys(ctx context.Context, s drivers.Session, schema, table string) ([]foreignKey, []incomingKey, error) {
	d := lSqlite
	sl, err := literal(d, schema)
	if err != nil {
		return nil, nil, err
	}
	tl, err := literal(d, table)
	if err != nil {
		return nil, nil, err
	}
	out, err := query(ctx, s, fmt.Sprintf(`SELECT %s, id, seq, "table", "from", "to" `+
		`FROM pragma_foreign_key_list(%s, %s) ORDER BY id, seq`, tl, tl, sl), fkRows)
	if err != nil {
		return nil, nil, err
	}
	inc, err := query(ctx, s, fmt.Sprintf(`SELECT m.name, f.id, f.seq, f."table", f."from", f."to" `+
		`FROM %s.sqlite_schema m JOIN pragma_foreign_key_list(m.name, %s) f `+
		`WHERE m.type = 'table' AND LOWER(f."table") = LOWER(%s) `+
		`ORDER BY m.name, f.id, f.seq`, sqliteIdent(schema), sl, tl), fkRows)
	if err != nil {
		return nil, nil, err
	}

	// (declaring table, constraint id) → key.
	type grouped struct {
		owner, id string
		fk        foreignKey
		implicit  bool
	}
	group := func(r *model.ExecResult) []grouped {
		keys := []grouped{}
		for _, row := range r.Rows {
			owner, id := cellText(row, 0), cellText(row, 1)
			to := cellPtr(row, 5)
			implicit := to == nil
			if n := len(keys); n > 0 && keys[n-1].owner == owner && keys[n-1].id == id {
				k := &keys[n-1]
				k.fk.Columns = append(k.fk.Columns, cellText(row, 4))
				if to != nil {
					k.fk.RefColumns = append(k.fk.RefColumns, *to)
				}
				k.implicit = k.implicit || implicit
				continue
			}
			refColumns := []string{}
			if to != nil {
				refColumns = append(refColumns, *to)
			}
			keys = append(keys, grouped{owner, id, foreignKey{
				Columns:    []string{cellText(row, 4)},
				RefSchema:  model.Str(schema),
				RefTable:   cellText(row, 3),
				RefColumns: refColumns,
			}, implicit})
		}
		return keys
	}

	outgoing := []foreignKey{}
	for _, k := range group(out) {
		if k.implicit {
			if k.fk.RefColumns, err = sqlitePrimaryKey(ctx, s, schema, k.fk.RefTable); err != nil {
				return nil, nil, err
			}
		}
		outgoing = append(outgoing, k.fk)
	}
	incoming := []incomingKey{}
	var ownKey []string
	for _, k := range group(inc) {
		if k.implicit {
			if ownKey == nil {
				if ownKey, err = sqlitePrimaryKey(ctx, s, schema, table); err != nil {
					return nil, nil, err
				}
			}
			k.fk.RefColumns = slices.Clone(ownKey)
		}
		incoming = append(incoming, incomingKey{model.Str(schema), k.owner, k.fk})
	}
	return outgoing, incoming, nil
}

func sqlitePrimaryKey(ctx context.Context, s drivers.Session, schema, table string) ([]string, error) {
	d := lSqlite
	tl, err := literal(d, table)
	if err != nil {
		return nil, err
	}
	sl, err := literal(d, schema)
	if err != nil {
		return nil, err
	}
	r, err := query(ctx, s, fmt.Sprintf("SELECT name FROM pragma_table_info(%s, %s) WHERE pk > 0 ORDER BY pk", tl, sl), fkRows)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(r.Rows))
	for i, row := range r.Rows {
		out[i] = cellText(row, 0)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Explain

// stripTerminator drops trailing `;` and whitespace.
func stripTerminator(sql string) string {
	text := strings.TrimRightFunc(sql, unicode.IsSpace)
	for {
		stripped, ok := strings.CutSuffix(text, ";")
		if !ok {
			return text
		}
		text = strings.TrimRightFunc(stripped, unicode.IsSpace)
	}
}

// afterComments is the text after leading whitespace and comments (`--`,
// `#` for MySQL, `/* */`).
func afterComments(sql string, hash bool) string {
	s := strings.TrimLeftFunc(sql, unicode.IsSpace)
	for {
		switch {
		case strings.HasPrefix(s, "--") || (hash && strings.HasPrefix(s, "#")):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
			} else {
				s = ""
			}
		case strings.HasPrefix(s, "/*"):
			rest := s[2:]
			if i := strings.Index(rest, "*/"); i >= 0 {
				s = rest[i+2:]
			} else {
				s = ""
			}
		default:
			return s
		}
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
	}
}

// checkExplainable: only queries and DML can be explained. Anything else is
// refused before it reaches the server, so the wrapper cannot become
// something that runs (EXPLAIN ANALYZE, MySQL /*! */ code, a second
// statement).
func checkExplainable(engine model.Engine, sql string) error {
	mysql := engine == model.MySQL || engine == model.MariaDB
	var allowed []string
	switch engine {
	case model.Postgres:
		allowed = []string{"SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "MERGE", "VALUES", "TABLE"}
	case model.MySQL, model.MariaDB:
		allowed = []string{"SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "REPLACE", "TABLE", "VALUES"}
	case model.Oracle, model.SQLServer:
		allowed = []string{"SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "MERGE"}
	case model.SQLite:
		allowed = []string{"SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "REPLACE", "VALUES"}
	case model.ClickHouse:
		allowed = []string{"SELECT", "WITH", "FROM"}
	}
	rest := afterComments(sql, mysql)
	if rest == "" {
		return apperr.New(apperr.Invalid, "Nothing to explain.")
	}
	ok := strings.HasPrefix(rest, "(")
	if !ok {
		first := drivers.FirstKeywords(rest, 1)
		ok = len(first) > 0 && slices.Contains(allowed, first[0])
	}
	if !ok && engine == model.ClickHouse {
		return apperr.New(apperr.Invalid, "Only queries can be explained. Pass the statement itself, without EXPLAIN.")
	}
	if !ok {
		listed := ""
		if len(allowed) > 2 {
			listed = strings.Join(allowed[2:], ", ")
		}
		return apperr.Newf(apperr.Invalid, "Only queries and %s statements can be explained. Pass the statement itself, without EXPLAIN.", listed)
	}
	if mysql {
		upper := upperASCII(sql)
		if strings.Contains(upper, "/*!") || strings.Contains(upper, "/*M!") {
			return apperr.New(apperr.Invalid, "Remove the /*! */ comments to explain the statement.")
		}
		if mysqlHasSeparator(sql, true) || mysqlHasSeparator(sql, false) {
			return apperr.New(apperr.Invalid, "Explain one statement at a time.")
		}
	}
	return nil
}

// mysqlHasSeparator reports a `;` outside literals, quoted identifiers and
// comments, reading backslashes in strings as escapes or not (the server's
// NO_BACKSLASH_ESCAPES decides; both readings are checked).
func mysqlHasSeparator(sql string, backslash bool) bool {
	b := []byte(sql)
	i := 0
	for i < len(b) {
		switch c := b[i]; {
		case c == '\'' || c == '"' || c == '`':
			q := c
			i++
			for i < len(b) {
				if backslash && q != '`' && b[i] == '\\' {
					i += 2
				} else if b[i] == q {
					if i+1 < len(b) && b[i+1] == q {
						i += 2
					} else {
						break
					}
				} else {
					i++
				}
			}
			i++
		case c == '#':
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case c == '-' && i+1 < len(b) && b[i+1] == '-' &&
			(i+2 >= len(b) || isASCIISpace(b[i+2]) || isASCIIControl(b[i+2])):
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			i += 2
			for i < len(b) && !(b[i] == '*' && i+1 < len(b) && b[i+1] == '/') {
				i++
			}
			i += 2
		case c == ';':
			return true
		default:
			i++
		}
	}
	return false
}

// shifted makes the error position relative to the agent's statement
// instead of the wrapper.
func shifted(err error, prefix string) error {
	e := apperr.From(err)
	if e.Position != nil {
		p := *e.Position - utf8.RuneCountInString(prefix)
		if p < 0 {
			e.Position = nil
		} else {
			e.Position = &p
		}
	}
	return e
}

// mysqlPlan: MySQL and MariaDB refuse EXPLAIN of a DML statement inside a
// READ ONLY transaction (1792), although EXPLAIN never runs it. That plan is
// made in a read-write transaction that is rolled back, so nothing can
// change.
func mysqlPlan(ctx context.Context, s drivers.Session, text string) (*model.ExecResult, error) {
	r, err := query(ctx, s, text, planRows)
	if err == nil || !strings.HasPrefix(apperr.From(err).Code, "1792") {
		return r, err
	}
	if _, err := query(ctx, s, "ROLLBACK", 0); err != nil {
		return nil, err
	}
	if _, err := query(ctx, s, "START TRANSACTION READ WRITE", 0); err != nil {
		return nil, err
	}
	r, err = query(ctx, s, text, planRows)
	if _, back := query(ctx, s, "ROLLBACK", 0); back != nil {
		return nil, back
	}
	return r, err
}

// mysqlExplain: MySQL 8.0.16+ prints a tree; MariaDB and older MySQL the
// classic table.
func mysqlExplain(ctx context.Context, s drivers.Session, sql string) (string, error) {
	if s.Engine() == model.MySQL {
		const prefix = "EXPLAIN FORMAT=TREE "
		r, err := mysqlPlan(ctx, s, prefix+sql)
		if err == nil {
			return lines(r, 0), nil
		}
		if apperr.From(err).Kind != apperr.Database {
			return "", shifted(err, prefix)
		}
	}
	const prefix = "EXPLAIN "
	r, err := mysqlPlan(ctx, s, prefix+sql)
	if err != nil {
		return "", shifted(err, prefix)
	}
	return textTable(r.Columns, r.Rows), nil
}

// oracleExplain: EXPLAIN PLAN writes the plan to PLAN_TABLE (a
// session-private temporary table), which a read-only transaction refuses
// (ORA-01456). In that case the read-only transaction, which holds no
// changes, is rolled back, the plan is made and read in a fresh transaction
// that is rolled back too, and the read-only transaction is started again.
// Otherwise the plan rows are deleted once read.
func oracleExplain(ctx context.Context, s drivers.Session, sql string) (string, error) {
	id := "LQ_MCP_" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:16])
	prefix := fmt.Sprintf("EXPLAIN PLAN SET STATEMENT_ID = '%s' FOR ", id)
	plan := prefix + sql
	display := fmt.Sprintf("SELECT plan_table_output FROM TABLE(DBMS_XPLAN.DISPLAY(NULL, '%s', 'TYPICAL'))", id)
	_, err := query(ctx, s, plan, 0)
	if err == nil {
		shown, err := query(ctx, s, display, planRows)
		_, _ = query(ctx, s, fmt.Sprintf("DELETE FROM plan_table WHERE statement_id = '%s'", id), 0)
		if err != nil {
			return "", err
		}
		return lines(shown, 0), nil
	}
	// Raised directly, or wrapped in ORA-00604 by the recursive insert.
	if e := apperr.From(err); e.Code != "ORA-01456" && !strings.Contains(e.Message, "ORA-01456") {
		return "", shifted(err, prefix)
	}
	if _, err := s.EndTransaction(ctx, false); err != nil {
		return "", err
	}
	var shown *model.ExecResult
	_, outcome := query(ctx, s, plan, 0)
	if outcome == nil {
		shown, outcome = query(ctx, s, display, planRows)
	} else {
		outcome = shifted(outcome, prefix)
	}
	_, back := s.EndTransaction(ctx, false)
	_, readOnly := query(ctx, s, "SET TRANSACTION READ ONLY", 0)
	if outcome != nil {
		return "", outcome
	}
	if back != nil {
		return "", back
	}
	if readOnly != nil {
		return "", readOnly
	}
	return lines(shown, 0), nil
}

// sqlserverExplain: with SHOWPLAN_ALL on, SQL Server compiles the batch and
// returns its plan without running anything. SHOWPLAN_TEXT would put the
// plan in a second result set, which the driver does not return, so the
// StmtText column of SHOWPLAN_ALL (the same text) is used, with the
// estimates.
//
// The setting lasts for the session: if this call is interrupted between ON
// and OFF, later statements are not executed, so the caller must drop the
// session after an interrupted explain.
func sqlserverExplain(ctx context.Context, s drivers.Session, sql string) (string, error) {
	if _, err := query(ctx, s, "SET SHOWPLAN_ALL ON", 0); err != nil {
		return "", err
	}
	r, outcome := query(ctx, s, sql, 0)
	_, off := query(ctx, s, "SET SHOWPLAN_ALL OFF", 0)
	if outcome != nil {
		return "", outcome
	}
	if off != nil {
		return "", off
	}
	at := func(name string) int {
		for i, c := range r.Columns {
			if equalFoldASCII(c.Name, name) {
				return i
			}
		}
		return -1
	}
	text, rows, cost, kind := at("StmtText"), at("EstimateRows"), at("TotalSubtreeCost"), at("Type")
	if text < 0 {
		text = 0
	}
	out := make([]string, 0, len(r.Rows))
	for _, row := range r.Rows {
		line := strings.TrimRightFunc(cellText(row, text), unicode.IsSpace)
		operator := kind >= 0 && cellText(row, kind) == "PLAN_ROW"
		if operator && rows >= 0 && cost >= 0 {
			line += fmt.Sprintf("  [rows %s, cost %s]", cellText(row, rows), cellText(row, cost))
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

// planRow is one EXPLAIN QUERY PLAN row of SQLite.
type planRow struct {
	id, parent int64
	detail     string
}

// sqlitePlanTree draws EXPLAIN QUERY PLAN rows (id, parent, detail) like the
// sqlite3 shell does.
func sqlitePlanTree(rows []planRow) string {
	var out strings.Builder
	out.WriteString("QUERY PLAN")
	var walk func(parent int64, prefix string, depth int)
	walk = func(parent int64, prefix string, depth int) {
		if depth > 64 {
			return
		}
		kids := []planRow{}
		for _, r := range rows {
			if r.parent == parent && r.id != parent {
				kids = append(kids, r)
			}
		}
		for k, r := range kids {
			last := k+1 == len(kids)
			out.WriteString("\n")
			out.WriteString(prefix)
			if last {
				out.WriteString("`--")
			} else {
				out.WriteString("|--")
			}
			out.WriteString(r.detail)
			deeper := prefix + "|  "
			if last {
				deeper = prefix + "   "
			}
			walk(r.id, deeper, depth+1)
		}
	}
	walk(0, "", 0)
	return out.String()
}

// textTable writes rows as an aligned text table with a header.
func textTable(columns []model.ColumnInfo, rows []model.Row) string {
	show := func(v *string) string {
		if v == nil {
			return "NULL"
		}
		return *v
	}
	widths := make([]int, len(columns))
	for i, c := range columns {
		widths[i] = utf8.RuneCountInString(c.Name)
	}
	for _, row := range rows {
		for i, v := range row {
			if i < len(widths) {
				widths[i] = max(widths[i], utf8.RuneCountInString(show(v)))
			}
		}
	}
	line := func(cells []string) string {
		parts := []string{}
		for i, c := range cells {
			if i >= len(widths) {
				break
			}
			pad := widths[i] - utf8.RuneCountInString(c)
			parts = append(parts, c+strings.Repeat(" ", max(pad, 0)))
		}
		return strings.TrimRightFunc(strings.Join(parts, " | "), unicode.IsSpace)
	}
	names := make([]string, len(columns))
	for i, c := range columns {
		names[i] = c.Name
	}
	out := []string{line(names)}
	dashes := make([]string, len(widths))
	for i, w := range widths {
		dashes[i] = strings.Repeat("-", w)
	}
	out = append(out, strings.Join(dashes, "-+-"))
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = show(v)
		}
		out = append(out, line(cells))
	}
	return strings.Join(out, "\n")
}

// ---------------------------------------------------------------------------
// Helpers

func query(ctx context.Context, s drivers.Session, sql string, maxRows int) (*model.ExecResult, error) {
	return s.Execute(ctx, model.ExecRequest{SQL: sql, MaxRows: maxRows})
}

// cellText is value i of row, "" for NULL or a missing value.
func cellText(row model.Row, i int) string {
	if i < len(row) && row[i] != nil {
		return *row[i]
	}
	return ""
}

// cellPtr is value i of row, nil for NULL or a missing value.
func cellPtr(row model.Row, i int) *string {
	if i < len(row) && row[i] != nil {
		v := *row[i]
		return &v
	}
	return nil
}

// lines is column i of every row, one per line.
func lines(r *model.ExecResult, i int) string {
	out := make([]string, len(r.Rows))
	for j, row := range r.Rows {
		out[j] = cellText(row, i)
	}
	return strings.Join(out, "\n")
}

// ---------------------------------------------------------------------------
// MongoDB

// mongoSystem are the databases of the server itself, left out of
// searches.
var mongoSystem = []string{"admin", "config", "local"}

// mongoSearch finds collections and views by name in every database.
// Documents have no fixed fields, so columns are not searched.
func mongoSearch(ctx context.Context, s drivers.Session, pattern string) ([]objectMatch, error) {
	dbs, err := s.ListSchemas(ctx)
	if err != nil {
		return nil, err
	}
	p := strings.ToLower(pattern)
	found := []objectMatch{}
	for _, db := range dbs {
		if slices.Contains(mongoSystem, db) {
			continue
		}
		objects, err := s.ListObjects(ctx, db)
		if err != nil {
			// A database the user cannot list.
			if apperr.From(err).Kind == apperr.Database {
				continue
			}
			return nil, err
		}
		for _, o := range objects {
			if strings.Contains(strings.ToLower(o.Name), p) {
				found = append(found, objectMatch{Schema: model.Str(db), Table: o.Name, Kind: o.Kind})
			}
		}
	}
	return found, nil
}

// mongoExplain runs the command with .explain() and writes the reply as
// field: value lines.
func mongoExplain(ctx context.Context, s drivers.Session, text string) (string, error) {
	text = strings.TrimRight(strings.TrimSpace(text), "; \t\r\n")
	if _, err := mongodb.Classify(text); err != nil {
		return "", apperr.New(apperr.Invalid, err.Error())
	}
	r, err := query(ctx, s, text+".explain()", planRows)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, row := range r.Rows {
		b.WriteString(cellText(row, 0) + ": " + cellText(row, 1) + "\n")
	}
	return b.String(), nil
}
