#!/bin/sh
# Adds missing geodata to the config directory, then runs aster-core with the
# given arguments. A bind mount hides everything the image stores at the mount
# point, so the bundled files live elsewhere and are copied on start.
#
# Nothing here may keep the core from starting: failures are only reported.

src=/usr/share/aster-core/geodata
dst=/root/.config/mihomo

warn() {
    printf 'entrypoint: %s\n' "$1" >&2
}

# add_missing FILE [ALIAS...]
# Copies FILE unless it or one of the aliases is already there. The core
# ignores case when it looks for these files, so this check does as well.
add_missing() {
    file=$1
    for name in "$@"; do
        if ! found=$(find "$dst/" -maxdepth 1 -iname "$name"); then
            warn "cannot list $dst, continuing without adding $file"
            return
        fi
        if [ -n "$found" ]; then
            return
        fi
    done

    # Copy to a temporary name first: an interrupted copy must not leave a
    # truncated file that later starts would keep.
    if ! tmp=$(mktemp "$dst/.$file.XXXXXX"); then
        warn "cannot write to $dst, continuing without adding $file"
        return
    fi
    if cp "$src/$file" "$tmp"; then
        # mktemp creates the file as 0600. Some file systems have no modes.
        chmod 0644 "$tmp" 2>/dev/null
        if mv -f "$tmp" "$dst/$file"; then
            return
        fi
    fi
    rm -f "$tmp"
    warn "cannot copy $file to $dst, continuing without it"
}

mkdir -p "$dst"
# The core uses any of these three names as its GeoIP database.
add_missing geoip.metadb Country.mmdb geoip.db
add_missing geosite.dat
add_missing geoip.dat

exec /aster-core "$@"
