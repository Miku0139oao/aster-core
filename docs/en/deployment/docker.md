# Docker

Binaries, packages, and image sources are listed on [Downloads](/en/downloads). Public builds currently come from [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main); no official numbered `v*` release exists yet.

## Image publish status

CI is intended to publish to:

```text
docker.io/miku0139oao/aster-core
```

The Build workflow currently has no Docker Hub credentials, so the latest `main` run skipped the push. `main` and `latest` on that repository cannot be pulled anonymously. Until that is published, build `aster-core:local` as described in "Build an image locally" below. The examples use that local tag.

CI publish platforms:

- `linux/386`
- `linux/amd64`
- `linux/arm64`
- `linux/arm/v7`

The image includes:

- Alpine 3.22 runtime
- `ca-certificates`
- `tzdata`
- `iptables`
- GeoIP/GeoSite data
- Release `aster-core` binary

Default volume:

```text
/root/.config/mihomo
```

Entry point:

```text
/entrypoint.sh
```

It adds missing geodata, then runs `/aster-core` with the same arguments.

## Build an image locally

You need Docker 23 or later (or BuildKit enabled) and Docker Compose v2. Go is not needed. Downloading `compose.yaml` alone is not enough, so clone the repository:

```sh
git clone --depth 1 https://github.com/Miku0139oao/aster-core.git
cd aster-core/docker
mkdir -p config
```

Put your configuration at `config/config.yaml`, then build and start:

```sh
docker compose up -d --build
docker compose exec aster-core /aster-core -v
docker compose logs -f aster-core
```

The build downloads the binary for your host architecture from `Prerelease-main` and checks it against `checksums.txt` from the same release. It supports `linux/amd64`, `linux/386`, `linux/arm64`, `linux/arm/v7`, and `linux/riscv64`. If a new version is published while you build, the download fails; run the build again.

`compose.yaml` uses host networking and mounts `docker/config` at `/root/.config/mihomo`. The `cap_add` and `devices` entries for TUN and a Controller health check are included as comments; enable them when you need them. `docker/config/` and `docker/.env` are listed in `.gitignore`.

To build the image without starting it through Compose:

```sh
docker build -f Dockerfile.release -t aster-core:local .
```

### Bundled geodata

The image ships `geoip.metadb`, `geosite.dat`, and `geoip.dat` in `/usr/share/aster-core/geodata`. When the container starts, the entrypoint adds the files missing from the config directory and then runs `/aster-core` with the original arguments:

- A file with the same name, in any letter case, is left alone. `geoip.metadb` is also skipped when `Country.mmdb` or `geoip.db` exists.
- If the config directory is read-only or full, you get a warning and the core starts as usual.
- Updating the image does not update geodata already in the config directory. Use `geo-auto-update`, or delete the old files and restart.
- To skip this step, use `docker run --entrypoint /aster-core … aster-core:local`, or add `entrypoint: ["/aster-core"]` to `compose.yaml`.

### Build arguments

| Argument | Default | Description |
|---|---|---|
| `ASTER_TAG` | `Prerelease-main` | Release tag to package. Only `Dockerfile.release` uses it. With Compose, override it in the environment or in `.env` |
| `GEODATA_BASE` | `https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest` | Geodata download location, without the file name |
| `GEODATA_SHA256_GEOIP_METADB` | empty | Fixed SHA-256 for `geoip.metadb` |
| `GEODATA_SHA256_GEOSITE_DAT` | empty | Fixed SHA-256 for `geosite.dat` |
| `GEODATA_SHA256_GEOIP_DAT` | empty | Fixed SHA-256 for `geoip.dat` |

Without a fixed hash, each file is checked against `<file>.sha256sum` from the same location. Because the hash and the file share one source, this detects damaged downloads but not a tampered source. The same limit applies to `checksums.txt`. For fixed content, host the geodata yourself and set both `GEODATA_BASE` and the three hashes. The default source is republished daily, so setting only the hashes makes builds fail the next day.

Docker caches downloaded geodata. Add `--no-cache` to download it again when you rebuild.

### Package a binary you compiled

The Dockerfile in the repository root only packages prebuilt files from `bin/`; it does not compile Go. For amd64, run this in the repository root:

