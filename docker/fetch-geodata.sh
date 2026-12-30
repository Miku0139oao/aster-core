#!/bin/sh
# Usage: fetch-geodata.sh <output directory>
#
# Downloads and verifies the geodata files that are bundled into the images.
# Optional environment variables, all available as Docker build arguments:
#
#   GEODATA_BASE                 where the files are, without the file name
#   GEODATA_SHA256_GEOIP_METADB  expected SHA-256 of geoip.metadb
#   GEODATA_SHA256_GEOSITE_DAT   expected SHA-256 of geosite.dat
#   GEODATA_SHA256_GEOIP_DAT     expected SHA-256 of geoip.dat
#
# Without an expected value the hash comes from <file>.sha256sum next to the
# file. That only detects a damaged download: whoever can replace the file can
# replace the hash as well.
set -eu

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
    echo "usage: fetch-geodata.sh <output directory>" >&2
    exit 2
fi

out=$1
base=${GEODATA_BASE:-https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest}
base=${base%/}
attempts=3

# try_fetch FILE EXPECTED_SHA256
try_fetch() {
    file=$1
    expected=$2

    if ! wget -q -T 60 -O "$tmp/$file" "$base/$file"; then
        echo "fetch-geodata: cannot download $file" >&2
        return 1
    fi
    if [ -z "$expected" ]; then
        if ! wget -q -T 60 -O "$tmp/$file.sha256sum" "$base/$file.sha256sum"; then
            echo "fetch-geodata: cannot download $file.sha256sum" >&2
            return 1
        fi
        expected=$(awk 'NR == 1 { print $1 }' "$tmp/$file.sha256sum" | tr -d '\r')
    fi
    expected=$(printf '%s' "$expected" | tr 'A-F' 'a-f')

    actual=$(sha256sum "$tmp/$file") || return 1
    actual=${actual%% *}
    if [ "$actual" != "$expected" ]; then
        echo "fetch-geodata: $file has SHA-256 $actual, expected '$expected'" >&2
        return 1
    fi

    chmod 0644 "$tmp/$file" && mv -f "$tmp/$file" "$out/$file"
}

# fetch FILE EXPECTED_SHA256
# The files are republished daily. When that happens between the two downloads
# they do not match, so every attempt fetches both again.
fetch() {
    attempt=1
    until try_fetch "$1" "$2"; do
        if [ "$attempt" -ge "$attempts" ]; then
            echo "fetch-geodata: giving up on $1 after $attempts attempts" >&2
            return 1
        fi
        attempt=$((attempt + 1))
        sleep 5
    done
}

mkdir -p "$out"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch geoip.metadb "${GEODATA_SHA256_GEOIP_METADB:-}" || exit 1
fetch geosite.dat "${GEODATA_SHA256_GEOSITE_DAT:-}" || exit 1
fetch geoip.dat "${GEODATA_SHA256_GEOIP_DAT:-}" || exit 1
