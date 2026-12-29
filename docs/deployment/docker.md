# Docker

二進位檔、套件與映像來源見[下載](/downloads)。目前公開建置來自 [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main)；官方編號 `v*` 尚未發布。

## 映像發布狀態

CI 預定發布到：

```text
docker.io/miku0139oao/aster-core
```

但目前 Build workflow 沒有 Docker Hub credentials，最新 `main` run 略過了 push；該 repository 的 `main` 與 `latest` 都無法匿名拉取。在真正發布前，請先依下方「在本機建立 image」建立 `aster-core:local`。下列範例也使用這個本機 tag。

CI 發布平台：

- `linux/386`
- `linux/amd64`
- `linux/arm64`
- `linux/arm/v7`

Image 包含：

- Alpine 3.22 runtime
- `ca-certificates`
- `tzdata`
- `iptables`
- GeoIP/GeoSite data
- Release `aster-core` binary

預設 volume：

```text
/root/.config/mihomo
```

Entry point：

```text
/entrypoint.sh
```

它補上缺少的 geodata 後，以相同參數執行 `/aster-core`。

## 在本機建立 image

需要 Docker 23 以上（或已啟用 BuildKit）與 Docker Compose v2，不需要 Go。只下載 `compose.yaml` 不夠，請 clone 整個 repository：

```sh
git clone --depth 1 https://github.com/Miku0139oao/aster-core.git
cd aster-core/docker
mkdir -p config
```

把設定檔放到 `config/config.yaml`，然後建立並啟動：

```sh
docker compose up -d --build
docker compose exec aster-core /aster-core -v
docker compose logs -f aster-core
```

建置時會依主機架構從 `Prerelease-main` 下載對應的執行檔，並用同一個 release 的 `checksums.txt` 核對。支援 `linux/amd64`、`linux/386`、`linux/arm64`、`linux/arm/v7` 與 `linux/riscv64`。如果建置途中剛好發布新版，下載會失敗，重跑一次即可。

`compose.yaml` 使用 host network，並把 `docker/config` 掛到 `/root/.config/mihomo`。TUN 需要的 `cap_add` 與 `devices`、Controller 的 health check 都以註解附在檔案裡，需要時再打開。`docker/config/` 與 `docker/.env` 已列入 `.gitignore`。

只想建 image、不用 Compose 啟動：

```sh
docker build -f Dockerfile.release -t aster-core:local .
```

### 內建 geodata

image 內建 `geoip.metadb`、`geosite.dat` 與 `geoip.dat`，放在 `/usr/share/aster-core/geodata`。container 啟動時，entrypoint 會把設定目錄缺少的檔案補上，再以原本的參數執行 `/aster-core`：

- 已有同名檔案（不分大小寫）就不動；已有 `Country.mmdb` 或 `geoip.db` 時，不會再補 `geoip.metadb`。
- 設定目錄唯讀或空間不足時只印警告，核心照常啟動。
- 更新 image 不會更新設定目錄裡既有的 geodata。要更新，請用 `geo-auto-update`，或刪掉舊檔再重新啟動。
- 不想補檔時，用 `docker run --entrypoint /aster-core … aster-core:local`，或在 `compose.yaml` 加上 `entrypoint: ["/aster-core"]`。

### 建置參數

| 參數 | 預設 | 說明 |
|---|---|---|
| `ASTER_TAG` | `Prerelease-main` | 要打包的 release tag，只有 `Dockerfile.release` 使用。Compose 可以用環境變數或 `.env` 覆寫 |
| `GEODATA_BASE` | `https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest` | geodata 的下載位置，不含檔名 |
| `GEODATA_SHA256_GEOIP_METADB` | 空 | `geoip.metadb` 的固定 SHA-256 |
| `GEODATA_SHA256_GEOSITE_DAT` | 空 | `geosite.dat` 的固定 SHA-256 |
| `GEODATA_SHA256_GEOIP_DAT` | 空 | `geoip.dat` 的固定 SHA-256 |

沒有指定固定雜湊時，會核對來源旁邊的 `<檔名>.sha256sum`。雜湊與檔案來自同一個地方，只能發現傳輸損壞，不能防止來源被竄改；`checksums.txt` 也是同樣的限制。需要固定內容時，請把 geodata 放到自己的位置，同時設定 `GEODATA_BASE` 與三個雜湊；預設來源每天更新，只設雜湊的話隔天就會建置失敗。

