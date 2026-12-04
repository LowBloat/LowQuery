import { expect, test } from "bun:test";
import { applyLegacyStorage, needsLegacyImport } from "./legacy-storage";

test("legacy storage fills only what the new storage lacks, once", () => {
	const store = new Map<string, string>([["lowquery.sidebar.width", "300"]]);
	const storage = {
		getItem: (k: string) => store.get(k) ?? null,
		setItem: (k: string, v: string) => void store.set(k, v),
	};
	const found = { "lowquery.tabs.v1": '{"drafts":[]}', "lowquery.sidebar.width": "250", "other.key": "x" };
	expect(needsLegacyImport(storage)).toBe(true);
	expect(applyLegacyStorage(storage, found)).toEqual(["lowquery.tabs.v1"]);
	expect(store.get("lowquery.sidebar.width")).toBe("300");
	expect(store.get("lowquery.tabs.v1")).toBe('{"drafts":[]}');
	expect(store.has("other.key")).toBe(false);
	expect(needsLegacyImport(storage)).toBe(false);
});
