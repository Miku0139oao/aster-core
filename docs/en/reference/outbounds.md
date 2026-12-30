# Outbounds and groups

## Supported outbounds

| `type` | Protocol |
| --- | --- |
| `ss` | Shadowsocks |
| `ssr` | ShadowsocksR |
| `socks5` | SOCKS5 upstream |
| `http` | HTTP CONNECT upstream |
| `vmess` | VMess |
| `vless` | VLESS |
| `snell` | Snell |
| `trojan` | Trojan |
| `hysteria` | Hysteria 1 |
| `hysteria2` | Hysteria 2 |
| `wireguard` | WireGuard; AmneziaWG uses `amnezia-wg-option` of the same `type` |
| `tuic` | TUIC |
| `shadowquic` | ShadowQUIC |
| `gost-relay` | Gost relay |
| `ssh` | SSH |
| `mieru` | Mieru |
| `anytls` | AnyTLS |
| `sudoku` | Sudoku |
| `masque` | MASQUE |
| `trusttunnel` | TrustTunnel |
| `openvpn` | OpenVPN |
| `tailscale` | Tailscale |
| `tsubasa` | Tsubasa v2 |
| `direct` | Direct with options |
| `dns` | Send into internal DNS |
| `reject` | Reject |
| `rematch` | Match again |

## Shared fields

Most remote proxies have:

```yaml
- name: edge
  type: <type>
  server: proxy.example.com
  port: 443
  udp: true
  interface-name: eth0
  routing-mark: 6666
  dialer-proxy: upstream-hop
```

`dialer-proxy` builds a chain. The old `relay` proxy group was removed.

## VLESS

```yaml
proxies:
  - name: edge-vless
    type: vless
    server: proxy.example.com
    port: 443
    uuid: 00000000-0000-0000-0000-000000000000
    udp: true
    tls: true
    servername: proxy.example.com
    client-fingerprint: chrome
    network: tcp
```

Common networks:

- `tcp`
- `ws`
- `grpc`
- `xhttp`

### XHTTP

```yaml
network: xhttp
xhttp-opts:
  path: /xhttp
  mode: auto
```

Supports `auto`, `stream-one`, `stream-up`, `packet-up`, plus HTTP/1.1, HTTP/2, HTTP/3, XMUX reuse, split download, and advanced placement/padding.

`max-receive-buffer-per-stream` sets the HTTP/2 receive window of each stream in bytes, from 0 to 2147483647. The configuration fails to load when the value is out of range. The default of 4 MiB is used when the key is absent or 0. A larger window raises the download speed of a single connection on links with high latency and high bandwidth, but uses more memory when the data is read slowly.

`download-settings` accepts a key with the same name. It inherits the outer value when absent, and an explicit 0 selects the default. The key only affects HTTP/2 and does nothing with `alpn: [h3]` or `alpn: [http/1.1]`.

### VLESS + REALITY

```yaml
tls: true
servername: www.example.com
reality-opts:
  public-key: <server-public-key>
  short-id: 0123456789abcdef
client-fingerprint: chrome
```

## AnyTLS + REALITY

```yaml
proxies:
  - name: edge-anytls-reality
    type: anytls
    server: proxy.example.com
    port: 443
    password: replace-with-a-long-random-password
    sni: www.microsoft.com
    client-fingerprint: chrome
    reality-opts:
      public-key: <server-public-key>
      short-id: 0123456789abcdef
    udp: true
```

This is a security mode Aster added on top of the Mihomo `v1.19.29` AnyTLS outbound. `public-key` must be the public key of the server REALITY key pair. `sni` and `short-id` must match the listener. REALITY uses uTLS, so set `client-fingerprint` explicitly.

`reality-opts` cannot be used together with `shadow-tls-opts`, `restls-opts`, or `jls-opts`. Full notes are in [AnyTLS + REALITY](/en/reference/anytls-reality).

## OpenVPN

```yaml
proxies:
  - name: office
    type: openvpn
    server: vpn.example.com
    port: 1194
    # ca, credentials and other fields omitted
    tran-window: 3600
    handshake-timeout: 180
```

### Renewing keys

