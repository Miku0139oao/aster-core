# Architecture

## Startup

```mermaid
flowchart TD
    A[main.go] --> B{Configuration source}
    B -->|Base64| C[config bytes]
    B -->|stdin| C
    B -->|file| D[config file]
    C --> E[config.Parse]
    D --> E
    E --> F[hub.ApplyConfig]
    F --> G[executor.ApplyConfig]
    G --> H[Controller routes]
```

`main.go` calls `component/cli`:

1. Handle the `generate`, `age`, `convert-ruleset`, `convert-links`, `help`, and `version` subcommands.
2. Parse flags/env.
3. Set home, geodata, and age keys.
4. On `-t`, only check the configuration and list every problem.
5. Obtain config bytes or a file.
6. In normal mode call `hub.Parse`.
7. Run post-up and wait for signals; on exit, shut down and run post-down.

## Apply config

The main `hub/executor` order is:

1. Lock config apply.
2. On a reload, prefetch providers to shorten the pause.
3. Pause the tunnel.
4. Update CA, experimental, and auth users.
5. Update proxies.
6. Update traffic control, sniffer, hosts.
7. Update general, DNS, NTP.
8. Stage Aster managed listeners, update listeners, then configure Aster.
9. Update iptables, tunnels.
10. Load proxy providers, profile, and rule providers.
11. Switch to the new rules, start the new health checks, and retire providers and geodata that are no longer used.
12. Update TUN.
13. Resume running.
14. Run a GC, reset resolver connections, and start UI and geodata updates in the background.

This is not a full ACID transaction. Later errors can still happen after some subsystems have already updated. The Aster listener path is separately fail-closed.

## Data plane

```mermaid
flowchart LR
    A[Listener] --> B[ConnContext / PacketAdapter]
    B --> C[Tunnel]
    C --> D[Metadata normalization]
    D --> E[Fake-IP / Hosts]
    E --> F[Sniffer]
    F --> G[Process lookup]
    G --> H[Rule match]
    H --> I[Proxy group]
    I --> J[Outbound adapter]
    J --> K[Transport]
```

TCP creates a connection tracker. All UDP packets are hashed by key onto a worker queue, and the worker creates flows and forwards packets to them. A worker queue holds 256 packets (64 under `with_low_memory`). When it is full, packets are dropped with a warning, so busy environments need a real capacity and latency test.

## Package map

| Path | Responsibility |
| --- | --- |
| `adapter/inbound` | Inbound connection/packet metadata adapters |
| `adapter/outbound` | Proxy outbound implementations |
| `adapter/outboundgroup` | Select, URL test, fallback, load balance |
| `adapter/provider` | Proxy providers and health checks |
| `common` | Generic collections, pools, network wrappers, sync |
| `component` | CA, dialer, resolver, geodata, sniffer, profile, updater |
| `component/aster` | Aster manager, users, traffic, store, subscriptions |
| `config` | YAML decode, defaults, validation |
| `constant` | Interfaces, metadata, paths, features |
| `dns` | DNS clients, server, policy, fake-IP integration |
| `hub` | Apply config and Controller |
| `listener` | General and named inbound servers |
| `rules` | Rule parsing/matching/providers |
| `transport` | Protocol/crypto/mux/obfuscation |
| `tunnel` | Central TCP/UDP routing data plane |

## Aster control plane

```mermaid
flowchart TD
    API[Admin API] --> M[Manager]
    M --> S[Store]
    M --> R[Runtime indexes]
    M --> L[Managed Listener]
    T[Traffic Tracker] --> M
    M --> U[Subscription Builder]
```

The manager keeps:

- A locked mutable store.
- Atomic immutable runtime indexes.
- The managed listener set.
- A subscription-token index.
- A traffic accumulator.

Read hot paths prefer the atomic runtime snapshot. Mutations enter the manager lock and store commit.

## Controller route groups

The router first mounts:

- Aster subscriptions.
- Aster admin when policy allows.

Then it creates the ordinary Controller auth group:

- `/configs`
- `/proxies`
- `/rules`
- `/connections`
- `/providers`
- `/cache`
- `/dns`
- `/storage`
- `/restart`
- `/upgrade`

Finally it mounts `/ui` and optional DoH. The three route groups therefore do not share the same authentication boundary.

## Platform abstraction

Go build constraints split:

- Listener/socket APIs.
- TUN.
- Process lookup.
- Memory statistics.
- Store lock/replace/security.
- Power events.
- Routing mark/reuse.

When you change platform files, at least keep Linux, Windows, and macOS building. CI macOS root tests exclude some inbound tests, so one CI job is not enough to infer every platform’s runtime behavior.

## Shutdown

A graceful shutdown:

- Pauses the tunnel.
- Flushes Aster traffic.
- Closes listeners/TUN.
- Cleans automatic iptables.
- Closes providers and background services.
- Saves fake-IP/cache.

A hard kill cannot guarantee the last flush. Deployments should use SIGTERM and give a long enough termination grace period.
