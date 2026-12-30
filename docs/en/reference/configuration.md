# Configuration overview

## Minimal skeleton

```yaml
mixed-port: 7890
allow-lan: false
mode: rule
log-level: info

dns:
  enable: true
  enhanced-mode: fake-ip
  nameserver:
    - system

proxies: []
proxy-groups: []
rules:
  - MATCH,DIRECT
```

Large annotated example: [`config.yaml`](/config.yaml). It keeps the broad upstream-style examples but does not promise to list every field added by Aster. For the Aster TUN fields, the list below on this page is authoritative.

## General

| Field | Purpose |
| --- | --- |
| `port` | HTTP proxy port |
| `socks-port` | SOCKS5 port |
| `mixed-port` | Shared HTTP/SOCKS port |
| `redir-port` | Redir transparent-proxy port |
| `tproxy-port` | Linux TProxy TCP/UDP port |
| `allow-lan` | Whether non-loopback clients are allowed |
| `bind-address` | LAN listener bind address |
| `mode` | `rule`, `global`, or `direct` |
| `log-level` | `silent`, `error`, `warning` (or `warn`), `info`, `debug` |
| `ipv6` | Enable IPv6 resolution/routing |
| `interface-name` | Default outbound interface |
| `routing-mark` | Linux socket mark |
| `find-process-mode` | `always`, `strict`, `off` |
| `tcp-concurrent` | Dial TCP in parallel to resolved IPs |
| `unified-delay` | Unify delay-test calculation |
| `geo-auto-update` | Periodically update the geo files in use, default `false`; applied on reload |
| `geo-update-interval` | Update interval in hours, default `24`, at least 1; counts from the modification time of the oldest file |

Failed automatic geo updates are retried after 1 minute, doubling up to 1 hour.

### Mode

- `rule`: match `rules` in order.
- `global`: send all traffic to the `GLOBAL` group.
- `direct`: send all traffic directly.

Rule mode falls back to `DIRECT` when nothing matches. You should still add an explicit:

```yaml
rules:
  - MATCH,FINAL
```

and make sure `FINAL` is an existing proxy/group name.

## Checking a configuration

You can check a configuration file before starting or reloading:

```sh
aster-core -t -f config.yaml
```

- Every independent problem is listed at once, sorted by its position in the file, with the line, column, full path, name, and closest valid spelling.
- Results are either errors (the configuration cannot be used) or warnings (for example unknown fields; the configuration still works). With `-strict`, warnings also fail the check.
- Errors exit with code 1. The text format lists every error and at most 20 warnings.
- `-test-format json` prints one JSON document to stdout and sends logs to stderr. It contains `valid`, `source`, and `issues` with every error and warning; `valid` matches the exit code.
- A value of the wrong type is skipped and the rest is checked with the default in its place, so some problems only appear once earlier ones are fixed. For ordinary fields of the wrong type the original value is not printed, because it may be a password.
- Fields with a fixed set of options (`log-level`, `mode`, `find-process-mode`, `dns.enhanced-mode`, `dns.fake-ip-filter-mode`, `tun.stack`) list the valid values.
- For values that arrive through an anchor or `<<`, the position is that of the original line. Line numbers of an encrypted configuration refer to the decrypted content.
- Checking neither creates a configuration file nor applies the configuration. A missing file is reported as an error. Geo databases that the configuration needs and that are missing are still downloaded into the home directory.

Starting and reloading stop at the first error.

### How errors are written

List items use an index counted from 0 plus the name, for example `proxy 37 [HK-02]: …`. Other fields use the full path, for example `sniffer.skip-domain[1]: …`. A key that contains `.` is written as `hosts["router.example.com"]`.

An invalid domain in `hosts` is skipped with a warning and the other entries still apply. In `*foo.com`, for example, the wildcard does not fill a whole label.

### Unknown fields

Fields the core does not recognize are ignored with a warning that contains the line, column, path, and a suggested name. Each load lists at most 20 of them, followed by one line with the number of remaining ones.