The server asks for new keys at regular intervals (OpenVPN's `reneg-sec`, every hour by default). The tunnel keeps working meanwhile:

- Outgoing packets move to the new key once the server starts to use it, after 60 seconds at the latest.
- `tran-window` is how many seconds the previous key still receives packets, counted from the server's request. The default is 3600; `0` drops the previous key as soon as the new one is ready; a negative value is an error. There is usually no reason to change it, unless the server uses another `--tran-window`.
- When the server pushes an `auth-token`, the next rekey logs in with it instead of the configured password. A tunnel that is set up again starts with the configured credentials.
- A rekey has to finish within 30 seconds. If it fails, the tunnel is closed, the log names the reason, and the next connection dials again.

### Login and connection

- When the server refuses the login, the connection fails at once and the error contains the server's reason, for example `openvpn authentication failed: "AUTH_FAILED,account expired"`.
- When the server wants the login to be confirmed in a browser or on a phone (`AUTH_PENDING`), the core waits as long as the server announces: 60 seconds if it does not say, and at most 30 minutes. The wait never exceeds `handshake-timeout`, or the usual connect timeout if that is not set, so such servers need a long enough `handshake-timeout`.
- Over UDP, control packets that were not acknowledged are sent again every second while connecting and renewing keys.
- Over UDP, a packet that cannot be sent for the moment counts as lost. The tunnel is closed only when no packet could be sent for 10 seconds, and the next connection dials again.
- With `comp-lzo`, a decompressed packet has at most 16,384 bytes. Packets that cannot be decompressed are dropped and the tunnel stays connected.

## Tailscale

`advertise-tags` is an optional list of ACL tags requested when the node registers. No tags are requested by default. Each entry starts with `tag:` followed by a letter; the rest may contain only letters, digits, and hyphens, for example `tag:aster`. The configuration fails to load when an entry does not match. Whether the control server grants a tag depends on `tagOwners` in the ACL.

With an OAuth client secret (`tskey-client-...`) in `auth-key`, `advertise-tags` is required, and the core exchanges the secret for a login key when it logs in. Nodes created this way are ephemeral by default: the control server removes them after they have been offline for a while, regardless of `ephemeral: false` on the node. To keep the node, add a parameter to the secret: `tskey-client-xxxx?ephemeral=false`. Add `&preauthorized=true` as well if the tailnet uses device approval.

```yaml
proxies:
  - name: tailnet
    type: tailscale
    auth-key: tskey-client-xxxx?ephemeral=false&preauthorized=true
    advertise-tags: [tag:aster]
```

## Tsubasa

```yaml
proxies:
  - name: edge-tsubasa
    type: tsubasa
    server: proxy.example.com
    port: 15300
    password: replace-with-the-server-password
```

The server must run `tsubasa-tun -streams`. Proxying UDP targets also needs datagram support on the server, and each datagram has to fit into a single tunnel packet because there is no fragmentation. The transport, `look`, `obfs`, and `via` settings must match the server.

| Field | Default | Meaning |
| --- | --- | --- |
| `server`, `port`, `password` | Required | Server address and password |
| `udp` | `true` | Whether UDP targets may be proxied |
| `paths` | `1` | Number of paths, 1 to 16 |
| `mtu` | `1452` | Maximum size of the outer packet, 1200 to 65507 |
| `fec` | `false` | Send additional forward error correction packets |
| `obfs` | `false` | Obfuscation; cannot be combined with `look` |
| `obfs-prefix` | `none` | `tls` is available when `obfs` is on |
| `transport` | `udp` | `udp`, `faketcp`, `auto`, `faketcp-auto` |
| `look` | None | `quic` or `tls`: makes the traffic look like that protocol; needs `look-name` |
| `look-name` | None | Domain used for the disguise; `sni` is another name for this field |
| `also` | None | Additional server addresses separated by commas, up to 15 |
| `via` | None | Password of the first relay; `via-password` is another name for this field |

- **`faketcp`:** Linux only, requires `CAP_NET_RAW`.
- **`auto`, `faketcp-auto`:** try UDP first and use fake-TCP when no handshake completes within 5 seconds. They never switch after a successful connection.
- **`look: quic`** needs a transport that can use UDP; **`look: tls`** needs `transport: faketcp`.
- **`also`** only works with `udp`, `auto`, and `faketcp-auto`, and not together with `via` or `look: tls`.
- **`via`:** the outer session connects to the relay at `server:port` with the `via` password, and the inner session connects to the target server with `password`. The relay runs `tsubasa-tun -carry-listen` or `tsubasa-middle`.
- `faketcp`, `auto`, `faketcp-auto`, and `look: tls` cannot be combined with `dialer-proxy`, `interface-name`, or `routing-mark`.
- The `no_tsubasa` build tag leaves this outbound out of the binary.

## Proxy groups

### Select

```yaml
proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - edge-a
      - edge-b
      - DIRECT
```

### URL test

```yaml
proxy-groups:
  - name: AUTO
    type: url-test
    proxies: [edge-a, edge-b]
    url: https://www.gstatic.com/generate_204
    interval: 300
    tolerance: 50
```

### Fallback

Pick the first healthy proxy:

```yaml
proxy-groups:
  - name: FALLBACK
    type: fallback
    proxies: [edge-a, edge-b]
    url: https://www.gstatic.com/generate_204
    interval: 300
```

### Load balance

```yaml
proxy-groups:
  - name: BALANCE
    type: load-balance
    strategy: consistent-hashing
    proxies: [edge-a, edge-b]
```

`hash-key: in-user` picks the proxy by the logged-in user of the inbound, the same field that `IN-USER` rules match. One user stays on the same proxy for every destination:

- `consistent-hashing`: until the core restarts, as long as the proxy list and its health do not change.
- `sticky-sessions`: for 10 minutes.

Connections without a logged-in user keep the usual basis of the strategy (the destination for `consistent-hashing`, source and destination for `sticky-sessions`), so the key only matters when the inbound uses authentication. Only `in-user` is supported; any other value, or using it with `strategy: round-robin`, makes the configuration invalid.

### Relay is not supported

```yaml
# Not available
type: relay
```

Use this instead:

```yaml
proxies:
  - name: hop-2
    type: vless
    dialer-proxy: hop-1
```

## Proxy providers

```yaml
proxy-providers:
  remote:
    type: http
    url: https://example.com/nodes.yaml
    path: ./providers/remote.yaml
    interval: 3600
    override:
      udp: true
    health-check:
      enable: true
      url: https://www.gstatic.com/generate_204
      interval: 300
```

Use them in a group:

```yaml
proxy-groups:
  - name: PROVIDER-AUTO
    type: url-test
    use:
      - remote
```

Providers also support filter, exclude-filter, exclude-type, expected-status, and similar fields. Regex/filter on a large provider can affect load time. Test with representative data first.

`skip-invalid` decides what happens with proxies that cannot be used, for example because the core does not support the type or a required field is missing:

- `false` (default): a single faulty proxy rejects the whole content. The error names the proxy and its type, and the provider keeps its previous proxies.
- `true`: faulty proxies are skipped with a warning (the total and up to 10 details). Loading only fails when every proxy is faulty.

The setting only concerns proxies selected by `filter`, `exclude-filter`, and `exclude-type`. Lines in share link format that cannot be converted are always skipped.

### Reloading

On reload, a proxy provider with exactly the same configuration is kept, along with its proxies, connections, and delay results. It is rebuilt when one of these changes:

- The name or any field of the provider
- Global settings: custom certificates, `interface-name`, `routing-mark`, `ipv6`, `unified-delay`

Rebuilding an `http` or `file` provider closes the connections that go through it. Changing `url`, `interval`, and similar settings of a group does not rebuild the provider; the new health check takes effect once the configuration is applied. At most 256 providers are remembered, and any beyond that are rebuilt on reload. The limit is not configurable.

In `GET /providers/proxies` and `GET /providers/proxies/{name}`, `lastError` is the reason why the latest load of the provider failed. The field disappears after a successful load. Providers with `type: inline` do not have it.

### Health checks

Background checks are the test at startup, periodic checks, and tests after the proxy list was updated.

- Background tests with the same proxy, test URL, `expected-status`, and `unified-delay` are merged into one, and a proxy tested within the last 5 seconds is not tested again (half the interval when the interval is below 10 seconds).
- Health checks triggered through the API, and checks after repeated connection failures, always test again.
- The whole core runs at most 64 health check tests at the same time, or 10 in low-memory (`with_low_memory`) and MIPS builds. Waiting for a slot does not count toward `timeout`.
- The first round of a periodic check is delayed by a random time of up to a tenth of `interval`, at most 30 seconds.
- `/group/{name}/delay` tests any number of proxies at once in standard builds and at most 32 in low-memory and MIPS builds.

There are no configuration keys for these limits.

## Share link support

Subscriptions and proxy providers can import the following share links, either as plain text with one link per line or as a single Base64 document. Empty lines and lines starting with `#` are ignored.

| Scheme | Outbound type |
| --- | --- |
| `hysteria` | `hysteria` |
| `hysteria2`, `hy2`, `hysteria2+realm`, `hy2+realm` | `hysteria2` |
| `tsubasa` | `tsubasa` |
| `tuic` | `tuic` |
| `trojan` | `trojan` |
| `vless` | `vless` |
| `vmess` (v2rayN Base64 JSON and the Xray URI format) | `vmess` |
| `ss` | `ss` |
| `ssr` | `ssr` |
| `socks`, `socks5`, `socks5h` | `socks5` |
| `http`, `https` | `http` |
| `anytls` | `anytls` |
| `mierus` | `mieru` |

These types have an outbound but no share link import; write the proxy in the configuration instead: `snell`, `wireguard`, `shadowquic`, `gost-relay`, `ssh`, `sudoku`, `masque`, `trusttunnel`, `openvpn`, `tailscale`.

Lines that cannot be imported are skipped and do not affect other proxies. The log lists the line number, scheme, and reason of up to 10 lines, plus the total, and never prints link content. Line numbers refer to the content after Base64 decoding and include empty lines. For a proxy provider these log lines start with `[Provider]` and the provider name.

To convert share links to proxies for a configuration file, use `aster-core convert-links`.

## Build-tag notes

Full Tailscale support depends on `with_gvisor`, which official releases already include. A plain `go build` may use a stub or miss the complete outbound.
