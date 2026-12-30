<p align="center">
  <img src="docs/logo.png" width="160" alt="Aster Core logo">
</p>

<h1 align="center">Aster Core</h1>

<p align="center">
  A client-first Mihomo-based proxy core with AnyTLS + REALITY, upstream fixes, and performance improvements.
</p>

<p align="center">
  <strong>English</strong> · <a href="README.zh-TW.md">繁體中文</a> · <a href="https://astercore.fubukishop.app/">Documentation</a>
</p>

<p align="center">
  <a href="https://github.com/Miku0139oao/aster-core/actions/workflows/build.yml">
    <img src="https://github.com/Miku0139oao/aster-core/actions/workflows/build.yml/badge.svg?branch=main" alt="Build and test status">
  </a>
  <a href="https://goreportcard.com/report/github.com/Miku0139oao/aster-core">
    <img src="https://goreportcard.com/badge/github.com/Miku0139oao/aster-core?style=flat-square" alt="Go Report Card">
  </a>
  <img src="https://img.shields.io/github/go-mod/go-version/Miku0139oao/aster-core/main?style=flat-square" alt="Go version">
  <a href="https://github.com/Miku0139oao/aster-core/releases">
    <img src="https://img.shields.io/github/v/release/Miku0139oao/aster-core?display_name=tag&sort=semver&style=flat-square" alt="Latest release">
  </a>
  <a href="LICENSE">
    <img src="https://img.shields.io/github/license/Miku0139oao/aster-core?style=flat-square" alt="GPL-3.0 license">
  </a>
</p>

