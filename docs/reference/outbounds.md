# 出站與代理群組

## 支援的出站

| `type` | 協定 |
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
| `wireguard` | WireGuard；AmneziaWG 使用同一 `type` 的 `amnezia-wg-option` |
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
| `dns` | 送入內部 DNS |
| `reject` | 拒絕 |
| `rematch` | 重新比對 |

## 共用欄位

多數遠端 proxy 具有：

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

`dialer-proxy` 用來建立 chain。舊 `relay` proxy group 已移除。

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

常用 network：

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

支援 `auto`、`stream-one`、`stream-up`、`packet-up`，以及 HTTP/1.1、HTTP/2、HTTP/3、XMUX reuse、split download 與進階 placement/padding。

`max-receive-buffer-per-stream` 設定 HTTP/2 每條串流的接收視窗，單位是 bytes，範圍 0 到 2147483647，超出範圍時設定會載入失敗。不填或填 0 時使用預設值 4 MiB。延遲高、頻寬大的線路可以調大來提高單一連線的下載速度，代價是讀取較慢時會佔用更多記憶體。

`download-settings` 裡也可以填同名的鍵：不填時沿用外層的值，明確填 0 則使用預設值。這個鍵只影響 HTTP/2，使用 `alpn: [h3]` 或 `alpn: [http/1.1]` 時沒有作用。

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

這是 Aster 在 Mihomo `v1.19.29` AnyTLS outbound 上新增的 security mode。`public-key` 必須是伺服器 REALITY key pair 的 public key，`sni` 與 `short-id` 必須符合 listener 設定；REALITY 使用 uTLS，因此應明確設定 `client-fingerprint`。

`reality-opts` 不能與 `shadow-tls-opts`、`restls-opts` 或 `jls-opts` 同時使用。完整說明見 [AnyTLS + REALITY](/reference/anytls-reality)。

## OpenVPN

```yaml
proxies:
  - name: office
    type: openvpn
    server: vpn.example.com
    port: 1194
    # ca、帳號等其他欄位省略
    tran-window: 3600
    handshake-timeout: 180
```

### 更換金鑰

伺服器會定期要求更換金鑰（OpenVPN 的 `reneg-sec`，預設每小時一次）。更換期間隧道照常收發：

- 送出的封包會等伺服器開始使用新金鑰才切換過去，最多等 60 秒。
- `tran-window` 是舊金鑰還能收包的秒數，從收到伺服器的更換要求開始計算。預設 3600；`0` 代表新金鑰就緒後立刻捨棄舊金鑰；負值會報錯。一般不需要修改，除非伺服器端也改了 `--tran-window`。
- 伺服器推送 `auth-token` 時，下一次更換金鑰會改用它登入，不會再送出設定裡的密碼。隧道重新建立時仍使用設定裡的帳號密碼。
- 更換金鑰要在 30 秒內完成。失敗時隧道會關閉，日誌會寫出原因，下一個連線會重新撥號。

### 登入與連線

- 伺服器拒絕登入時，連線會立刻失敗，錯誤訊息帶有伺服器給的理由，例如 `openvpn authentication failed: "AUTH_FAILED,account expired"`。
- 伺服器要求在瀏覽器或手機確認登入（`AUTH_PENDING`）時，核心會等待伺服器宣布的時間，沒有宣布時是 60 秒，最長 30 分鐘。實際等待不會超過 `handshake-timeout`，沒有設定時則是一般的連線逾時，所以這類伺服器要設定夠長的 `handshake-timeout`。
- 使用 UDP 時，連線與更換金鑰途中沒有得到回應的控制封包每秒重送一次。
- 使用 UDP 時，暫時送不出的封包視為掉包。連續 10 秒都送不出任何封包，隧道才會關閉，下一個連線會重新撥號。
- 使用 `comp-lzo` 時，單一封包解壓後最多 16,384 bytes；無法解壓的封包會被丟棄，隧道維持連線。

## Tailscale