Top-level keys that hold shared templates stay silent when they start with `x-` or define a YAML anchor. Nested sections have no such exception. Sections whose keys are chosen by the user, such as `hosts` and `nameserver-policy`, are not checked.

### Passwords that look like numbers

Quote passwords, UUIDs, and short-ids that look like numbers, for example `password: "2024.10"`. Without quotes YAML reads a number first, so trailing zeros are lost (`2024.10` becomes `2024.1`) and `1e5` becomes `100000`.

## Experimental

These fields are off by default. They change runtime behaviour, not proxy semantics.

```yaml
experimental:
  idle-memory-scavenge: false
  idle-memory-scavenge-idle: 300
```

| Field | Default | Meaning |
| --- | --- | --- |
| `idle-memory-scavenge` | `false` | After every connection tracker has closed and the idle period has elapsed, run one `runtime.GC()`. Dead objects become idle spans and Go’s background scavenger returns them to the OS. This does **not** call `debug.FreeOSMemory()`, which would return every idle page immediately. A later connection restarts the idle clock; each busy period runs at most once. Process start with no prior connections does not trigger it. |
| `idle-memory-scavenge-idle` | `300` | Seconds to wait after the last tracker closes. `0` or omitted uses 300. Must be ≥ 0. |

This is not GOGC/GOMEMLIMIT tuning and not a periodic GC. It stays off by default. Go cannot GC with zero stop-the-world pause; the remaining pause is the short GC STW, not a multi-millisecond forced return-to-OS. RSS then falls in the background. `PUT /debug/gc` still returns memory to the OS immediately.

## Controller

```yaml
external-controller: 127.0.0.1:9090
external-controller-tls: 127.0.0.1:9443
external-controller-unix: mihomo.sock
external-controller-pipe: \\.\pipe\mihomo
secret: "replace-with-a-strong-secret"
```

| Field | Meaning |
| --- | --- |
| `external-controller` | HTTP Controller |
| `external-controller-tls` | HTTPS Controller, using `tls` certificates |
| `external-controller-unix` | Unix socket; newer Windows may also support it |
| `external-controller-pipe` | Windows named pipe |
| `external-controller-routing-mark` | Linux listener routing mark |
| `external-controller-cors` | Origin and private-network CORS |
| `external-ui` | UI directory. Must be a directory used only for the UI; an update replaces everything inside it |
| `external-ui-url` | UI archive URL |
| `external-doh-server` | DoH path on the Controller |

A non-empty `secret` protects the ordinary Controller API. Static `/ui`, Aster subscriptions, and the optional DoH route are not in the same authentication group. Unix sockets and named pipes verify the `secret` as well.

On the first start the Controller is ready before the providers are loaded, and the external UI is downloaded in the background.

### Allowed hosts

Without a `secret`, the ordinary API of the HTTP and HTTPS Controller checks the request Host, ignoring port and case. It accepts only:

- IP addresses, such as `127.0.0.1:9090` and `[::1]:9090`
- `localhost` and other single names without a dot, such as container names
- Names ending in `.localhost`, `.local`, `.lan`, `.home.arpa`, or `.internal`
- Hosts listed in `external-controller-cors.allow-origins`

Any other Host gets 403. Set `secret`, or add the origin to `allow-origins`. `*` does not stand for a host. A wildcard such as `https://*.example.com` matches hosts, but one at the end of the host name, such as `https://dash.*`, does not admit other domains.

The check is off when `secret` is set. It also does not apply to Unix sockets, named pipes, TLS that requires and verifies client certificates, `/ui`, Aster subscriptions, or DoH.

### Allowed origins

```yaml
external-controller-cors:
  allow-origins:
    - https://dash.example.com
    - https://*.example.net
  allow-private-network: true
```

`allow-origins` defaults to `["*"]`, which allows every origin. With a list, the ordinary API, including WebSocket, accepts only the following requests. Others get 403 with the refused Origin in the message:

