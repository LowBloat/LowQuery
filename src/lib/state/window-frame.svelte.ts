import { appWindow, invoke, isDesktop, type UnlistenFn } from "../host";

/** The page background as `#rrggbb`, whatever color syntax the theme uses. */
function backgroundHex(): string {
	const canvas = document.createElement("canvas");
	canvas.width = canvas.height = 1;
	const context = canvas.getContext("2d");
	if (!context) return "";
	context.fillStyle = getComputedStyle(document.body).backgroundColor;
	context.fillRect(0, 0, 1, 1);
	const [r, g, b] = context.getImageData(0, 0, 1, 1).data;
	return `#${[r, g, b].map((v) => v.toString(16).padStart(2, "0")).join("")}`;
}

/** The window frame drawn by the title bar: maximized and focus state, and the
 * actions behind its buttons. Outside the desktop app (the browser dev mock)
 * there is no window to drive. */
class WindowFrame {
	maximized = $state(false);
	focused = $state(true);
	private unlisteners: UnlistenFn[] = [];

	/** The window starts hidden so the webview's white background never shows;
	 * this gives it the page background and shows it the first time. Theme
	 * changes call it again. */
	painted() {
		const background = backgroundHex();
		if (background && isDesktop) void invoke("window_painted", { background }).catch(() => {});
	}

	async start() {
		if (!isDesktop) return;
		try {
			this.unlisteners.push(
				appWindow.onResized(() => void this.refresh()),
				appWindow.onFocusChanged((focused) => (this.focused = focused)),
			);
		} catch {
			// Without events the buttons still work; only the icons may lag.
		}
		await this.refresh();
	}

	stop() {
		this.unlisteners.splice(0).forEach((unlisten) => unlisten());
	}

	private async refresh() {
		try {
			this.maximized = await appWindow.isMaximized();
		} catch {
			// Keep the last known state.
		}
	}

	minimize = () => void (isDesktop && appWindow.minimize().catch(() => {}));
	toggleMaximize = () => void (isDesktop && appWindow.toggleMaximize().then(() => this.refresh(), () => {}));
	close = () => void (isDesktop && appWindow.close().catch(() => {}));
}

export const windowFrame = new WindowFrame();
