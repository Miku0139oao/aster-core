# 設定總覽

## 最小骨架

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

大型帶註解範例：[`config.yaml`](/config.yaml)。它保留上游風格的廣泛範例，但不保證列出每個 Aster 新增欄位；Aster 的 TUN 欄位以本頁下方清單為準。

## General

| 欄位 | 用途 |
| --- | --- |
| `port` | HTTP proxy port |
| `socks-port` | SOCKS5 port |
| `mixed-port` | HTTP/SOCKS 共用 port |
| `redir-port` | Redir transparent proxy port |
| `tproxy-port` | Linux TProxy TCP/UDP port |
| `allow-lan` | 是否允許非 loopback client |
| `bind-address` | LAN listener bind address |
| `mode` | `rule`、`global` 或 `direct` |
| `log-level` | `silent`、`error`、`warning`（也可寫 `warn`）、`info`、`debug` |
| `ipv6` | 啟用 IPv6 resolution/routing |
| `interface-name` | 預設出站 interface |
| `routing-mark` | Linux socket mark |
| `find-process-mode` | `always`、`strict`、`off` |
| `tcp-concurrent` | 對解析出的 IP 並行建立 TCP |
| `unified-delay` | 統一 delay test 計算 |
| `geo-auto-update` | 定期更新目前有使用的 geo 檔案，預設 `false`；重新載入即生效 |
| `geo-update-interval` | 更新間隔，單位小時，預設 `24`，最小 1；由最舊的檔案的修改時間起算 |

geo 自動更新失敗時由 1 分鐘起重試，每次加倍，最長 1 小時。

### Mode

- `rule`：依序比對 `rules`。
- `global`：所有流量交給 `GLOBAL` group。
- `direct`：所有流量直接送出。

Rule mode 沒有任何規則命中時會回落 `DIRECT`，仍建議明確加入：

```yaml
rules:
  - MATCH,FINAL
```

並確保 `FINAL` 是存在的 proxy/group 名稱。

## 檢查設定

啟動或重新載入之前，可以先檢查設定檔：

```sh
aster-core -t -f config.yaml
```

- 一次列出所有各自獨立的問題，依照在檔案中的位置排序，附上行、列、完整路徑、名稱與最接近的正確寫法。
- 結果分成錯誤（設定不能用）與警告（例如未知欄位，設定仍可用）。加上 `-strict` 時，有警告也算失敗。
- 有錯誤時以 exit code 1 結束。文字格式列出所有錯誤與最多 20 筆警告。
- `-test-format json` 會在 stdout 輸出一份 JSON，日誌改走 stderr。內容有 `valid`、`source` 與 `issues`，列出全部錯誤與警告；`valid` 與 exit code 一致。
- 型別不對的值會略過並以預設值繼續檢查，所以有些問題要等前面的錯誤修好才會出現。一般欄位型別不對時不會印出原本的值，避免洩漏密碼。
- 只有固定選項的欄位（`log-level`、`mode`、`find-process-mode`、`dns.enhanced-mode`、`dns.fake-ip-filter-mode`、`tun.stack`）會列出可用值。
- 透過 anchor 或 `<<` 引用的值，位置指向原本寫的那一行。加密的設定檔以解密後的內容計算行號。
- 檢查不會建立設定檔，也不會套用設定；檔案不存在時回報錯誤。設定用到 geo 資料庫而本機沒有時，仍會下載到主目錄。

正常啟動與重新載入遇到第一個錯誤就停止。

### 錯誤訊息的寫法

清單項目用從 0 起算的序號加名稱，例如 `proxy 37 [HK-02]: …`；其他欄位用完整路徑，例如 `sniffer.skip-domain[1]: …`；鍵含有 `.` 時寫成 `hosts["router.example.com"]`。

`hosts` 的網域寫法無效時（例如 `*foo.com`，萬用字元必須佔滿整個標籤），該筆會略過並警告，其他項目照常生效。

### 未知欄位

核心不認得的欄位會被忽略並印出警告，內容包含行、列、路徑與建議名稱。每次載入最多列 20 筆，再加一行剩餘筆數。

