// Runs the desktop app in development: the Vite dev server for the interface
// (hot reload) and the Go backend, which proxies the interface from Vite.
// Restart it after changing Go code; `go run` rebuilds in seconds.
//
//   bun run app
import { spawn } from "node:child_process";
import { existsSync, mkdirSync, writeFileSync } from "node:fs";

const VITE_URL = "http://127.0.0.1:1420";

// The Go binary embeds dist/; dev mode serves from Vite, but the embed still
// needs the folder to hold a file.
if (!existsSync("dist/index.html")) {
	mkdirSync("dist", { recursive: true });
	writeFileSync("dist/index.html", "<!doctype html><title>LowQuery</title>");
}

const children = [];
const stop = (code = 0) => {
	for (const child of children) child.kill();
	process.exit(code);
};
process.on("SIGINT", () => stop(0));

const vite = spawn("bun", ["x", "vite"], { stdio: "inherit", shell: process.platform === "win32" });
children.push(vite);

async function viteReady() {
	for (let i = 0; i < 300; i++) {
		try {
			if ((await fetch(VITE_URL)).ok) return;
		} catch {
			// Not listening yet.
		}
		await new Promise((r) => setTimeout(r, 200));
	}
	throw new Error(`Vite did not start at ${VITE_URL}`);
}

await viteReady();
const app = spawn("go", ["run", "."], {
	stdio: "inherit",
	env: { ...process.env, FRONTEND_DEVSERVER_URL: VITE_URL },
});
children.push(app);
app.on("exit", (code) => stop(code ?? 0));
vite.on("exit", (code) => stop(code ?? 1));
