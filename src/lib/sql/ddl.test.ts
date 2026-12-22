import { describe, expect, it } from "bun:test";
import {
	alterTableSql,
	canDrop,
	columnDef,
	createIndexSql,
	createKeyspaceSql,
	createSchemaSql,
	createTableSql,
	dropObjectSql,
	dropSchemaSql,
	duplicateTableSql,
	foldName,
	hasDdl,
	objectTemplate,
	schemaWord,
	templateKinds,
	truncateSql,
	refreshMatviewSql,
	renameTableSql,
	toScript,
	typeFor,
	updateSql,
	useSchemaSql,
	withoutNullable,
	type ColumnDraft,
	type ColumnSpec,
} from "./ddl";
import { splitStatements } from "./split";

const col = (name: string, type: string, extra: Partial<ColumnSpec> = {}): ColumnSpec => ({
	name,
	type,
	nullable: true,
	defaultValue: "",
	primaryKey: false,
	identity: false,
	...extra,
});
const keep = (c: ColumnSpec, extra: Partial<ColumnDraft> = {}): ColumnDraft => ({ ...c, origin: c.name, ...extra });

describe("foldName", () => {
	it("folds plain names like the database does", () => {
		expect(foldName("Orders", "postgres")).toBe("orders");
		expect(foldName("orders", "oracle")).toBe("ORDERS");
		expect(foldName("Orders", "mysql")).toBe("Orders");
		expect(foldName("  Order Items ", "postgres")).toBe("Order Items");
	});
});

describe("createTableSql", () => {
	it("needs a name and named, typed columns", () => {
		expect(createTableSql("public", "", [col("a", "int")], "postgres").statements).toEqual([]);
		const plan = createTableSql("public", "t", [col("a", ""), col("A", "int")], "postgres");
		expect(plan.statements).toEqual([]);
		expect(plan.warnings).toContain("Column a needs a type.");
		expect(plan.warnings).toContain("Column A appears twice.");
	});

	it("uses each engine's identity clause", () => {
		const cols = [col("id", "bigint", { primaryKey: true, identity: true }), col("name", "text", { defaultValue: "'x'" })];
		expect(createTableSql("dbo", "t", cols, "sqlserver").statements[0]).toBe(
			"CREATE TABLE dbo.t (\n    id bigint IDENTITY(1,1) NOT NULL,\n    name text NULL DEFAULT 'x',\n    PRIMARY KEY (id)\n)",
		);
		expect(createTableSql("db", "t", cols, "mysql").statements[0]).toContain("id bigint NOT NULL AUTO_INCREMENT");
		expect(createTableSql("main", "t", [col("id", "INTEGER", { primaryKey: true, identity: true })], "sqlite").statements[0]).toBe(
			"CREATE TABLE main.t (\n    id INTEGER PRIMARY KEY AUTOINCREMENT\n)",
		);
	});

	it("warns when SQLite cannot generate the values", () => {
		const plan = createTableSql("main", "t", [col("id", "TEXT", { primaryKey: true, identity: true })], "sqlite");
		expect(plan.warnings[0]).toContain("INTEGER PRIMARY KEY");
	});
});

describe("alterTableSql", () => {
	const before = [col("id", "int", { primaryKey: true, nullable: false }), col("name", "text")];

	it("reports no change", () => {
		const plan = alterTableSql("public", "t", before, before.map((c) => keep(c)), "postgres");
		expect(plan.statements).toEqual([]);
		expect(plan.warnings).toEqual(["Nothing changed."]);
	});

	it("renames the table last", () => {
		const plan = alterTableSql("public", "t", before, [keep(before[0]), keep(before[1], { name: "title" })], "postgres", "u");
		expect(plan.statements).toEqual(["ALTER TABLE public.t RENAME COLUMN name TO title", "ALTER TABLE public.t RENAME TO u"]);
	});

	it("rewrites a MySQL column with MODIFY and warns about it", () => {
		const plan = alterTableSql("db", "t", before, [keep(before[0]), keep(before[1], { nullable: false })], "mysql");
		expect(plan.statements).toEqual(["ALTER TABLE db.t MODIFY COLUMN name text NOT NULL"]);
		expect(plan.warnings[0]).toContain("MODIFY COLUMN");
	});

	it("explains what SQLite cannot change", () => {
		const plan = alterTableSql("main", "t", before, [keep(before[0]), keep(before[1], { type: "INTEGER" })], "sqlite");
		expect(plan.statements).toEqual([]);
		expect(plan.warnings[0]).toContain("SQLite cannot change the type of name");
	});

	it("replaces the primary key where the engine can drop it by kind", () => {
		const after = [keep(before[0], { primaryKey: false }), keep(before[1], { primaryKey: true })];
		expect(alterTableSql("APP", "T", before, after, "oracle").statements).toEqual([
			"ALTER TABLE APP.T DROP PRIMARY KEY",
			// Lowercase names are case-sensitive in Oracle, hence the quotes.
			'ALTER TABLE APP.T ADD PRIMARY KEY ("name")',
		]);
		const pg = alterTableSql("public", "t", before, after, "postgres");
		expect(pg.statements).toEqual(["ALTER TABLE public.t ADD PRIMARY KEY (name)"]);
		expect(pg.warnings[0]).toContain("drop the existing primary key");
	});
});

