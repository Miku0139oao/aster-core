#!/usr/bin/env bash
# 用法:VERSION=... verify-assets.sh <目錄>
# 目錄內容必須跟目標表完全一致;pacman 套件缺少只警告(bsdtar 裝不到時會略過)。
set -euo pipefail
expected="$(mktemp)"
actual="$(mktemp)"
bash .github/scripts/expected-assets.sh > "$expected"
find "${1:?}" -maxdepth 1 -type f -printf '%f\n' | LC_ALL=C sort > "$actual"
missing="$(LC_ALL=C comm -23 "$expected" "$actual")"
extra="$(LC_ALL=C comm -13 "$expected" "$actual")"
if [[ -n "$extra" ]]; then
  printf 'unexpected asset: %s\n' $extra >&2
  exit 1
fi
fatal=0
for name in $missing; do
  case "$name" in
    *.pkg.tar.zst) echo "::warning::missing pacman package $name" ;;
    *) echo "missing asset: $name" >&2; fatal=1 ;;
  esac
done
exit "$fatal"
