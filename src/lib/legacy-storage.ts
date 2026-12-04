/** Carries over what the Tauri builds kept in their webview's localStorage
 * (editor drafts, export preferences, sidebar width). The Go build runs on
 * another origin and data folder, so it starts empty; on its first start the
 * backend reads the old storage (legacy_storage) and the entries the new
 * storage lacks are written here, once. */

/** Set once the import ran, so it never runs again. */
export const LEGACY_IMPORTED_KEY = "lowquery.legacyImported";

/** The keys carried over; the backend returns only these. */
export const LEGACY_KEYS = ["lowquery.tabs.v1", "lowquery.export.v1", "lowquery.sidebar.width"];

/** How long startup waits for the backend before going on without the import. */
const TIMEOUT_MS = 3000;

type Storage = Pick<globalThis.Storage, "getItem" | "setItem">;

export function needsLegacyImport(storage: Storage): boolean {
	return storage.getItem(LEGACY_IMPORTED_KEY) === null;
}

/** Writes each carried-over entry the storage does not have yet, sets the
 * marker and returns the keys written. */
export function applyLegacyStorage(storage: Storage, found: Record<string, string>): string[] {
	const written: string[] = [];
	for (const key of LEGACY_KEYS) {
		const value = found[key];
		if (typeof value !== "string" || storage.getItem(key) !== null) continue;
		storage.setItem(key, value);
		written.push(key);
	}
	storage.setItem(LEGACY_IMPORTED_KEY, new Date().toISOString());
	return written;
}

/** Runs the import on the first start. Must finish before the workspace
 * reads its drafts, so main.ts awaits it before mounting the app. Never
 * throws: a failure leaves the marker unset and the import is tried again on
 * the next start. */
export async function importLegacyStorage(): Promise<void> {
	try {
		if (!needsLegacyImport(localStorage)) return;
		const { invoke } = await import("./host");
		const found = await Promise.race([
			invoke<Record<string, string>>("legacy_storage"),
			new Promise<never>((_, reject) => setTimeout(() => reject(new Error("timed out")), TIMEOUT_MS)),
		]);
		const written = applyLegacyStorage(localStorage, found ?? {});
		if (written.length) console.info(`Carried over from the previous LowQuery: ${written.join(", ")}`);
	} catch (e) {
		console.error("Could not carry over the previous LowQuery's storage:", e);
	}
}
