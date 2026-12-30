# 流量治理與報表

Aster 可以針對所有經核心處理的流量、LAN 裝置、命中的路由規則、代理節點與策略組，統計上下行、限制聚合頻寬，並套用滾動流量配額。Nikki 使用者應優先從 LuCI 的「Traffic Control」頁管理；Nikki 會把 UCI 設定注入 runtime profile，並依 MAC 從 neighbor table 更新來源位址。

不經 Aster 的 Nikki firewall bypass 流量不會被計算或限速。

## 最小設定

```yaml
traffic-control:
  enabled: true
  store: traffic-control.db
  checkpoint-interval: 5m
  max-store-size: 64MiB
  portal:
    listen: 0.0.0.0:7893
    url: http://192.168.1.1:7893
  reports:
    enabled: true
    hourly-retention: 31d
    daily-retention: 397d
    monthly-retention: 397d
    orphan-retention: 90d
  global:
    id: global
    enabled: true
    download-bps: 100mbps
    quota:
      total-bytes: 100GiB
      window: 30d
      overage-upload-bps: 64kbps
      overage-download-bps: 256kbps
      portal: true
```

速率與容量可以寫整數，也可以寫「整數加單位」，數字與單位之間可以有空格：

| 種類 | 欄位 | 整數的單位 | 可用單位 |
| --- | --- | --- | --- |
| 速率 | `upload-bps`、`download-bps`、`overage-upload-bps`、`overage-download-bps` | bit/s | `bps`、`kbps`、`mbps`、`gbps`（1000 進位） |
| 容量 | `total-bytes`、`upload-bytes`、`download-bytes`、`max-store-size` | byte | `B`、`KB`、`MB`、`GB`、`TB`（1000 進位）；`KiB`、`MiB`、`GiB`、`TiB`（1024 進位） |

例如 `100mbps` 等於 `100000000`，`100GiB` 等於 `107374182400`，`100GB` 等於 `100000000000`。

- 速率單位的 k、m、g 不分大小寫，但 `bps` 必須小寫。`MBps`、`MB/s` 是每秒位元組，與 `mbps` 差 8 倍，會被拒絕。
- 容量單位的大小寫必須完全相同。
- 負數、小數與超出範圍的值會被拒絕。

同樣的寫法可用在設定檔與 `PUT /api/aster/traffic-control/policies`；API 回傳的一律是整數。

`0` 或省略代表不限制。配額窗口支援 `m`、`h`、`d`、`w`，範圍為一小時至 365 天。

## 裝置、規則與代理

```yaml
traffic-control:
  enabled: true
  devices:
    - id: phone
      name: Phone
      mac: aa:bb:cc:dd:ee:ff
      source-cidrs: [192.168.1.20/32]
      download-bps: 20000000
  rules:
    - id: video-rule
      type: DOMAIN-SUFFIX
      payload: example.video
      target: Proxy
      quota:
        total-bytes: 10737418240
        window: 7d
  targets:
    - id: proxy-group
      kind: group
      target: Proxy
      download-bps: 50000000
```

規則以類型、正規化 matcher 與目標策略產生內容簽名，因此重排規則不會丟失歷史。修改規則內容或配額窗口會建立新的 generation。

`mac` 可作為 Nikki／管理端的穩定裝置識別，但核心目前不會在每條 flow 執行 neighbor lookup，也沒有 ingress MAC attribution。每個 device policy 都必須帶 `source-cidrs`；MAC-only 設定會被拒絕，避免看似成功卻永遠不命中。

## 持久化與壓縮

治理狀態與報表保存在 bbolt。一般流量每五分鐘 checkpoint；超額、重置、設定變更與正常關閉會立即提交。每個 policy／report series 以帶原始長度與 CRC32C 的 Zstandard blob 保存；啟動時會載入並解碼目前資料，報表查詢再從記憶體中的 hour/day/month map 篩選。這不是 query-time lazy segment storage。

主資料庫會建立驗證備份；損壞時可自動恢復。Nikki package 會把資料庫與備份加入 sysupgrade 保留清單。

保存的是計數與報表，不包含政策本身。API 變更不會寫回設定檔：用 `PUT /api/aster/traffic-control/policies` 改的政策只在執行中有效，重新載入設定或重新啟動後會換回設定檔的內容。要長期保留，請修改設定檔。

## Controller API

所有端點使用標準 Controller Bearer secret：

- `GET /api/aster/capabilities`
- `GET /api/aster/diagnostics`
- `GET /api/aster/kernel-direct/status`
- `GET /api/aster/traffic-control/status`
- `GET/PUT /api/aster/traffic-control/policies`
- `GET /api/aster/traffic-control/rules`
- `POST /api/aster/traffic-control/policies/{id}/reset`
- `GET /api/aster/traffic-control/reports`
- `GET /api/aster/traffic-control/reports/keys`
- `GET /api/aster/traffic-control/reports/summary`
- `GET /api/aster/traffic-control/reports/export.csv`

