import { getVersion, invoke, isDesktop, openUrl } from "../host";

export interface UpdatePolicy {
	/** installer, appimage, deb, rpm, package or portable. */
	channel: string;
	canInstall: boolean;
	target: string | null;
}

interface AvailableUpdate {
	version: string;
	notes: string;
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
	package: "Installed by the system package manager: update it there or download the new package.",
	appimage: "This AppImage is in a read-only folder: download the new AppImage to replace it.",
	portable: "Portable copy: download the new version and replace this one, or use the installer for automatic updates.",
};

/**
 * New versions from GitHub Releases. The app checks shortly after it opens,
 * every minute and whenever the window comes back, and offers the download
 * link. Installing in place returns with the installers of this build.
 */
class Updates {
	currentVersion = $state("");
	policy = $state<UpdatePolicy | null>(null);
	available = $state<AvailableUpdate | null>(null);
	checking = $state(false);
	downloading = $state(false);
	/** Downloaded and verified: a restart installs it. */
	ready = $state(false);
	installing = $state(false);
	/** Download progress from 0 to 1, or null when the size is unknown. */
	progress = $state<number | null>(null);
	error = $state<string | null>(null);
	dialogOpen = $state(false);
	private timer: ReturnType<typeof setInterval> | undefined;
	private lastCheck = 0;

	get offered(): boolean {
		return this.available !== null && !this.downloading;
	}

	get label(): string {
		if (!this.available) return "";
		return this.ready ? `Restart to update to ${this.available.version}` : `Update to ${this.available.version}`;
	}

	get manualHint(): string | null {
		if (!this.policy || this.policy.canInstall) return null;
		return MANUAL_HINT[this.policy.channel] ?? MANUAL_HINT.portable;
	}

	/** Starts background checks; safe to call once at startup. */
	start() {
		if (!isDesktop || this.timer) return;
		getVersion().then((v) => (this.currentVersion = v)).catch(() => {});
		setTimeout(() => this.check(false), FIRST_CHECK_MS);
		this.timer = setInterval(() => this.check(false), CHECK_EVERY_MS);
		const checkSoon = () => {
			if (Date.now() - this.lastCheck > FOCUS_GAP_MS) void this.check(false);
		};
		window.addEventListener("focus", checkSoon);
		document.addEventListener("visibilitychange", () => {
			if (document.visibilityState === "visible") checkSoon();
		});
	}

	/** `interactive`: the user asked, so report "up to date" and errors. */
	async check(interactive: boolean): Promise<void> {
		if (this.checking) return;
		this.checking = true;
		this.lastCheck = Date.now();
		if (interactive) this.error = null;
		try {
			this.policy ??= await invoke<UpdatePolicy>("update_policy");
			this.available = await invoke<AvailableUpdate | null>("update_check");
			if (interactive && this.available) this.dialogOpen = true;
		} catch (e) {
			if (interactive) this.error = e && typeof e === "object" && "message" in e ? String(e.message) : String(e);
		} finally {
			this.checking = false;
		}
	}

	async install(): Promise<void> {
		await this.download();
	}

	async download(): Promise<void> {
		await openUrl(RELEASES_URL);
	}
}

export const updates = new Updates();
