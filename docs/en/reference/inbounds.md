# Inbounds

## Two inbound styles

### General ports

The most common local and transparent proxies can be set directly:

```yaml
port: 7890
socks-port: 7891
mixed-port: 7892
redir-port: 7893
tproxy-port: 7894
```

These listeners are managed by general config and have no custom names.

### Named listeners

`listeners` can create multiple named servers:

```yaml
listeners:
  - name: office-socks
    type: socks
    listen: 127.0.0.1
    port: 1080
```

Only named listeners can be targeted by inbound rules or a special proxy/rule. Aster also only manages named listeners.

## Shared fields

| Field | Meaning |
| --- | --- |
| `name` | Unique name |
| `type` | Listener type |
| `listen` | Bind IP, default `0.0.0.0` |
| `port` | A single port, comma list, or range |
| `routing-mark` | Linux socket mark |
| `rule` | Use a sub-rule |
| `proxy` | Skip ordinary rules and send traffic to a specified proxy |

Port forms:

```yaml
port: 443
port: 200,302
port: 401-429,501-503
```

## Supported types

| Type | Purpose | Main transport |
| --- | --- | --- |
| `socks` | SOCKS server | TCP/UDP |
| `http` | HTTP CONNECT proxy | TCP |
| `mixed` | HTTP + SOCKS | TCP/UDP |
| `tunnel` | Fixed-target forward | TCP/UDP |
| `tun` | Named TUN | IP |
| `redir` | NAT redirect | TCP |
| `tproxy` | Transparent proxy | TCP/UDP |
| `shadowsocks` | Shadowsocks server | TCP/UDP |
| `snell` | Snell server | TCP/UDP |
| `vmess` | VMess server | Multiple transports |
| `vless` | VLESS server | TCP/WS/gRPC/XHTTP |
| `trojan` | Trojan server | TCP/WS/gRPC |
| `hysteria2` | Hysteria 2 server | QUIC |
| `hysteria2-realm` | Realm server | QUIC |
| `tuic` | TUIC server | QUIC |
| `shadowquic` | ShadowQUIC server | QUIC |
| `anytls` | AnyTLS server | TLS/REALITY and others |
| `mieru` | Mieru server | TCP/UDP |
| `sudoku` | Sudoku server | TCP |
| `trusttunnel` | TrustTunnel server | QUIC |

## Handshake deadlines and limits

