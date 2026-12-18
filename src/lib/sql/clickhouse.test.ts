import { describe, expect, it } from "bun:test";
import { alterTableSql, clickhouseType, createTableSql, dropObjectSql } from "./ddl";
import { quoteIdent } from "./ident";

const col = (name: string, type: string, extra: Partial<{ nullable: boolean; primaryKey: boolean; defaultValue: string }> = {}) => ({
	name,
	type,
	nullable: extra.nullable ?? true,
	defaultValue: extra.defaultValue ?? "",
	primaryKey: extra.primaryKey ?? false,
	identity: false,
});

describe("ClickHouse DDL", () => {
	it("writes nullability in the type", () => {
		expect(clickhouseType("String", true)).toBe("Nullable(String)");
		expect(clickhouseType("Nullable(String)", false)).toBe("String");
		expect(clickhouseType("LowCardinality(String)", true)).toBe("LowCardinality(Nullable(String))");
		expect(clickhouseType("Array(String)", true)).toBe("Array(String)");
	});

	it("creates a MergeTree table sorted by the key", () => {
		const plan = createTableSql("db", "events", [col("id", "UInt64", { primaryKey: true }), col("name", "String", { defaultValue: "'x'" })], "clickhouse");
		expect(plan.statements).toEqual(["CREATE TABLE db.events (\n    id UInt64,\n    name Nullable(String) DEFAULT 'x'\n)\nENGINE = MergeTree\nORDER BY id"]);
		const noKey = createTableSql("db", "t", [col("a", "String")], "clickhouse");
		expect(noKey.statements[0]).toEndWith("ORDER BY tuple()");
		expect(noKey.warnings.length).toBe(1);
	});

	it("alters columns with MODIFY COLUMN", () => {
		const before = [col("id", "UInt64", { primaryKey: true, nullable: false }), col("name", "Nullable(String)")];
		const after = [
			{ ...before[0], origin: "id" },
			{ ...col("label", "String", { nullable: false }), origin: "name" },
			{ ...col("n", "Int32"), origin: null },
		];
		expect(alterTableSql("db", "t", before, after, "clickhouse").statements).toEqual([
			"ALTER TABLE db.t RENAME COLUMN name TO label",
			"ALTER TABLE db.t MODIFY COLUMN label String",
			"ALTER TABLE db.t ADD COLUMN n Nullable(Int32)",
		]);
	});

	it("drops views and dictionaries with their own words, and quotes names", () => {
		expect(dropObjectSql("db", "mv", "matview", "clickhouse")).toEqual(["DROP VIEW db.mv"]);
		expect(dropObjectSql("db", "d", "dictionary", "clickhouse")).toEqual(["DROP DICTIONARY db.d"]);
		expect(quoteIdent("my col", "clickhouse")).toBe("`my col`");
		expect(quoteIdent("a`b\\c", "clickhouse")).toBe("`a\\`b\\\\c`");
	});
});
