# Linux 套件與 systemd

::: tip 正式環境逐步部署
要從 release asset、檔案權限、防火牆、systemd、驗證一路做到更新與回退，請使用[Linux VPS 正式部署實戰](/tutorials/linux-production)。
:::

目前請從[下載](/downloads)取得 [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main) 的 `.gz`／`.deb`／`.rpm`。官方編號 `v*` 尚未發布。

## Release packages

發行流程可產生：

- Debian/Ubuntu `.deb`
- RPM `.rpm`
- Arch/Pacman `.pkg.tar.zst`

套件安裝：

```text
/usr/bin/aster-core
/usr/bin/mihomo -> aster-core compatibility
/etc/mihomo/config.yaml
aster-core.service
aster-core@.service
```

## 安裝前驗證

```sh
sha256sum --check --ignore-missing checksums.txt
```

請在已下載的目標 asset 與 `checksums.txt` 所在目錄執行。Checksum 清單包含該 release 的所有 assets；只下載一個套件時，不加 `--ignore-missing` 會把其他未下載檔案報成失敗。

套件安裝後：

```sh
sudo /usr/bin/aster-core -d /etc/mihomo -t
```

## 目錄與權限

新安裝的套件已經把 `config.yaml` 設為 `0600`。從舊套件升級，或自己建立檔案時，用下面的指令確認權限：

```sh
sudo install -d -m 700 /etc/mihomo
sudo chmod 600 /etc/mihomo/config.yaml
sudo chmod 600 /etc/mihomo/aster-state.json* 2>/dev/null || true
```

如果 service 使用專用 user，請把 owner 改成該 account。Aster store directory 必須由執行服務的帳號擁有，且不可讓 group 或 other 寫入。

## 主服務

```sh
sudo systemctl enable --now aster-core
sudo systemctl status aster-core
sudo journalctl -u aster-core -f
```

Unit 執行：

```text
/usr/bin/aster-core -d /etc/mihomo
```

重新載入：

```sh
sudo systemctl reload aster-core
```

單元會先用 `-t` 檢查設定，通過才通知核心重新載入。檢查失敗時指令會回報錯誤，服務繼續用原本的設定執行。原因可以從日誌看到：

```sh
sudo journalctl -u aster-core -n 20 --no-pager
```

檢查期間可能出現 `can't open cache file` 警告，因為執行中的核心正在使用 `cache.db`，可以忽略。

用 drop-in 改過 `ExecStart` 的 `-d` 或 `-f` 時，要一起覆寫 `ExecReload`。執行 `sudo systemctl edit aster-core`，空白的那一行用來清掉原本的指令：

```ini
[Service]
ExecStart=
ExecStart=/usr/bin/aster-core -d /srv/aster-core
ExecReload=
ExecReload=/usr/bin/aster-core -d /srv/aster-core -t
ExecReload=/bin/kill -HUP $MAINPID
```

## 多實例

```sh
sudo systemctl enable --now aster-core@edge
```

設定目錄：

```text
/etc/mihomo/edge
```

每個 instance 必須使用不同：

- Proxy/listener ports
- Controller address
- TUN device/name
- Aster store
- Unix socket/named resource

不要讓兩個 instance 指向同一份 Aster state；store generation 與 lock 雖可避免部分衝突，但 runtime listener ownership 仍不成立。

## Capabilities

Package unit 可能授予：

- `CAP_NET_ADMIN`
- `CAP_NET_RAW`
- `CAP_NET_BIND_SERVICE`
- `CAP_SYS_TIME`
- `CAP_SYS_PTRACE`
- `CAP_DAC_READ_SEARCH`
- `CAP_DAC_OVERRIDE`

這組能力涵蓋多種 Mihomo 功能，但權限很高。若只跑 HTTP/SOCKS client，可建立更小權限的自訂 unit。

套件的單元另外限制了這些行為：

- `/home`、`/root` 與 `/run/user` 是唯讀。設定目錄請放在 `/etc/mihomo`；一定要放在家目錄時，用 drop-in 設定 `ProtectHome=false`。
- 新建立的檔案只有擁有者能讀（`UMask=0077`）。
- 不能載入核心模組、讀取核心日誌、修改 cgroup，也不能取得額外權限。

單元沒有開啟 `ProtectSystem`、`ProtectKernelTunables`、`ProtectClock` 與 `PrivateTmp`，因為更新核心、透明代理、NTP 寫入系統時間與放在 `/tmp` 的 Unix socket 需要這些存取。用不到這些功能時，可以在 drop-in 自行開啟。

## 手動 binary service

範例：

```ini
[Unit]
Description=Aster Core
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/aster-core -d /etc/mihomo
ExecReload=/usr/local/bin/aster-core -d /etc/mihomo -t
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=5
LimitNOFILE=infinity

[Install]
WantedBy=multi-user.target
```

TUN/transparent proxy 需要額外 capabilities。若不需要，不要照抄 package unit 的完整權限。

## Geodata

Docker image 內建 geodata；binary/package 部署時，依設定可能在首次使用時下載，或需要自行放入 home directory：

- `geoip.metadb`
- `GeoIP.dat`
- `GeoSite.dat`
- `ASN.mmdb`

上線環境若無外網，應在部署 artifact 中一併提供並驗證來源。

## Upgrade/rollback

1. 備份 `/etc/mihomo`。
2. 保存舊 binary/package。
3. 用新 binary 執行 `-t`。
4. 停止或 reload service。
5. 驗證 Controller、DNS、TCP、UDP 與 managed users。
6. 發現問題時回復 binary 與相容 state/config。

Aster state version 不支援時會拒絕載入，不應手動修改 `version` 欄位繞過。
