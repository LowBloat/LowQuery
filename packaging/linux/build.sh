#!/usr/bin/env bash
# Builds the Linux release files from the Go app (x86_64):
#   build/release/LowQuery-<v>-linux-x64.deb               (updater file)
#   build/release/LowQuery-<v>-linux-x64.rpm               (updater file)
#   build/release/LowQuery-<v>-linux-x64.AppImage          (updater file)
#   build/release/LowQuery-<v>-linux-x64-portable.tar.gz   LowQuery, README, LICENSE
# and build/linux/lowquery, which packaging/arch/build.sh packages for pacman.
# Needs dist/ (bun run build), Go, a C compiler, libgtk-3-dev and
# libwebkit2gtk-4.1-dev. Build on the oldest distro the AppImage should run on
# (the release uses Ubuntu 22.04, as the Tauri builds did).
set -euo pipefail
cd "$(dirname "$0")/../.."
source packaging/common.sh

NFPM_VERSION=v2.48.0
LINUXDEPLOY_TAG=1-alpha-20251107-1
LINUXDEPLOY_SHA256=c20cd71e3a4e3b80c3483cef793cda3f4e990aca14014d23c544ca3ce1270b4d

version="$(app_version)"
require_dist
work=build/linux
rm -rf "$work"
mkdir -p "$work" "$RELEASE_DIR"

# gtk3: WebKitGTK 4.1 and GTK 3, which the Tauri builds used; Wails' default
# Linux backend is GTK 4 with WebKitGTK 6.0.
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -tags production,gtk3 -trimpath \
	-ldflags "-s -w" -o "$work/lowquery" .

# .deb and .rpm (package low-query, /usr/bin/lowquery, as Tauri's).
export VERSION="$version"
for format in deb rpm; do
	go run "github.com/goreleaser/nfpm/v2/cmd/nfpm@$NFPM_VERSION" package \
		--config packaging/linux/nfpm.yaml --packager "$format" \
		--target "$RELEASE_DIR/LowQuery-$version-linux-x64.$format"
done

# AppImage: wails3 copies the WebKit helper processes in and runs linuxdeploy
# with its GTK plugin. linuxdeploy is pinned here; wails3 would otherwise
# download the "continuous" build.
appimage="$work/appimage"
mkdir -p "$appimage"
curl -fsSL -o "$appimage/linuxdeploy-x86_64.AppImage" \
	"https://github.com/linuxdeploy/linuxdeploy/releases/download/$LINUXDEPLOY_TAG/linuxdeploy-x86_64.AppImage"
echo "$LINUXDEPLOY_SHA256  $appimage/linuxdeploy-x86_64.AppImage" | sha256sum -c -
cp packaging/icons/128x128@2x.png "$work/lowquery.png"
wails3 generate appimage -binary "$work/lowquery" -icon "$work/lowquery.png" \
	-desktopfile packaging/linux/LowQuery.desktop -outputdir "$work" -builddir "$appimage"
mv "$work/lowquery-x86_64.AppImage" "$RELEASE_DIR/LowQuery-$version-linux-x64.AppImage"
chmod 755 "$RELEASE_DIR/LowQuery-$version-linux-x64.AppImage"

portable="$work/portable"
mkdir -p "$portable"
cp "$work/lowquery" "$portable/LowQuery"
chmod 755 "$portable/LowQuery"
cp README.md LICENSE "$portable/"
tar -czf "$RELEASE_DIR/LowQuery-$version-linux-x64-portable.tar.gz" -C "$portable" .

ls -l "$RELEASE_DIR"
