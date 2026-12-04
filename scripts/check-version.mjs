// Usage: bun scripts/check-version.mjs [vX.Y.Z]
// The app version lives in package.json (main.go embeds it; the packaging
// scripts read it). Fails when it is not X.Y.Z, when the Tauri files that are
// still around disagree with it, or when it differs from the given tag.
import { appendFileSync, existsSync, readFileSync } from "node:fs";

const path = (file) => new URL(`../${file}`, import.meta.url);
const read = (file) => readFileSync(path(file), "utf8");

const versions = [{ file: "package.json", version: JSON.parse(read("package.json")).version }];
// Optional while the Tauri sources remain in the repository.
if (existsSync(path("src-tauri/tauri.conf.json")))
	versions.push({ file: "src-tauri/tauri.conf.json", version: JSON.parse(read("src-tauri/tauri.conf.json")).version });
if (existsSync(path("src-tauri/Cargo.toml")))
	versions.push({
		file: "src-tauri/Cargo.toml",
		version: /^\[package\][\s\S]*?^version\s*=\s*"([^"]+)"/m.exec(read("src-tauri/Cargo.toml"))?.[1],
	});

for (const { file, version } of versions) console.log(`${String(version).padEnd(10)} ${file}`);

const version = versions[0].version;
// The Windows setup and the release tags need a plain X.Y.Z.
if (!/^\d+\.\d+\.\d+$/.test(String(version))) {
	console.error(`package.json version ${version} is not X.Y.Z.`);
	process.exit(1);
}
if (versions.some((v) => v.version !== version)) {
	console.error("Version files disagree. Update them together with package.json.");
	process.exit(1);
}

const tag = process.argv[2];
if (tag && tag !== `v${version}`) {
	console.error(`Tag ${tag} does not match version ${version}.`);
	process.exit(1);
}

if (process.env.GITHUB_OUTPUT) appendFileSync(process.env.GITHUB_OUTPUT, `version=${version}\n`);
