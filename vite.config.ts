import { svelte } from "@sveltejs/vite-plugin-svelte";
import { caThemePlugin } from "@codeatlasdev/ui/vite";
import { defineConfig } from "vite";
import { theme } from "./src/theme.ts";

const debug = !!process.env.LQ_DEBUG_BUILD;

export default defineConfig({
	plugins: [caThemePlugin(theme), svelte()],
	// Keeps the Go build output visible in the dev terminal.
	clearScreen: false,
	server: {
		port: 1420,
		strictPort: true,
		host: "127.0.0.1",
		watch: { ignored: ["**/src-tauri/**", "**/internal/**", "**/bin/**", "**/*.go"] },
	},
	build: {
		// Builds are native per OS: WebView2 (Chromium) on Windows, WebKit on
		// macOS and Linux.
		target: process.platform === "win32" ? "chrome111" : "safari15",
		minify: !debug,
		sourcemap: debug,
	},
});