放共用樣板的頂層欄位請用 `x-` 開頭，或在裡面定義 YAML anchor，就不會警告；巢狀區段內沒有這個例外。`hosts`、`nameserver-policy` 這類鍵由使用者自訂的區段不檢查。

### 看起來像數字的密碼

全是數字的密碼、UUID、short-id 請加引號，例如 `password: "2024.10"`。沒加引號時 YAML 會先當成數字，尾端的 0 會消失（`2024.10` 變成 `2024.1`），`1e5` 會變成 `100000`。

## Experimental

這些欄位預設關閉，改變的是 runtime 行為而不是代理語意。

```yaml
experimental:
  idle-memory-scavenge: false
  idle-memory-scavenge-idle: 300
```

| 欄位 | 預設 | 說明 |
| --- | --- | --- |
| `idle-memory-scavenge` | `false` | 所有連線 tracker 關閉並持續閒置後，跑一次 `runtime.GC()`。死掉的物件會先變成 idle span，再由 Go 背景 scavenger 慢慢還給 OS，**不會**呼叫 `debug.FreeOSMemory()` 一次把所有頁面還完。連線再出現後會重新計時，每個忙碌週期最多一次。啟動時若從未有過連線，不會觸發。 |
| `idle-memory-scavenge-idle` | `300` | 最後一條連線關閉後要等待的秒數。`0` 或省略時使用 300 秒。必須 ≥ 0。 |

這不是 GOGC／GOMEMLIMIT 調參，也不是定時 GC。預設維持關閉。Go 的垃圾回收**做不到完全不停機**，仍會有極短的 stop-the-world；這次改成只做 GC、不強制立刻還頁，避免整理當下新連線卡好幾毫秒。RSS 回落會比「立刻還」慢一些。若要一次把記憶體還給系統，仍可用手動 `PUT /debug/gc`。

## Controller

```yaml
external-controller: 127.0.0.1:9090
external-controller-tls: 127.0.0.1:9443
external-controller-unix: mihomo.sock
external-controller-pipe: \\.\pipe\mihomo
secret: "replace-with-a-strong-secret"
```

| 欄位 | 說明 |
| --- | --- |
| `external-controller` | HTTP Controller |
| `external-controller-tls` | HTTPS Controller，使用 `tls` 憑證 |
| `external-controller-unix` | Unix socket；Windows 新版也可能支援 |
| `external-controller-pipe` | Windows named pipe |
| `external-controller-routing-mark` | Linux listener routing mark |
| `external-controller-cors` | Origin 與 private-network CORS |
| `external-ui` | UI directory。必須是 UI 專用的目錄，更新 UI 時會取代裡面的全部內容 |
| `external-ui-url` | UI archive URL |
| `external-doh-server` | Controller 上的 DoH path |

非空白 `secret` 會保護一般 Controller API。靜態 `/ui`、Aster subscription 與可選 DoH route 不在同一 authentication group。Unix socket 與 named pipe 同樣會驗證 `secret`。

首次啟動時，Controller 會在載入 provider 之前就緒，外部 UI 在背景下載。

### 允許的 Host

沒設 `secret` 時，HTTP 與 HTTPS Controller 的一般 API 會檢查請求的 Host（不看埠、不分大小寫），只接受：

- IP 位址，例如 `127.0.0.1:9090`、`[::1]:9090`
- `localhost` 與其他沒有點的單一名稱，例如容器名稱
- 結尾為 `.localhost`、`.local`、`.lan`、`.home.arpa`、`.internal` 的名稱
- `external-controller-cors.allow-origins` 列出的主機

其他 Host 回 403。解法是設定 `secret`，或把來源加進 `allow-origins`。`*` 不代表任何主機；`https://*.example.com` 這類萬用字元可以比對主機，但主機名稱結尾的萬用字元（例如 `https://dash.*`）不會放行其他網域。

設了 `secret` 就不檢查。Unix socket、named pipe、要求並驗證用戶端憑證的 TLS，以及 `/ui`、Aster 訂閱與 DoH 也不檢查。

### 允許的 Origin

```yaml
external-controller-cors:
  allow-origins:
    - https://dash.example.com
    - https://*.example.net
  allow-private-network: true
```

`allow-origins` 預設是 `["*"]`，允許所有來源。寫成清單後，一般 API（包含 WebSocket）只接受下列請求，其他回 403，並在訊息寫出被拒的 Origin：

