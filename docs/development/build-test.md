# 建置與測試

## Go 版本

`go.mod` 宣告最低 Go 1.27.5，CI 也從 `go.mod` 讀取版本。`test.yml` 在 Linux 與 Windows 上測試，macOS 由 `portability.yml` 測試。

```sh
go version
go mod download
```

## 本機建置

```sh
# 快速建置
go build -o aster-core .

# Release-equivalent features
CGO_ENABLED=0 go build \
  -tags with_gvisor \
  -trimpath \
  -o aster-core \
  .
```

正式 Makefile 還會透過 ldflags 注入：

- `constant.Version`
- `constant.BuildTime`
- `constant.ReleaseAsset`

因此直接 `go build` 顯示的版本是開發預設值，不應拿來當正式 release。

## Build tags

| Tag | 作用 |
| --- | --- |
| `with_gvisor` | gVisor TUN stack 與完整 Tailscale |
| `with_low_memory` | 低記憶體 buffer 策略 |
| `no_tailscale` | 排除 Tailscale |
| `no_tsubasa` | 排除 Tsubasa outbound |
| `no_fake_tcp` | 排除 Hysteria fake TCP |
| `cmfa` | CMFA integration mode |

檢查 binary：

```sh
./aster-core -v
```

輸出會列出實際 build tags。

## Make targets

```sh
make linux-amd64-v1
make linux-arm64
make windows-amd64-v1
make darwin-arm64
make all
make all-arch
make releases
```

- `all`：主要桌面/伺服器 targets。
- `all-arch`：全部未壓縮 targets。
- `releases`：Unix `.gz` 與 Windows `.zip`。
- `make vet`：歷史命名，實際執行 `go test ./...`，不是 `go vet`。

## Root module tests

避免下載外部 V2Ray interop binary：

```sh
SKIP_INTEROP_TEST=1 go test ./... -count=1
```

GVisor：

```sh
SKIP_INTEROP_TEST=1 go test ./... -count=1 -tags with_gvisor
```

低記憶體版本的上限與佇列大小不同，CI 另外測這幾個 package：

```sh
SKIP_INTEROP_TEST=1 go test -count=1 -tags "with_gvisor,with_low_memory" \
  ./tunnel/... \
  ./component/nat/... \
  ./component/resource/... \
  ./component/wgbind/... \
  ./adapter/outbound/... \
  ./adapter/provider/... \
  ./dns/...
```

要執行 VMess interoperability test，移除 `SKIP_INTEROP_TEST`。測試會在 temp directory 下載並建置外部依賴，所需時間較長。

## Race tests

CI 的 targeted set，以 `.github/workflows/test.yml` 的 `race` 工作為準：

```sh
CGO_ENABLED=1 SKIP_INTEROP_TEST=1 go test -race -count=1 \
  ./adapter \
  ./adapter/inbound \
  ./adapter/outbound \
  ./adapter/outboundgroup \
  ./adapter/provider \
  ./common/net \
  ./common/observable \
  ./common/singleflight \
  ./component/aster \
  ./component/ca \
  ./component/fakeip \
  ./component/geodata \
  ./component/kerneldirect \
  ./component/mmdb \
  ./component/nat \
  ./component/profile/cachefile \
  ./component/resource \
  ./component/trafficcontrol \
  ./component/updater \
  ./dns \
  ./hub/executor \
  ./hub/route \
  ./listener \
  ./listener/anytls \
  ./listener/shadowsocks \
  ./listener/sing_tun \
  ./listener/sing_vless \
  ./listener/sing_vmess \
  ./listener/socks \
  ./listener/tproxy \
  ./listener/trojan \
  ./log \
  ./rules/provider \
  ./rules/wrapper \
  ./transport/anytls/session \
  ./transport/gun \
  ./transport/masque \
  ./transport/mekya \
  ./transport/mkcp \
  ./transport/openvpn \
  ./transport/shadowquic \
  ./transport/snell \
  ./transport/sudoku/... \
  ./transport/tsubasa \
  ./transport/vless \
  ./transport/xhttp \
  ./tunnel \
  ./tunnel/statistic
```

這些 package 涵蓋連線與佇列、節點與規則資源更新、Controller 與 Aster 狀態，以及自行管理工作階段的傳輸協定。

## Lint 與 format

```sh
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
golangci-lint run --timeout=10m
```

設定啟用：

- `govet`
- `staticcheck`
- `gci`
- `gofumpt`

提交前也執行：

```sh
go mod tidy -diff
git diff --check
```

## Docker interoperability module

`test/` 有自己的 `go.mod`，**不會**被 root `go test ./...` 執行。

需求：

- Docker daemon
- 可下載多個 proxy server images
- 足夠的 network/port 權限

```sh
cd test
make test
make benchmark
```

涵蓋：

- Shadowsocks + obfs/plugin
- VMess normal/AEAD/HTTP/H2/TLS/WebSocket/gRPC
- Trojan
- Snell
- VLESS
- DNS/fake-IP/hosts
- TCP/UDP ping-pong 與大資料

Benchmark 適合比較相對變動，不代表正式環境絕對 throughput。

## 文件站

```sh
cd docs
npm install
npm run dev
npm run build
```

GitHub Pages 子路徑可指定：

```sh
DOCS_BASE=/aster-core/ npm run build
```

文件變更應確認：

- Local search 能找到新頁。
- Sidebar links 不失效。
- Code examples 可解析。
- `config.yaml` raw link 正常。
- Mobile table 可水平捲動。
- 繁體中文（`/`）與英文（`/en/`）都能建置。
