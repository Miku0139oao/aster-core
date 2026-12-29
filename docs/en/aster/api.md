# Aster Admin API

## Base URL and authentication

The examples assume:

```text
http://127.0.0.1:9090
```

Every admin request must include:

```http
Authorization: Bearer <aster-secret>
```

This token comes from `aster.secret`, not the ordinary Controller `secret`.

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

The response includes:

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

`version` is `constant.Version`, which is set at build time. It should match `version.txt` from the release you downloaded. Aster has no official `v*` release yet, so the example does not use a made-up SemVer number.

## Protocols

```http
GET /api/admin/protocols
```

Currently returns VLESS and AnyTLS, with `update_policy` `live`.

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

`listeners` is a compatibility alias for the same data.

## List users

```http
GET /api/admin/users
GET /api/admin/users?inbound=edge-vless
```

The list response does not include UUID/password:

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

A single-user response includes the credential and an eligible subscription URL. Treat this endpoint’s output as sensitive.

The response has either `subscription_url` or `subscription_url_unavailable`, which explains why there is no address. This also applies to the responses for creating a user, updating a user, and resetting traffic. The user list has neither.

| Code | Meaning |
| --- | --- |
| `no_public_base_url` | `aster.public-base-url` is not set |
| `user_disabled` | The user is disabled |
| `not_managed` | The listener is not running or is not managed by Aster |
| `unsupported_protocol` | A share link cannot express the protocol or transport of the listener, for example advanced XHTTP settings |
| `unsupported_security` | A share link cannot express the security layer of the listener, for example ShadowTLS, ResTLS, JLS, or AnyTLS with neither a certificate nor REALITY |
| `no_port` | The listener has no usable port |

## Revision

Every listener has its own `revision`. It increases with each change, but not necessarily by one, so do not calculate it yourself.

- **Creating a user, resetting traffic, rotating a subscription:** optional. Without it, the current revision of the listener is used, and a conflict is retried up to 3 times before `409` is returned.
- **Updating and deleting a user:** required, so that changes made by others are not overwritten. Without it the response is `400` and the message points to `GET /api/admin/inbounds`.
- A `revision` that is present is compared strictly and never retried. Zero and negative values always return `400`.

## Create a VLESS user

The shortest way to create a user:

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"inbound": "edge-vless", "name": "alice"}' \
  "$ASTER_API/api/admin/users"
```

You can also choose the credential yourself and send a `revision` for a strict comparison:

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

Success returns `201 Created` and the new revision.

## Create an AnyTLS user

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

## Update a user

```http
PUT /api/admin/users/{id}
```

Only changed fields need to appear. `revision` is required:

```json
{
  "name": "alice-renamed",
  "enabled": false,
  "revision": 5
}
```

VLESS can update `uuid` and `flow`. AnyTLS can update `password`.

## Delete a user

```sh
curl \
  -X DELETE \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/users/user-id?revision=6"
```

`revision` is required. Success returns `204 No Content`.

## Reset traffic

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/users/user-id/reset-traffic"
```

No body is needed; send `{"revision": 6}` for a strict comparison. Returns the updated user view.

## Rotate subscription

```sh
curl \
  -X POST \
  -H "Authorization: Bearer $ASTER_TOKEN" \
  "$ASTER_API/api/admin/users/user-id/rotate-subscription"
```

No body is needed; send `{"revision": 7}` for a strict comparison.

```json
{
  "revision": 8,
  "subscription_url": "https://proxy.example.com/sub/aster/new-token"
}
```

The old token is invalid immediately. When the rotation succeeds but the user has no subscription address, the response is still `200` with an empty `subscription_url` and the reason in `subscription_url_unavailable`.

## Subscription endpoint

```http
GET /sub/aster/{token}
HEAD /sub/aster/{token}
```

- Does not use a Bearer token.
- The token must be unpredictable.
- Without `format`, the response is `text/plain; charset=utf-8` and the body is a Base64-encoded single proxy share link.
- `?format=clash` returns `text/yaml; charset=utf-8` with a YAML document that only has `proxies`. The address can be used directly as the URL of a proxy provider.
- An unknown `format` returns `400`. Every other failure, such as an invalid, disabled, or ineligible user, returns `404` without a reason.
- Successful responses include `Subscription-Userinfo: upload=1024; download=4096` (current usage in bytes) and `Profile-Title: base64:YWxpY2U=` (the user name). Aster has no quota or expiry, so `total` and `expire` are not sent.
- Sent with `Cache-Control: no-store`.
- `HEAD` returns the same headers as `GET`, including `Content-Length`.

## Status codes

| Code | Meaning |
| --- | --- |
| `200` | Success |
| `201` | User created |
| `204` | Delete succeeded |
| `400` | Invalid JSON, field, credential, revision, or subscription `format`; no revision for an update or delete |
| `401` | Invalid Aster Bearer token |
| `403` | Same-origin check failed |
| `404` | Aster is not enabled, the Controller address does not serve the Admin API, the resource does not exist, or the subscription is ineligible |
| `409` | Revision/store generation conflict |
| `413` | Request body exceeds 1 MiB |
| `500` | Store, runtime apply, or internal error |

The `409` response to a revision conflict includes the current revision:

```json
{"message": "aster revision conflict: expected 4, current 5", "current_revision": 5}
```

A conflict of the state file itself has no `current_revision`, because another revision does not resolve it.

## Dashboard implementation notes

1. Read `/inbounds` and `/users` first.
2. Updates and deletes should use the listener revision last read on the screen. It is optional for creating users, resetting traffic, and rotating subscriptions.
3. On 409, reread and prompt the user to merge changes; `current_revision` is the current revision.
4. List views should not depend on credentials. Call GET one only when editing a single user.
5. Do not put the Aster token in a URL, localStorage, or frontend bundle.
6. The admin UI should call the API through a same-origin backend/BFF.
