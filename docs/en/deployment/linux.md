# Linux packages and systemd

::: tip Production walkthrough
To go from a release asset, file permissions, firewall, and systemd through verification, upgrade, and rollback, use [Linux VPS production deployment](/en/tutorials/linux-production).
:::

For now, get the `.gz`, `.deb`, or `.rpm` of [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main) from [Downloads](/en/downloads). No official numbered `v*` release has been published yet.

## Release packages

The release pipeline can produce:

- Debian/Ubuntu `.deb`
- RPM `.rpm`
- Arch/Pacman `.pkg.tar.zst`

A package install provides:

```text
/usr/bin/aster-core
/usr/bin/mihomo -> aster-core compatibility
/etc/mihomo/config.yaml
aster-core.service
aster-core@.service
```

## Verify before install

```sh
sha256sum --check --ignore-missing checksums.txt
```

Run this in the directory that holds the downloaded asset and `checksums.txt`. The list covers every asset of the release, so without `--ignore-missing` the files you did not download are reported as failures.

After the package is installed:

```sh
sudo /usr/bin/aster-core -d /etc/mihomo -t
```

## Directories and permissions

New package installs already set `config.yaml` to `0600`. Use the commands below after upgrading from an older package or when you created the file yourself:

```sh
sudo install -d -m 700 /etc/mihomo
sudo chmod 600 /etc/mihomo/config.yaml
sudo chmod 600 /etc/mihomo/aster-state.json* 2>/dev/null || true
```

If the service uses a dedicated user, change the owner to that account. The Aster store directory must be owned by the account that runs the service and must not be writable by group or other.

## Main service

```sh
sudo systemctl enable --now aster-core
sudo systemctl status aster-core
sudo journalctl -u aster-core -f
```

The unit runs:

```text
/usr/bin/aster-core -d /etc/mihomo
```

Reload:

```sh
sudo systemctl reload aster-core
```

The unit checks the configuration with `-t` first and signals the core only if the check passes. If it fails, the command reports an error and the service keeps running with its current configuration. The log shows the reason:

```sh
sudo journalctl -u aster-core -n 20 --no-pager
```

The check may log a `can't open cache file` warning because the running core is using `cache.db`. You can ignore it.

If a drop-in changes `-d` or `-f` in `ExecStart`, override `ExecReload` as well. Run `sudo systemctl edit aster-core`; the empty lines clear the original commands:

```ini
[Service]
ExecStart=
ExecStart=/usr/bin/aster-core -d /srv/aster-core
ExecReload=
ExecReload=/usr/bin/aster-core -d /srv/aster-core -t
ExecReload=/bin/kill -HUP $MAINPID
```

## Multiple instances

```sh
sudo systemctl enable --now aster-core@edge
```

Configuration directory:

```text
/etc/mihomo/edge
```

Each instance must use different:

- Proxy/listener ports
- Controller address
- TUN device/name
- Aster store
- Unix socket/named resource

Do not point two instances at the same Aster state. Store generation and locking prevent some conflicts, but runtime listener ownership still does not work.

## Capabilities

The package unit may grant:

- `CAP_NET_ADMIN`
- `CAP_NET_RAW`
- `CAP_NET_BIND_SERVICE`
- `CAP_SYS_TIME`
- `CAP_SYS_PTRACE`
- `CAP_DAC_READ_SEARCH`
- `CAP_DAC_OVERRIDE`

That set covers many Mihomo features and is high privilege. If you only run an HTTP/SOCKS client, create a custom unit with fewer capabilities.

The packaged unit also applies these limits:

- `/home`, `/root` and `/run/user` are read-only. Keep the configuration directory in `/etc/mihomo`. If it has to be in a home directory, set `ProtectHome=false` in a drop-in.
- New files are readable by their owner only (`UMask=0077`).
- The service cannot load kernel modules, read the kernel log, change cgroups or gain extra privileges.

The unit leaves `ProtectSystem`, `ProtectKernelTunables`, `ProtectClock` and `PrivateTmp` off because core updates, transparent proxying, NTP writes to the system clock and Unix sockets in `/tmp` need that access. If you use none of these, you can turn them on in a drop-in.

## Manual binary service

Example:

```ini
[Unit]
Description=Aster Core
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/aster-core -d /etc/mihomo
ExecReload=/usr/local/bin/aster-core -d /etc/mihomo -t
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=5
LimitNOFILE=infinity

[Install]
WantedBy=multi-user.target
```

TUN/transparent proxy needs extra capabilities. If you do not need them, do not copy the full package-unit privilege set.

## Geodata

The Docker image ships geodata. Binary/package deployments may download it on first use, or you may need to place it in the home directory yourself:

- `geoip.metadb`
- `GeoIP.dat`
- `GeoSite.dat`
- `ASN.mmdb`

If production has no outbound Internet, include and verify these in the deploy artifact.

## Upgrade/rollback

1. Back up `/etc/mihomo`.
2. Keep the old binary/package.
3. Run `-t` with the new binary.
4. Stop or reload the service.
5. Verify Controller, DNS, TCP, UDP, and managed users.
6. On a problem, restore the binary and a compatible state/config.

An unsupported Aster state version refuses to load. Do not hand-edit the `version` field to bypass that.
