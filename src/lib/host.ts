// The desktop host: calls to the Go backend, native dialogs, the window and
// other system services, through the Wails runtime. Outside the app (a plain
// browser during development) calls go to the mock installed by dev-mock.ts.

import { Application, Browser, Call, Dialogs, Events, Window } from "@wailsio/runtime";

/** Whether the page runs inside the desktop app. Wails serves the interface
 * from wails.localhost (Windows) or the wails: scheme (macOS, Linux). */
export const isDesktop = typeof location !== "undefined" && (location.hostname === "wails.localhost" || location.protocol === "wails:");

type MockHandler = (command: string, args: Record<string, unknown>) => unknown;
let mock: MockHandler | null = null;

/** Development only: answers every command in the browser preview. */
export function setMockHandler(handler: MockHandler): void {
	mock = handler;
}

const INVOKE = "github.com/LowBloat/LowQuery/internal/app.Service.Invoke";

/** Calls a backend command with named arguments. Errors arrive as the
 * backend's AppError object ({ kind, message, code, ... }). */
export async function invoke<T>(command: string, args: Record<string, unknown> = {}): Promise<T> {
	if (mock) {
		try {
			return (await mock(command, args)) as T;
		} catch (e) {
			throw normalizeError(e);
		}
	}
	try {
		return (await Call.ByName(INVOKE, command, args)) as T;
	} catch (e) {
		throw normalizeError(e);
	}
}

function normalizeError(e: unknown): unknown {
	if (e && typeof e === "object") {
		const cause = (e as { cause?: unknown }).cause;
		if (cause && typeof cause === "object" && "kind" in cause && "message" in cause) return cause;
		if ("kind" in e && "message" in e && typeof (e as { kind: unknown }).kind === "string") {
			const kind = (e as { kind: string }).kind;
			// Wails' own error kinds mean the call never reached a command.
			if (!["ReferenceError", "TypeError", "RuntimeError"].includes(kind)) return e;
		}
		if ("message" in e) return { kind: "internal", message: String((e as { message: unknown }).message) };
	}
	return { kind: "internal", message: String(e) };
}

export interface Event<T> {
	payload: T;
}
export type UnlistenFn = () => void;

/** Listens to an event the backend emits. */
export async function listen<T>(event: string, handler: (event: Event<T>) => void): Promise<UnlistenFn> {
	if (!isDesktop) return () => {};
	return Events.On(event, (e) => handler({ payload: e.data as T }));
}

// Dialogs ------------------------------------------------------------------

export interface DialogFilter {
	name: string;
	extensions: string[];
}

export interface OpenDialogOptions {
	title?: string;
	directory?: boolean;
	multiple?: boolean;
	defaultPath?: string;
	filters?: DialogFilter[];
}

export interface SaveDialogOptions {
	title?: string;
	defaultPath?: string;
	filters?: DialogFilter[];
}

function filters(list: DialogFilter[] | undefined) {
	return list?.map((f) => ({ DisplayName: f.name, Pattern: f.extensions.map((e) => `*.${e}`).join(";") }));
}

function splitPath(path: string | undefined): { Directory?: string; Filename?: string } {
	if (!path) return {};
	const cut = Math.max(path.lastIndexOf("/"), path.lastIndexOf("\\"));
	return cut < 0 ? { Filename: path } : { Directory: path.slice(0, cut), Filename: path.slice(cut + 1) };
}

/** The native "Open" dialog: a path, a list of paths with `multiple`, or
 * null when cancelled. */
export async function openDialog(options: OpenDialogOptions = {}): Promise<string | string[] | null> {
	const result = await Dialogs.OpenFile({
		Title: options.title,
		CanChooseDirectories: !!options.directory,
		CanChooseFiles: !options.directory,
		CanCreateDirectories: true,
		AllowsMultipleSelection: !!options.multiple,
		Directory: splitPath(options.defaultPath).Directory,
		Filters: options.directory ? undefined : filters(options.filters),
	});
	if (Array.isArray(result)) return result.length ? result : null;
	return result || null;
}

/** The native "Save as" dialog: the chosen path, or null when cancelled. */
export async function saveDialog(options: SaveDialogOptions = {}): Promise<string | null> {
	const { Directory, Filename } = splitPath(options.defaultPath);
	const path = await Dialogs.SaveFile({
		Title: options.title,
		Directory,
		Filename,
		CanCreateDirectories: true,
		Filters: filters(options.filters),
	});
	return path || null;
}

// System -------------------------------------------------------------------

export function openUrl(url: string): Promise<void> {
	if (!isDesktop) {
		window.open(url, "_blank", "noopener");
		return Promise.resolve();
	}
	return Browser.OpenURL(url);
}

/** Opens the system file manager with the file selected. */
export function revealItemInDir(path: string): Promise<void> {
	return invoke("reveal_item_in_dir", { path });
}

export function exitApp(): Promise<void> {
	return Application.Quit();
}

export function getVersion(): Promise<string> {
	return invoke<string>("app_version");
}

// Window -------------------------------------------------------------------

/** The main window, for the title bar drawn by the page. */
export const appWindow = {
	minimize: () => Window.Minimise(),
	toggleMaximize: () => Window.ToggleMaximise(),
	close: () => Window.Close(),
	isMaximized: () => Window.IsMaximised(),
	/** Calls `handler` after resizes, maximize and restore. */
	onResized(handler: () => void): UnlistenFn {
		const off = [
			Events.On(Events.Types.Common.WindowDidResize, handler),
			Events.On(Events.Types.Common.WindowMaximise, handler),
			Events.On(Events.Types.Common.WindowUnMaximise, handler),
			Events.On(Events.Types.Common.WindowRestore, handler),
		];
		return () => off.forEach((unlisten) => unlisten());
	},
	onFocusChanged(handler: (focused: boolean) => void): UnlistenFn {
		const off = [
			Events.On(Events.Types.Common.WindowFocus, () => handler(true)),
			Events.On(Events.Types.Common.WindowLostFocus, () => handler(false)),
		];
		return () => off.forEach((unlisten) => unlisten());
	},
};
