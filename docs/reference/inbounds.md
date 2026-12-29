# 入站

## 兩種入站設定

### General ports

最常用的本機與透明代理可直接設定：

```yaml
port: 7890
socks-port: 7891
mixed-port: 7892
redir-port: 7893
tproxy-port: 7894
```

這些 listener 由 general config 管理，沒有自訂名稱。

### Named listeners

`listeners` 可建立多個具名 server：

```yaml
listeners:
  - name: office-socks
    type: socks
    listen: 127.0.0.1
    port: 1080
```

具名 listener 才能被 inbound rules、特殊 proxy/rule 指向，Aster 也只管理具名 listener。

## 共用欄位

| 欄位 | 說明 |
| --- | --- |
| `name` | 唯一名稱 |
| `type` | Listener type |
| `listen` | Bind IP，預設 `0.0.0.0` |
| `port` | 單一 port、逗號清單或 range |
| `routing-mark` | Linux socket mark |
| `rule` | 指定 sub-rule |
| `proxy` | 跳過一般規則，直接交給指定 proxy |

Port 支援：

```yaml
port: 443
port: 200,302
port: 401-429,501-503
```

## 支援類型

| Type | 用途 | 主要 transport |
| --- | --- | --- |
| `socks` | SOCKS server | TCP/UDP |
| `http` | HTTP CONNECT proxy | TCP |
| `mixed` | HTTP + SOCKS | TCP/UDP |
| `tunnel` | 固定目標 forward | TCP/UDP |
| `tun` | 具名 TUN | IP |
| `redir` | NAT redirect | TCP |
| `tproxy` | Transparent proxy | TCP/UDP |
| `shadowsocks` | Shadowsocks server | TCP/UDP |
| `snell` | Snell server | TCP/UDP |
| `vmess` | VMess server | 多 transport |
| `vless` | VLESS server | TCP/WS/gRPC/XHTTP |
| `trojan` | Trojan server | TCP/WS/gRPC |
| `hysteria2` | Hysteria 2 server | QUIC |
| `hysteria2-realm` | Realm server | QUIC |
| `tuic` | TUIC server | QUIC |
| `shadowquic` | ShadowQUIC server | QUIC |
| `anytls` | AnyTLS server | TLS/REALITY 等 |
| `mieru` | Mieru server | TCP/UDP |
| `sudoku` | Sudoku server | TCP |
| `trusttunnel` | TrustTunnel server | QUIC |

## 握手期限與上限