`advertise-tags` 是節點註冊時申請的 ACL 標籤清單，選填，預設不申請。每一項都要以 `tag:` 開頭，後面先接英文字母，其餘只能用英文字母、數字與連字號，例如 `tag:aster`；格式不符時設定會載入失敗。控制伺服器是否核准標籤由 ACL 的 `tagOwners` 決定。

`auth-key` 填 OAuth 用戶端密鑰（`tskey-client-...`）時必須設定 `advertise-tags`，核心會在登入時用它換一把登入金鑰。用這種方式產生的節點預設是 ephemeral，離線一段時間後會被控制伺服器移除，而且不受節點的 `ephemeral: false` 影響。要保留節點，請在密鑰後面加上參數：`tskey-client-xxxx?ephemeral=false`。tailnet 有開啟裝置核准時，再加上 `&preauthorized=true`。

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

伺服器需要執行 `tsubasa-tun -streams`；要代理 UDP 目標時，伺服器還要支援 datagram，而且每個 datagram 必須放得進單一隧道封包，不支援分片。傳輸方式、`look`、`obfs` 與 `via` 的設定必須和伺服器一致。

| 欄位 | 預設 | 說明 |
| --- | --- | --- |
| `server`、`port`、`password` | 必填 | 伺服器位址與密碼 |
| `udp` | `true` | 是否允許代理 UDP 目標 |
| `paths` | `1` | 路徑數，1 到 16 |
| `mtu` | `1452` | 外層封包的大小上限，1200 到 65507 |
| `fec` | `false` | 發送額外的前向糾錯封包 |
| `obfs` | `false` | 混淆，不可與 `look` 同時使用 |
| `obfs-prefix` | `none` | 開啟 `obfs` 後可選 `tls` |
| `transport` | `udp` | `udp`、`faketcp`、`auto`、`faketcp-auto` |
| `look` | 無 | `quic` 或 `tls`，把流量偽裝成對應的協定，需要 `look-name` |
| `look-name` | 無 | 偽裝用的網域；`sni` 是同義欄位 |
| `also` | 無 | 額外的伺服器位址，以逗號分隔，最多 15 個 |
| `via` | 無 | 第一個中繼的密碼；`via-password` 是同義欄位 |

- **`faketcp`：** 只支援 Linux，需要 `CAP_NET_RAW`。
- **`auto`、`faketcp-auto`：** 先試 UDP，5 秒內沒有完成握手才改用 fake-TCP，連線成功後不會再切換。
- **`look: quic`** 需要能使用 UDP 的傳輸方式；**`look: tls`** 需要 `transport: faketcp`。
- **`also`** 只能用於 `udp`、`auto`、`faketcp-auto`，不可與 `via` 或 `look: tls` 同時使用。
- **`via`：** 外層以 `via` 的密碼連到 `server:port` 的中繼，內層再以 `password` 連到目標伺服器。中繼需要執行 `tsubasa-tun -carry-listen` 或 `tsubasa-middle`。
- `faketcp`、`auto`、`faketcp-auto` 與 `look: tls` 不能搭配 `dialer-proxy`、`interface-name` 或 `routing-mark`。
- 編譯時加上 `no_tsubasa` build tag 可以排除這個出站。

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

依健康狀態選擇第一個可用 proxy：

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

`hash-key: in-user` 改用入站的登入使用者決定節點，與 `IN-USER` 規則比對的是同一個欄位。同一位使用者連不同目的地都走同一個節點：

- `consistent-hashing`：節點清單與健康狀態不變時，會維持到核心重新啟動。
- `sticky-sessions`：維持 10 分鐘。

沒有登入使用者的連線沿用策略原本的依據（`consistent-hashing` 看目的地，`sticky-sessions` 看來源與目的地），所以只有入站啟用帳號驗證時才有作用。目前只支援 `in-user`；寫其他值，或與 `strategy: round-robin` 一起使用時，設定檔會被拒絕。

### 不支援 Relay

```yaml
# 不可用
type: relay
```

改用：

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

在 group 中使用：

```yaml
proxy-groups:
  - name: PROVIDER-AUTO
    type: url-test
    use:
      - remote
```