These values are fixed and have no configuration keys. A connection is no longer subject to the handshake deadline once it has authenticated. See [Safety limits and timeouts](/en/reference/configuration#safety-limits-and-timeouts) for the complete table.

| Inbound | What has to happen within 15 seconds |
| --- | --- |
| HTTP, mixed | The first accepted request arrives; retrying after a rejection does not restart the clock |
| SOCKS, Snell, Shadowsocks | The client authenticates and sends the target address; progress does not restart the clock |
| Trojan, VMess, VLESS | The handshake completes (including `decryption` for VLESS) and the request header of the protocol arrives |
| TrustTunnel (TCP) | The handshake completes and the client authenticates; does not apply to QUIC (HTTP/3) |
| ShadowTLS, RESTLS, JLS, REALITY, TLSMirror | The complete ClientHello arrives |

- **WebSocket, gRPC, XHTTP:** the 15 seconds are counted twice: from the connection to the first request, and from the established transport to the end of the protocol's request header. The headers of each HTTP/1.1 request must arrive within 10 seconds, and the body of a rejected request within 15 seconds.
- **mixed:** waiting for the first byte and the protocol handshake that follows each get their own 15 seconds.
- **VMess over mKCP or Mekya:** mKCP's own 10-second authentication deadline comes first.
- **Snell connection reuse:** only the first request is subject to the deadline; waiting between requests is not limited.
- **TrustTunnel:** a 30-second idle timeout still applies when no request is in progress.
- **Camouflage sites:** with RESTLS, JLS, REALITY, or TLSMirror, connections that are not TLS are forwarded to the camouflage site and are not subject to the deadline. ShadowTLS has to receive a complete record before it forwards. The deadline ends with the ClientHello; later handshake steps and forwarded connections have no time limit.

Size limits:

- HTTP and mixed inbounds accept up to 1 MiB of headers per request (request line plus all headers). Larger requests get 431 and the connection is closed. Bodies and data after CONNECT do not count.
- simple-obfs `http`: the first request may have up to 64 KiB of headers and 64 KiB of body; the connection is closed beyond that.
- TLSMirror connection enrolment: 4 KiB each for the request and the response (a larger request gets 413, other read errors get 400), with limits of 10 seconds for headers, 30 seconds for a whole request, and 30 seconds idle.
- gRPC transport (inbound and outbound): at most 1,024 consecutive empty frames, and at most 2^31−1 bytes of data in a single frame. A connection that exceeds either limit ends.

## ShadowQUIC listener

`quic-versions` selects the accepted QUIC versions, `v1` and `v2`; the default is `[v1]`. Connections that use any other version are forwarded to the camouflage upstream.

`jls-upstream.quic-version-probe` is deprecated: it is still accepted but ignored.

## VLESS listener

```yaml
listeners:
  - name: edge-vless
    type: vless
    listen: 0.0.0.0
    port: 8443
    users:
      - username: alice
        uuid: 00000000-0000-0000-0000-000000000000
        flow: xtls-rprx-vision
    certificate: ./server.crt
    private-key: ./server.key
```

Transport options:

- `ws-path`
- `grpc-service-name`
- `xhttp-config`
- `mux-option`

Security options:

- `certificate` + `private-key`
- `reality-config`
- `shadow-tls`
- `res-tls`
- `jls-config`
- VLESS `decryption`

If `allow-insecure` is not `true`, at least one valid security/decryption must be configured.

When `uplink-data-placement` in `xhttp-config` is `header` or `cookie`, a request may contain up to 16,384 header values; otherwise the limit is 500. The headers of a request are limited to 1 MiB in total. With `cookie`, a request may contain at most 3,000 cookies, so do not choose a very small `uplink-chunk-size`. None of these limits can be configured.

### REALITY

```yaml
reality-config:
  dest: www.example.com:443
  private-key: <server-private-key>
  short-id:
    - 0123456789abcdef
  server-names:
    - www.example.com
```

Generate a key:

```sh
aster-core generate reality-keypair
```

## AnyTLS listener

Certificate TLS:

```yaml
listeners:
  - name: edge-anytls
    type: anytls
    listen: 0.0.0.0
    port: 9443
    users:
      alice: replace-with-a-random-password
    certificate: ./server.crt
    private-key: ./server.key
```

### AnyTLS + REALITY

```yaml
listeners:
  - name: edge-anytls-reality
    type: anytls
    listen: 0.0.0.0
    port: 443
    users:
      alice: replace-with-a-long-random-password
    reality-config:
      dest: www.microsoft.com:443
      private-key: <server-private-key>
      short-id:
        - 0123456789abcdef
      server-names:
        - www.microsoft.com
```

AnyTLS + REALITY listeners are an Aster addition relative to Mihomo `v1.19.29`. AnyTLS supports certificate/private key, REALITY, ShadowTLS, ResTLS, JLS, and a padding scheme. Those security modes are mutually exclusive. If no security is enabled and `allow-insecure` is not `true`, configuration validation fails.

For complete server/client pairing, share links, and deployment checks, see [AnyTLS + REALITY](/en/reference/anytls-reality).

## Aster managed listener

To let Aster manage VLESS or AnyTLS:

```yaml
aster:
  secret: "replace-with-at-least-32-random-bytes"
  managed-listeners:
    - edge-vless
    - edge-anytls
```

At startup, YAML users are taken into Aster state. Later API changes are persisted by the state store. If a managed listener name is missing, duplicated, or an unsupported type, the whole configuration fails validation.

## TUN, Redir, TProxy

| Type | Platform notes |
| --- | --- |
| TUN | Needs device and route privileges; implementations differ by platform |
| Redir | Linux, macOS, and FreeBSD support differ |
| TProxy TCP | Mainly Linux |
| TProxy UDP | Linux |
| Automatic iptables | Linux; cannot be enabled together with TUN |

Automatic iptables (`iptables.enable: true`) only works on Linux and needs a `tproxy-port` other than 0:

- `iptables.dns-redirect` is on by default and needs `dns.enable: true` and a `dns.listen` in the form `IP:port`, for example `0.0.0.0:1053`. Set it to `false` if you do not need it.
- `iptables.inbound-interface` defaults to `lo`, and an empty value also means `lo`. A name has 1 to 15 bytes, contains no spaces, slashes, or control characters, does not start with `-`, and is not `.` or `..`.
- If applying the rules fails during a reload, the core keeps running without automatic iptables rules until the next successful reload.

Always test TCP, UDP, DNS hijack, IPv4, IPv6, and local traffic loops separately for transparent proxy.