這些數值都是固定值，沒有設定鍵。通過驗證後，連線不再受握手期限限制。所有上限的總表請看[安全上限與逾時](/reference/configuration#安全上限與逾時)。

| 入站 | 15 秒內要完成的事 |
| --- | --- |
| HTTP、mixed | 送出第一個通過驗證的請求；被拒絕後重試不會重新計時 |
| SOCKS、Snell、Shadowsocks | 完成驗證並送出目標位址；中途有進度不會重新計時 |
| Trojan、VMess、VLESS | 完成握手（VLESS 包含 `decryption`）並送完協定的請求標頭 |
| TrustTunnel（TCP） | 完成握手並通過驗證；QUIC（HTTP/3）不套用 |
| ShadowTLS、RESTLS、JLS、REALITY、TLSMirror | 送完 ClientHello |

- **WebSocket、gRPC、XHTTP：** 15 秒會計算兩次：先是連線建立到第一個請求，再來是傳輸建立後到協定的請求標頭收完。每個 HTTP/1.1 請求的標頭要在 10 秒內送完；被拒絕的請求若帶有內容，內容要在 15 秒內送完。
- **mixed：** 等待第一個 byte 與接下來的協定握手各自計算 15 秒。
- **VMess 走 mKCP 或 Mekya：** mKCP 本身 10 秒的驗證期限會先到。
- **Snell 重用連線：** 只有第一個請求受期限限制，請求之間的等待不受限。
- **TrustTunnel：** 沒有任何進行中的請求時，仍有 30 秒的閒置逾時。
- **偽裝網站：** 使用 RESTLS、JLS、REALITY 或 TLSMirror 時，不是 TLS 的連線會直接轉送到偽裝網站，不受期限限制；ShadowTLS 要先收完一整個 record 才會轉送。這個期限只到 ClientHello 收完為止，之後的握手步驟與轉送的連線都沒有時間上限。

大小上限：

- HTTP、mixed 入站每個請求的標頭（請求行加全部標頭）最多 1 MiB，超過時回 431 並關閉連線。請求內容與 CONNECT 之後的資料不計。
- simple-obfs `http` 的第一個請求：標頭 64 KiB、內容 64 KiB，超過時關閉連線。
- TLSMirror 連線登記：請求與回應各 4 KiB（請求超過時回 413，其他讀取錯誤回 400）；標頭 10 秒、整個請求 30 秒、閒置 30 秒。
- gRPC 傳輸（入站與出站相同）：連續空 frame 最多 1,024 個，單一 frame 的資料長度最多 2^31−1 bytes，超過時該連線結束。

## ShadowQUIC listener

`quic-versions` 決定接受哪些 QUIC 版本，可填 `v1`、`v2`，預設 `[v1]`。其他版本的連線會直接轉給偽裝上游處理。

`jls-upstream.quic-version-probe` 已停用：仍可寫在設定裡，但會被忽略。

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

Transport 選項：

- `ws-path`
- `grpc-service-name`
- `xhttp-config`
- `mux-option`

Security 選項：

- `certificate` + `private-key`
- `reality-config`
- `shadow-tls`
- `res-tls`
- `jls-config`
- VLESS `decryption`

若 `allow-insecure` 不是 `true`，必須配置至少一種有效 security/decryption。

`xhttp-config` 的 `uplink-data-placement` 設為 `header` 或 `cookie` 時，每個請求最多 16,384 個標頭值，其他設定是 500 個；標頭總大小以 1 MiB 為限。使用 `cookie` 時，單一請求最多 3,000 個 cookie，`uplink-chunk-size` 不要設得太小。這些上限都不能設定。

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

產生 key：

```sh
aster-core generate reality-keypair
```

## AnyTLS listener

憑證 TLS：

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

AnyTLS + REALITY listener 是 Aster 相對 Mihomo `v1.19.29` 新增的能力。AnyTLS 支援 certificate/private key、REALITY、ShadowTLS、ResTLS、JLS 與 padding scheme；這些 security mode 互斥。未啟用任何 security 且 `allow-insecure` 不是 `true` 時，設定驗證會失敗。

完整的 server/client 配對、分享連結與部署檢查請參閱 [AnyTLS + REALITY](/reference/anytls-reality)。

## Aster managed listener

要讓 VLESS 或 AnyTLS 由 Aster 管理：

```yaml
aster:
  secret: "replace-with-at-least-32-random-bytes"
  managed-listeners:
    - edge-vless
    - edge-anytls
```

啟動時 YAML users 會納入 Aster state；之後 API 變更由 state store 持久化。管理 listener 名稱不存在、重複或 type 不支援時，整份設定驗證會失敗。

## TUN、Redir、TProxy

| 類型 | 平台重點 |
| --- | --- |
| TUN | 需要裝置與 route 權限；各平台實作不同 |
| Redir | Linux、macOS、FreeBSD 支援程度不同 |
| TProxy TCP | 主要 Linux |
| TProxy UDP | Linux |
| 自動 iptables | Linux，不能與 TUN 同時啟用 |

自動 iptables（`iptables.enable: true`）只在 Linux 生效，需要 `tproxy-port` 不為 0：

- `iptables.dns-redirect` 預設開啟，需要 `dns.enable: true` 與 `IP:port` 格式的 `dns.listen`（例如 `0.0.0.0:1053`）；不需要時設為 `false`。
- `iptables.inbound-interface` 預設 `lo`，留空也代表 `lo`。名稱長度 1 到 15 bytes，不可含空白、斜線或控制字元，不可以 `-` 開頭，也不可以是 `.` 或 `..`。
- 重新載入時若套用失敗，核心繼續執行，但沒有自動 iptables 規則，直到下一次成功載入。

透明代理務必分開測試 TCP、UDP、DNS hijack、IPv4、IPv6 與 local traffic loop。