- Same origin as the Controller: the host and port of the Origin equal the request Host, or the browser sent `Sec-Fetch-Site: same-origin` or `none`
- Listed origins, ignoring case; each entry may contain one `*`
- Requests without an Origin, such as command-line tools, unless the browser marked them as cross-site

`allow-origins: []` allows the same origin only. `Origin: null` is accepted only when the list contains `*`.

### Warnings without a secret

Without a `secret`, startup and reload log one warning for each `external-controller` and `external-controller-tls` listener that needs no authentication. If the listener is not limited to this machine, the warning includes an example: set `secret`, or listen on `127.0.0.1` only. An HTTPS Controller that requires and verifies client certificates is not reported. A configuration with an `aster:` section adds one more reminder.

When Aster is used without a `secret`, `PUT /configs` can only reload the current configuration file (no `payload`, and `path` empty or set to the current file). Other requests return 403. While Aster is not in use, a `payload` or another file with an `aster:` section returns 403 as well. This also applies to Unix sockets, named pipes, and Controllers that only verify client certificates.

### Directory of external-ui

`/ui` needs no `secret`, so `external-ui` must be a directory of its own, for example `external-ui: ui`. If it is the directory of the configuration file, the home directory, or a parent of either, `/ui` and UI updates are disabled and an error is logged. The core still starts.

### Unix socket file

`external-controller-unix` replaces a socket left by a previous run and sets its permissions to `0600`. If the path is a regular file or a directory, the listener does not start and the file is kept.

### Reloads and partial updates

A reload through the API (`PUT /configs`) does not apply the following settings. Restart the core, or send SIGHUP where it is supported:

- `secret`
- `external-controller`, `external-controller-tls`, `external-controller-unix`, `external-controller-pipe`, `external-controller-routing-mark`
- `external-controller-cors`, `external-doh-server`, `external-ui`
- The certificate, private key, client authentication, and ECH settings of `tls`

When one of them changed, the response is still 204, and the log and the `X-Aster-Restart-Required` header name them, separated by commas and without their values. Values overridden on the command line do not count as changes. If applying the configuration fails, for example because of automatic iptables, the response is 500 and the core keeps running.

`PATCH /configs` updates only some fields:

- When a port change fails, the old port stays available. The response is 204 and the `X-Aster-Warning` header explains the reason.
- With `?strict=true`, a failed port change gets 500 with the cause in `message`, and an unknown field gets 400 with its name in `detail`. Without it, unknown fields are ignored.
- When a listener fails to start, the other fields of the request are still applied, with `strict` as well. A failure is only reported if the request has the field of that listener, `allow-lan`, or `bind-address`; other failures are only logged.
- `X-Aster-Warning` is a single line of at most 512 bytes, with several causes separated by `; `.
- Use `PUT /configs` to replace the whole configuration.

### Connection limits

| Item | Limit |
| --- | --- |
| Sending the request headers | 10 seconds |
| Size of the headers | 64 KiB, larger requests get 431 |
| Sending the request body | 30 seconds |
| Idle keep-alive connections | 120 seconds |

They apply to all four listeners. Responses have no time limit, so `/logs`, `/traffic`, `/memory`, and WebSocket can stay open.

### Compression

When the client accepts gzip, JSON, HTML, CSS, JavaScript, SVG, and plain text from `/proxies`, `/group`, `/rules`, `/providers/proxies`, `/providers/rules`, and `/ui/` are compressed. Images, fonts, audio, video, requests with `Range`, and `HEAD` are not. `/configs` is never compressed because it can contain secrets, and neither are `/connections`, `/logs`, `/traffic`, `/memory`, `/debug`, and DoH. Low-memory (`with_low_memory`) and MIPS builds do not compress at all. There is no setting for this.

### Error format

Errors are JSON: `message` is a fixed text, and the optional `detail` explains the cause. The path and query of a tested URL are hidden in it.

```json
{"message":"Body invalid","detail":"query parameter \"level\" must be one of debug, info, warning, error, silent"}
```