- 與 Controller 同源：Origin 的主機與埠等於請求的 Host，或瀏覽器標示 `Sec-Fetch-Site: same-origin` 或 `none`
- 清單內的來源；不分大小寫，每一項可以有一個 `*`
- 沒有 Origin 的請求，例如命令列工具；瀏覽器標示為跨站的除外

`allow-origins: []` 代表只允許同源。`Origin: null` 只有清單含 `*` 時才接受。

### 沒設 secret 的提醒

沒設 `secret` 時，啟動與重新載入會對每個不需驗證的 `external-controller`、`external-controller-tls` 各記一則警告。監聽位址不是本機時，警告會附上範例：設定 `secret`，或改成只監聽 `127.0.0.1`。要求並驗證用戶端憑證的 HTTPS Controller 不警告。設定檔含 `aster:` 時會多一則提醒。

沒設 `secret` 又使用 Aster 時，`PUT /configs` 只能重新載入目前的設定檔（不帶 `payload`，`path` 留空或填目前的設定檔），其他要求回 403。目前沒有使用 Aster 時，`payload` 或其他檔案若含 `aster:` 也回 403。Unix socket、named pipe 與只驗證用戶端憑證的 Controller 同樣適用。

### external-ui 的目錄

`/ui` 不需要 `secret`，所以 `external-ui` 必須是獨立的目錄，例如 `external-ui: ui`。指到設定檔所在目錄、主目錄或它們的上層時，`/ui` 與 UI 更新會停用並記錄錯誤，核心照常啟動。

### Unix socket 的檔案

`external-controller-unix` 會自動取代前次執行留下的 socket，並把權限設為 `0600`。路徑若是一般檔案或目錄，該監聽不啟動，原檔案保留。

### 重新載入與部分更新

用 API（`PUT /configs`）重新載入時，下列設定不會套用，需要重新啟動，或在支援的平台送出 SIGHUP：

- `secret`
- `external-controller`、`external-controller-tls`、`external-controller-unix`、`external-controller-pipe`、`external-controller-routing-mark`
- `external-controller-cors`、`external-doh-server`、`external-ui`
- `tls` 的憑證、私鑰、用戶端驗證與 ECH 設定

有變動時仍回 204，並在日誌與 `X-Aster-Restart-Required` 標頭列出名稱（以逗號分隔），不顯示內容。用命令列覆寫的值不算變動。套用失敗（例如自動 iptables）時回 500，核心繼續執行。

`PATCH /configs` 只更新部分欄位：

- 換埠失敗時舊的埠仍可用，回 204 並在 `X-Aster-Warning` 標頭說明原因。
- 加上 `?strict=true` 時，換埠失敗回 500，原因在 `message`；不認得的欄位回 400，`detail` 會寫出欄位名稱。沒加時會忽略不認得的欄位。
- 監聽啟動失敗時，同一個請求的其他欄位仍會套用，`strict` 也一樣。只有請求帶了該監聽的欄位、`allow-lan` 或 `bind-address` 時才會回報，其他失敗只寫入日誌。
- `X-Aster-Warning` 是單行文字，多個原因以 `; ` 分隔，最長 512 bytes。
- 要取代整份設定請用 `PUT /configs`。

### 連線限制

| 項目 | 限制 |
| --- | --- |
| 送完請求標頭 | 10 秒 |
| 標頭大小 | 64 KiB，超過回 431 |
| 送完請求內容 | 30 秒 |
| 閒置的 keep-alive 連線 | 120 秒 |

四種監聽都適用。回應沒有時間限制，`/logs`、`/traffic`、`/memory` 與 WebSocket 可以一直開著。

### 壓縮

用戶端接受 gzip 時，`/proxies`、`/group`、`/rules`、`/providers/proxies`、`/providers/rules` 與 `/ui/` 的 JSON、HTML、CSS、JavaScript、SVG 和純文字會壓縮。圖片、字型、影音、帶 `Range` 的請求與 `HEAD` 不壓縮。`/configs` 可能含有密鑰，所以不壓縮；`/connections`、`/logs`、`/traffic`、`/memory`、`/debug` 與 DoH 同樣不壓縮。低記憶體版（`with_low_memory`）與 MIPS 版完全不壓縮。這項功能沒有設定鍵。