Docker 會快取下載過的 geodata。要在重建時重新下載，請加 `--no-cache`。

### 使用自己編譯的執行檔

根目錄的 Dockerfile 只打包 `bin/` 裡的預編檔，不會編譯 Go。以 amd64 為例，在 repository 根目錄執行：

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

## 一般 HTTP/SOCKS

以下的 `docker run` 範例不經過 Compose，請在 `config/` 的上一層目錄執行。如果已經用 Compose 啟動，先執行 `docker compose down`，避免兩個 container 同時使用同一份設定與 port。

`config/config.yaml`：

```yaml
mixed-port: 7890
allow-lan: true
bind-address: "*"
mode: rule
rules:
  - MATCH,DIRECT
```

執行：

```sh
docker run -d \
  --name aster-core \
  --restart unless-stopped \
  -p 127.0.0.1:7890:7890 \
  -v "$PWD/config:/root/.config/mihomo" \
  aster-core:local
```

即使 host 只 publish 到 loopback，container 內仍需 `allow-lan: true`，否則 Aster 只綁 container 自己的 `127.0.0.1`，Docker port forwarding 無法到達。

## TUN 或透明代理

Linux：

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

視設定可能還需要 `NET_RAW` 或 host routing/iptables 調整。不要直接使用 `--privileged`，除非已確認最小 capabilities 無法滿足且接受其風險。

## Controller 與 Aster API

Host network 可讓 loopback Controller 保持：

```yaml
external-controller: 127.0.0.1:9090
```

Bridge network 若需要 publish Controller：

```yaml
external-controller: 0.0.0.0:9090
secret: "replace-with-a-strong-secret"
```

```sh
-p 127.0.0.1:9090:9090
```

::: warning Aster Admin
明文 TCP Controller 綁定非 loopback address 時，Aster Admin routes 不會掛載。Bridge network 若需要 Aster Admin，建議使用 HTTPS Controller，或讓 container 使用 host network 並把 Controller 綁 host loopback。
:::

Subscription routes 可經過 reverse proxy 對外發布；admin routes 不應直接 public。

## Persistent files

應持久化整個 config home：

```text
config.yaml
cache.db
aster-state.json
aster-state.json.bak
providers/
rules/
certificates
```

如果只 bind mount 單一 `config.yaml`，container recreation 後 Aster users、traffic、subscriptions 與 provider cache 會遺失。

## Health check

映像本身沒有內建 `HEALTHCHECK`。可依需求使用 Controller：

```sh
curl -fsS \
  -H "Authorization: Bearer $CONTROLLER_SECRET" \
  http://127.0.0.1:9090/version
```

或 Aster：

```sh
curl -fsS \
  -H "Authorization: Bearer $ASTER_SECRET" \
  http://127.0.0.1:9090/api/admin/status
```

`docker/compose.yaml` 附有預設註解掉的 health check，用 container 內的 `wget` 查 `/version`。啟用前要先設定 `external-controller: 127.0.0.1:9090`，並把 `secret` 的值以 `CONTROLLER_SECRET` 寫進 `docker/.env`；沒有開 Controller 時檢查一定失敗。能執行 `docker inspect` 的人看得到這個值。

不要把 secret 直接寫進會被所有使用者讀取的 container metadata。

## Docker Desktop

Docker Desktop 的 host networking、TUN device 與 route 能力和原生 Linux 不同。一般 proxy 使用 `-p`；需要透明代理時，優先在 Linux VM、WSL network namespace 或實體 Linux host 驗證。

## 更新

`Prerelease-main` 會隨著 `main` 移動，每次重建都可能得到不同版本。先備份 `config/`（含 Aster state）並看過 release notes，再於 `docker` 目錄執行：

```sh
git pull
docker image tag aster-core:local aster-core:rollback
docker compose build
docker compose run --rm aster-core -t
docker compose up -d
docker compose exec aster-core /aster-core -v
```

`-t` 沒有通過時不要執行 `docker compose up -d`，執行中的 container 不受影響。要退回舊版：

```sh
docker image tag aster-core:rollback aster-core:local
docker compose up -d
```

正式環境請記錄測試過的 image digest，不要只依賴會移動的 tag：

```sh
docker image inspect --format '{{.Id}}' aster-core:local
```
