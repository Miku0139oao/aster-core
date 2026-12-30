# Aster Admin API

## Base URL 與認證

以下範例假設：

```text
http://127.0.0.1:9090
```

每個 admin request 都必須帶：

```http
Authorization: Bearer <aster-secret>
```

這個 token 來自 `aster.secret`，不是一般 Controller `secret`。

```sh
export ASTER_API=http://127.0.0.1:9090
export ASTER_TOKEN='replace-with-a-random-secret-at-least-32-bytes'

curl \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/overview"
```

## Overview

```http
GET /api/admin/overview
GET /api/admin/status
```

回應包含：

```json
{
  "version": "alpha-main-<sha7>",
  "api_version": 1,
  "status": "running",
  "started_at": 1785312000000,
  "uptime_seconds": 3600,
  "platform": {
    "os": "linux",
    "arch": "amd64",
    "cpu_cores": 4,
    "memory_bytes": 12345678,
    "goroutines": 42
  },
  "traffic": {
    "uplink_total": 1024,
    "downlink_total": 4096,
    "active_connections": 3
  },
  "users": {
    "total": 10,
    "enabled": 9,
    "disabled": 1
  },
  "capabilities": {
    "quota": false,
    "expiration": false
  },
  "authentication_enabled": true,
  "inbounds": []
}
```

`version` 是 build 注入的 `constant.Version`，應與下載 asset 的 `version.txt` 一致。Aster 目前沒有 `v*` 正式 release；這裡不使用虛構的 SemVer。

## Protocols

```http
GET /api/admin/protocols
```

目前回傳 VLESS 與 AnyTLS，`update_policy` 為 `live`。

## Inbounds

```http
GET /api/admin/inbounds
GET /api/admin/listeners
```

```json
{
  "inbounds": [
    {
      "tag": "edge-vless",
      "type": "vless",
      "managed": true,
      "credential": "uuid",
      "flow": true,
      "traffic": true,
      "user_count": 2,
      "enabled_user_count": 2,
      "revision": 4,
      "applied_revision": 4
    }
  ],
  "listeners": [
    {
      "tag": "edge-vless",
      "type": "vless",
      "managed": true,
      "credential": "uuid",
      "flow": true,
      "traffic": true,
      "user_count": 2,
      "enabled_user_count": 2,
      "revision": 4,
      "applied_revision": 4
    }
  ]
}
```

`listeners` 是相同資料的 compatibility alias。

## List users

```http
GET /api/admin/users
GET /api/admin/users?inbound=edge-vless
```

List response 不包含 UUID/password：

```json
{
  "users": [
    {
      "id": "user-id",
      "inbound": "edge-vless",
      "type": "vless",
      "name": "alice",
      "flow": "xtls-rprx-vision",
      "enabled": true,
      "upload_bytes": 1024,
      "download_bytes": 4096,
      "traffic_generation": 0,
      "created_at": 1785312000000,
      "updated_at": 1785312000000,
      "active_connections": 1,
      "revision": 4,
      "applied_revision": 4
    }
  ],
  "inbounds": []
}
```

## Get one user

```http
GET /api/admin/users/{id}
```

單一 user response 會包含 credential 及 eligible subscription URL。此 endpoint 的輸出應視為敏感資料。

回應有 `subscription_url`，或是說明為什麼沒有網址的 `subscription_url_unavailable`，兩者只會出現一個。建立、更新、重設流量的回應也一樣；使用者列表兩者都沒有。

| 代碼 | 意義 |
| --- | --- |
| `no_public_base_url` | 沒有設定 `aster.public-base-url` |
| `user_disabled` | 使用者已停用 |
| `not_managed` | 入站沒有在執行，或不是由 Aster 管理 |
| `unsupported_protocol` | 分享連結無法表示這個入站的協定或傳輸方式，例如使用進階 XHTTP 設定 |
| `unsupported_security` | 分享連結無法表示這個入站的安全層，例如 ShadowTLS、ResTLS、JLS，或 AnyTLS 既沒有憑證也沒有 REALITY |
| `no_port` | 入站沒有可用的埠 |

## Revision

每個 listener 有自己的 `revision`，每次變更都會增加，但不保證只加一，請不要自行推算。

- **建立使用者、重設流量、輪替訂閱：** 可以省略。省略時使用入站目前的 revision，遇到衝突會自動重試最多 3 次，仍衝突才回 `409`。
- **更新與刪除使用者：** 必填，避免蓋掉別人的修改。缺少時回 `400`，訊息會指出可以從 `GET /api/admin/inbounds` 讀取。
- 有帶時嚴格比對，不會重試；0 或負數一律回 `400`。

