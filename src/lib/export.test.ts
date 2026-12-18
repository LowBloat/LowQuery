import { describe, expect, it } from "bun:test";
import { formatValue } from "./export";

describe("formatValue", () => {
	it("indents JSON", () => {
		expect(formatValue('{"a":[1]}', "json")).toBe('{\n  "a": [\n    1\n  ]\n}');
	});

	it("indents MongoDB shell literals, keeping strings and calls", () => {
		expect(formatValue('{"_id": ObjectId("665f"), "b": [1, {"c": "x, y {"}], "e": {}, "f": []}', "json")).toBe(
			'{\n  "_id": ObjectId("665f"),\n  "b": [\n    1,\n    {\n      "c": "x, y {"\n    }\n  ],\n  "e": {},\n  "f": []\n}',
		);
	});
});
