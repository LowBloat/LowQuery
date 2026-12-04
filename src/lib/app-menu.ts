/** Application menus (File, Query, View, Help). Windows and Linux show them in
 * the title bar; macOS puts them in the global menu bar. */

export const IS_MAC = typeof navigator !== "undefined" && /Mac/.test(navigator.platform);

export interface MenuItem {
	label: string;
	/** Written for Windows ("Ctrl+T") and shown in the platform's notation. The
	 * shortcut itself lives elsewhere. */
	shortcut?: string;
	disabled?: boolean;
	/** Shown as a check box when defined. */
	checked?: boolean;
	action: () => unknown;
}

export type MenuEntry = MenuItem | { separator: true };

export interface AppMenu {
	id: string;
	label: string;
	entries: MenuEntry[];
}

export function isSeparator(entry: MenuEntry): entry is { separator: true } {
	return "separator" in entry;
}

/** Drops omitted entries (`false`, `null`) and separators at the edges or next to each other. */
export function appMenu(id: string, label: string, entries: Array<MenuEntry | false | null | undefined>): AppMenu {
	const out: MenuEntry[] = [];
	for (const entry of entries) {
		if (!entry) continue;
		if (isSeparator(entry) && (!out.length || isSeparator(out[out.length - 1]))) continue;
		out.push(entry);
	}
	while (out.length && isSeparator(out[out.length - 1])) out.pop();
	return { id, label, entries: out };
}

/** "Ctrl+Shift+Enter" reads "⌘⇧Enter" on macOS. */
export function shortcutLabel(keys: string, mac = IS_MAC): string {
	return mac ? keys.replace("Ctrl+", "⌘").replace("Shift+", "⇧").replace("Alt+", "⌥") : keys;
}

/** Native accelerator for a shortcut hint: Ctrl is Command on macOS. */
export function accelerator(shortcut: string | undefined): string | undefined {
	return shortcut?.replace(/^Ctrl\+/, "CmdOrCtrl+");
}

/** Replaces the macOS menu bar: an application menu (About, Hide, Quit), the
 * standard Edit menu so Command+C and friends keep working in text fields,
 * `menus`, and the standard Window menu.
 *
 * TODO(go-wails): Wails builds menus on the Go side; until the backend takes
 * the menu description, macOS keeps the default menu bar. */
export async function setNativeAppMenu(_menus: AppMenu[], _about: MenuItem): Promise<void> {}