## Create VLESS user

最短的建立方式：

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"inbound": "edge-vless", "name": "alice"}' \
  "$ASTER_API/api/admin/users"
```

也可以自己指定 credential，並帶上 `revision` 做嚴格比對：

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "inbound": "edge-vless",
    "name": "alice",
    "uuid": "00000000-0000-0000-0000-000000000000",
    "flow": "xtls-rprx-vision",
    "enabled": true,
    "revision": 4
  }' \
  "$ASTER_API/api/admin/users"
```

成功回傳 `201 Created` 及新的 revision。

## Create AnyTLS user

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "inbound": "edge-anytls",
    "name": "bob",
    "password": "replace-with-a-random-password",
    "enabled": true,
    "revision": 2
  }' \
  "$ASTER_API/api/admin/users"
```

## Update user

```http
PUT /api/admin/users/{id}
```

只有要變更的欄位需要出現；`revision` 必填：

```json
{
  "name": "alice-renamed",
  "enabled": false,
  "revision": 5
}
```

VLESS 可更新 `uuid`、`flow`；AnyTLS 可更新 `password`。

## Delete user

```sh
curl \
  -X DELETE \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/users/user-id?revision=6"
```

`revision` 必填。成功回傳 `204 No Content`。

## Reset traffic

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/users/user-id/reset-traffic"
```

可以完全不帶 body；要嚴格比對時帶 `{"revision": 6}`。回傳更新後 user view。

## Rotate subscription

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/users/user-id/rotate-subscription"
```

可以完全不帶 body；要嚴格比對時帶 `{"revision": 7}`。

```json
{
  "revision": 8,
  "subscription_url": "https://proxy.example.com/sub/aster/new-token"
}
```

舊 token 立即失效。輪替成功但使用者沒有訂閱網址時仍回 `200`，`subscription_url` 是空字串，原因在 `subscription_url_unavailable`。

## Subscription endpoint

```http
GET /sub/aster/{token}
HEAD /sub/aster/{token}
```

- 不使用 Bearer token。
- Token 必須不可預測。
- 不帶 `format` 時，回應 `text/plain; charset=utf-8`，body 是 Base64 編碼的單一 proxy share link。
- `?format=clash` 回傳 `text/yaml; charset=utf-8`，內容是只有 `proxies` 的 YAML，可以直接當作 proxy provider 的網址。
- 未知的 `format` 回 `400`；無效、停用或不 eligible user 等其他失敗一律回 `404`，不說明原因。
- 成功時附上 `Subscription-Userinfo: upload=1024; download=4096`（目前用量，單位 byte）與 `Profile-Title: base64:YWxpY2U=`（使用者名稱）。Aster 沒有額度與到期日，所以不送 `total` 與 `expire`。
- 帶 `Cache-Control: no-store`。
- `HEAD` 的標頭與 `GET` 相同，包含 `Content-Length`。

## Status codes

| Code | 意義 |
| --- | --- |
| `200` | 成功 |
| `201` | User 建立成功 |
| `204` | 刪除成功 |
| `400` | JSON、欄位、credential、revision 或訂閱 `format` 無效；更新與刪除缺少 revision |
| `401` | Aster Bearer token 無效 |
| `403` | Same-origin 檢查失敗 |
| `404` | Aster 未啟用、Controller 位址不提供 Admin API、資源不存在或 subscription 不 eligible |
| `409` | Revision/store generation conflict |
| `413` | Request body 超過 1 MiB |
| `500` | Store、runtime apply 或內部錯誤 |

Revision 衝突的 `409` 回應附上目前的 revision：

```json
{"message": "aster revision conflict: expected 4, current 5", "current_revision": 5}
```

狀態檔本身的衝突沒有 `current_revision`，因為換 revision 無法解決。

## 面板實作建議

1. 先讀 `/inbounds` 與 `/users`。
2. 更新與刪除使用畫面最後讀到的 listener revision；建立、重設流量與輪替訂閱可以省略。
3. 遇到 409 重新讀取並提示使用者合併變更；`current_revision` 是目前的 revision。
4. List view 不依賴 credentials；只有編輯單一 user 時才呼叫 GET one。
5. 不把 Aster token 寫入 URL、localStorage 或前端 bundle。
6. 管理端透過同 origin backend/BFF 呼叫 API。
