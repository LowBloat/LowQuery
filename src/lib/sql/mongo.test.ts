import { describe, expect, it } from "bun:test";
import { collectionRef, fieldKey, findCommand, insertCommand, duplicateCommand } from "./mongo";

describe("mongosh commands", () => {
	it("names collections the short way in the session's database", () => {
		expect(collectionRef("shop", "orders", "shop")).toBe("db.orders");
		expect(collectionRef("shop", "my-orders", "shop")).toBe('db.getCollection("my-orders")');
		expect(collectionRef("shop", "stats", "shop")).toBe('db.getCollection("stats")');
		expect(collectionRef("shop", "orders", "test")).toBe('db.getSiblingDB("shop").orders');
	});

	it("quotes field names only when needed", () => {
		expect(fieldKey("name")).toBe("name");
		expect(fieldKey("first name")).toBe('"first name"');
	});

	it("writes commands from the sampled fields", () => {
		expect(findCommand("db.o", [{ name: "_id", typeName: "objectId" }, { name: "total", typeName: "double" }])).toBe(
			"db.o.find(\n  {},\n  { _id: 1, total: 1 }\n).limit(200)",
		);
		expect(insertCommand("db.o", [{ name: "_id", typeName: "objectId" }, { name: "at", typeName: "date|null" }])).toBe(
			"db.o.insertOne({\n  at: new Date()\n})",
		);
		expect(duplicateCommand("shop", "db.o", "o2", true, "shop")).toBe('db.o.aggregate([{ $match: {} }, { $out: "o2" }])');
		expect(duplicateCommand("shop", "db.o", "o2", false, "test")).toBe('db.getSiblingDB("shop").createCollection("o2")');
	});
});