### 錯誤格式

錯誤回 JSON：`message` 是固定文字，`detail` 選填，說明原因。其中測試網址的路徑與查詢字串會被遮蔽。

```json
{"message":"Body invalid","detail":"query parameter \"level\" must be one of debug, info, warning, error, silent"}
```

找不到路徑回 404（`Resource not found`），方法不對回 405（`Method not allowed`），並用 `Allow` 標頭列出該路徑可用的方法。`/ui` 的檔案、Aster 訂閱與 DoH 的錯誤是純文字。

### 測延遲

- `timeout` 必填，單位毫秒，範圍 1 到 2147483647，單一節點與群組相同。
- `expected` 選填，是可接受的狀態碼或範圍，例如 `200/204/300-399`，最多 28 個。
- `GET /group/{name}/delay` 預設會清除 URLTest、Fallback 群組手動固定的節點；加上 `keep-fixed=true` 就保留。

### 診斷

`GET /api/aster/diagnostics` 一次列出最近一次套用設定的結果、provider 狀態、UDP 丟包計數與最近的警告。欄位說明請看[流量治理](/reference/traffic-control#診斷)。

## TLS

Controller TLS 與部分共用憑證設定使用：

```yaml
tls:
  certificate: ./server.crt
  private-key: ./server.key
  client-auth-type: ""
  client-auth-cert: ""
```

Certificate 可是 PEM 內容或安全路徑內的檔案。啟用 mTLS verification 時必須提供 client CA/cert。

`tls.custom-certificates` 是自訂信任憑證清單，每一項是 PEM 內容，從第一次啟動就對所有節點生效。`custom-certifactes` 是沿用已久的舊拼法，仍然有效，兩者都寫時以舊拼法為準。無效的憑證會略過，並在套用時寫進日誌。

## Proxies 與 groups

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

詳細欄位見[出站與代理群組](/reference/outbounds)。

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

Provider path 同樣受 safe-path 檢查。遠端內容應視為不可信設定，限制來源並使用 HTTPS。

- **`size-limit`：** 下載內容解壓縮後的上限，單位為 bytes。`0` 或不設定時使用預設值（標準版 64 MiB，`with_low_memory` 版本 16 MiB），負值無效。超過上限時該次更新失敗，原有內容保留。
- **檔案：** 以暫存檔加取代的方式更新。新檔案權限為 0600、新目錄為 0700，既有檔案保留原本的權限，符號連結會保留。
- **同時載入：** 同時下載 8 個（mips 系列 4 個），同時解析的數量等於可用 CPU 數，最多 4 個。超過的會排隊，排隊時間不計入下載逾時。
- **更新時間：** 本機檔超過 `interval` 沒更新時，啟動後隨機等 0 到 10 秒再更新；之後每輪為 `interval` 加減 5%。更新失敗時從 10 秒起逐次加長重試，最長不超過 `interval`。
- **重新載入：** `type: http`、本機檔不存在、而且沒有設定 `path-in-bundle` 的 provider 會先下載好才切換設定，期間新連線照常使用原本的設定。`global-ua` 有變動時，proxy provider 不會預先下載；provider 的 `proxy` 指到只存在於新設定的節點時也不會。這些 provider 在切換設定後才下載，期間新連線需要等待。

## Listeners

`listeners` 用於額外 server inbound：

```yaml
listeners:
  - name: local-socks
    type: socks
    listen: 127.0.0.1
    port: 1080
```

每個 listener 必須有唯一 `name`。詳情見[入站參考](/reference/inbounds)。

## Aster

```yaml
aster:
  secret: "replace-with-at-least-32-random-bytes"
  public-base-url: https://proxy.example.com
  store: aster-state.json
  managed-listeners:
    - edge-vless
```

只要存在 `aster` block 就會啟用 Aster manager。完整說明見[Aster 管理概覽](/aster/overview)。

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
  auto-detect-interface: false # dual-WAN / macvlan / mwan3 必須 false；true 時 FindInterfaceName 可能回 <invalid>
  dns-hijack:
    - any:53
```

Release build 已包含 `with_gvisor`。TUN 的 route、auto-redirect、UID/package include/exclude 及平台差異很多，請先在目標平台用最小設定驗證。

`kernel-direct` 是 Linux/OpenWrt 專用的 kernel forwarding 模式。Aster 觀察自己處理的真實 A/AAAA 回應，並可從已判定為 `DIRECT`／`Compatible` 的 live flow 學習純 IP 目的地（會 unwrap 選擇器／URLTest／fallback，因此 `漏網之魚` → `DIRECT` 也會學到），使用目前路由規則做保守分類，將可由目的網域/IP 單獨確定為 `DIRECT` 的位址放進 nftables auto-redirect exclude set；之後的新連線留在 Linux forwarding/NAT path，不再建立 Aster `DIRECT` socket。它要求 `auto-route: true`、`auto-redirect: true`、可用的 nftables，以及 client DNS 經過 Aster。未啟用 `kernel-direct-ebpf` 時，Aster 會在啟動 TUN 前探測 nftables，不可用便拒絕啟動（Android 沒有 nftables，必須啟用 eBPF 或關閉 `kernel-direct`），不再出現設定成功但 learned 位址全被丟棄的情況。共享 IP 出現任何代理判定時採 proxy-wins；source/process/inbound/port 等無法以目的 IP 等價表達的規則不會 bypass。規則、proxy、mode 或 provider 更新會立即清空 learned set，等待新的 DNS 或 live flow 重新學習；fake-IP、private、loopback、link-local 與其他非 global 位址永不學習。`backend: nftables` 是此功能的推薦正常狀態，不是降級錯誤。

不要在 userspace 丟本機來源的 REDIR／TUN SYN 來「防迴圈」：`auto-redirect` 已經拿走唯一一份封包，直接 return 會黑洞 DIRECT 與未綁定介面的節點。迴圈防護是 `DIRECT.CheckConn`（只拒絕已登記的 outbound AddrPort）、`ObserveFlow`，以及 30 秒零位元組 TCP reaper（略過 UDP，含 `500`／`4500`）。

fake-IP 回應不會加入 kernel set；因此要取得完整收益，建議使用 redir-host/mapping DNS，或把希望 kernel-direct 的網域放入 `fake-ip-filter`。繞過流量不會出現在 Aster connection/traffic 統計中。

`kernel-direct-ebpf` 是預設關閉的實驗性 TC classifier，會在列出的 Linux interface ingress 對每個封包執行。若列出的是 Linux bridge（OpenWrt 通常為 `br-lan`），Aster 會自動解析並掛到目前的 bridge ports（例如 `eth0`/WLAN）。IPv4 與 IPv6 使用 LPM trie，因此 `/0`、網段與 DNS 學到的 `/32`／`/128` 可以按 longest-prefix 決策；相同 prefix 仍採 proxy-wins。它可能使 OpenWrt software/hardware flow offload 無法生效，不能因為使用 eBPF 就假定吞吐量較高。

開啟 `kernel-direct-ebpf-proxy` 後，安全的全域位址先以 PROXY `/0` 作保守 fallback，已確認的 DIRECT prefix 再以較長 prefix 覆蓋。每個 TCP／UDP／ICMP flow 的 family、protocol、來源/目的位址與 port 會存入 LRU 5-tuple cache。TC 命中 DIRECT 時由 nft mark-return 回 Linux forwarding。未開啟 `kernel-direct-ebpf-proxy-redirect` 時，PROXY 仍使用相容的 nftables TCP redirect／UDP-ICMP mark shim。

開啟 `kernel-direct-ebpf-proxy-redirect` 後，IPv4 與 IPv6 的 PROXY TCP／UDP／ICMP 封包會由 TC eBPF 直接 `bpf_redirect()` 至 Aster TUN，不再建立兩條 PROXY nftables shim。sing-tun 原本的 auto-redirect 規則仍完整保留：generation 更新期間、DNS、fragment/extension header、無法分類的封包，或 TC 被 fail-open 卸載後，都會繼續走原路徑。Aster 也會把啟動時所有本機 IPv4 `/32` 與 IPv6 `/128` 位址放入最高優先 bypass，避免回程或送往路由器本身的封包被 PROXY `/0` 再導回 TUN。

Map 更新先發布奇數 generation，使 classifier 暫時 fail-open，再同步 IPv4/IPv6 LPM，最後用偶數 generation 原子啟用；舊 flow cache entry 因 generation 不符會立即失效。TCP/UDP 53 不會被標記，確保 client DNS 仍先經過 sing-tun DNS hijack；private、loopback、link-local、multicast、TUN fake-IP、IPv4 fragments、IPv6 extension headers、載入/同步失敗、非 Ethernet/單層 VLAN 封包及路由器本機輸出都使用原 nftables fallback。任何 map 同步錯誤會先留下奇數 generation 並卸載 TC filter，再關閉 eBPF backend。

- `kernel-direct-ebpf-required: true`：TC、BPF map 或 nft mark rule 任一建立失敗時拒絕啟動 TUN；預設為 `false`，失敗會記錄警告並自動降級為 nftables。
- `kernel-direct-ebpf-interfaces`：必填，OpenWrt 通常填 `br-lan`；多個 LAN/guest bridge 應全部列出。狀態 API 的 `requested-interfaces` 是設定值，`interfaces` 是實際掛載的 bridge ports。
- `kernel-direct-ebpf-mark`：預設 `0x40000000`。Aster 使用 bit mask 比對，不覆寫其他 mark bits。
- `kernel-direct-max-entries`：learned address set 容量上限，預設 4096，最大 65536；`0` 代表使用預設值，YAML 解析與 `PATCH /configs` 都會把 `0` 寫成 4096，超過上限則拒絕（PATCH 回 400）。
- `kernel-direct-ebpf-max-entries`：IPv4 與 IPv6 合計的 LPM prefix 上限（含靜態 prefix 等額外項目），預設 65536。
- `kernel-direct-ebpf-proxy`：啟用雙向 DIRECT/PROXY steering 與安全的 PROXY `/0` fallback；預設關閉。
- `kernel-direct-ebpf-proxy-redirect`：把 PROXY 決策由 TC 直接送入目前的 Aster TUN，移除 PROXY nftables shim；需要 `kernel-direct-ebpf-proxy`，預設關閉。
- `kernel-direct-ebpf-proxy-mark`：PROXY classifier bit，預設 `0x20000000`，不可與 DIRECT 或 auto-redirect marks 重疊。
- `kernel-direct-ebpf-flow-entries`：5-tuple LRU 容量，預設 65536。
- `kernel-direct-ebpf-direct-prefixes`／`kernel-direct-ebpf-proxy-prefixes`：可選靜態 CIDR；longest-prefix 優先，相同 prefix 時 PROXY 優先。

狀態可從 `GET /api/aster/kernel-direct/status` 取得；未啟用 TC 時 backend 為推薦的 `nftables`（主機無法初始化 nftables 時回報 `unavailable`），相容 mark 模式為 `ebpf-tc-lpm-lru`，TC 直接導入 TUN 時為 `ebpf-tc-lpm-lru-redirect`。`packets`／`bytes` 等同 DIRECT 計數，PROXY 使用獨立的 `proxy-packets`／`proxy-bytes`；狀態也會回傳 redirect interface、direct/proxy/bypass prefix、flow hits、LRU 容量與最後同步錯誤。

同一個回應還包含 `learned_sets`、`process`、`aster_traffic` 與相容欄位 `proxy_traffic`：

- `learned_sets`：各 kernel-direct consumer 的 snapshot，含 `max_entries`、`max_records`（domain budget，通常為 `max_entries × 4`）、`learned_addresses`、`direct_addresses`、`proxy_addresses`、`learned_domains`、`evictions`。
- `process`：controller 行程 `pid` 與 `started_at`（Unix 秒）。
- `aster_traffic`：目前所有由 Aster 處理的流量估計，包含 TUN DIRECT／default-tun fallback，不含已被 kernel-direct 繞過的 DIRECT。
- `proxy_traffic`：已棄用別名，內容與 `aster_traffic` 完全相同，不是「僅代理流量」。`GET /api/aster/capabilities` 的 `kernel_direct.deprecated_fields` 會列出此欄位。
- `learned_sets[].evictions`：行程啟動以來 address LRU 因容量上限淘汰的次數；TTL 到期、規則 reload flush 或 set collapse 不計入。

實機吞吐量必須以同一 server A/B。曾有一台 OpenWrt 路由器在 TC eBPF 開啟時約 692 Mbps，卸載後約 1,647 Mbps，持久關閉重啟後約 1,644 Mbps；原因是逐封包 TC 工作與 flow offload 互動，而不是「eBPF 天生較慢」。詳見 [OpenWrt 與 Nikki](/deployment/openwrt)及 [效能優化與基準](/reference/performance)。

## 安全上限與逾時

核心對來自網路的資料設有上限，避免單一來源耗盡記憶體或長時間佔住連線。除非表中註明設定鍵，這些數值都不能調整。

### 入站與傳輸

| 項目 | 上限 | 超過時 |
| --- | --- | --- |
| 入站通過驗證前的握手 | 15 秒，AnyTLS 為 10 秒 | 關閉連線；通過後不限制閒置時間 |
| WebSocket、gRPC、XHTTP 等 HTTP 類入站的請求標頭 | 10 秒 | 關閉連線 |
| HTTP 與 mixed 入站的請求標頭 | 每個請求 1 MiB；請求內容與 CONNECT 之後的資料不限 | 回 431，然後關閉連線 |
| VLESS XHTTP 入站每個請求的標頭值 | 500 個；`uplink-data-placement` 是 `header` 或 `cookie` 時 16,384 個 | 拒絕該請求 |
| gRPC 傳輸連續的空 frame | 1,024 個；單一 frame 長度最大 2^31−1 | 關閉該連線 |
| VLESS Vision 連續的空填充區塊 | 1,024 個 | 關閉該連線 |
| simple-obfs `http` 的第一個請求 | 標頭 64 KiB、內容 64 KiB；用 chunked 傳送時含分段標頭合計 64 KiB | 回錯並關閉連線 |
| TLSMirror 連線登記 | 請求與回應各 4 KiB；標頭 10 秒、整個請求 30 秒、閒置 30 秒 | 回 413 或 400，或關閉連線 |
| QUIC 嗅探的單一 Initial 封包 | 16,368 bytes（低記憶體建置 8,176 bytes），含封包標頭 | 略過該封包，繼續嗅探後面的封包；封包照常轉送 |
| XHTTP packet-up 上傳 | 同時 256 個，其中每個來源 IP 最多 128 個 | 超過來源上限立刻回 429；總數用完時最多等 30 秒，之後回 429 |
| XHTTP packet-up 等待佇列空間 | 30 秒 | 回 503，由用戶端重送 |
| XHTTP packet-up 上傳時間 | 15 秒沒有新資料，或總共 1 分鐘 | 回 400 |
| XHTTP 工作階段 | 總共 4,096 個，其中每個來源 IP 最多 2,048 個尚未通過認證 | 超過總數時先淘汰最舊、還沒有下載連線的，沒有可淘汰的才回 503；超過來源上限回 429 |
| XHTTP 沒有下載連線的工作階段 | 閒置 30 秒 | 回收 |
| XHTTP 單一請求的 cookie | 3,000 個 | 回 431 |
| XHTTP 被拒絕的 HTTP/1 請求 | 等請求內容最多 15 秒 | 照常回應，然後關閉連線 |
| mKCP 每個監聽的工作階段 | 4,096 個 | 先淘汰最舊的未驗證項目；全部已驗證時不接受新的 |
| mKCP 每個來源 IP 的未驗證工作階段 | 128 個 | 淘汰該來源最舊的未驗證項目 |
| mKCP 完成上層認證的時間 | 10 秒 | 關閉工作階段 |
| mKCP 的確認 | 每收到一次資料最多回覆 3 次 | 等對端重送才再回覆 |
| mKCP 認證完成前的 ping 與結束通知 | 各 3 次 | 不再回覆 |
| mKCP 與 Mekya 的 `tti` | 0（預設值），或 10 到 1,000 毫秒 | 調整到最接近的界限 |
| mKCP 的 `read-buffer` | 預設 2 MiB，可設定 | 對端暫停傳送，直到資料被讀走 |
| Mekya 工作階段 | 預設 1,024 個，最多可設為 4,096 個 | 先關閉最舊、還沒完成認證的；沒有可關閉的就回 503 |
| Mekya 工作階段的閒置時間 | 未認證 15 秒，已認證 1 分鐘 | 回收 |
| Sudoku HTTPMask 工作階段（`stream`、`poll`） | 每個入站 4,096 個 | 新的工作階段回 503 |
| Sudoku HTTPMask 單一上傳請求 | 75 秒 | 回 408，工作階段保留 |
| Sudoku HTTPMask 未完成握手的工作階段 | 20 秒，或 `handshake-timeout` 加 5 秒，取較長者 | 回收 |
| Sudoku 多工串流 | 每個工作階段 4,096 條 | 重設新的串流 |
| Sudoku 多工的開啟資料 | 512 bytes | 重設該條串流 |
| Sudoku 多工的未讀資料 | 每個工作階段 64 MiB，單一串流 4 MiB | 重設超過上限的串流 |
| Sudoku 多工待送的重設通知 | 1,024 個 | 關閉該工作階段 |
| Sudoku 多表探測 | 每條連線、每張表累計解碼 16 MiB | 握手失敗並回落 |
| ShadowQUIC 等待控制訊息的 UDP 資料 | 每條連線 1 MiB、256 個 context（每個最多 32 個封包）、256 條等待中的封包 stream，保留 10 秒 | 丟棄超出或過期的封包，context 用完時淘汰最舊的；連線與已建立的 UDP 工作階段不受影響 |
| OpenVPN `comp-lzo` 單一封包解壓後的大小 | 16,384 bytes | 丟棄該封包，隧道不中斷 |
| OpenVPN 單一控制訊息 | 16 KiB；等待 `PUSH_REPLY` 期間合計 1 MiB | 連線失敗 |
| OpenVPN 等待對端確認的控制封包 | 256 個 | 連線或更換金鑰失敗 |
| Tsubasa 修復符號 | 每條連線 34 MiB，最舊的未完成條帶不受限，不可設定 | 修復封包當作沒收到，不確認；更舊的條帶出現時，原本豁免的條帶若使合計超過上限，會捨棄它的修復符號 |

XHTTP 的每個來源 IP 上限不適用於 loopback、私有與 link-local 位址，這些位址常見於反向代理，只受總數限制。mKCP 的每個來源 IP 上限只用於 UDP，不含 Mekya。

### 核心、Controller 與下載

| 項目 | 上限 | 超過時 |
| --- | --- | --- |
| Controller 請求標頭 | 10 秒、64 KiB | 關閉連線；太大時回 431 |
| Controller 請求內容 | 30 秒；`PUT /configs` 的內容 16 MiB | 該請求失敗；太大時回 413 |
| Controller 閒置連線 | 120 秒 | 關閉連線 |
| provider 下載 | 64 MiB（`with_low_memory` 16 MiB），用 `size-limit` 調整 | 更新失敗，保留原有內容 |
| geo 檔案下載 | 每個檔案 128 MiB，解壓縮後計算 | 更新失敗，保留舊檔 |
| 外部 UI 下載 | 64 MiB，解開 HTTP 壓縮後計算 | 更新失敗，保留原本的 UI |
| 外部 UI 解壓縮 | 合計 256 MiB、20,000 個項目（含目錄） | 更新失敗，保留原本的 UI |
| 核心更新試跑新檔 | 30 秒 | 更新失敗，原執行檔不變 |
| 每個 UDP 流的送出佇列 | 128 個封包（`with_low_memory` 16） | 丟棄新封包並記錄警告 |
| 每個 UDP worker 的佇列 | 256 個封包（`with_low_memory` 64） | 丟棄新封包並記錄警告 |

UDP 丟包的累計數量可以從[診斷端點](/reference/traffic-control#診斷)查看。

## Profile 與 cache

Profile cache 可保存 selected proxy、fake-IP 與 provider subscription information。預設 cache file 位於 home directory 的 `cache.db`。

不要把 Aster state 與 profile cache 混為一談：

- `cache.db`：Mihomo runtime/profile cache。
- `aster-state.json`：Aster managed users、traffic、revision 與 subscriptions。
