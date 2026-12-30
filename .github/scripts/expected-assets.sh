#!/usr/bin/env bash
# 用法:VERSION=... expected-assets.sh
# 依 .github/build-targets.txt 印出一次發布應有的全部檔名(已排序)。
set -euo pipefail
: "${VERSION:?}"
{
  while read -r row goos _ _ _ _ _ output deb rpm pacman _; do
    case "$row" in ''|'#'*) continue ;; esac
    base="aster-core-$goos-$output-$VERSION"
    if [[ "$goos" == windows ]]; then echo "$base.zip"; else echo "$base.gz"; fi
    if [[ "$deb" != - ]]; then echo "$base.deb"; fi
    if [[ "$rpm" != - ]]; then echo "$base.rpm"; fi
    if [[ "$pacman" != - ]]; then echo "$base.pkg.tar.zst"; fi
  done < .github/build-targets.txt
  printf '%s\n' checksums.txt toolchain.tar.gz vendor.tar.gz version.txt
} | LC_ALL=C sort