describe("objects", () => {
	it("drops PostgreSQL functions with their argument types", () => {
		expect(dropObjectSql("public", "Calc(integer, text)", "function", "postgres", true)).toEqual([
			'DROP FUNCTION public."Calc"(integer, text) CASCADE',
		]);
	});

	it("drops Oracle public synonyms and cascades constraints", () => {
		expect(dropObjectSql("PUBLIC", "DUAL2", "synonym", "oracle")).toEqual(["DROP PUBLIC SYNONYM DUAL2"]);
		expect(dropObjectSql("APP", "T", "table", "oracle", true)).toEqual(["DROP TABLE APP.T CASCADE CONSTRAINTS"]);
		expect(dropObjectSql("db", "t", "table", "mysql", true)).toEqual(["DROP TABLE db.t"]);
	});

	it("renames with each engine's statement", () => {
		expect(renameTableSql("dbo", "a", "b", "sqlserver")).toEqual(["EXEC sp_rename N'dbo.a', N'b'"]);
		expect(renameTableSql("db", "a", "b", "mariadb")).toEqual(["RENAME TABLE db.a TO db.b"]);
	});

	it("switches the session's schema", () => {
		expect(useSchemaSql("sales", "postgres")).toBe("SET search_path TO sales");
		expect(useSchemaSql("db3", "redis")).toBe("SELECT 3");
		expect(useSchemaSql("dbo", "sqlserver")).toBeNull();
	});
});

describe("toScript", () => {
	it("keeps PL/SQL blocks whole for the Oracle splitter", () => {
		const script = toScript([...refreshMatviewSql("APP", "MV", "oracle"), "DROP TABLE APP.T"], "oracle");
		const parts = splitStatements(script, "oracle").map((s) => s.text);
		expect(parts).toHaveLength(2);
		expect(parts[0]).toContain("DBMS_MVIEW.REFRESH('APP.MV');");
	});

	it("keeps T-SQL blocks whole for the SQL Server splitter", () => {
		const before = [col("id", "int", { primaryKey: true }), col("v", "int", { defaultValue: "((0))" })];
		const plan = alterTableSql("dbo", "t", before, [keep(before[0])], "sqlserver");
		expect(plan.statements).toHaveLength(2);
		const parts = splitStatements(toScript(plan.statements, "sqlserver"), "sqlserver");
		expect(parts).toHaveLength(2);
		expect(parts[0].text).toStartWith("BEGIN");
		expect(parts[1].text).toBe("ALTER TABLE dbo.t DROP COLUMN v");
	});
});

