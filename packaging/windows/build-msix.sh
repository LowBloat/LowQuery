#!/usr/bin/env bash
# Builds the MSIX package for the Microsoft Store, in Git Bash:
#   build/store/LowQuery-<v>-windows-x64.msix
# from build/windows/lowquery.exe (build.sh exe), so the Store gets the same
# executable as the setup. The package is unsigned: the Store signs it with the
# identity Partner Center reserved. To install it outside the Store, sign it
# with a certificate whose subject is PUBLISHER (see packaging/test).
#
# Needs the Windows 10/11 SDK (makeappx, makepri); WINDOWS_SDK_BIN overrides
# the folder holding them.
set -euo pipefail
cd "$(dirname "$0")/../.."
source packaging/common.sh

version="$(app_version)"
# Package/Identity/Publisher from Partner Center (Product identity).
publisher="${PUBLISHER:-CN=410B2CD6-64E3-4957-B02E-7559FA08B767}"
exe=build/windows/lowquery.exe
if [ ! -f "$exe" ]; then
	echo "$exe is missing: run packaging/windows/build.sh exe first." >&2
	exit 1
fi

sdk="${WINDOWS_SDK_BIN:-}"
if [ -z "$sdk" ]; then
	sdk="$(ls -d "/c/Program Files (x86)/Windows Kits/10/bin/"10.*/x64 2>/dev/null | sort -V | tail -n 1 || true)"
fi
if [ -z "$sdk" ] || [ ! -x "$sdk/makeappx.exe" ] || [ ! -x "$sdk/makepri.exe" ]; then
	echo "makeappx.exe and makepri.exe not found: install the Windows SDK or set WINDOWS_SDK_BIN." >&2
	exit 1
fi

work=build/msix
root="$work/root"
rm -rf "$work"
mkdir -p "$root" build/store
cp "$exe" "$root/lowquery.exe"
cp -r packaging/windows/msix/Assets "$root/Assets"
sed -e "s/@VERSION@/$version/g" -e "s/@PUBLISHER@/$publisher/g" \
	packaging/windows/msix/AppxManifest.xml > "$root/AppxManifest.xml"

# resources.pri indexes the scaled and unplated icons, so the Start menu and
# the taskbar pick the right size.
MSYS_NO_PATHCONV=1 "$sdk/makepri.exe" createconfig /cf "$(cygpath -w "$work/priconfig.xml")" /dq en-US /pv 10.0.0 /o
MSYS_NO_PATHCONV=1 "$sdk/makepri.exe" new /pr "$(cygpath -w "$root")" /cf "$(cygpath -w "$work/priconfig.xml")" \
	/mn "$(cygpath -w "$root/AppxManifest.xml")" /of "$(cygpath -w "$root/resources.pri")" /o

msix="build/store/LowQuery-$version-windows-x64.msix"
rm -f "$msix"
MSYS_NO_PATHCONV=1 "$sdk/makeappx.exe" pack /d "$(cygpath -w "$root")" /p "$(cygpath -w "$msix")" /o
ls -l build/store
