import type { Engine } from "../api";

const RESERVED = new Set([
	"ALL", "AND", "AS", "ASC", "BY", "CASE", "CHECK", "COLUMN", "CREATE", "DEFAULT", "DELETE",
	"DESC", "DISTINCT", "DROP", "ELSE", "END", "FROM", "GRANT", "GROUP", "HAVING", "IN", "INDEX",
	"INSERT", "INTO", "IS", "JOIN", "LEVEL", "LIKE", "LIMIT", "NOT", "NULL", "ON", "OR", "ORDER",
	"SELECT", "SET", "SIZE", "TABLE", "THEN", "TO", "UNION", "UNIQUE", "UPDATE", "USER", "VALUES",
	"VIEW", "WHEN", "WHERE", "WITH",
]);

/** Words CQL does not accept as a bare name (reserved keywords of Cassandra 3 to 5). */
const CQL_RESERVED = new Set([
	"ADD", "ALLOW", "ALTER", "AND", "APPLY", "ASC", "AUTHORIZE", "BATCH", "BEGIN", "BY", "COLUMNFAMILY",
	"CREATE", "DEFAULT", "DELETE", "DESC", "DESCRIBE", "DROP", "ENTRIES", "EXECUTE", "FROM", "FULL",
	"GRANT", "IF", "IN", "INDEX", "INFINITY", "INSERT", "INTO", "IS", "KEYSPACE", "LIMIT",
	"MATERIALIZED", "MODIFY", "NAN", "NORECURSIVE", "NOT", "NULL", "OF", "ON", "OR", "ORDER", "PRIMARY",
	"RENAME", "REPLACE", "REVOKE", "SCHEMA", "SELECT", "SET", "TABLE", "TO", "TOKEN", "TRUNCATE",
	"UNLOGGED", "UPDATE", "USE", "USING", "VIEW", "WHERE", "WITH",
]);

/** Words ClickHouse reads as syntax where a bare name could stand. */
const CLICKHOUSE_RESERVED = new Set([
	"ANTI", "ANY", "ARRAY", "ASOF", "BETWEEN", "CAST", "CROSS", "DIV", "EXCEPT", "EXISTS", "FALSE", "FINAL",
	"FORMAT", "FULL", "GLOBAL", "ILIKE", "INF", "INNER", "INTERSECT", "INTERVAL", "LEFT", "MOD", "NAN", "OFFSET",
	"ONLY", "PREWHERE", "QUALIFY", "RIGHT", "SAMPLE", "SEMI", "SETTINGS", "TRUE", "USING", "WINDOW",
]);

/** Backtick name with ClickHouse's backslash escapes, as SHOW CREATE writes it. */
export const backtick = (name: string): string => `\`${name.replace(/[\\`]/g, "\\$&")}\``;

/**
 * Quotes the identifier only when needed, in each engine's style.
 * PostgreSQL folds unquoted names to lowercase and Oracle to uppercase;
 * MySQL, SQL Server, SQLite and ClickHouse keep the case and only need quotes for
 * special characters or reserved words.
 */
export function quoteIdent(name: string, engine: Engine): string {
	const reserved = RESERVED.has(name.toUpperCase());
	switch (engine) {
		case "postgres":
			return /^[a-z_][a-z0-9_$]*$/.test(name) && !reserved ? name : `"${name.replace(/"/g, '""')}"`;
		case "oracle":
			return /^[A-Z][A-Z0-9_$#]*$/.test(name) && !reserved ? name : `"${name.replace(/"/g, '""')}"`;
		case "mysql":
		case "mariadb":
			return /^[A-Za-z_][A-Za-z0-9_$]*$/.test(name) && !reserved ? name : `\`${name.replace(/`/g, "``")}\``;
		case "sqlserver":
			return /^[A-Za-z_][A-Za-z0-9_@#$]*$/.test(name) && !reserved ? name : `[${name.replace(/]/g, "]]")}]`;
		case "sqlite":
			return /^[A-Za-z_][A-Za-z0-9_]*$/.test(name) && !reserved ? name : `"${name.replace(/"/g, '""')}"`;
		case "cassandra":
			// CQL folds unquoted names to lowercase.
			return /^[a-z][a-z0-9_]*$/.test(name) && !CQL_RESERVED.has(name.toUpperCase()) ? name : `"${name.replace(/"/g, '""')}"`;
		case "clickhouse":
			return /^[A-Za-z_][A-Za-z0-9_]*$/.test(name) && !reserved && !CLICKHOUSE_RESERVED.has(name.toUpperCase()) ? name : backtick(name);
		case "redis":
			return redisArg(name);
		case "mongodb":
			// A field name as an object key.
			return /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(name) ? name : JSON.stringify(name);
	}
}

/** A redis-cli argument: bare when safe, double-quoted with escapes otherwise. */
export function redisArg(value: string): string {
	// Binary key names arrive from the driver already in redis-cli quoted form.
	if (value.length >= 2 && value.startsWith('"') && value.endsWith('"')) return value;
	if (/^[^\s"'\\]+$/.test(value)) return value;
	const escaped = value
		.replace(/[\\"]/g, (c) => `\\${c}`)
		.replace(/\n/g, "\\n")
		.replace(/\r/g, "\\r")
		.replace(/\t/g, "\\t");
	return `"${escaped}"`;
}

/** Redis command that shows a key, chosen by its type. */
export function redisPreview(key: string, kind: string): string {
	const k = redisArg(key);
	switch (kind) {
		case "hash":
			return `HGETALL ${k}`;
		case "list":
			return `LRANGE ${k} 0 199`;
		case "set":
			return `SSCAN ${k} 0 COUNT 200`;
		case "zset":
			return `ZRANGE ${k} 0 199 WITHSCORES`;
		case "stream":
			return `XRANGE ${k} - + COUNT 200`;
		case "json":
			return `JSON.GET ${k}`;
		default:
			return `GET ${k}`;
	}
}

export function qualified(schema: string, name: string, engine: Engine): string {
	if (engine === "mongodb") return `db.getSiblingDB(${JSON.stringify(schema)}).getCollection(${JSON.stringify(name)})`;
	return `${quoteIdent(schema, engine)}.${quoteIdent(name, engine)}`;
}

/** Preview SELECT with the row limit in each database's syntax. */
export function previewQuery(schema: string, name: string, engine: Engine): string {
	const target = qualified(schema, name, engine);
	switch (engine) {
		case "oracle":
			return `SELECT * FROM ${target} FETCH FIRST 200 ROWS ONLY`;
		case "sqlserver":
			return `SELECT TOP 200 * FROM ${target}`;
		case "mongodb":
			return `${target}.find({}).limit(200)`;
		default:
			return `SELECT * FROM ${target} LIMIT 200`;
	}
}