Provider 可使用 filter、exclude-filter、exclude-type、expected-status 等欄位。Regex/filter 在大型 provider 上可能影響載入時間，應先用代表性資料測試。

`skip-invalid` 決定遇到無法使用的節點時怎麼處理，例如核心不支援的類型或缺少必要欄位：

- `false`（預設）：只要有一個節點有錯，整份內容都不採用，錯誤會寫出節點名稱與類型，provider 繼續使用原本的節點。
- `true`：略過有錯的節點並記錄警告（總數與最多 10 筆明細），全部節點都有錯才算失敗。

這個設定只影響被 `filter`、`exclude-filter`、`exclude-type` 選中的節點。分享連結格式中無法轉換的行，不論這個設定為何都會略過。

### 重新載入

重新載入設定時，設定完全相同的 proxy provider 會沿用，節點、連線與測速結果都保留。下列項目有變動時會重建：

- provider 的名稱或任何一個欄位
- 全域設定：自訂憑證、`interface-name`、`routing-mark`、`ipv6`、`unified-delay`

`http` 與 `file` 類型重建時會關閉經過它的連線。策略組改變 `url`、`interval` 等設定時不必重建 provider，新的健康檢查會在設定套用後生效。一次最多記住 256 個 provider，超過的部分在重新載入時會重建；這個上限不能設定。

`GET /providers/proxies` 與 `GET /providers/proxies/{名稱}` 的 `lastError` 是 provider 最近一次載入失敗的原因，載入成功後這個欄位會消失。`type: inline` 沒有這個欄位。

### 健康檢查

背景檢查包含啟動時的測試、定時檢查與節點清單更新後的測試。

- 節點、測試網址、`expected-status` 與 `unified-delay` 都相同的背景測試會合併成一次，5 秒內測過的不再重測（檢查間隔小於 10 秒時，改為間隔的一半）。
- 從 API 觸發的健康檢查，以及連線連續失敗後的檢查，一定會重新測試。
- 整個核心同時最多進行 64 個健康檢查測試，低記憶體版（`with_low_memory`）與 MIPS 版為 10 個；等待名額的時間不計入 `timeout`。
- 定時檢查的第一輪會隨機延後 0 到 `interval` 的十分之一，最多 30 秒。
- `/group/{name}/delay` 在一般版不限制同時測試的節點數，低記憶體版與 MIPS 版為 32 個。

這些上限沒有設定鍵。

## 分享連結支援

訂閱與 proxy provider 可以匯入下列分享連結，內容可以是每行一條的純文字，或整份 Base64。空行與 `#` 開頭的行會忽略。

| Scheme | 出站類型 |
| --- | --- |
| `hysteria` | `hysteria` |
| `hysteria2`、`hy2`、`hysteria2+realm`、`hy2+realm` | `hysteria2` |
| `tsubasa` | `tsubasa` |
| `tuic` | `tuic` |
| `trojan` | `trojan` |
| `vless` | `vless` |
| `vmess`（v2rayN 的 Base64 JSON 與 Xray 的 URI 格式） | `vmess` |
| `ss` | `ss` |
| `ssr` | `ssr` |
| `socks`、`socks5`、`socks5h` | `socks5` |
| `http`、`https` | `http` |
| `anytls` | `anytls` |
| `mierus` | `mieru` |

下列類型有出站，但沒有分享連結匯入，請在設定檔裡寫節點：`snell`、`wireguard`、`shadowquic`、`gost-relay`、`ssh`、`sudoku`、`masque`、`trusttunnel`、`openvpn`、`tailscale`。

無法匯入的行會略過，不影響其他節點。日誌會列出行號、scheme 與原因，最多 10 筆，再加上總數，不會印出連結內容。行號以 Base64 解碼後的內容計算，空行也算一行。Proxy provider 的這類日誌以 `[Provider]` 與 provider 名稱開頭。

要把分享連結轉成設定檔裡的節點，可以用 `aster-core convert-links`。

## Build tag 注意

Tailscale 完整支援依賴 `with_gvisor`，正式 release 已包含。若用一般 `go build`，相關 outbound 可能使用 stub 或缺少完整功能。
