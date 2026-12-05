#!/usr/bin/env bash
# Builds the Windows release files from the Go app, in Git Bash:
#   build/release/LowQuery-<v>-windows-x64-setup.exe     NSIS setup (updater file)
#   build/release/LowQuery-<v>-windows-x64-portable.zip  LowQuery.exe, README, LICENSE
# Needs dist/ (bun run build), Go and makensis (MAKENSIS overrides the path).
#
# The release signs in between, so the build runs in stages:
#   build.sh exe      build/windows/lowquery.exe
#   build.sh package  the setup and the zip from build/windows/lowquery.exe
#   build.sh          both
set -euo pipefail
cd "$(dirname "$0")/../.."
source packaging/common.sh

stage="${1:-all}"
case "$stage" in
exe | package | all) ;;
*)
	echo "usage: build.sh [exe|package]" >&2
	exit 2
	;;
esac
version="$(app_version)"
work=build/windows
mkdir -p "$RELEASE_DIR"

if [ "$stage" != package ]; then
	require_dist
	rm -rf "$work"
	mkdir -p "$work"

	# Icon, version information and manifest (DPI awareness, Common Controls 6),
	# compiled into a .syso that go build links into package main. Wails' own
	# build generates it the same way and deletes it afterwards.
	render packaging/windows/info.json "$version" "$work/info.json"
	render packaging/windows/lowquery.exe.manifest "$version" "$work/lowquery.exe.manifest"
	syso="$PWD/wails_windows_amd64.syso"
	trap 'rm -f "$syso"' EXIT
	wails3 generate syso -arch amd64 -icon packaging/icons/icon.ico \
		-manifest "$work/lowquery.exe.manifest" -info "$work/info.json" -out "$syso"

	GOOS=windows GOARCH=amd64 go build -tags production -trimpath \
		-ldflags "-s -w -H windowsgui" -o "$work/lowquery.exe" .
	rm -f "$syso"
fi
[ "$stage" = exe ] && exit 0

if [ ! -f "$work/lowquery.exe" ]; then
	echo "$work/lowquery.exe is missing: run build.sh exe first." >&2
	exit 1
fi

makensis="${MAKENSIS:-}"
if [ -z "$makensis" ]; then
	for candidate in makensis "/c/Program Files (x86)/NSIS/makensis.exe" "/c/Program Files/NSIS/makensis.exe"; do
		if command -v "$candidate" >/dev/null 2>&1; then
			makensis="$candidate"
			break
		fi
	done
fi
if [ -z "$makensis" ]; then
	echo "makensis not found: install NSIS 3 or set MAKENSIS." >&2
	exit 1
fi
setup="$RELEASE_DIR/LowQuery-$version-windows-x64-setup.exe"
MSYS_NO_PATHCONV=1 "$makensis" -V3 -WX -INPUTCHARSET UTF8 \
	"-DVERSION=$version" \
	"-DAPPEXE=$(cygpath -w "$PWD/$work/lowquery.exe")" \
	"-DOUTFILE=$(cygpath -w "$PWD/$setup")" \
	"$(cygpath -w "$PWD/packaging/windows/installer.nsi")"

portable="$work/portable"
mkdir -p "$portable"
cp "$work/lowquery.exe" "$portable/LowQuery.exe"
cp README.md LICENSE "$portable/"
zip="$RELEASE_DIR/LowQuery-$version-windows-x64-portable.zip"
rm -f "$zip"
powershell.exe -NoProfile -NonInteractive -Command \
	"Compress-Archive -Path '$(cygpath -w "$PWD/$portable")\\*' -DestinationPath '$(cygpath -w "$PWD/$zip")'"

ls -l "$RELEASE_DIR"
