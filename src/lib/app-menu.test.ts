import { expect, test } from "bun:test";
import { accelerator, appMenu, describeNativeMenu, runNativeMenuAction, shortcutLabel } from "./app-menu";

const item = (label: string) => ({ label, action: () => {} });
const separator = { separator: true } as const;

test("menus drop omitted entries and stray separators", () => {
	const menu = appMenu("file", "File", [separator, item("New query"), false, separator, null, separator, item("Quit"), separator]);
	expect(menu.entries.map((entry) => ("label" in entry ? entry.label : "-"))).toEqual(["New query", "-", "Quit"]);
});

test("shortcuts follow the platform", () => {
	expect(shortcutLabel("Ctrl+Enter", false)).toBe("Ctrl+Enter");
	expect(shortcutLabel("Ctrl+Shift+Enter", true)).toBe("⌘⇧Enter");
	expect(accelerator("Ctrl+T")).toBe("CmdOrCtrl+T");
	expect(accelerator("F5")).toBe("F5");
});

test("the native menu bar description maps ids back to actions", () => {
	const ran: string[] = [];
	const run = (name: string) => () => ran.push(name);
	const menus = [
		appMenu("file", "File", [{ label: "New query", shortcut: "Ctrl+T", action: run("new") }, separator, { label: "Close tab", shortcut: "Ctrl+W", disabled: true, action: run("close") }]),
		appMenu("view", "View", [
			{ label: "Dark theme", checked: false, action: run("dark") },
			{ label: "Dark theme", checked: true, action: run("dark2") },
		]),
	];
	const { bar, actions } = describeNativeMenu(menus, { label: "About LowQuery", action: run("about") });
	expect(bar).toEqual({
		about: { id: "about", label: "About LowQuery" },
		menus: [
			{
				label: "File",
				entries: [
					{ id: "file/New query", label: "New query", accelerator: "CmdOrCtrl+T" },
					{ separator: true },
					{ id: "file/Close tab", label: "Close tab", accelerator: "CmdOrCtrl+W", disabled: true },
				],
			},
			{
				label: "View",
				entries: [
					{ id: "view/Dark theme", label: "Dark theme", checked: false },
					{ id: "view/Dark theme#2", label: "Dark theme", checked: true },
				],
			},
		],
	});
	for (const id of ["file/New query", "file/Close tab", "view/Dark theme#2", "about", "unknown"]) runNativeMenuAction(id, actions);
	// Disabled entries and unknown ids do nothing.
	expect(ran).toEqual(["new", "dark2", "about"]);
});