`GET /api/aster/capabilities` 的 `kernel_direct` 目前 schema version 為 `4`；`deprecated_fields` 含 `proxy_traffic`。`traffic_control.policy_persistence` 固定為 `false`（`persistence` 指的是計數與報表），最外層的 `diagnostics` 是 `{"version":1}`。

錯誤回應是 `{"error":"…","message":"…"}`，兩個欄位內容相同。

`GET /api/aster/kernel-direct/status` 除既有的 `backend`／`fast_paths` 外還回傳：

- `learned_sets`：各 kernel-direct consumer 的 snapshot，含 `max_entries`、`max_records`（domain budget，通常為 `max_entries × 4`）、`learned_addresses`、`direct_addresses`、`proxy_addresses`、`learned_domains`、`evictions`。
- `process`：controller 行程 `pid` 與 `started_at`（Unix 秒）。
- `aster_traffic`：目前所有由 Aster 處理的流量估計，包含 TUN DIRECT／default-tun fallback，不含已被 kernel-direct 繞過的 DIRECT。
- `proxy_traffic`：已棄用別名，內容與 `aster_traffic` 完全相同，不是「僅代理流量」。

`learned_sets[].evictions` 是行程啟動以來 address LRU 因容量上限淘汰的次數；TTL 到期、規則 reload flush 或 set collapse 不計入。

`GET /api/aster/traffic-control/policies` 與成功的 PUT 回傳 `{revision, config, persisted, note}`。`persisted` 固定為 `false`，`note` 說明變更只在執行中有效。PUT 必須送回 `revision` 與 `config`，另外兩個欄位送了也會忽略；revision 過期時回 409。Controller JSON body 上限為 1 MiB。失敗的 Configure／PUT 會保留先前的 runtime、revision、store、flusher 與 portal；相同 store path 與 portal listen 會被重用，活躍 session 會切到新 generation。政策數量上限 256，每個 session 最多 128 個 report key，全域 report series 上限 4,096。

報表查詢接受 `key`、`granularity=hour|day|month`、`from` 與 `to`；時間可以是 Unix 秒或 RFC 3339，例如 `2026-12-01T00:00:00Z`、`2026-12-01T08:00:00+08:00`，回應中的 `from`、`to` 仍是 Unix 秒。範圍必須為正且最多 400 天。未知 key 回傳 `buckets: []`，無效 granularity 即使 key 不存在也會回 400。交叉維度 key 使用 `|` 連接，例如 `device:phone|rule:video-rule`。

`GET /api/aster/traffic-control/reports/keys?prefix=device:` 列出目前有資料的 key：

```json
{"keys":[{"key":"device:phone","last_seen":1798300800}]}
```

`prefix` 可省略；結果依 key 排序，最多 4,096 筆；`last_seen` 是最後更新的 Unix 秒；沒有資料時 `keys` 是 `[]`。

## 診斷

`GET /api/aster/diagnostics` 和其他 Controller API 使用同一個 secret，回應不會被快取（`Cache-Control: no-store`）。

```json
{
  "status": "degraded",
  "version": "alpha-main-f4b466d",
  "last_apply": {"at": 1798300800, "ok": false, "error": "…"},
  "providers": [
    {"kind": "proxy", "name": "airport", "count": 0, "last_error": "unexpected status: 403 Forbidden", "last_error_at": 1798300790}
  ],
  "udp_drops": {"worker_queue_full": 0, "flow_queue_full": 0, "nat_admission": 0, "local_conn_rejected": 0},
  "recent_logs": [{"time": "2026-12-27T04:40:00Z", "level": "error", "message": "…"}]
}
```

- `status`：最近一次套用設定失敗，或任何 provider 有 `last_error` 時是 `degraded`，否則是 `ok`。
- `last_apply`：`at` 是 Unix 秒，`0` 代表還沒套用過設定（此時 `ok` 是 `false`，但不影響 `status`）；`error` 只在失敗時出現。
- `providers`：`kind` 是 `proxy` 或 `rule`，依 `kind`、`name` 排序；群組自動產生的 provider 不列出。`last_error` 與 `last_error_at`（Unix 秒）只在最近一次載入失敗時出現，載入成功後消失。沒有 provider 時是 `[]`。
- `udp_drops`：啟動後累計丟棄的 UDP 封包數。`worker_queue_full` 是共用佇列已滿，`flow_queue_full` 是單一流的佇列已滿，`nat_admission` 是連線表已滿；`local_conn_rejected` 是因連線表上限而拒絕建立的回覆 socket 數。
- `recent_logs`：最近 128 筆 `warning` 以上的日誌，由舊到新，每筆最多保留 1 KiB，時間是 UTC。`log-level: silent` 時不收集。
- 錯誤與日誌訊息中的 HTTP、HTTPS 網址只保留主機，其他網址與分享連結只保留 scheme，例如 `https://airport.example/***?***`、`vless://***`。
