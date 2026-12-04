#!/usr/bin/env bash
# Builds the native Arch Linux package (pacman -U) with makepkg in an Arch
# container, from build/linux/lowquery (run packaging/linux/build.sh first):
#   build/release/LowQuery-<v>-linux-x86_64.pkg.tar.zst
# Needs Docker and python3.
set -euo pipefail
cd "$(dirname "$0")/../.."
source packaging/common.sh

version="$(app_version)"
if [ ! -x build/linux/lowquery ]; then
	echo "build/linux/lowquery is missing: run packaging/linux/build.sh first." >&2
	exit 1
fi
arch_build="$PWD/build/arch"
# The container leaves files owned by its build user.
rm -rf "$arch_build" 2>/dev/null || sudo rm -rf "$arch_build"
mkdir -p "$arch_build" "$RELEASE_DIR"
cp build/linux/lowquery "$arch_build/lowquery"
cp packaging/icons/128x128.png "$arch_build/lowquery.png"
cp packaging/arch/lowquery.desktop "$arch_build/lowquery.desktop"
python3 .github/scripts/render_pkgbuild.py local "$version" "$arch_build"
docker run --rm -v "$arch_build":/workspace -w /workspace archlinux:base-devel bash -c "
	useradd -m builder && chown -R builder:builder /workspace &&
	su builder -c 'makepkg -f --nodeps' &&
	pacman -Qip *.pkg.tar.zst && pacman -Qlp *.pkg.tar.zst
"
package="$(find "$arch_build" -maxdepth 1 -name 'lowquery-bin-*.pkg.tar.zst' ! -name '*-debug-*' | head -n 1)"
cp "$package" "$RELEASE_DIR/LowQuery-$version-linux-x86_64.pkg.tar.zst"