describe("Cassandra", () => {
	const key = (name: string, type: string, role: string) => col(name, type, { primaryKey: role === "partition" || role === "clustering", keyRole: role });

	it("folds names to lowercase only when they are plain", () => {
		expect(foldName("Events", "cassandra")).toBe("events");
		expect(foldName("My Events", "cassandra")).toBe("My Events");
		expect(foldName("_x", "cassandra")).toBe("_x");
	});

	it("creates keyspaces with either replication strategy", () => {
		expect(createSchemaSql("shop", "cassandra")).toEqual(["CREATE KEYSPACE shop WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}"]);
		expect(createKeyspaceSql("Shop", "network", "dc1", 3)).toEqual([
			"CREATE KEYSPACE \"Shop\" WITH replication = {'class': 'NetworkTopologyStrategy', 'dc1': 3}",
		]);
		expect(createKeyspaceSql("s", "network", "")[0]).toContain("'datacenter1': 3");
		expect(dropSchemaSql("shop", "cassandra")).toEqual(["DROP KEYSPACE shop"]);
		expect(schemaWord("cassandra")).toBe("keyspace");
	});

	it("creates a table whose first key column is the partition key", () => {
		const plan = createTableSql("shop", "events", [key("tenant", "text", "partition"), key("ts", "timestamp", "clustering"), col("kind", "text")], "cassandra");
		expect(plan.statements).toEqual(["CREATE TABLE shop.events (\n    tenant text,\n    ts timestamp,\n    kind text,\n    PRIMARY KEY (tenant, ts)\n)"]);
		expect(plan.warnings[0]).toContain("partition key");
	});

	it("needs a primary key", () => {
		const plan = createTableSql("shop", "t", [col("a", "int")], "cassandra");
		expect(plan.statements).toEqual([]);
		expect(plan.warnings[0]).toContain("needs a primary key");
	});

	it("adds and drops columns without the COLUMN keyword", () => {
		const before = [key("k", "text", "partition"), col("a", "int", { keyRole: "regular" }), col("b", "int", { keyRole: "regular" })];
		const after = [keep(before[0]), keep(before[1]), { ...col("c", "list<int>"), origin: null }];
		expect(alterTableSql("ks", "t", before, after, "cassandra").statements).toEqual(["ALTER TABLE ks.t DROP b", "ALTER TABLE ks.t ADD c list<int>"]);
	});

	it("renames clustering columns only", () => {
		const before = [key("k", "text", "partition"), key("c", "int", "clustering"), col("v", "int", { keyRole: "regular" })];
		const renamed = alterTableSql("ks", "t", before, [keep(before[0]), keep(before[1], { name: "d" }), keep(before[2])], "cassandra");
		expect(renamed.statements).toEqual(["ALTER TABLE ks.t RENAME c TO d"]);
		const refused = alterTableSql("ks", "t", before, [keep(before[0], { name: "j" }), keep(before[1]), keep(before[2], { name: "w" })], "cassandra");
		expect(refused.statements).toEqual([]);
		expect(refused.warnings).toEqual([
			"Cassandra renames only clustering columns; k keeps its name.",
			"Cassandra renames only clustering columns; v keeps its name.",
		]);
	});

	it("refuses what CQL cannot alter", () => {
		const before = [key("k", "text", "partition"), col("v", "int", { keyRole: "regular" })];
		const plan = alterTableSql("ks", "t", before, [keep(before[0]), keep(before[1], { type: "bigint" })], "cassandra", "u");
		expect(plan.statements).toEqual([]);
		expect(plan.warnings).toContain("Cassandra cannot change the type of v; add a column and copy the data.");
		expect(plan.warnings).toContain("Cassandra cannot rename a table.");
		const dropKey = alterTableSql("ks", "t", before, [keep(before[1])], "cassandra");
		expect(dropKey.statements).toEqual([]);
		expect(dropKey.warnings[0]).toContain("part of the primary key");
	});

	it("drops every kind with its own statement", () => {
		expect(dropObjectSql("ks", "t", "table", "cassandra")).toEqual(["DROP TABLE ks.t"]);
		expect(dropObjectSql("ks", "mv", "matview", "cassandra")).toEqual(["DROP MATERIALIZED VIEW ks.mv"]);
		expect(dropObjectSql("ks", "addr", "type", "cassandra")).toEqual(["DROP TYPE ks.addr"]);
		expect(dropObjectSql("ks", "Calc(int, text)", "function", "cassandra")).toEqual(['DROP FUNCTION ks."Calc"(int, text)']);
		expect(dropObjectSql("ks", "total(int)", "aggregate", "cassandra")).toEqual(["DROP AGGREGATE ks.total(int)"]);
		expect(dropObjectSql("ks", "ix", "index", "cassandra")).toEqual(["DROP INDEX ks.ix"]);
		expect(dropObjectSql("ks", "t", "table", "cassandra", true)).toEqual(["DROP TABLE ks.t"]);
	});

	it("truncates, indexes and switches keyspace", () => {
		expect(truncateSql("ks", "t", "cassandra")).toEqual(["TRUNCATE TABLE ks.t"]);
		expect(createIndexSql("ks", "t", "name", "cassandra")).toBe("CREATE INDEX ix_t_name ON ks.t (name)");
		expect(useSchemaSql("Shop", "cassandra")).toBe('USE "Shop"');
	});

	it("offers only actions CQL has", () => {
		expect(renameTableSql("ks", "a", "b", "cassandra")).toEqual([]);
		expect(duplicateTableSql("ks", "a", "b", true, "cassandra").statements).toEqual([]);
		expect(templateKinds("cassandra")).toEqual(["type", "function", "aggregate", "view"]);
		for (const kind of ["table", "matview", "type", "function", "aggregate", "index"]) {
			expect(canDrop(kind, "cassandra")).toBe(true);
			expect(hasDdl(kind, "cassandra")).toBe(true);
		}
		for (const kind of ["view", "sequence", "procedure", "package", "synonym", "foreign"]) {
			expect(canDrop(kind, "cassandra")).toBe(false);
		}
	});

	it("writes templates the CQL splitter keeps whole", () => {
		for (const kind of templateKinds("cassandra")) {
			const script = toScript([objectTemplate(kind, "ks", "cassandra")], "cassandra");
			expect(splitStatements(script, "cassandra")).toHaveLength(1);
		}
		expect(objectTemplate("function", "ks", "cassandra")).toContain("$$");
		expect(objectTemplate("view", "ks", "cassandra")).toStartWith("CREATE MATERIALIZED VIEW ks.new_view");
	});
});

