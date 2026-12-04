# Shared by the packaging scripts. Source it from the repository root.
#
# Release files go to build/release/ (git-ignored) under the names the
# releases have always used; intermediate files stay in build/<platform>/.

RELEASE_DIR=build/release

# The Wails version in go.mod, so the wails3 tool matches the library.
wails_version() {
	go list -m -f '{{.Version}}' github.com/wailsapp/wails/v3
}

wails3() {
	local tags=""
	# On Linux the CLI links WebKitGTK through cgo; gtk3 picks WebKitGTK 4.1.
	if [ "$(uname -s)" = Linux ]; then
		tags=gtk3
	fi
	go run -tags "$tags" "github.com/wailsapp/wails/v3/cmd/wails3@$(wails_version)" "$@"
}

# VERSION from the environment (the release passes the checked tag version,
# CI a test version), otherwise package.json, which main.go embeds.
app_version() {
	local version="${VERSION:-}"
	if [ -z "$version" ]; then
		version="$(sed -nE 's/^[[:space:]]*"version":[[:space:]]*"([^"]+)".*/\1/p' package.json | head -n 1)"
	fi
	if ! [[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
		echo "Version '$version' is not X.Y.Z." >&2
		return 1
	fi
	printf '%s\n' "$version"
}

# main.go embeds dist/, so the interface has to be built first.
require_dist() {
	if [ ! -f dist/index.html ]; then
		echo "dist/index.html is missing: run 'bun run build' first." >&2
		return 1
	fi
}

# Replaces @VERSION@ in a template.
render() {
	sed "s/@VERSION@/$2/g" "$1" > "$3"
}

# <file>.sha256 next to every release file, in sha256sum's format.
write_checksums() {
	local dir="$1" file hash
	for file in "$dir"/*; do
		case "$file" in *.sig | *.sha256) continue ;; esac
		[ -f "$file" ] || continue
		if command -v sha256sum >/dev/null 2>&1; then
			hash="$(sha256sum "$file" | cut -d ' ' -f 1)"
		else
			hash="$(shasum -a 256 "$file" | cut -d ' ' -f 1)"
		fi
		printf '%s  %s\n' "$hash" "$(basename "$file")" > "$file.sha256"
	done
}