Aster Core is a client-oriented fork of [MetaCubeX/mihomo](https://github.com/MetaCubeX/mihomo) for desktops, routers, and gateways. It keeps Mihomo YAML, routing, DNS, TUN, proxy groups, and the Clash-compatible API while adding AnyTLS + REALITY, upstream fixes, and performance improvements. Remote servers may run Xray, sing-box, SideraCore, or another compatible implementation.

Built-in VLESS/AnyTLS listeners and live user management are available for deployments that need Aster on the server as well.

The current upstream baseline is Mihomo `v1.19.29` at commit `e26714a181ac0e2fa803453c0a8e9a9ce94e31cb`. See [NOTICE.md](NOTICE.md) and [UPSTREAM.md](UPSTREAM.md) for provenance and the upstream update policy.

> [!IMPORTANT]
> Aster Core reads Mihomo YAML, not sing-box or Xray JSON. Add the connection parameters supplied by the server under `proxies`, or import a supported share link.

## Contents

- [Highlights](#highlights)
- [How Aster differs from Mihomo](#how-aster-differs-from-mihomo)
- [AnyTLS + REALITY](#anytls--reality)
- [Tsubasa v2](#tsubasa-v2)
- [Supported capabilities](#supported-capabilities)
- [Documentation site](#documentation-site)
- [Quick start](#quick-start)
- [Configuration](#configuration)
- [Aster user management](#aster-user-management)
- [Deployment](#deployment)
- [Command-line reference](#command-line-reference)
- [Architecture](#architecture)
- [Development](#development)
- [Compatibility and operational notes](#compatibility-and-operational-notes)
- [License and credits](#license-and-credits)

## Highlights

- Client-first operation for desktop, mobile, router, gateway, and TUN use cases.
- Mihomo-compatible YAML, rule engine, proxy providers, rule providers, and Clash-compatible REST API.
- HTTP, SOCKS5, mixed, transparent proxy, and TUN local inbounds.
- Broad outbound protocol support, including VLESS/XHTTP, VMess, Shadowsocks, Trojan, AnyTLS, Hysteria, TUIC, WireGuard, OpenVPN, Tailscale, Tsubasa v2, and more.
- Integrated DNS server with fake-IP, hosts, policy routing, cache, and DoH/DoT/DoQ/DHCP upstream support.
- `select`, `url-test`, `fallback`, and `load-balance` proxy groups with health checks.
- Domain, GeoIP, GeoSite, IP/CIDR, ASN, process, port, inbound, user, network, and logical routing rules.
- AnyTLS + REALITY outbound support, including `anytls://` REALITY link import.
- Tsubasa v2 outbound with TCP streams, UDP datagrams, FEC, obfuscation, QUIC/TLS look, fake-TCP, relay chains (`via`), extra addresses, multipath, and `tsubasa://` link import.
- Optional AnyTLS + REALITY server listeners and live VLESS/AnyTLS user CRUD for advanced deployments.
- Per-principal upload, download, and active-connection accounting.
- Persistent global, device, rule, proxy, and proxy-group traffic governance with rolling quotas and compressed reports.
- Durable Aster state with locking, generation checks, a redundant backup, and restrictive file permissions.
- Fixes Mihomo issues affecting configuration reloads, reconnects, Hysteria UDP, VLESS packets, XHTTP shutdown, DNS responses, and core updates.
- Reduces repeated searches, data copies, connection scans, and state-file writes in busy deployments.
- Linux, Windows, macOS, Android, and FreeBSD build targets; OpenWrt/Nikki integration is included.

## How Aster differs from Mihomo

Aster keeps Mihomo configuration and most Mihomo features, then adds:

- AnyTLS + REALITY client support and share-link import.
- Tsubasa v2 outbound support and direct `tsubasa://` share-link import.
- Fixes for reloads, reconnects, UDP, DNS, and core updates.
- Lower unnecessary CPU, memory, and disk work under busy workloads.
- Optional VLESS and AnyTLS server-user management.
- Aster-native packages and OpenWrt/Nikki integration.

See the [plain-language comparison](docs/reference/mihomo-differences.md) for details.

## AnyTLS + REALITY

Aster supports AnyTLS + REALITY. In a normal setup, Xray, sing-box, SideraCore, or a provider supplies the node address, port, password, SNI, public key, and short ID. Enter those values in Aster:

```yaml
proxies:
  - name: edge-anytls-reality
    type: anytls
    server: proxy.example.com
    port: 443
    password: "replace-with-a-long-random-password"
    sni: www.microsoft.com
    client-fingerprint: chrome
    reality-opts:
      public-key: <server-public-key>
      short-id: 0123456789abcdef
    udp: true
```

Aster also imports and emits the corresponding share-link form:

```text
anytls://<password>@proxy.example.com:443?security=reality&sni=www.microsoft.com&fp=chrome&pbk=<server-public-key>&sid=0123456789abcdef#Aster-AnyTLS-REALITY
```

Do not copy Xray or sing-box JSON fields directly into this YAML; use the connection values delivered by the server. Aster can also host its own AnyTLS + REALITY listener for testing, an all-Aster environment, or specialized deployments. That optional path supports live passwords and managed subscriptions. See the [client-first tutorial](docs/tutorials/anytls-reality.md) and [field reference](docs/reference/anytls-reality.md).

## Tsubasa v2

Aster includes a built-in Tsubasa v2 client for the [Tsubasa](https://github.com/AFK-in-RL/tsubasa) tunnel and VPN. A `tsubasa` outbound carries TCP connections as reliable streams and UDP datagrams over one session, with the handshake's Argon2id/X25519/ML-KEM chain, optional stream FEC, obfuscation, QUIC/TLS look handshakes, fake-TCP transport, relay chains (`via`), extra addresses (`also`), and multipath `paths`:

```yaml
proxies:
  - name: tsubasa
    type: tsubasa
    server: proxy.example.com
    port: 15300
    password: "replace-with-the-server-password"
    udp: true
    paths: 1
    mtu: 1452
    fec: false
    transport: udp          # udp, faketcp, auto, faketcp-auto
    obfs: false
    obfs-prefix: none       # none or tls (requires obfs)
    # look: quic            # quic (with look-name) or tls (fake-TCP only)
    # look-name: example.com
    # sni: example.com      # alias for look-name
    # also: "[2001:db8::1]:15300,203.0.113.2"
    # via: "relay-password" # or via-password
```

Supported modes and limitations:

- **Transport:** `udp` (default) sends Tsubasa packets directly over UDP. `faketcp` wraps them in a synthetic TCP handshake over raw IPv4/IPv6 sockets (Linux only, requires `CAP_NET_RAW` / root). `auto` and `faketcp-auto` try UDP first for up to 5 seconds during the handshake and then fall back to fake-TCP (changing `look: quic` to `look: tls` under fake-TCP). Unlike upstream's bandwidth-driven mode, Aster does not switch transports mid-session after the handshake succeeds. Because fake-TCP uses raw sockets, `dialer-proxy`, `interface-name`, and `routing-mark` are rejected for `faketcp`, `auto`, `faketcp-auto`, and `look: tls`.
- **Look:** `look: quic` needs `look-name` (or `sni`) and a UDP-capable transport (`udp`, `auto`, or `faketcp-auto`); it wraps the handshake in a browser-like QUIC Initial flight with ECH. `look: tls` needs `look-name`/`sni` and `transport: faketcp` and wraps fake-TCP segments as TLS records. `look` and `obfs` are mutually exclusive. Look modes use the classic 12-byte session header (the `cap312` flow-comeback exchange is not advertised).
- **Obfs:** `obfs: true` with `obfs-prefix: tls` adds the fake TLS-record prefix; works with UDP, fake-TCP, and `via`.
- **Also:** `also` lists up to 15 extra server addresses (IP or IP:port, comma-separated, with IPv6 ports bracketed as `[addr]:port`) for `udp`, `auto`, and `faketcp-auto` only; it cannot be combined with `via` or `look: tls`. Every listed address is a candidate session path: entries whose dial returns an error are skipped, and the initial handshake is tried on connected paths in order until one answers (failed candidates are closed). Look modes then join further paths best-effort within a bounded timeout and skip failed joins; plain UDP and fake-TCP keep subsequent paths as multipath sockets, so an address that dials but never answers can still appear in path rotation.
- **Via:** `via` is the password of the first relay node (`tsubasa-tun -carry-listen` or `tsubasa-middle`). Aster opens the outer session to `server:port` with `via` and carries the inner end-server session with `password` over it; the outer hop supports classic/obfs/QUIC-look/TLS-look transports and can use multiple `paths`.
- **Server requirements:** the server must run `tsubasa-tun -streams` (and datagram support for UDP forwarding); each UDP datagram must fit in one tunnel packet. `transport`/`look`/`obfs`/`via` must match the server and relay configuration. Fake-TCP needs Linux with raw socket permission; other platforms reject `faketcp`, `look: tls`, and the fake-TCP fallback of `auto`/`faketcp-auto`.

Proxy providers accept direct `tsubasa://` links in plain text or Base64 lists, including the `transport`, `obfs`, `look`, `sni`/`look-name`, `also`, and `via` query fields, and skip links with invalid or conflicting combinations; `sni`/`look-name` without `look` is ignored like upstream. Build with `no_tsubasa` to exclude the outbound.

## Supported capabilities

| Area | Included |
| --- | --- |
| Local and transparent inbounds | HTTP, SOCKS5, mixed, tunnel, TUN, redir, TProxy |
| Protocol inbounds | Shadowsocks, Snell, VMess, VLESS, Trojan, Hysteria 2, Hysteria 2 Realm, TUIC, ShadowQUIC, AnyTLS, Mieru, Sudoku, TrustTunnel |
| Outbounds | Shadowsocks, ShadowsocksR, SOCKS5, HTTP, VMess, VLESS, Snell, Trojan, Hysteria 1/2, WireGuard, TUIC, ShadowQUIC, SSH, Mieru, AnyTLS, Sudoku, MASQUE, TrustTunnel, OpenVPN, Tailscale, Gost Relay, Tsubasa |
| Built-in outbounds | `DIRECT`, `REJECT`, `DNS`, `REMATCH` |
| Proxy groups | `select`, `url-test`, `fallback`, `load-balance` |
| DNS | UDP/TCP DNS, DoH, DoT, DoQ, DHCP, fake-IP, fallback, nameserver policy, hosts, cache |
| Controller transports | HTTP, HTTPS, Unix socket, Windows named pipe |
| Routing inputs | Domain, suffix, keyword, regex, wildcard, GeoIP, GeoSite, IP/CIDR, IP suffix, ASN, process, UID, ports, DSCP, inbound, network type, rule sets, logical rules |

The full configuration surface is documented in [docs/config.yaml](docs/config.yaml). Mihomo-compatible options are also covered by the [Mihomo documentation](https://wiki.metacubex.one/).

## Documentation site

Searchable documentation is published at [astercore.fubukishop.app](https://astercore.fubukishop.app/). Traditional Chinese is the default locale; English lives at [/en/](https://astercore.fubukishop.app/en/). Binaries are on [Downloads](https://astercore.fubukishop.app/downloads) ([English](https://astercore.fubukishop.app/en/downloads)). Aster-era changes are on [Changelog](https://astercore.fubukishop.app/changelog) ([English](https://astercore.fubukishop.app/en/changelog)). Source pages are kept under [`docs/`](docs/index.md). Start with the [step-by-step tutorials](https://astercore.fubukishop.app/en/tutorials/) or read the [plain-language Aster and Mihomo comparison](https://astercore.fubukishop.app/en/reference/mihomo-differences).

```sh
cd docs
npm ci
npm run dev
```

Build the production site with `npm run build`. The original fully annotated YAML remains available as [`docs/config.yaml`](docs/config.yaml).

## Quick start

### 1. Install

Download a binary or native package from the current [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main), or build from source. Aster does not yet have a stable `v*` release; Mihomo `v1.19.29` is the upstream baseline, not an Aster version.

```sh
git clone https://github.com/Miku0139oao/aster-core.git
cd aster-core
go mod download
mkdir -p bin
CGO_ENABLED=0 go build -tags with_gvisor -trimpath -o bin/aster-core .
```

Go 1.27.5 or newer is required. Release builds use the `with_gvisor` tag; use the same tag when TUN or Tailscale support is required.

### 2. Create a minimal configuration

Create `config/config.yaml`:

```yaml
mixed-port: 7890
allow-lan: false
mode: rule
log-level: info

external-controller: 127.0.0.1:9090
secret: "replace-this-controller-secret"

dns:
  enable: true
  enhanced-mode: fake-ip
  nameserver:
    - system

rules:
  - MATCH,DIRECT
```

This configuration starts a local HTTP/SOCKS mixed proxy on `127.0.0.1:7890`, a Controller API on `127.0.0.1:9090`, and sends traffic directly. Add proxies, groups, and routing rules before using it as an actual proxy profile.

### 3. Validate and run

```sh
./bin/aster-core -d ./config -f ./config/config.yaml -t
./bin/aster-core -d ./config -f ./config/config.yaml
```

`-t` creates no files for a mistyped path; a missing configuration file is an error. If you already have share links, `aster-core convert-links -profile links.txt` prints a complete configuration.

On Windows, use `.\bin\aster-core.exe`. Send `SIGHUP` on Unix to reload a file-backed configuration without stopping the process.

## Configuration

Without `-d` or `-f`, Aster Core uses the Mihomo-compatible paths below:

| Platform | Default configuration |
| --- | --- |
| Linux, macOS, and other Unix systems | `$HOME/.config/mihomo/config.yaml` |
| Windows | `%USERPROFILE%\.config\mihomo\config.yaml` |

If the default file does not exist, Aster Core creates it with `mixed-port: 7890`. Related assets, cache data, downloaded providers, and the default Aster state are stored under the same home directory.

Configuration can be supplied in four ways:

```sh
# Explicit file
aster-core -d /etc/mihomo -f /etc/mihomo/config.yaml

# Standard input
aster-core -d /etc/mihomo -f - < /etc/mihomo/config.yaml

# Base64-encoded YAML
aster-core --config '<base64-data>'

# Default path
aster-core
```

Relative `-d` and `-f` values are resolved from the current working directory. In particular, a relative `-f` path is not resolved from the directory passed to `-d`.

Age-armored configuration is supported through `--age-secret-key` or `CLASH_AGE_SECRET_KEY`. Generate keys and encrypt a configuration with the built-in `age` subcommand described below.

Paths referenced by configuration are restricted to the home directory by default. Additional trusted roots can be supplied through the `SAFE_PATHS` environment variable. `SKIP_SAFE_PATH_CHECK=true` disables this protection and should only be used in a controlled environment.

### Dashboard and Controller API

The standard Clash-compatible API exposes configuration, proxies, groups, rules, connections, providers, DNS, cache, storage, logs, traffic, memory, restart, and upgrade routes. Protect it with a non-empty Controller `secret`, and avoid exposing a plaintext Controller directly to an untrusted network.

[metacubexd](https://github.com/MetaCubeX/metacubexd) can be used as a web dashboard for the standard Controller API. Set `external-ui` to serve a dashboard from `/ui`.

The static `/ui` route, Aster subscription routes, and an optional Controller DoH route are outside the standard Controller authentication group. Treat each as a separately exposed service when designing firewall or reverse-proxy rules.

## Aster user management

Aster management is opt-in and currently supports named VLESS and AnyTLS entries under `listeners`. Managed user changes are persisted and applied live without recreating the listener.

### Example

```yaml
external-controller: 127.0.0.1:9090
secret: "replace-this-controller-secret"

listeners:
  - name: edge-vless
    type: vless
    listen: 0.0.0.0
    port: 8443
    users: []
    certificate: ./server.crt
    private-key: ./server.key

aster:
  # Independent from the Controller secret; minimum 32 bytes.
  secret: "replace-with-a-random-aster-secret-of-32-bytes"
  public-base-url: "https://proxy.example.com"
  store: "aster-state.json"
  managed-listeners:
    - edge-vless

rules:
  - MATCH,DIRECT
```

`public-base-url` must be an absolute HTTPS URL without user information, query parameters, or a fragment. Its hostname is used in generated proxy links, while each managed listener contributes its actual listening port. Publish `/sub/aster/*` through that HTTPS origin if subscriptions are required.

The Aster secret is not the Controller secret. Authenticate admin requests with:

```http
Authorization: Bearer <aster-secret>
```

For example:

```sh
curl \
  -H 'Authorization: Bearer replace-with-a-random-aster-secret-of-32-bytes' \
  http://127.0.0.1:9090/api/admin/inbounds
```

### API surface

| Method and path | Purpose |
| --- | --- |
| `GET /api/admin/overview` | Runtime, platform, traffic, connection, user, and inbound summary |
| `GET /api/admin/status` | Alias of the overview route |
| `GET /api/admin/protocols` | Managed protocol capabilities |
| `GET /api/admin/inbounds` | Managed listener state and revisions |
| `GET /api/admin/listeners` | Alias of the inbound route |
| `GET /api/admin/users?inbound=<name>` | List users, optionally filtered by inbound |
| `POST /api/admin/users` | Create a user |
| `GET /api/admin/users/{id}` | Read one user, including credentials and subscription URL |
| `PUT /api/admin/users/{id}` | Update credentials, flow, name, or enabled state |
| `DELETE /api/admin/users/{id}?revision=<revision>` | Delete a user |
| `POST /api/admin/users/{id}/reset-traffic` | Reset the user's traffic counters |
| `POST /api/admin/users/{id}/rotate-subscription` | Rotate the subscription token |
| `GET /sub/aster/{token}` | Return a Base64-encoded single-user proxy link, or YAML with `?format=clash` |

Every mutation uses optimistic concurrency. Updating and deleting a user require the current listener `revision`: read it first, then include it in the JSON request body, or as a query parameter for deletion. Creating a user, resetting traffic, and rotating a subscription accept it but also work without it. A stale revision returns HTTP `409 Conflict` with `current_revision`.

### Security model and current limits

- The Aster secret must contain at least 32 bytes and cannot have leading or trailing whitespace.
- Admin routes enforce both Bearer authentication and same-origin checks.
- Admin request bodies are limited to 1 MiB.
- A plaintext TCP Controller mounts Aster admin routes only when bound to a loopback address. HTTPS, Unix socket, and Windows named-pipe Controllers may mount them normally.
- Subscription routes are token-authenticated and intentionally outside Controller and Aster Bearer authentication. Responses use `Cache-Control: no-store`.
- The state file contains credentials and subscription tokens in plaintext JSON. Keep the configuration directory private and include both `aster-state.json` and `aster-state.json.bak` in backups.
- Unix state directories must be owned by the user running Aster and must not be writable by group or other; state files use mode `0600`; Windows applies equivalent ACL hardening.
- Generated subscription links support eligible VLESS and AnyTLS listeners. ShadowTLS, ResTLS, JLS, and advanced XHTTP options are not emitted as subscription links.
- Quotas and expiration policies are not implemented in the current API version.

## Deployment

### Docker

No public Docker image is currently available, so build one locally. You need Docker 23 or later and Compose v2, but not Go:

```sh
git clone --depth 1 https://github.com/Miku0139oao/aster-core.git
cd aster-core/docker
mkdir -p config
```

Put your configuration at `config/config.yaml`, then run:

```sh
docker compose up -d --build
docker compose exec aster-core /aster-core -v
```

The build downloads the `Prerelease-main` binary and checks it against `checksums.txt`. On start, the image fills in geodata missing from the config directory from its bundled files and never overwrites existing ones.

`compose.yaml` uses host networking. Ordinary HTTP/SOCKS use requires neither `NET_ADMIN` nor `/dev/net/tun`; for TUN or transparent proxying, enable the matching comments in the file. On Docker Desktop, publish the TCP and UDP ports instead and set `allow-lan: true` so the proxy listens beyond the container's loopback interface.

To update, run `git pull` and then `docker compose up -d --build` again. For testing a new version, rolling back, build arguments, and packaging a binary you compiled, see the [Docker guide](docs/en/deployment/docker.md).

### Nix

Build the default package from the included flake:

```sh
nix build .#
./result/bin/aster-core -v
```

### Linux packages

Release automation produces supported `.deb`, `.rpm`, and `.pkg.tar.zst` packages with systemd units. The installed service runs:

```text
/usr/bin/aster-core -d /etc/mihomo
```

### OpenWrt and Nikki

The package recipe in [openwrt/aster-core](openwrt/aster-core) provides the virtual `mihomo` package and the `/usr/bin/mihomo` compatibility path expected by Nikki. See [openwrt/README.md](openwrt/README.md) for SDK builds, installation, alternatives behavior, and profile validation.

## Command-line reference

| Flag | Environment variable | Description |
| --- | --- | --- |
| `-d <dir>` | `CLASH_HOME_DIR` | Configuration and data directory |
| `-f <file>` | `CLASH_CONFIG_FILE` | Configuration file; use `-` for stdin |
| `--config <base64>` | `CLASH_CONFIG_STRING` | Base64-encoded configuration |
| `--age-secret-key <key>` | `CLASH_AGE_SECRET_KEY` | Decrypt age-armored configuration |
| `--ext-ui <dir>` | `CLASH_OVERRIDE_EXTERNAL_UI_DIR` | Override the external UI directory |
| `--ext-ctl <addr>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER` | Override the HTTP Controller address |
| `--ext-ctl-tls <addr>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_TLS` | Override the HTTPS Controller address |
| `--ext-ctl-unix <path>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_UNIX` | Override the Unix socket path |
| `--ext-ctl-pipe <path>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_PIPE` | Override the Windows named pipe |
| `--ext-ctl-routing-mark <mark>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_ROUTING_MARK` | Linux routing mark for Controller sockets |
| `--secret <secret>` | `CLASH_OVERRIDE_SECRET` | Override the standard Controller secret |
| `--post-up <command>` | `CLASH_POST_UP` | Run a shell command after startup |
| `--post-down <command>` | `CLASH_POST_DOWN` | Run a shell command during shutdown |
| `-m` | — | Enable geodata mode |
| `-t` | — | Validate configuration and exit; no configuration file is created or applied |
| `-strict` | — | With `-t`, fail on warnings too |
| `-test-format <format>` | — | With `-t`, output `text` (default) or `json` |
| `-keep-running` | `CLASH_KEEP_RUNNING` | Stay up when a valid configuration cannot be applied, so it can be fixed through the Controller |
| `-v` | — | Print version, platform, Go version, build time, and build tags |

`--post-up` and `--post-down` execute their values through the system shell. Do not populate them from untrusted input.

The exit code is `0` on success, `1` when running or the configuration fails, and `2` on wrong usage, such as an unknown command or flag.

Built-in utility commands:

```sh
# All commands and flags, and the version (same as -v)
aster-core help
aster-core version

# Credentials and protocol keys
aster-core generate uuid
aster-core generate ss-password <128|256|512>
aster-core generate reality-keypair
aster-core generate wg-keypair
aster-core generate ech-keypair example.com
aster-core generate vless-mlkem768
aster-core generate vless-x25519
aster-core generate sudoku-keypair

# Age configuration encryption
aster-core age keygen
aster-core age keygen-pq
aster-core age convert <secret-key>
aster-core age encrypt <public-key> <source> <target>
aster-core age decrypt <secret-key> <source> <target>

# Rule-set conversion: yaml or text to mrs, and mrs back to text
aster-core convert-ruleset <domain|ipcidr> <yaml|text|mrs> <source> <target>

# Share links or a Base64 subscription to YAML; -profile writes a complete configuration
aster-core convert-links [-profile] <file or ->
```

`convert-ruleset` does not support `classical` rule sets. The output of `convert-links` contains node credentials, so mind the file permissions. See the [CLI reference](docs/en/reference/cli.md) for details.

## Architecture

```mermaid
flowchart LR
    A[CLI / YAML / reload] --> B[config]
    B --> C[hub / executor]
    C --> D[listener inbounds]
    D --> E[tunnel]
    E --> F[sniffer / DNS / process lookup]
    F --> G[rules and providers]
    G --> H[proxy groups and outbound adapters]
    H --> I[transport implementations]
    C --> J[Controller API]
    C --> K[Aster manager and state]
    K --> D
    E --> K
```

During configuration application, the runtime suspends the tunnel, updates proxies, DNS, listeners, Aster state, providers, rules, and TUN, then returns the tunnel to the running state.

| Path | Responsibility |
| --- | --- |
| `main.go` | CLI, configuration source selection, process lifecycle, and signals |
| `config/` | Defaults, YAML decoding, validation, and construction of runtime configuration |
| `hub/` | Configuration application and Controller server lifecycle |
| `listener/` | Local, transparent, TUN, and protocol-server inbounds |
| `tunnel/` | TCP/UDP data plane, metadata processing, rule matching, and connection tracking |
| `adapter/` | Outbound adapters, proxy groups, and proxy providers |
| `rules/` | Routing rules and rule providers |
| `dns/` | DNS server, clients, policies, cache, and fake-IP |
| `transport/` | Protocol, encryption, multiplexing, and obfuscation implementations |
| `component/aster/` | Managed users, subscriptions, traffic accounting, and persistent state |
| `component/` | Geodata, updater, resolver, sniffer, CA, dialer, profile, and platform services |
| `common/` | Shared collections, network wrappers, pools, synchronization, and utilities |
| `test/` | Docker-backed interoperability test suite |
| `openwrt/` | OpenWrt package recipe and Nikki integration |

## Development

### Build

```sh
# Fast local build
go build -o aster-core .

# Release-equivalent feature set
CGO_ENABLED=0 go build -tags with_gvisor -trimpath -o aster-core .

# Common release targets
make linux-amd64-v1
make linux-arm64
make windows-amd64-v1
make darwin-arm64
```

The Makefile writes platform binaries to `bin/` and injects version, build time, and release asset metadata.

Available feature tags include:

| Tag | Effect |
| --- | --- |
| `with_gvisor` | Include the gVisor TUN stack and full Tailscale integration |
| `with_low_memory` | Select lower-memory buffer behavior |
| `no_tailscale` | Exclude Tailscale support |
| `no_tsubasa` | Exclude Tsubasa outbound support |
| `no_fake_tcp` | Exclude Hysteria fake-TCP support |
| `cmfa` | Build for the CMFA integration mode |

### Test and lint

```sh
SKIP_INTEROP_TEST=1 go test ./... -count=1
SKIP_INTEROP_TEST=1 go test ./... -count=1 -tags with_gvisor
CGO_ENABLED=1 SKIP_INTEROP_TEST=1 go test -race ./common/net ./component/aster ./hub/route ./listener/anytls ./listener/sing_vless ./transport/tsubasa ./tunnel/statistic
golangci-lint run --timeout=10m
```

CI uses Go 1.27.5 on Linux and Windows for code changes, and on macOS in a separate portability workflow. It also runs gVisor builds, targeted race tests (the full package list is in [Build and test](docs/en/development/build-test.md)), `govet`, `staticcheck`, `gci`, and `gofumpt`. The pinned lint version is `golangci-lint v2.15.0`. Unset `SKIP_INTEROP_TEST` to run the VMess interoperability test, which downloads and builds an external V2Ray test binary.

The root command does not include the separate Go module under `test/`. That interoperability suite uses Docker:

```sh
cd test
make test
```

## Compatibility and operational notes

- Proxy groups with `type: relay` are not supported. Replace them with `dialer-proxy` chains.
- Release builds include `with_gvisor`; a plain `go build` does not provide the same TUN and Tailscale feature set.
- TProxy UDP, automatic iptables configuration, and socket routing marks are Linux-specific. Redir support is platform-dependent.
- Automatic iptables management and TUN mode cannot be enabled at the same time.
- TUN, TProxy, redir, low ports, and system routing changes may require root privileges or specific capabilities.
- Linux/OpenWrt `tun.kernel-direct` requires auto-route, auto-redirect, nftables, and DNS through Aster; it keeps safely classified DIRECT destinations (including live flows whose unwrapped group currently selects DIRECT) in the kernel forwarding path. Do not drop inbound REDIR/TUN SYNs to prevent self-hijack. The recommended backend is nftables with OpenWrt flow offload. Disable `auto-detect-interface` on dual-WAN. The optional TC eBPF DIRECT/PROXY classifier is experimental and disabled by default because its per-packet hook can reduce throughput; enable it only after a same-server A/B test.
- `-v` intentionally retains the `Mihomo Meta` prefix because Nikki uses it for compatibility detection.
- `SIGHUP` re-reads file-backed configuration. Configurations supplied through stdin or Base64 reapply the original in-memory bytes.
- A configured Controller with an empty `secret` is unauthenticated. Always set a strong secret, even when it is bound to loopback, because every local program can reach it.
- Aster admin routes use their own mandatory token even when the standard Controller is unauthenticated.
- Rule mode falls back to `DIRECT` when no rule matches, so production profiles should include an explicit final rule.
- Before production use, test TCP, UDP, DNS hijacking, IPv4, IPv6, and transparent routing separately on the target platform.

## License and credits

Aster Core is distributed under the [GNU General Public License v3.0](LICENSE). Existing upstream and third-party notices remain in effect.

Major upstream projects include:

- [MetaCubeX/mihomo](https://github.com/MetaCubeX/mihomo)
- [Dreamacro/clash](https://github.com/Dreamacro/clash)
- [SagerNet/sing-box](https://github.com/SagerNet/sing-box)
- [XTLS/Xray-core](https://github.com/XTLS/Xray-core)
- [WireGuard/wireguard-go](https://github.com/WireGuard/wireguard-go)
- [riobard/go-shadowsocks2](https://github.com/riobard/go-shadowsocks2)
