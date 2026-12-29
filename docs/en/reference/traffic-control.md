# Traffic control and reports

Aster can account upload and download for traffic the core handled, LAN devices, matched routing rules, proxy nodes, and policy groups, limit aggregate bandwidth, and apply rolling quotas. Nikki users should prefer the LuCI “Traffic Control” page. Nikki injects UCI settings into the runtime profile and updates source addresses from the neighbor table by MAC.

Nikki firewall-bypass traffic that never enters Aster is not counted or rate-limited.

## Minimal configuration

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

Rates and sizes are either an integer or a whole number followed by a unit. A space between the number and the unit is allowed:

| Kind | Fields | Unit of an integer | Units |
| --- | --- | --- | --- |
| Rate | `upload-bps`, `download-bps`, `overage-upload-bps`, `overage-download-bps` | bit/s | `bps`, `kbps`, `mbps`, `gbps` (powers of 1000) |
| Size | `total-bytes`, `upload-bytes`, `download-bytes`, `max-store-size` | byte | `B`, `KB`, `MB`, `GB`, `TB` (powers of 1000); `KiB`, `MiB`, `GiB`, `TiB` (powers of 1024) |

For example, `100mbps` is `100000000`, `100GiB` is `107374182400`, and `100GB` is `100000000000`.

- The k, m, and g of a rate are case-insensitive, but `bps` must be lower case. `MBps` and `MB/s` are bytes per second, eight times as much as `mbps`, and are rejected.
- Size units are case-sensitive.
- Negative numbers, fractions, and values out of range are rejected.

The same forms work in the configuration file and in `PUT /api/aster/traffic-control/policies`. The API always returns integers.

`0` or omitting a field means no limit. Quota windows support `m`, `h`, `d`, and `w`, from one hour to 365 days.

## Devices, rules, and proxies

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

Rules produce a content signature from type, normalized matcher, and target policy, so reordering rules does not lose history. Changing rule content or a quota window creates a new generation.

`mac` can remain a stable device identity for Nikki or another manager, but the core does not perform a neighbor lookup for every flow and currently has no ingress MAC attribution. Every device policy must include `source-cidrs`; MAC-only configuration is rejected instead of being accepted but never matching.

## Persistence and compression

Governance state and reports live in bbolt. Ordinary traffic is checkpointed every five minutes. Overage, reset, configuration changes, and a clean shutdown commit immediately. Each policy or report series is stored as a Zstandard blob with original length and CRC32C. Startup loads and decodes the current data, and report queries filter the in-memory hour/day/month maps. This is not query-time lazy segmented storage.

The primary database creates a verified backup and can recover automatically when it is damaged. The Nikki package adds the database and backup to the sysupgrade keep list.

Counters and reports are stored, policies are not. API changes are not written to the configuration file. Policies changed with `PUT /api/aster/traffic-control/policies` apply only while the core is running, and a reload or restart replaces them with the content of the configuration file. Edit the configuration file to keep a change.

## Controller API

Every endpoint uses the standard Controller Bearer secret:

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

The `kernel_direct` object from `GET /api/aster/capabilities` currently uses schema version `4`. `deprecated_fields` includes `proxy_traffic`. `traffic_control.policy_persistence` is always `false` (`persistence` refers to counters and reports), and the top level has `diagnostics` with `{"version":1}`.

Errors are `{"error":"…","message":"…"}` with the same text in both fields.

Besides the existing `backend` / `fast_paths`, `GET /api/aster/kernel-direct/status` also returns:

- `learned_sets`: snapshot per kernel-direct consumer, including `max_entries`, `max_records` (domain budget, usually `max_entries × 4`), `learned_addresses`, `direct_addresses`, `proxy_addresses`, `learned_domains`, `evictions`.
- `process`: controller process `pid` and `started_at` (Unix seconds).
- `aster_traffic`: estimate of all traffic Aster currently handles, including TUN DIRECT / default-tun fallback, excluding DIRECT already bypassed by kernel-direct.
- `proxy_traffic`: deprecated alias with the same content as `aster_traffic`. It is not “proxy-only traffic.”

`learned_sets[].evictions` is how many address-LRU entries were dropped because of the capacity cap since process start. TTL expiry, rule-reload flush, or set collapse are not counted.

`GET /api/aster/traffic-control/policies` and a successful PUT return `{revision, config, persisted, note}`. `persisted` is always `false`, and `note` states that changes last only while the core is running. PUT must send `revision` and `config` and ignores the other two fields; a stale revision returns 409. Controller JSON bodies are limited to 1 MiB. A failed Configure/PUT leaves the previous runtime, revision, store, flusher, and portal in place. The same store path and portal listen address are reused, and live sessions rebind to the new generation. Policy count is capped at 256, each session at 128 report keys, and the global report-series table at 4,096.

Report queries accept `key`, `granularity=hour|day|month`, and `from` / `to`. Times are Unix seconds or RFC 3339, such as `2026-12-01T00:00:00Z` or `2026-12-01T08:00:00+08:00`; `from` and `to` in the response are still Unix seconds. The range must be positive and no longer than 400 days. An unknown key returns `buckets: []`; an invalid granularity returns 400 even when the key is absent. Cross-dimension keys are joined with `|`, for example `device:phone|rule:video-rule`.

`GET /api/aster/traffic-control/reports/keys?prefix=device:` lists the keys that currently have data:

```json
{"keys":[{"key":"device:phone","last_seen":1798300800}]}
```

`prefix` is optional. Results are sorted by key and limited to 4,096 entries. `last_seen` is the Unix time in seconds of the latest update. Without data `keys` is `[]`.

## Diagnostics

`GET /api/aster/diagnostics` uses the same secret as the rest of the Controller API, and responses are not cached (`Cache-Control: no-store`).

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

- `status` is `degraded` when the latest configuration load failed or any provider has a `last_error`, and `ok` otherwise.
- `last_apply`: `at` is a Unix time in seconds. `0` means that no configuration has been applied yet; `ok` is then `false` without affecting `status`. `error` is present only after a failure.
- `providers`: `kind` is `proxy` or `rule`. Entries are sorted by `kind`, then `name`. Providers generated for groups are not listed. `last_error` and `last_error_at` (Unix seconds) are present only when the latest load failed and disappear after a successful one. Without providers the value is `[]`.
- `udp_drops` counts UDP packets dropped since startup: `worker_queue_full` because the shared queue was full, `flow_queue_full` because the queue of one flow was full, and `nat_admission` because the flow table was full. `local_conn_rejected` counts reply sockets refused by the flow table limit.
- `recent_logs` holds the latest 128 log entries of level `warning` or higher, oldest first, with up to 1 KiB kept per entry and times in UTC. Nothing is collected with `log-level: silent`.
- In errors and log messages, HTTP and HTTPS addresses keep only their host, and other addresses and share links keep only their scheme, for example `https://airport.example/***?***` and `vless://***`.
