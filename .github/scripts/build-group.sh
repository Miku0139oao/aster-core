#!/usr/bin/env bash
# 用法:build-group.sh <group>
# 目標表在 .github/build-targets.txt,一列一個對外產物。
# CHECK_ONLY=1:只編譯連結,不壓縮、不打包(PR 編譯檢查用)。
set -euo pipefail

group="${1:?usage: build-group.sh <group>}"
: "${VERSION:?}" "${PACKAGE_VERSION:?}" "${BUILDTIME:?}"
check_only="${CHECK_ONLY:-0}"
root="$PWD"
out="$root/dist"
work="$root/build-work"
const_pkg='github.com/Miku0139oao/aster-core/constant'
mkdir -p "$out" "$work"

have_bsdtar=1
command -v bsdtar >/dev/null 2>&1 || have_bsdtar=0

if [[ "$check_only" != 1 ]]; then
  cp .github/release/.fpm_systemd .fpm
  # fpm keeps these modes in the packages. Users store secrets in config.yaml.
  chmod 0600 .github/release/config.yaml
  chmod 0644 .github/release/aster-core.service .github/release/aster-core@.service LICENSE
fi

package() { # <deb|rpm|pacman> <架構> <副檔名> <工作目錄> <產物名稱>
  fpm -t "$1" -v "$PACKAGE_VERSION" -p "$out/$5-$VERSION.$3" --architecture "$2" \
    "$4/aster-core=/usr/bin/aster-core" "$4/mihomo=/usr/bin/mihomo"
}

compress() { # <goos> <工作目錄> <產物名稱>
  cd "$2"
  if [[ "$1" == windows ]]; then
    cp aster-core.exe "$3.exe"
    touch -d "$BUILDTIME" "$3.exe"
    TZ=UTC zip -X -q "$out/$3-$VERSION.zip" "$3.exe"
  else
    cp aster-core "$3"
    touch -d "$BUILDTIME" "$3"
    # 不可以加 -n,也不可以改成從 stdin 壓縮:更新器用 gzip 標頭裡的檔名
    # 找解壓後的執行檔(component/updater/update_core.go 的 gzFileUnpack)。
    gzip -c "$3" > "$out/$3-$VERSION.gz"
  fi
}

pids=()
built=0
while read -r -u 3 row goos goarch goamd64 go386 goarm gomips output deb rpm pacman ndk; do
  [[ "$row" == "$group" ]] || continue
  built=$((built + 1))
  name="aster-core-$goos-$output"
  dir="$work/$name"
  mkdir -p "$dir"
  exe=aster-core
  if [[ "$goos" == windows ]]; then exe=aster-core.exe; fi

  # 表裡的 "-" 代表空值,空字串等同沒設。
  build_env=(GOOS="$goos" GOARCH="$goarch" GOAMD64="${goamd64#-}" GO386="${go386#-}"
    GOARM="${goarm#-}" GOMIPS="${gomips#-}" CGO_ENABLED=0)
  link_mode='-extldflags --static'
  if [[ "$ndk" != - ]]; then
    build_env+=(CGO_ENABLED=1 CC="${ANDROID_NDK_BIN:?}/$ndk-clang")
    link_mode=''
  fi
  ldflags="$link_mode -X '$const_pkg.Version=$VERSION' -X '$const_pkg.BuildTime=$BUILDTIME' -X '$const_pkg.ReleaseAsset=$name' -w -s -buildid="

  echo "::group::$name"
  time env "${build_env[@]}" go build -o "$dir/$exe" -tags with_gvisor -trimpath -ldflags "$ldflags" .
  echo "::endgroup::"

  if [[ "$check_only" == 1 ]]; then
    rm -rf "$dir"
    continue
  fi

  # 壓縮與打包都是單執行緒,放背景跟下一個編譯並行。
  (compress "$goos" "$dir" "$name") & pids+=($!)
  if [[ "$goos" == linux ]]; then ln -sfn aster-core "$dir/mihomo"; fi
  if [[ "$deb" != - ]]; then package deb "$deb" deb "$dir" "$name" & pids+=($!); fi
  if [[ "$rpm" != - ]]; then package rpm "$rpm" rpm "$dir" "$name" & pids+=($!); fi
  if [[ "$pacman" != - ]]; then
    if [[ "$have_bsdtar" == 1 ]]; then
      package pacman "$pacman" pkg.tar.zst "$dir" "$name" & pids+=($!)
    else
      echo "::warning::bsdtar unavailable; skip pacman package for $name"
    fi
  fi
done 3< .github/build-targets.txt

if [[ "$built" == 0 ]]; then
  echo "no target in group '$group'" >&2
  exit 1
fi
failed=0
for pid in "${pids[@]}"; do
  wait "$pid" || failed=1
done
exit "$failed"
