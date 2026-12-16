---
title: Changelog
description: Aster Core changes since the Mihomo v1.19.29 baseline
---

# Changelog

> [!NOTE]
> This is the Aster Core rolling snapshot changelog, with its latest addendum dated `2026-12-16`. It covers only Aster-era changes after baseline commit `e26714a1` (Mihomo `v1.19.29`). Dates follow commit/review dates and do not represent release versions. The Unreleased section is not a downloadable release until it lands on `main` and Prerelease-main is refreshed.

Aster Core does not have an official Aster `v*` release yet. GitHub's `Prerelease-main` is a continuously updated prerelease, so its contents may change with `main`.

- [View the full GitHub comparison for `e26714a1..main`](https://github.com/Miku0139oao/aster-core/compare/e26714a1..main)
- [Get the GitHub `Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main)
- [繁體中文版](/changelog)

For the full feature and compatibility overview, see [Aster vs. Mihomo](/en/reference/mihomo-differences). This page keeps the dated Aster highlights without reproducing the upstream Mihomo history.

## Unreleased | 2026-12-16 long-run latency and memory-growth fixes

- **Kernel DIRECT:** the nftables route-exclude set is updated only when the DIRECT set changes (PROXY-only observations no longer trigger a full FlushSet/re-add); pure additions are coalesced with a 200ms debounce while removals, flushes, and revocations still apply synchronously; the controller now uses a per-record expiry min-heap and aggregate decision counters, `status()` is O(1), and refreshes no longer degrade into full-table scans; eBPF LPM maps no longer bump the generation (clearing the flow LRU) when nothing changed; a rule-provider update not referenced by any active rule no longer flushes all learned state; host-only changes skip IPSet rebuilds. `UpdateRouteAddressSet` still runs under `ruleUpdateMutex`; a full async publish-barrier redesign is left for follow-up.
- **Traffic Control and Aster:** orphan report series are pruned after `orphan-retention` and the oldest series is evicted at the 4096 cap; `Configure` only bumps the revision when the config is semantically identical (no store rewrite), and flushes before taking `recordGate` only for the pointer swap so `Session.Record` no longer waits behind rollup/bbolt save; `Store.Save` encodes only dirty policies/series and adds/deletes keys in place instead of rewriting all history at every checkpoint; rollup locks each series separately; quota pruning uses `nextCutoff` to skip scans; Aster deletes removed managed listeners' state and subscription tokens, `buildRuntimeState` ignores unmanaged entries, and `Configure` skips rewriting the store when the config and listener instances are unchanged.
- **DNS:** the DoT pool adds a 30-second idle TTL and 2-second reused-connection timeout and forces a fresh dial after a reused connection fails (no longer trying further stale pooled connections); canceled/timed-out resolver lookups no longer spawn detached retries, and `LookupIP` cancels unfinished AAAA work after `ipv6Timeout`; a DoQ caller cancellation aborts only its own stream instead of closing the shared QUIC connection, and failures close only the connection that observed them.
- **Fake-IP / cachefile:** `PurgeOutOfRange` scans read-only and skips committing when clean; 4-/16-byte hostnames are no longer mistaken for IP keys and deleted; `DelByIP` only deletes a forward mapping still pointing at that IP; Pool allocation merges three writes into a single `PutPair` transaction and removes bbolt Batch's fixed wait; when the cache file cannot be opened the pool falls back to an in-memory store instead of reallocating and logging failed writes on every lookup.
- **Tunnel / NAT / statistics:** UDP NAT destination mappings gain a 5-minute idle TTL, per-minute pruning, and oldest-entry eviction at 4096 (with matching reverse-map cleanup); each TPROXY flow's transparent local UDP sockets are capped at 256 with LRU eviction, 2-minute idle pruning refreshed by reads and writes, and immediate close on eviction or flow teardown so per-destination goroutines and buffers cannot accumulate without bound; `ResolveUDP` is bounded by the DNS timeout so a stuck lookup cannot freeze an association's send loop; the tracker `reapOnce` entry no longer leaks when the reaper races close; `log` tracks subscriber minimum levels so an error-only `/logs` subscriber no longer makes global `Enabled(DEBUG)` true, and `logCh` is buffered.
- **API:** `/connections` shares one JSON snapshot per tick through a snapshot hub, slow clients keep only the latest snapshot, and the minimum interval is clamped to 250ms; `extra` delay history is an 8-entry LRU; `ReCreateServer` closes hijacked WebSocket connections so traffic/memory/logs/connections handlers and subscriptions exit on reload; `/logs` subscribes at the requested level.
- **Outbounds and listeners:** the MASQUE TUN reader is one long-lived goroutine per outbound, so reconnects no longer accumulate blocked readers and pooled buffers; `h3-l4proxy` cancels and releases HTTP/3 streams on header-exchange errors, timeouts, and rejected CONNECTs; `handleContextListener` retries transient accept errors with exponential backoff and reports terminal errors wrapped with `net.ErrClosed`; accept loops across SOCKS, HTTP, mixed, Shadowsocks, Snell, AnyTLS, sing inbounds, redir, tproxy, Sudoku, and tunnel plus the sing-shadowsocks UDP read loop use a shared backoff helper instead of spinning on persistent errors; the OpenVPN control channel validates session ID and key epoch and bounds out-of-order `recvPending` to a 64-entry window.

### Compatibility notes

- Pure additions to the Kernel DIRECT set may take up to 200ms to appear in the nftables exclude set (the eBPF map still updates immediately); removals or proxy-wins revocation apply immediately. Flushes and route changes still flush the set synchronously.
- The OpenVPN control channel drops packets whose session ID or key epoch does not match and packets beyond a 64-entry window ahead of the expected MessageID; ordinary reordering and retransmission are unaffected.
- `handleContextListener` and listener accept loops now retry non-`net.ErrClosed` errors with backoff (5ms doubling to 1 second) instead of stopping permanently.
- An invalid or unchanged Aster `Configure` no longer rewrites the store; pending traffic is still persisted at the next checkpoint or `Flush`. Removing a managed listener deletes its users' and subscriptions' persisted state.
- A single TPROXY UDP flow with more than 256 simultaneously used destinations evicts its least recently used transparent local socket; later packets recreate it through the normal TPROXY path.

## Unreleased | 2026-12-16 reliability, performance, and resource-bound fixes

- **Core concurrency and data structures:** `queue` `Pop`/`Last` now check length under the lock; `arc` treats ghost entries as pure misses and no longer decrements `len` twice; `picker` cancel is immutable after construction; `LruCache` honors stored expiries and `CloneTo` deep-copies entries; `ToStringSlice(nil)` returns an explicit error; range parsing checks integer widths; `resolver.DisableIPv6` is now an atomic getter/setter; `observable`/`log` `Emit` is non-blocking with dropped counters; trackers drop `RawSrcAddr`/`RawDstAddr`, connection snapshots pre-size from the connection count, and the NAT raw-key cache slot uses a spread hash.
- **Kernel DIRECT and TUN:** non-eBPF `kernel-direct` probes nftables at startup and refuses to start when it is unavailable or on Android without `kernel-direct-ebpf`; the `/kernel-direct/status` fallback backend now reflects the probe (`unavailable` when unusable); disabling rules flushes the learned set; the classifier skips disabled rules and checks special proxies before mode; flow/DNS observation is skipped when there are no consumers; UDP reads are right-sized (packets <= 2 KiB are copied and the 16 KiB slab returned immediately) in the common packet layer, tproxy, and tunnel listeners; the sing-tun DNS relay always releases `writeBuff`; AnyTLS bounds the handshake preamble with a 10-second read deadline; mieru returns the buffer on UDP decode failure; Hysteria2 realm applies `alpn`.
- **DNS, rules, and geodata:** the DNS service is published atomically and a nil service returns SERVFAIL; the fake-IP pool rejects and purges out-of-window persisted IPs; `FindHostByIP` drops the both-pools bypass that could return an expired entry; EDNS0 Client Subnet keeps the existing OPT record; trie `DataPtr` exposes an immutable alias and domain splitting uses a stack buffer; hosts lookup no longer escapes; GeoSite regex TLD bucketing is sound; logic rule formatting is regex-aware; the MMDB reader supports locked reloads and atomic replacement (`ReplaceIP`/`ReplaceASN`) with fixed ASN parsing; geodata updates download to a same-directory temp file, verify it, then rename, and retries re-verify every path.
- **Listeners and transports:** HTTP proxy failed auth no longer exposes or reuses a previous username and reads `Proxy-Connection` before stripping headers; Sudoku fallback preserves pre-buffered bytes and httpmask passes through valid HTTP requests without a tunnel header; SOCKS/mixed UDP drops datagrams when authentication is configured; Snell v6 decodes packet frames (including server-side UDP); MASQUE checks capsule types before allocating, drains unknown capsules, and bounds DATAGRAM payloads; SSR auth protocols add missing bounds checks; AnyTLS session buffering and dieHook are synchronized; OpenVPN soft-reset uses the server-advertised key epoch; `with_low_memory` reduces the TUIC/ShadowQUIC/Hysteria v1 default receive windows to 2 MiB stream / 8 MiB connection; shadowaead returns `ErrShortPacket` instead of panicking on short datagrams.
- **Providers, outbound groups, CA, and dialer:** healthcheck snapshots proxies and options under its mutex; outbound-group selected users are atomic and the dial-failed callback unlocks before invoking user code; Sudoku closes the raw socket on handshake failure; CA keypairs return a copy and the cert pool is copy-on-write; TFO fixes the `Close`/`Dial` race and error propagation.
- **Traffic Control, API, and configuration:** orphan cleanup keeps configured policies; portal URLs truncate over-long policy IDs; session rebind does not recount report connections; resetting an unknown policy returns 404 (new `ErrPolicyNotFound`); the executor serializes parsing, full applies, and PATCH under one lock, and a Traffic Control configure failure no longer aborts the rest of the apply; config PUT/PATCH go through the same executor entry points; WebSocket stream handlers (traffic/memory/logs/connections) install a read pump, write deadlines, and exit on disconnect; the Aster management snapshot emits structured listener summaries without cloning the whole snapshot; listener allow-lan/bind-address are atomic, TUIC config and port reads are locked, and address generation uses `net.JoinHostPort`.

### Compatibility notes

- `Observable.Emit` and log delivery are now non-blocking: items are dropped when a slow subscriber's buffer is full instead of stalling other goroutines; inspect `Observable.Dropped()` / `log.Dropped()`.
- SOCKS/mixed inbounds drop unauthenticated UDP datagrams when `users` or global authentication is configured (the socket still binds). For authenticated UDP, use TUN, Sudoku, or another authenticated transport, or remove authentication from that listener.
- Non-eBPF `kernel-direct` requires usable nftables and now fails TUN startup otherwise; Android must enable `kernel-direct-ebpf` or disable `kernel-direct`. `/api/aster/kernel-direct/status` reports `unavailable` as `backend` when there is no eBPF fast path and the nftables probe fails.
- `with_low_memory` builds lower the TUIC/ShadowQUIC/Hysteria v1 default receive windows to 2 MiB stream / 8 MiB connection (configurable); regular builds are unchanged.
- OpenVPN renegotiation now adopts the key ID advertised by the server's soft reset.

## Unreleased | 2026-11-25 Mihomo 1.19.34 sync and Xray security items

- **Remotely triggerable dependency bugs:** `klauspost/compress` 1.20.3 can be panicked by a crafted zstd frame on the uTLS certificate-decompression path (now 1.20.5); `gobwas/ws` 1.4.0 allocated from a peer-declared frame length without bound (now 1.5.0); `andybalholm/brotli` 1.1.1 over-allocated on crafted streams (now 1.3.0). `govulncheck` now finds nothing reachable in this tree (three findings before; one needed the Go 1.27.4 standard library).
- **Go 1.27.4:** the `net/http` `MaxBytesReader` header race (GO-2026-6859) is fixed only in the 1.27.4 standard library, so `go.mod` and both CI workflows moved to it.
- **MPTCP:** Go 1.27 enables MPTCP on every Linux listener by default. The main inbounds and the API already follow `inbound-mptcp` (default false), but the Linux `redir` inbound and the traffic-control portal (its address is user-configurable, possibly `0.0.0.0`) used a bare `net.Listen` and inherited it. Both now pin it off like tproxy already did.
- **Vision:** the `unsafe` offset reads of the TLS connection's `input`/`rawInput` now require those fields to be pointer-typed, and the read path no longer writes `*rawInput` back (the buffer belongs to the TLS conn and may become a pooled pointer). The TLS libraries linked today still store them by value, so this is not a live crash — it removes a future landmine (Xray #7176).
- **VLESS/VMess WebSocket:** a failed upgrade (`request.Write` or a non-101 response) now closes the underlying TCP conn instead of leaking it until GC (Xray #7395).
- **Snell v6:** outbound and inbound v6 support with `mode` (default / unshaped / unsafe-raw) and `userkey` (ClientID). v6 replaces simple-obfs with PSK-derived shaping, so http/tls obfs are rejected on v6.
- **Shadowsocks multi-user:** the inbound accepts `users: {name: password}` and the matched name reaches IN-USER rules. On 2022-blake3-aes-* the existing `password` is the server PSK and each user password is the user PSK (client password `iPSK:uPSK`); legacy AEAD requires an empty `password` and tries every user per packet. Adds `generate ss-password <128|256|512>`.
- **GOST relay WebSocket:** `gost-relay` gains `ws`/`ws-opts` for relay+wss/mws/mwss. The CONNECT response is now consumed on the first read, because with `nodelay=false` GOST piggybacks it on the target's first bytes and a blocking read at dial time would stall.
- **Rule case folding:** the GeoSite succinct matcher's substring/regex lookups and its TLD index compared raw bytes, so mixed-case hosts missed. The host is now folded once after the set misses; hosts that are already ASCII-lower stay allocation-free.
- **DNS:** new `dns.fake-ip-disable-mapping` to stop mapping real filtered IPs back to domains in fake-ip mode; the default fake-ip-filter's `msftncsi` typo is fixed.
- **Other upstream fixes:** ShadowTLS v2 with X25519MLKEM768, uTLS randomized-fingerprint weights, mieru inbound `tcp-idle-timeout` (seconds, >= 60), xhttp expired-connection reuse, Linux `/proc` scan when a process exits, Windows 386 `PROCESS_MEMORY_COUNTERS`, empty age secret keys, subscription-userinfo log verb, HTTP proxy CONNECT leftover bytes, SSH close on write error, httpupgrade share links, TUN invalid `dns-mode` now ignored, and dependency updates for `sing` / `sing-tun` / `sing-shadowsocks` / `tfo-go` (tfo-go fixes TFO silently not working on Go 1.27.2+).

### Compatibility notes

- Snell v6 is not compatible with pre-v5 obfs; `mode` must match the server.
- With Shadowsocks multi-user enabled, `users` and the legacy AEAD single `password` cannot be combined.
- `gost-relay`'s `ws` is an additive transport; existing configurations are unaffected.

## Unreleased | 2026-09-07 retained-memory regression fixes

- **DNS compact cache:** `getMsgFromCache` expands a compact A/AAAA entry once and does not `cloneMsg` the result. Full-message cache hits are back to about 5 allocs / 264 B; `LookupIPv4CacheHit` stays 88 B / 3 allocs.
- **Large allocator:** 16–128 KiB slabs use `sync.Pool` again, with an atomic occupancy cap. Get/Put no longer go through a channel; excess `Put`s are still dropped.
- **Idle relay buffers:** the fallback `copyConn` path starts at 4 KiB and grows on full reads. 256 idle `net.Pipe` pairs measured about 12 KiB heap/conn (previously about 68 KiB with a fixed 32 KiB slab). Chunked protocol `ReadBuffer` implementations keep `RelayBufferSize`. splice / readWaiter are unchanged. The 2026-09-05 / 2026-09-07 process RSS tables were not rerun.
- **Relay honours the writer MTU (review fix):** after the item above merged, `copyExtendedAdaptive` read a fixed `RelayBufferSize` whenever the writer declared `WriterMTU()` (16 KiB − 1 for sing-shadowsocks2 AEAD streams). A payload above the MTU makes shadowaead `WriteBuffer` fall back to its chunk-and-copy slow path; sing sized the buffer to `MTU + headroom`. The payload ceiling is now `options.MTU`: byte-stream sources still start at 4 KiB and grow up to the MTU, chunked sources read exactly MTU. Only non-`syscall.Conn` sources (gVisor tun, TLS / mux / QUIC streams) toward a Shadowsocks outbound were affected; splice / readWaiter paths are unchanged.
- **Relay headroom no longer inflates the slab (review fix):** `copyExtendedAdaptive` sized its buffer as `payload + headroom`, and `buf.NewSize` rounds that up to the next allocator class. Destinations that declare headroom without an MTU (VLESS-vision, WebSocket, gRPC) therefore held an 8 KiB slab when idle and a 64 KiB slab at full rate, where sing used one 32 KiB slab with the headroom carved inside. Sizing now follows sing: the size class is the total, headroom is carved from it. Byte-stream sources start at a 4 KiB slab (8 KiB when headroom is large) and grow to `RelayBufferSize`; MTU destinations keep `MTU + headroom`, and shrinks land back on a power of two. Measured WebSocket-like slab sequence `4096→8192→16384→32768` (previously `8192→…→65536`); vision-like (headroom 2424) `8192→…→32768` with a 30344-byte full-rate payload. `TestIdlePipeRelayHeapPerConn` now waits for each copier to enter `Read` instead of `time.Sleep`; the figure is unchanged (about 12.6 KiB/conn).

## Unreleased | 2026-09-06 idle memory scavenge (opt-in)

- **Idle memory scavenge:** Added `experimental.idle-memory-scavenge` (default `false`) and `experimental.idle-memory-scavenge-idle` (seconds, default 300). When enabled, Aster runs one `runtime.GC()` after every connection tracker has closed and the idle period has elapsed. Dead objects are left for the background scavenger; `debug.FreeOSMemory()` is not used. Each busy period runs at most once; process start with no connections does not trigger it. Go still has a short STW, but cleanup does not stall new allocations by returning every idle page immediately. Plan item P0-0 is decided as this opt-in.

## 2026-09-07 | PR #4 memory changes and Linux verification

- `c5f553dc` merged [PR #4](https://github.com/Miku0139oao/aster-core/pull/4): bounded pools for Aster's 16–128 KiB allocator slabs, and compact address storage for eligible A/AAAA-only DNS cache entries.
- Windows and Linux normal/low-memory full tests and builds passed, together with changed-package race tests. The new [memory optimization handoff plan](/en/development/memory-optimization-plan) describes future work, not additional completed optimizations.
- Seven-round Linux WSL2 A/B: median RSS with 4,096 DNS cache entries fell 2.5%, with overlapping ranges; 1,000 TCP connections did not use less RAM. Large-pool operations and full DNS-message cache hits became slower. See [performance validation](/en/reference/performance) for all results, limitations, and raw evidence rather than a universal speedup claim.
- This verifies the core commit and test results, not whether the current `Prerelease-main` assets already contain the same SHA.

## Unreleased | 2026-08-24 performance, memory, and reliability review

- **Kernel DIRECT hot path:** Skip full expiry scans until the next TTL, share one apply barrier per generation, and use a stack buffer for the common 1–4 observations. Existing-flow refresh fell from 15.286 µs / 64 B / 1 alloc to 270.8 ns / 0 alloc on the same host (**56.4×** median).
- **Rules and UDP mappings:** Restored binary lookup for finalized IP sets: a miss across 100k disjoint ranges fell from 2.385 ms to 114.7 ns. UDP associations no longer copy the complete reverse map for every destination; inserting 1,000 mappings fell from 41.31 ms / 46.37 MB to 486.3 µs / 542.6 KiB, with a 4,096-destination bound per association.
- **Low-memory bounds:** `bytes.Buffer` values above 128 KiB are not retained globally; `with_low_memory` defaults each DNS cache to 1,024 entries and negative sizes are rejected. TUIC fragment bags, Kernel DIRECT waiters, and eBPF prefix budgeting gained explicit bounds. Configured provider/rule-provider `size-limit` values now use a `limit+1` check and reject overflow instead of accepting truncated data.
- **DNS and routing safety:** Kernel DIRECT now trusts only one Answer-authorized CNAME/DNAME chain rooted at the query, accepts A/AAAA only for its terminal owner, and bounds addresses by alias TTL. Cycles, ambiguity, wrong class/family, truncated responses, and failed responses are rejected. Fake-IP flush, sniffer publication, and the second UDP fake-IP lookup also lost race/TOCTOU windows.
- **TUN and API:** PATCH snapshot→merge→validate→activate is serialized with reload. TUN activation runs before unrelated PATCH side effects; activation/rollback failures return 5xx; old-listener close errors are preserved. Equality/schema now cover loopback, IPv4, port exclusions, and ICMP-forwarding fields.
- **Protocols and lifecycle:** Fixed the deadline-wrapped sing-packet panic, a pool finalizer that blocked Go finalization, uninitialized XTLS Vision padding, REALITY + Vision unwrapping, first-buffer VLESS ownership, TUIC v5 wire sizing/fragment bounds, kcptun session shutdown, TrustTunnel health-loop shutdown, and OpenVPN `IV_VER` override. QUIC CRYPTO coverage now uses the bounded bitmap fix from Mihomo 1.19.30.
- **Traffic Control:** Fixed compound-duration overflow, default-store path disclosure, ancestor-symlink/existing-oversized-store checks, permanent low-rate UDP rejection, stacked-limiter token rollback, status slice aliasing, invalid granularity, and per-record report-key rebuilding. MAC-only policies are now rejected; `source-cidrs` is required.
- **Mihomo 1.19.30 benchmark:** Seven interleaved, fresh-process, single-core Windows rounds measured UDP metadata at 4.45×, disabled logging at 96.8×, AnyTLS 1 KiB at 2.29×, and 16 KiB at 1.32×. Both TCP relay ranges overlap; only zero allocation is claimed, not a significant desktop speedup. See [Performance and benchmarks](/en/reference/performance) for ranges, method, and the Windows working-set counter-example.
- **Residual-risk follow-up:** Kernel DIRECT classifiers stay serialized and quiescent through `Close`. UDP NAT keys now include an inbound namespace, TPROXY local sockets use a close-once promise, and the global NAT table has an admission cap. MRS/DomainSet reject hostile lengths and malformed tries; geosite AC/MPH no longer aliases unsupported bytes to `A`. Failed Traffic Control `Configure` keeps the previous runtime/store/portal, and live sessions rebind to the new generation. Mekya, XHTTP, TUIC pools, and rule-provider reloads gained session/queue/goroutine bounds; retired providers are closed.

### Compatibility notes

- Traffic Control may retain a MAC as device identity, but the core currently has no ingress MAC attribution. Every `devices` policy must provide `source-cidrs`; a MAC-only policy that could never match is no longer accepted.
- Kernel DIRECT dependency/capacity validation in `PATCH /configs` remains HTTP 400. Errors reached while constructing the TUN listener—device, permission, route/nftables, activation, or restoration—return HTTP 500.
- TC eBPF remains disabled by default and is not promoted to the recommended backend.

## Landed on main | follow-up reliability fixes after 2026-08-19

- **Controller compatibility:** Removed bulk `DELETE /connections`; per-ID `DELETE /connections/{id}` remains. Clients that relied on mass close must enumerate and close entries individually.
- **AnyTLS / REALITY:** Fixed frame alignment, wire lengths, authentication preamble handling, idle-pool state, sessions created after shutdown, v2 handshake synchronization, and REALITY close semantics through unwrap.
- **DNS and rules:** Preserved fake-IP clone offset/cycle and fixed AAAA fallback, Hosts alias cycles, IP4P misclassification, rcode request mutation, DIRECT case folding, wildcard validation, and single-line provider YAML.
- **Listeners and packet paths:** Redir/TPROXY UDP can retry independently; fixed TPROXY NAT waiters, ancillary TOS parsing, `RawConn.Control` errors, TUN route updates after close, and packets stranded during sender shutdown.
- **Controller and releases:** Hardened WebSocket interval/upgrade/streaming and empty-array schemas, bounded storage bodies, added revision validation, checksum self-checks, and repaired prerelease-note/build paths.

## Core and Kernel DIRECT

- **2026-07-29 | Aster foundation:** Created Aster Core from the Mihomo baseline and positioned it as a client-first core, with optional Aster management, user, subscription, and traffic-accounting capabilities.
- **2026-08-12 | Kernel DIRECT and traffic governance:** Added a Linux/OpenWrt Kernel DIRECT path and traffic governance so safely identified `DIRECT` flows can stay on the kernel forwarding/NAT path. nftables plus flow offload is the recommended backend; the TC eBPF classifier remains disabled by default as an experimental option.
- **2026-08-17–18 | DIRECT safety boundaries:** Bounded the kernel-direct cache and added loop-safety tests and verification commands. TUN no longer drops hijacked SYNs and can learn `DIRECT` selected by a proxy group. See [OpenWrt and Nikki](/en/deployment/openwrt) for configuration, risks, and measurements.

## Protocols and connections

- **2026-07-29 | AnyTLS + REALITY:** Added AnyTLS client support and REALITY configuration for Aster inbound listeners, including uTLS fingerprints, `anytls://` imports, and share-link output for managed users.
- **2026-08-15–16 | Connection lifecycle:** Fixed close, bidirectional-state, and concurrent lifecycle issues across AnyTLS, VLESS, XTLS Vision, and the Shadowsocks fallback listener, making reloads and abnormal shutdowns more reliable.
- **2026-08-18 | AnyTLS metadata:** Added AnyTLS client metadata and stopped sending version information by default; empty metadata is covered by session tests.
- **2026-08-18 | XHTTP:** Changed the default `uplink-chunk-size` to `0`, accepted `uplinkHTTPMethod`, and retained the existing `uplinkHttpMethod` alias.
- **2026-08-18 | Sniffing:** Added H2C QUICv2 and multi-round sniffing, with fragmented TLS, QUIC, and HTTP/2 handshake assembly. Sniff failures keep the connection open while bounding reads.
- **2026-08-18 | Other transports:** Added a Hysteria2 handshake timeout and a RESTLS listener rate limit, fixed MASQUE QUIC `ConnectionIDLength` at 20, and added AmneziaWG v3.0 and v3.1 support.

## DNS, routing, and matching

- **2026-08-18 | DNS initialization:** `ApplyConfig` now initializes DNS before NTP, avoiding reload ordering issues where DNS was not ready.
- **2026-08-18 | EDNS0 and UDP responses:** DNS replies echo the EDNS0 OPT record and are truncated to the client-advertised size. The internal DNS server handler was split while preserving DNS relay copy-back coverage.
- **2026-08-18 | Errors and performance:** DNS dialer UDP errors now use the adapter `Name()`, and `DomainSet.Has` avoids unnecessary string reversal.

## TLS, JLS, and security

- **2026-08-18 | TLS CVE:** Updated `metacubex/tls` to `v0.1.8` for the CVE-2026-56862 fix.
- **2026-08-18 | JLS / ShadowQUIC:** JLS FakeRandom now rejects reserved TLS suffixes. ShadowQUIC enforces JLS authentication at the QUIC layer and hardens camouflage forwarding.
- **2026-07-29–08-16 | Core hardening:** Bounded updater request bodies, kept unpacked update files inside the update directory, and improved listener-handle, shutdown-flag, and race safety.

## Aster management, reliability, and performance

- **2026-07-29 | Management layer:** Added the optional Aster state store, listener versioning, user/subscription management, permissions, and backup/locking protections. Client-only deployments do not need `aster:` enabled.
- **2026-08-15 | Reload handling:** Applying inbound management failures now applies the full configuration; unusable listeners left by a failed patch are rebuilt; listeners without stored state no longer break user listings.
- **2026-08-15 | Statistics and API work:** Batched per-user traffic accounting per connection, removed repeated expensive work from Aster API requests, and stopped cloning all users for overview summaries.
- **2026-08-15–18 | Long-running stability:** Strengthened idempotent listener close, atomic state, and request-size limits, with real-tracker, race, and transport-lifecycle coverage for the critical paths.

See [Performance and benchmarks](/en/reference/performance) and [Aster vs. Mihomo](/en/reference/mihomo-differences) for detailed measurements and compatibility differences.

## CI, builds, and documentation

- **2026-07-29 | Aster engineering foundation:** Reworked the Aster Build/Test workflows, Docker and systemd service names, and release-note grouping, and created the Traditional Chinese VitePress documentation site.
- **2026-07-29–30 | Documentation site:** Added AnyTLS + REALITY, architecture, tutorials, and the client-first project positioning, then published the site at its custom domain.
- **2026-08-12–18 | Verification and toolchain:** Added Kernel DIRECT, OpenWrt trade-off, traffic-governance, and performance documentation; added race/interop coverage and gci/gofumpt cleanup; changed Build to official Go and removed the obsolete Mihomo patched-toolchain matrix.
- **2026-08-18–19 | Prerelease flow:** Restored the Build workflow and generated Aster prerelease notes from `v1.19.29`; fixed artifact checkout, Pacman/apt hangs, and the no-Docker path when Hub credentials are unavailable.

This page records only Aster changes after the baseline. For later `main` updates, use the [GitHub comparison](https://github.com/Miku0139oao/aster-core/compare/e26714a1..main) and [Prerelease-main](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main) as the source of truth.