An unknown path returns 404 (`Resource not found`). A wrong method returns 405 (`Method not allowed`) and lists the methods of that path in the `Allow` header. Errors for files under `/ui`, Aster subscriptions, and DoH are plain text.

### Delay tests

- `timeout` is required, in milliseconds from 1 to 2147483647, for both single proxies and groups.
- The optional `expected` lists up to 28 accepted status codes or ranges, for example `200/204/300-399`.
- `GET /group/{name}/delay` clears the manually fixed proxy of a URLTest or Fallback group by default. Add `keep-fixed=true` to keep it.

### Diagnostics

`GET /api/aster/diagnostics` returns the result of the last applied configuration, provider state, UDP drop counters, and recent warnings in one response. See [Traffic control](/en/reference/traffic-control#diagnostics) for the fields.

## TLS

Controller TLS and some shared certificate settings use:

```yaml
tls:
  certificate: ./server.crt
  private-key: ./server.key
  client-auth-type: ""
  client-auth-cert: ""
```

A certificate can be PEM content or a file inside the safe path. Enabling mTLS verification requires a client CA/cert.

`tls.custom-certificates` is a list of extra trusted certificates, each given as PEM content. It applies to every proxy from the first start. `custom-certifactes` is the long-standing old spelling; it still works and wins when both are set. Invalid certificates are skipped and logged when the configuration is applied.

## Proxies and groups

```yaml
proxies:
  - name: edge
    type: vless
    server: proxy.example.com
    port: 443
    uuid: 00000000-0000-0000-0000-000000000000
    tls: true
    servername: proxy.example.com

proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - edge
      - DIRECT
```

Detailed fields are in [Outbounds and groups](/en/reference/outbounds).

## Providers

```yaml
proxy-providers:
  remote:
    type: http
    url: https://example.com/subscription.yaml
    path: ./providers/remote.yaml
    interval: 3600
    health-check:
      enable: true
      url: https://www.gstatic.com/generate_204
      interval: 300
```

Provider paths are also subject to the safe-path check. Treat remote content as untrusted configuration: limit the source and use HTTPS.

- **`size-limit`:** the maximum decompressed size of a download in bytes. `0` or leaving it out selects the default (64 MiB, or 16 MiB in `with_low_memory` builds); negative values are invalid. A download above the limit fails and the current content is kept.
- **Files:** updated through a temporary file that replaces the old one. New files use mode 0600 and new directories 0700; existing files keep their permissions, and symbolic links are kept.
- **Concurrent loading:** 8 downloads (4 on the mips family) and as many parses as available CPUs, up to 4. The rest wait in a queue, and the time in the queue does not count toward the download timeout.
- **Update times:** when the local file is older than `interval`, it is refreshed after a random wait of 0 to 10 seconds; every later round takes `interval` plus or minus 5%. Failed updates are retried with growing pauses that start at 10 seconds and never exceed `interval`.
- **Reloads:** providers with `type: http`, no local file, and no `path-in-bundle` are downloaded before the new configuration takes over, and new connections keep using the previous one meanwhile. Proxy providers are not downloaded ahead when `global-ua` changed, and neither is a provider whose `proxy` only exists in the new configuration. They are downloaded after the switch, and new connections have to wait until that is done.

## Listeners

`listeners` are extra server inbounds:

```yaml
listeners:
  - name: local-socks
    type: socks
    listen: 127.0.0.1
    port: 1080
```

Each listener must have a unique `name`. Details are in [Inbounds](/en/reference/inbounds).

## Aster

```yaml
aster:
  secret: "replace-with-at-least-32-random-bytes"
  public-base-url: https://proxy.example.com
  store: aster-state.json
  managed-listeners:
    - edge-vless
```

The presence of an `aster` block enables the Aster manager. The full description is in [Aster management overview](/en/aster/overview).

## TUN

```yaml
tun:
  enable: true
  stack: gvisor
  auto-route: true
  auto-redirect: true
  kernel-direct: true
  kernel-direct-max-entries: 4096
  # Experimental; keep disabled until a same-server A/B test proves a benefit.
  kernel-direct-ebpf: false
  kernel-direct-ebpf-interfaces:
    - br-lan
  kernel-direct-ebpf-mark: 1073741824 # 0x40000000
  kernel-direct-ebpf-max-entries: 65536
  kernel-direct-ebpf-proxy: false
  kernel-direct-ebpf-proxy-redirect: false
  kernel-direct-ebpf-proxy-mark: 536870912 # 0x20000000
  kernel-direct-ebpf-flow-entries: 65536
  kernel-direct-ebpf-direct-prefixes: []
  kernel-direct-ebpf-proxy-prefixes: []
  auto-detect-interface: false # dual-WAN / macvlan / mwan3 must be false; true can make FindInterfaceName return <invalid>
  dns-hijack:
    - any:53
```

Release builds already include `with_gvisor`. TUN routes, auto-redirect, UID/package include/exclude, and platform differences are large. Validate a minimal profile on the target platform first.

`kernel-direct` is a Linux/OpenWrt kernel-forwarding mode. Aster observes real A/AAAA answers it handled, and can learn pure-IP destinations from live flows already classified as `DIRECT` / `Compatible` (it unwraps selector / URLTest / fallback, so `漏網之魚` → `DIRECT` is learned too). It classifies conservatively with the current routing rules and puts addresses that can be decided as `DIRECT` from destination domain/IP alone into the nftables auto-redirect exclude set. Later new connections stay on the Linux forwarding/NAT path and no longer create an Aster `DIRECT` socket. It requires `auto-route: true`, `auto-redirect: true`, usable nftables, and client DNS going through Aster. Without `kernel-direct-ebpf`, Aster probes nftables before starting TUN and refuses to start when it is unusable (Android has no nftables, so enable eBPF or disable `kernel-direct`), instead of accepting the configuration and silently discarding every learned address. Any proxy classification on a shared IP is proxy-wins. Rules that cannot be expressed as a destination IP (source/process/inbound/port and similar) are not bypassed. Updating rules, proxies, mode, or providers immediately clears the learned set until new DNS or live flows relearn it. fake-IP, private, loopback, link-local, and other non-global addresses are never learned. `backend: nftables` is the recommended normal state for this feature, not a downgrade error.

Do not drop locally sourced REDIR / TUN SYNs in userspace to “prevent loops”: `auto-redirect` already took the only copy of the packet, and a direct return blackholes DIRECT plus nodes that are not bound to an interface. Loop protection is `DIRECT.CheckConn` (reject only registered outbound AddrPorts), `ObserveFlow`, and the 30-second zero-byte TCP reaper (it skips UDP, including `500` / `4500`).

fake-IP answers are not added to the kernel set. For the full benefit, prefer redir-host/mapping DNS, or put domains you want kernel-direct for into `fake-ip-filter`. Bypassed traffic does not appear in Aster connection/traffic statistics.

`kernel-direct-ebpf` is an experimental TC classifier that is off by default. It runs on ingress of the listed Linux interfaces for every packet. If the listed interface is a Linux bridge (usually `br-lan` on OpenWrt), Aster automatically resolves and attaches to the current bridge ports (for example `eth0`/WLAN). IPv4 and IPv6 use an LPM trie, so `/0`, prefixes, and DNS-learned `/32` / `/128` can be decided by longest prefix. The same prefix is still proxy-wins. It can prevent OpenWrt software/hardware flow offload from working. Do not assume higher throughput just because eBPF is in use.

With `kernel-direct-ebpf-proxy` on, safe global addresses first get a conservative PROXY `/0` fallback, then confirmed DIRECT prefixes override with a longer prefix. Each TCP / UDP / ICMP flow’s family, protocol, source/destination address, and port is stored in an LRU 5-tuple cache. A TC DIRECT hit returns to Linux forwarding via nft mark-return. Without `kernel-direct-ebpf-proxy-redirect`, PROXY still uses the compatible nftables TCP redirect / UDP-ICMP mark shim.

With `kernel-direct-ebpf-proxy-redirect` on, IPv4 and IPv6 PROXY TCP / UDP / ICMP packets are `bpf_redirect()`’d by TC eBPF straight into the current Aster TUN. The two PROXY nftables shims are not created. sing-tun’s original auto-redirect rules stay complete: during a generation update, DNS, fragment/extension headers, unclassifiable packets, or after TC is fail-open unloaded, traffic still takes the original path. Aster also puts every local IPv4 `/32` and IPv6 `/128` address present at startup into the highest-priority bypass so return traffic or packets destined for the router itself are not sent back into TUN by PROXY `/0`.

Map updates first publish an odd generation so the classifier is temporarily fail-open, then sync IPv4/IPv6 LPM, then atomically enable with an even generation. Old flow-cache entries become invalid immediately because the generation no longer matches. TCP/UDP 53 is not marked, so client DNS still goes through sing-tun DNS hijack first. Private, loopback, link-local, multicast, TUN fake-IP, IPv4 fragments, IPv6 extension headers, load/sync failures, non-Ethernet/single-layer VLAN packets, and the router’s own output all use the original nftables fallback. Any map-sync error leaves an odd generation, unloads the TC filter, then shuts the eBPF backend down.

- `kernel-direct-ebpf-required: true`: refuse to start TUN if TC, a BPF map, or an nft mark rule fails to create. Default is `false`; a failure is logged as a warning and automatically falls back to nftables.
- `kernel-direct-ebpf-interfaces`: required. OpenWrt is usually `br-lan`. List every LAN/guest bridge. Status API `requested-interfaces` is the configured value; `interfaces` are the actually attached bridge ports.
- `kernel-direct-ebpf-mark`: default `0x40000000`. Aster matches a bit mask and does not overwrite other mark bits.
- `kernel-direct-max-entries`: learned address-set capacity, default 4096, maximum 65536. `0` means the default. YAML parse and `PATCH /configs` both write `0` as 4096; values above the cap are rejected (PATCH returns 400).
- `kernel-direct-ebpf-max-entries`: combined IPv4/IPv6 LPM prefix safety cap, default 65536.
- `kernel-direct-ebpf-proxy`: enable bidirectional DIRECT/PROXY steering and a safe PROXY `/0` fallback. Off by default.
- `kernel-direct-ebpf-proxy-redirect`: send PROXY decisions from TC directly into the current Aster TUN and remove the PROXY nftables shim. Requires `kernel-direct-ebpf-proxy`. Off by default.
- `kernel-direct-ebpf-proxy-mark`: PROXY classifier bit, default `0x20000000`. Must not overlap DIRECT or auto-redirect marks.
- `kernel-direct-ebpf-flow-entries`: 5-tuple LRU capacity, default 65536.
- `kernel-direct-ebpf-direct-prefixes` / `kernel-direct-ebpf-proxy-prefixes`: optional static CIDRs. Longest prefix wins; PROXY wins on the same prefix.

Status is available from `GET /api/aster/kernel-direct/status`. When TC is not enabled the backend is the recommended `nftables` (or `unavailable` when the host cannot initialize nftables). Compatible mark mode is `ebpf-tc-lpm-lru`. When TC redirects straight into TUN it is `ebpf-tc-lpm-lru-redirect`. `packets` / `bytes` are the DIRECT counters. PROXY uses separate `proxy-packets` / `proxy-bytes`. Status also returns the redirect interface, direct/proxy/bypass prefixes, flow hits, LRU capacity, and the last sync error.

The same response also includes `learned_sets`, `process`, `aster_traffic`, and the compatibility field `proxy_traffic`:

- `learned_sets`: snapshot per kernel-direct consumer, including `max_entries`, `max_records` (domain budget, usually `max_entries × 4`), `learned_addresses`, `direct_addresses`, `proxy_addresses`, `learned_domains`, `evictions`.
- `process`: controller process `pid` and `started_at` (Unix seconds).
- `aster_traffic`: estimate of all traffic Aster currently handles, including TUN DIRECT / default-tun fallback, excluding DIRECT already bypassed by kernel-direct.
- `proxy_traffic`: deprecated alias with the same content as `aster_traffic`. It is not “proxy-only traffic.” `GET /api/aster/capabilities` lists this field under `kernel_direct.deprecated_fields`.
- `learned_sets[].evictions`: address-LRU evictions since process start because of the capacity cap. TTL expiry, rule-reload flush, or set collapse are not counted.

Real-hardware throughput must be A/B’d against the same server. One OpenWrt router was about 692 Mbps with TC eBPF on, about 1,647 Mbps after unload, and about 1,644 Mbps after a persistent-off restart. The cause is per-packet TC work interacting with flow offload, not “eBPF is inherently slower.” See [OpenWrt and Nikki](/en/deployment/openwrt) and [Performance and benchmarks](/en/reference/performance).

## Safety limits and timeouts

The core limits data that comes from the network, so that a single source cannot exhaust memory or hold connections for long. Unless the table names a configuration key, the values are not configurable.

### Inbounds and transports

| Item | Limit | When exceeded |
| --- | --- | --- |
| Inbound handshake before authentication | 15 seconds; 10 seconds for AnyTLS | The connection is closed; there is no idle limit after authentication |
| Request headers on HTTP-based inbounds such as WebSocket, gRPC, and XHTTP | 10 seconds | The connection is closed |
| Request headers on HTTP and mixed inbounds | 1 MiB per request; the body and data after CONNECT are not limited | Status 431, then the connection is closed |
| Header values per request on a VLESS XHTTP inbound | 500; 16,384 when `uplink-data-placement` is `header` or `cookie` | The request is refused |
| Consecutive empty gRPC frames | 1,024; a single frame is at most 2^31−1 bytes long | The connection is closed |
| Consecutive empty VLESS Vision padding blocks | 1,024 | The connection is closed |
| First simple-obfs `http` request | 64 KiB of headers and 64 KiB of body; a chunked body counts with its chunk headers, 64 KiB in total | An error is returned and the connection is closed |
| TLSMirror connection enrolment | 4 KiB each for request and response; 10 seconds for the headers, 30 seconds for the request, 30 seconds idle | Status 413 or 400, or the connection is closed |
| Single QUIC Initial packet for sniffing | 16,368 bytes (8,176 bytes in low-memory builds), including the packet header | The packet is skipped and sniffing continues with the next ones; packets are still forwarded |
| XHTTP packet-up uploads | 256 at the same time, of which 128 per source IP | Status 429 at once above the source limit; when all are in use, a wait of up to 30 seconds before status 429 |
| Wait of an XHTTP packet-up upload for queue space | 30 seconds | Status 503, and the client sends it again |
| Duration of an XHTTP packet-up upload | 15 seconds without new data, or 1 minute in total | Status 400 |
| XHTTP sessions | 4,096 in total, of which 2,048 not yet authenticated per source IP | Above the total, the oldest session without a download connection is dropped, or status 503 when there is none; status 429 above the source limit |
| XHTTP sessions without a download connection | 30 seconds idle | The session is removed |
| Cookies in one XHTTP request | 3,000 | Status 431 |
| Rejected XHTTP requests over HTTP/1 | Up to 15 seconds waiting for the body | Answered as usual, then the connection is closed |
| mKCP sessions per listener | 4,096 | The oldest unverified session is dropped first; new sessions are refused once all are verified |
| Unverified mKCP sessions per source IP | 128 | The oldest unverified session of that source is dropped |
| Time to finish authentication over mKCP | 10 seconds | The session is closed |
| mKCP acknowledgements | Sent up to 3 times for each time data arrives | Sent again only after the peer retransmits |
| mKCP pings and terminate notices before authentication | 3 each | No further reply |
| `tti` of mKCP and Mekya | 0 (the default), or 10 to 1,000 milliseconds | The nearest limit is used |
| `read-buffer` of mKCP | 2 MiB by default, configurable | The peer pauses until the data has been read |
| Mekya sessions | 1,024 by default, configurable up to 4,096 | The oldest unauthenticated session is closed first; status 503 when there is none |
| Idle time of Mekya sessions | 15 seconds before authentication, 1 minute after | The session is removed |
| Sudoku HTTPMask sessions (`stream`, `poll`) | 4,096 per listener | New sessions get status 503 |
| One Sudoku HTTPMask upload request | 75 seconds | Status 408; the session is kept |
| Sudoku HTTPMask session without a finished handshake | 20 seconds, or `handshake-timeout` plus 5 seconds, whichever is longer | The session is removed |
| Sudoku multiplexed streams | 4,096 per session | The new stream is reset |
| Open data of a Sudoku multiplexed stream | 512 bytes | The stream is reset |
| Unread data of Sudoku multiplexing | 64 MiB per session, 4 MiB per stream | The stream over the limit is reset |
| Pending Sudoku reset notices | 1,024 | The session is closed |
| Sudoku multi-table probing | 16 MiB of decoded data per connection and table | The handshake fails and falls back |
| ShadowQUIC UDP data waiting for its control message | 1 MiB, 256 contexts (32 packets each), and 256 waiting packet streams per connection, kept for 10 seconds | Excess or expired packets are dropped, and the oldest context makes room when all are in use; the connection and established UDP sessions are not affected |
| Decompressed size of one OpenVPN `comp-lzo` packet | 16,384 bytes | The packet is dropped and the tunnel stays connected |
| One OpenVPN control message | 16 KiB; 1 MiB in total while waiting for `PUSH_REPLY` | The connection fails |
| OpenVPN control packets waiting for an acknowledgement | 256 | The connection or the key change fails |
| Tsubasa repair symbols | 34 MiB per connection, with the oldest incomplete stripe exempt, not configurable | Repair packets are treated as lost and are not acknowledged; when an older stripe appears, the previously exempt stripe loses its repair symbols if the total is over the limit |

The XHTTP limits per source IP do not apply to loopback, private, and link-local addresses, which are common for reverse proxies. Only the totals apply to them. The mKCP limit per source IP is used for UDP only, not for Mekya.

### Core, Controller, and downloads

| Item | Limit | When exceeded |
| --- | --- | --- |
| Controller request headers | 10 seconds, 64 KiB | The connection is closed; status 431 when too large |
| Controller request body | 30 seconds; 16 MiB for `PUT /configs` | The request fails; status 413 when too large |
| Idle Controller connections | 120 seconds | The connection is closed |
| Provider downloads | 64 MiB (`with_low_memory` 16 MiB), adjustable with `size-limit` | The update fails and the existing content is kept |
| Geo file downloads | 128 MiB per file after decompression | The update fails and the old file is kept |
| External UI download | 64 MiB after HTTP decompression | The update fails and the existing UI is kept |
| Extracted external UI | 256 MiB and 20,000 entries including directories in total | The update fails and the existing UI is kept |
| Trial run of a new core executable | 30 seconds | The update fails and the existing executable stays as it was |
| Send queue of each UDP flow | 128 packets (`with_low_memory` 16) | New packets are dropped with a warning |
| Queue of each UDP worker | 256 packets (`with_low_memory` 64) | New packets are dropped with a warning |

The [diagnostics endpoint](/en/reference/traffic-control#diagnostics) shows how many UDP packets were dropped.

## Profile and cache

The profile cache can store the selected proxy, fake-IP, and provider subscription information. The default cache file is `cache.db` in the home directory.

Do not confuse Aster state with the profile cache:

- `cache.db`: Mihomo runtime/profile cache.
- `aster-state.json`: Aster managed users, traffic, revision, and subscriptions.
