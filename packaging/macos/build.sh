#!/usr/bin/env bash
# Builds the macOS release files from the Go app, on macOS:
#   build/release/LowQuery-<v>-macos-universal.app.tar.gz  (updater file)
#   build/release/LowQuery-<v>-macos-universal.dmg         (skipped with MACOS_DMG=0)
# LowQuery.app is universal (arm64 + x86_64) and ad-hoc signed; the Tauri
# updater swaps it in for the installed bundle.
# Needs dist/ (bun run build), Go and the Xcode command line tools.
set -euo pipefail
cd "$(dirname "$0")/../.."
source packaging/common.sh

version="$(app_version)"
require_dist
work=build/macos
rm -rf "$work"
mkdir -p "$work" "$RELEASE_DIR"

# Wails needs cgo; Go 1.25+ and Wails 3 support macOS 12 and later.
export CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=12.0
export CGO_CFLAGS="-mmacosx-version-min=12.0" CGO_LDFLAGS="-mmacosx-version-min=12.0"
for arch in arm64 amd64; do
	GOOS=darwin GOARCH="$arch" go build -tags production -trimpath \
		-ldflags "-s -w" -o "$work/lowquery-$arch" .
done

app="$work/LowQuery.app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
lipo -create -output "$app/Contents/MacOS/lowquery" "$work/lowquery-arm64" "$work/lowquery-amd64"
chmod 755 "$app/Contents/MacOS/lowquery"
cp packaging/icons/icon.icns "$app/Contents/Resources/icon.icns"
render packaging/macos/Info.plist "$version" "$app/Contents/Info.plist"
plutil -lint "$app/Contents/Info.plist"

codesign --force --deep --sign - "$app"
codesign --verify --deep --strict --verbose=2 "$app"

# Entries rooted at LowQuery.app/ (no ./): the updater drops the first path
# component. COPYFILE_DISABLE keeps AppleDouble (._*) files out.
COPYFILE_DISABLE=1 tar -czf "$RELEASE_DIR/LowQuery-$version-macos-universal.app.tar.gz" -C "$work" LowQuery.app

if [ "${MACOS_DMG:-1}" != "0" ]; then
	staging="$work/dmg"
	mkdir -p "$staging"
	cp -R "$app" "$staging/"
	ln -s /Applications "$staging/Applications"
	dmg="$RELEASE_DIR/LowQuery-$version-macos-universal.dmg"
	# hdiutil fails now and then on CI machines with "Resource busy".
	for attempt in 1 2 3; do
		if hdiutil create -volname LowQuery -srcfolder "$staging" -fs HFS+ -format UDZO -ov "$dmg"; then
			break
		fi
		[ "$attempt" = 3 ] && exit 1
		sleep 10
	done
fi

ls -l "$RELEASE_DIR"
