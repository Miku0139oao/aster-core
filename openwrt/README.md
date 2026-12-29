# OpenWrt package

The `aster-core` package provides the virtual `mihomo` package and registers
`/usr/libexec/aster-core` as `/usr/bin/mihomo` through OpenWrt alternatives.
Nikki can therefore use Aster Core without changes to its init script or LuCI
application.

## Build

Use OpenWrt 25.12 or newer with the packages feed enabled. Aster Core needs Go
1.27, which the 24.10 packages feed does not have. On 24.10, use the
[prebuilt binary](#install-without-building) instead.

```sh
cp -r openwrt/aster-core /path/to/openwrt/package/aster-core
cd /path/to/openwrt
./scripts/feeds update packages
./scripts/feeds install golang1.27 upx
make menuconfig
make package/aster-core/compile V=s
```

Select `Network -> aster-core` in `menuconfig`. The package uses the
`with_gvisor` build tag to match the TUN feature set expected by Nikki. It
strips and UPX-packs the binary to avoid exhausting small router overlays.

The in-tree recipe follows `main` and sets `PKG_MIRROR_HASH:=skip` for
development. Before publishing it in a feed, set `PKG_SOURCE_VERSION` to a
released tag or full commit ID, run the download step, and replace `skip` with
the generated source archive hash.

To package the current working tree without fetching GitHub, pass its absolute
Linux path to the SDK build:

```sh
make package/aster-core/compile V=s ASTER_CORE_LOCAL_SOURCE=/path/to/aster-core
```

### Version string

The package version is a date, such as `2026.12.27`. The version printed by
`mihomo -v` is separate and shows where the source came from:

| Source | Version |
| --- | --- |
| `PKG_SOURCE_VERSION` is a full 40-character commit ID | `alpha-main-<first 7 characters>` |
| `PKG_SOURCE_VERSION` is a branch or tag, or `ASTER_CORE_LOCAL_SOURCE` is set | `alpha-openwrt-<package version>` |

Set `ASTER_CORE_VERSION` to use your own string. Clean the package first so
that an earlier build is not reused:

```sh
make package/aster-core/clean
make package/aster-core/compile V=s ASTER_CORE_VERSION=alpha-openwrt-custom
```

Keep the `alpha-` prefix. It makes the built-in updater use the
`Prerelease-main` release, which is where builds are published. The updater
only checks whether the two version strings are equal, so a dashboard keeps
offering an update whenever your string differs from the published one, even if
your build is newer.

## Install with Nikki

On Nikki releases that use a separate Mihomo package, replace that package with
Aster Core and keep `nikki` and `luci-app-nikki` installed.

OpenWrt 25.12 and newer use apk. Name only the Mihomo package that is
installed:

```sh
apk del mihomo-meta
apk add --allow-untrusted ./aster-core-*.apk
apk add nikki luci-app-nikki
```

apk may keep `mihomo-meta` at the first step because Nikki still needs a
`mihomo` provider. Installing Aster Core then replaces it.
`--allow-untrusted` is needed because a package you built yourself is not
signed with a key the router trusts.

On systems that still use opkg:

```sh
opkg remove mihomo-meta mihomo-alpha --force-depends
opkg install ./aster-core_*.ipk
opkg install nikki luci-app-nikki
```

`--force-depends` only bridges the package replacement: install Aster Core
immediately afterward so Nikki's virtual `mihomo` dependency is satisfied
again.

Newer Nikki packages may bundle their core and provide `mihomo` themselves.
Do not remove Nikki in that case. Install `aster-core` alongside it; Aster's
higher alternatives priority selects `/usr/libexec/aster-core`, and removing
`aster-core` restores Nikki's bundled core.

Verify the compatibility path and the active profile before enabling traffic
hijacking:

```sh
readlink -f /usr/bin/mihomo
/usr/bin/mihomo -v
/usr/bin/mihomo -d /etc/nikki/run -t
/etc/init.d/nikki restart
```

`readlink` should resolve to `/usr/libexec/aster-core`. Aster intentionally
keeps `Mihomo Meta` in `-v` output because Nikki's LuCI backend parses that
string.

## Install without building

Every `Prerelease-main` release has prebuilt binaries. Print the router's
package architecture:

```sh
. /etc/openwrt_release; echo "$DISTRIB_ARCH"
```

Then pick the matching download name:

| OpenWrt architecture | Download name |
| --- | --- |
| `x86_64` | `amd64-v1` |
| `aarch64_*` | `arm64` |
| `arm_cortex-a7*` | `armv7` |
| `mipsel_24kc` | `mipsle-softfloat` |

Other names are in the `output` column of the `linux` rows in
[`.github/build-targets.txt`](../.github/build-targets.txt).

Download the binary and check it. Change `arch` to your download name:

```sh
cd /tmp
arch=arm64
base=https://github.com/Miku0139oao/aster-core/releases/download/Prerelease-main

wget -O version.txt "$base/version.txt"
wget -O checksums.txt "$base/checksums.txt"
file="aster-core-linux-${arch}-$(cat version.txt).gz"
wget -O "$file" "$base/$file"

grep -F "  ./$file" checksums.txt > aster-core.sha256 && sha256sum -c aster-core.sha256
```

The last command must print `OK`. BusyBox `sha256sum` has no
`--ignore-missing`, so `grep` first selects the line for this file. If the check
fails, download all three files again: the release may have been replaced in
between.

Install the binary and point `/usr/bin/mihomo` at it:

```sh
mkdir -p /usr/libexec
gzip -dc "$file" > /usr/libexec/aster-core.new &&
  chmod 0755 /usr/libexec/aster-core.new &&
  mv /usr/libexec/aster-core.new /usr/libexec/aster-core &&
  ln -sf /usr/libexec/aster-core /usr/bin/mihomo
/usr/bin/mihomo -v
```

The prebuilt binary is not UPX-packed, so check the free space with
`df -h /overlay` first. If the first command fails, delete
`/usr/libexec/aster-core.new`; the previous core is still in place.

The package manager does not know about these files:

- Keep the installed Mihomo package, or the Nikki package that bundles a core.
  Nikki still needs it to satisfy its `mihomo` dependency.
- Install the packages Aster Core uses if they are missing: `ca-bundle`,
  `ip-full`, `kmod-inet-diag`, `kmod-tun` and `kmod-sched-bpf`.
- Installing, upgrading or removing a package that provides `/usr/bin/mihomo`
  may rewrite the link. Run `/usr/bin/mihomo -v` afterward, and repeat the
  `ln -sf` command if it does not print the version you installed.

## Update

If you installed the `aster-core` package, update it by installing a newer
package. The dashboard's core update replaces the binary directly. The package
manager still records the old version, and a later package operation may put the
old binary back. The replacement is also not UPX-packed and takes more overlay
space.

If you installed a prebuilt binary, repeat the steps above or use the dashboard,
then restart Nikki.

## Compatibility notes

- Nikki redirect, TPROXY, TUN, DNS hijacking, controller API, and SIGHUP reload
  use interfaces retained from Mihomo.
- VLESS XHTTP is included in the normal `with_gvisor` build. It supports
  `auto`, `stream-one`, `stream-up`, and `packet-up`, HTTP/1.1, HTTP/2,
  HTTP/3, XMUX reuse, split download settings, REALITY, and VLESS Encryption.
- Proxy groups with `type: relay` are not supported. Replace them with
  `dialer-proxy` chains before testing a profile.
- Test redirect, TPROXY TCP/UDP, TUN, IPv4, IPv6, and DNS hijacking separately
  on the target router before production rollout.

Nikki subscriptions can use the regular Mihomo XHTTP form:

```yaml
proxies:
  - name: vless-xhttp
    type: vless
    server: proxy.example.com
    port: 443
    uuid: 00000000-0000-0000-0000-000000000000
    udp: true
    tls: true
    servername: proxy.example.com
    client-fingerprint: chrome
    network: xhttp
    xhttp-opts:
      path: /xhttp
      mode: auto
```