```sh
VERSION=local
mkdir -p bin
printf '%s\n' "$VERSION" > bin/version.txt
make VERSION="$VERSION" linux-amd64-v1.gz
docker buildx build \
  --load \
  --platform linux/amd64 \
  -t aster-core:local \
  .
```

## Ordinary HTTP/SOCKS

The `docker run` examples below do not go through Compose. Run them in the directory that contains `config/`. If you already started the container with Compose, run `docker compose down` first so that two containers do not share the same configuration and ports.

`config/config.yaml`:

```yaml
mixed-port: 7890
allow-lan: true
bind-address: "*"
mode: rule
rules:
  - MATCH,DIRECT
```

Run:

```sh
docker run -d \
  --name aster-core \
  --restart unless-stopped \
  -p 127.0.0.1:7890:7890 \
  -v "$PWD/config:/root/.config/mihomo" \
  aster-core:local
```

Even if the host only publishes to loopback, the container still needs `allow-lan: true`. Otherwise Aster binds only the container’s own `127.0.0.1` and Docker port forwarding cannot reach it.

## TUN or transparent proxy

Linux:

```sh
docker run -d \
  --name aster-core \
  --restart unless-stopped \
  --network host \
  --cap-add NET_ADMIN \
  --device /dev/net/tun \
  -v "$PWD/config:/root/.config/mihomo" \
  aster-core:local
```

Depending on the profile you may also need `NET_RAW` or host routing/iptables changes. Do not use `--privileged` unless you have confirmed the minimum capabilities are not enough and you accept the risk.

## Controller and Aster API

Host networking can keep the Controller on loopback:

```yaml
external-controller: 127.0.0.1:9090
```

If a bridge network needs the Controller published:

```yaml
external-controller: 0.0.0.0:9090
secret: "replace-with-a-strong-secret"
```

```sh
-p 127.0.0.1:9090:9090
```

::: warning Aster Admin
When a plaintext TCP Controller is bound off loopback, Aster Admin routes are not mounted. If a bridge network needs Aster Admin, prefer an HTTPS Controller, or use host networking and bind the Controller to the host loopback.
:::

Subscription routes can be published through a reverse proxy. Admin routes should not be public.

## Persistent files

Persist the entire config home:

```text
config.yaml
cache.db
aster-state.json
aster-state.json.bak
providers/
rules/
certificates
```

If you only bind-mount a single `config.yaml`, Aster users, traffic, subscriptions, and provider cache are lost when the container is recreated.

## Health check

The image itself has no built-in `HEALTHCHECK`. You can use the Controller if you need one:

```sh
curl -fsS \
  -H "Authorization: Bearer $CONTROLLER_SECRET" \
  http://127.0.0.1:9090/version
```

or Aster:

```sh
curl -fsS \
  -H "Authorization: Bearer $ASTER_SECRET" \
  http://127.0.0.1:9090/api/admin/status
```

`docker/compose.yaml` includes a health check that is commented out by default and queries `/version` with `wget` inside the container. Before you enable it, set `external-controller: 127.0.0.1:9090` and put the value of `secret` in `docker/.env` as `CONTROLLER_SECRET`. Without a Controller the check always fails. Anyone who can run `docker inspect` can read the value.

Do not put secrets in container metadata that every user can read.

## Docker Desktop

Docker Desktop host networking, TUN devices, and route capabilities differ from native Linux. Use `-p` for an ordinary proxy. For transparent proxy, validate first on a Linux VM, a WSL network namespace, or a physical Linux host.

## Updates

`Prerelease-main` moves with `main`, so each rebuild can produce a different version. Back up `config/` (it includes the Aster state) and read the release notes, then run this in the `docker` directory:

```sh
git pull
docker image tag aster-core:local aster-core:rollback
docker compose build
docker compose run --rm aster-core -t
docker compose up -d
docker compose exec aster-core /aster-core -v
```

If `-t` fails, do not run `docker compose up -d`; the running container is not affected. To go back to the previous version:

```sh
docker image tag aster-core:rollback aster-core:local
docker compose up -d
```

In production, record the digest of the image you tested instead of relying on a moving tag:

```sh
docker image inspect --format '{{.Id}}' aster-core:local
```