describe("ClickHouse", () => {
	const base = { defaultValue: "", primaryKey: false, identity: false };
	const id = { ...base, name: "id", type: "UInt64", nullable: false, primaryKey: true };
	const note = { ...base, name: "note", type: "String", nullable: true };

	it("writes NULL in the type and the key as ORDER BY", () => {
		expect(createTableSql("web", "hits", [id, note, { ...note, name: "tags", type: "Array(String)" }], "clickhouse").statements).toEqual([
			"CREATE TABLE web.hits (\n    id UInt64,\n    note Nullable(String),\n    tags Array(String)\n)\nENGINE = MergeTree\nORDER BY (id)",
		]);
		expect(createTableSql("web", "log", [note], "clickhouse").statements[0]).toEndWith("ORDER BY tuple()");
	});

	it("takes Nullable out of a type and puts it back", () => {
		expect(withoutNullable("Nullable(Decimal(10, 2))")).toBe("Decimal(10, 2)");
		expect(withoutNullable("LowCardinality(Nullable(String))")).toBe("LowCardinality(String)");
		expect(withoutNullable("Array(Nullable(String))")).toBe("Array(Nullable(String))");
		expect(columnDef({ ...note, type: "LowCardinality(String)" }, "clickhouse")).toBe("note LowCardinality(Nullable(String))");
		expect(columnDef({ ...note, type: "Nullable(String)", nullable: false }, "clickhouse")).toBe("note Nullable(String)");
	});

	it("keeps the default when the type changes, and removes it by its kind", () => {
		const up = { ...note, name: "up", nullable: false, defaultValue: "MATERIALIZED upper(note)" };
		const edit = (c: object) => alterTableSql("web", "hits", [id, up], [{ ...id, origin: "id" }, { ...up, ...c, origin: "up" }], "clickhouse");
		expect(edit({ type: "LowCardinality(String)" }).statements).toEqual([
			"ALTER TABLE web.hits MODIFY COLUMN up LowCardinality(String) MATERIALIZED upper(note)",
		]);
		expect(edit({ defaultValue: "" }).statements).toEqual(["ALTER TABLE web.hits MODIFY COLUMN up REMOVE MATERIALIZED"]);
	});

	it("leaves the key alone", () => {
		const plan = alterTableSql("web", "hits", [id, note], [{ ...note, origin: "note", primaryKey: true, nullable: false }], "clickhouse");
		expect(plan.statements.join()).not.toMatch(/DROP COLUMN id|PRIMARY KEY/);
		expect(plan.warnings.join(" ")).toContain("cannot drop id");
		expect(plan.warnings.join(" ")).toContain("recreate the table");
	});

	it("drops, updates and offers what the server has", () => {
		expect(dropObjectSql("web", "mv", "matview", "clickhouse")).toEqual(["DROP VIEW web.mv"]);
		expect(updateSql("web", "hits", ["id", "note"], ["id"], "clickhouse")).toBe("ALTER TABLE web.hits\nUPDATE note = ?\nWHERE id = ?");
		expect(useSchemaSql("web", "clickhouse")).toBe("USE web");
		expect(canDrop("function", "clickhouse")).toBe(false);
		expect(typeFor("timestamp", 0, "clickhouse")).toBe("DateTime64(6)");
		for (const kind of templateKinds("clickhouse")) {
			const sql = objectTemplate(kind, "web", "clickhouse");
			expect(splitStatements(sql, "clickhouse").map((s) => s.text)).toEqual([sql]);
		}
	});
});
