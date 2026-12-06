import { getVersion, invoke, isDesktop, listen, openUrl } from "../host";

export interface UpdatePolicy {
	/** installer, appimage, deb, rpm, package, portable or store. */
	channel: string;
	canInstall: boolean;
	target: string | null;
}

interface AvailableUpdate {
	version: string;
	notes: string;
}

/** Payload of the backend's `update-progress` event. */
interface UpdateProgress {
	version: string;
	received: number;
	/** Null when the server does not send the size. */
	total: number | null;
}

const RELEASES_URL = "https://github.com/LowBloat/LowQuery/releases/latest";
const FIRST_CHECK_MS = 5_000;
/** The manifest is a small file on GitHub; checking every minute means a new
 * release reaches open windows within a minute of being published. */
const CHECK_EVERY_MS = 60 * 1000;
/** Focus comes and goes quickly; at most one extra check per this long. */
const FOCUS_GAP_MS = 15 * 1000;

/** Why an installation cannot update itself, shown next to the download link. */
const MANUAL_HINT: Record<string, string> = {
	installer: "LowQuery is in a folder you cannot change: download the new version and replace it.",
	package: "Installed by the system package manager: update it there or download the new package.",
	appimage: "This AppImage is in a read-only folder: download the new AppImage to replace it.",
	portable: "Portable copy: download the new version and replace this one, or use the installer for automatic updates.",
};

function message(e: unknown): string {
	return e && typeof e === "object" && "message" in e ? String(e.message) : String(e);
}

/**
 * Automatic updates from GitHub Releases. The app checks shortly after it
 * opens, every minute and whenever the window comes back. A copy that
 * can update itself (Windows installer, macOS app, writable AppImage, .deb or
 * .rpm) downloads the signed update in the background; once it is verified and
 * ready, the sidebar offers "restart to update", which installs it right away.
 * Other formats (Arch package, portable copy) get a download link.
 */
class Updates {
	currentVersion = $state("");
	policy = $state<UpdatePolicy | null>(null);
	available = $state<AvailableUpdate | null>(null);
	checking = $state(false);
	/** Downloading in the background, before anyone asked. */
	downloading = $state(false);
	/** Downloaded and verified: a restart installs it. */
	ready = $state(false);
	installing = $state(false);
	/** Download progress from 0 to 1, or null when the size is unknown. */
	progress = $state<number | null>(null);
	error = $state<string | null>(null);
	dialogOpen = $state(false);
	/** The version found by the last check that is being or was downloaded. */
	private found: string | null = null;
	private timer: ReturnType<typeof setInterval> | undefined;
	private lastCheck = 0;
	private prefetching: Promise<void> | null = null;

	/** The sidebar offers the update once it is ready (or when it is manual). */
	get offered(): boolean {
		return this.available !== null && !this.downloading;
	}

	/** "Restart to update" once downloaded, "Update to" otherwise. */
	get label(): string {
		if (!this.available) return "";
		return this.ready ? `Restart to update to ${this.available.version}` : `Update to ${this.available.version}`;
	}

	/** Installed from the Microsoft Store, which updates it: no checks here. */
	get fromStore(): boolean {
		return this.policy?.channel === "store";
	}

	get manualHint(): string | null {
		if (!this.policy || this.policy.canInstall) return null;
		return MANUAL_HINT[this.policy.channel] ?? MANUAL_HINT.portable;
	}

	/** Starts background checks; safe to call once at startup. */
	start() {
		if (!isDesktop || this.timer) return;
		getVersion().then((v) => (this.currentVersion = v)).catch(() => {});
		void listen<UpdateProgress>("update-progress", ({ payload }) => {
			if (!this.downloading && !this.installing) return;
			this.progress = payload.total ? Math.min(1, payload.received / payload.total) : null;
		});
		setTimeout(() => this.check(false), FIRST_CHECK_MS);
		this.timer = setInterval(() => this.check(false), CHECK_EVERY_MS);
		const checkSoon = () => {
			if (Date.now() - this.lastCheck > FOCUS_GAP_MS) void this.check(false);
		};
		window.addEventListener("focus", checkSoon);
		// The window can come back from the tray or another desktop without focus.
		document.addEventListener("visibilitychange", () => {
			if (document.visibilityState === "visible") checkSoon();
		});
	}

	/** `interactive`: the user asked, so report "up to date" and errors. */
	async check(interactive: boolean): Promise<void> {
		if (this.checking || this.downloading || this.installing) {
			// Still downloading what was found: show it rather than nothing.
			if (interactive && this.available) this.dialogOpen = true;
			return;
		}
		this.checking = true;
		this.lastCheck = Date.now();
		if (interactive) this.error = null;
		try {
			this.policy ??= await invoke<UpdatePolicy>("update_policy");
			if (this.fromStore) {
				this.available = null;
				return;
			}
			const update = await invoke<AvailableUpdate | null>("update_check");
			if (!update) {
				this.found = null;
				this.available = null;
				this.ready = false;
				return;
			}
			// Already found this one: nothing to do until the restart. A background
			// download that failed is not repeated every minute; installing from
			// the dialog downloads it again.
			if (this.found === update.version) {
				if (interactive) this.dialogOpen = true;
				return;
			}
			this.found = update.version;
			this.ready = false;
			this.available = update;
			if (interactive) this.dialogOpen = true;
			if (this.policy.canInstall) this.prefetching = this.prefetch(update.version);
		} catch (e) {
			if (interactive) this.error = message(e);
		} finally {
			this.checking = false;
		}
	}

	/** Downloads and verifies in the background; the sidebar changes once it is ready. */
	private async prefetch(version: string): Promise<void> {
		this.downloading = true;
		this.progress = null;
		try {
			const got = await invoke<AvailableUpdate>("update_download", { version });
			if (this.found === version) this.accept(got);
		} catch {
			// The dialog falls back to download-and-install in one go.
		} finally {
			this.downloading = false;
			this.prefetching = null;
			if (!this.installing) this.progress = null;
		}
	}

	/** The backend may have found a newer release than the one asked for. */
	private accept(got: AvailableUpdate) {
		this.found = got.version;
		if (this.available?.version !== got.version) this.available = got;
		this.ready = true;
	}

	async install(): Promise<void> {
		const version = this.found;
		if (!version || !this.policy?.canInstall || this.installing) return;
		this.installing = true;
		this.error = null;
		try {
			// Clicked while the background download runs: let it finish first.
			if (this.prefetching) await this.prefetching;
			if (!this.ready) {
				this.progress = null;
				this.accept(await invoke<AvailableUpdate>("update_download", { version }));
			}
			this.progress = 1;
			// Installs, then the app closes and the new version starts.
			await invoke("update_install");
		} catch (e) {
			this.error = message(e);
			this.installing = false;
		}
	}

	async download(): Promise<void> {
		await openUrl(RELEASES_URL);
	}
}

export const updates = new Updates();
