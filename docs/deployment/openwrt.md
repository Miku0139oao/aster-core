# OpenWrt 與 Nikki

取得執行檔請看[下載](/downloads)。請用本專案的 `aster-core` 套件，或把 [`Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main) 的 `linux-amd64-v1`（或對應架構）解壓後放入 `/usr/libexec/aster-core`。不要使用騰訊雲或其他第三方 dump 的 Mihomo 二進位檔。

## 整合方式

Aster OpenWrt package：

- Package name：`aster-core`
- 提供 virtual package：`mihomo`
- Binary：`/usr/libexec/aster-core`
- Compatibility alternative：`/usr/bin/mihomo`
- Alternatives priority：400

因此 Nikki 不需修改 init script 或 LuCI code。

## 需求

- 從原始碼編譯需要 OpenWrt 25.12 或更新版本。24.10 的 feed 沒有 Go 1.27，請使用[預編檔](#不編譯直接安裝)。
- Packages feed。
- `golang1.27/host`
- `upx/host`
- Target dependencies：CA bundle、`ip-full`、`kmod-inet-diag`、`kmod-tun`、`kmod-sched-bpf`

## Build

```sh
cp -r openwrt/aster-core /path/to/openwrt/package/aster-core
cd /path/to/openwrt
./scripts/feeds update packages
./scripts/feeds install golang1.27 upx
make menuconfig
make package/aster-core/compile V=s
```

在 menuconfig 選擇：

```text
Network -> aster-core
```

Recipe 使用 `with_gvisor`，並 strip + UPX 以降低 router overlay 使用量。

## 使用本機 source

```sh
make package/aster-core/compile V=s \
  ASTER_CORE_LOCAL_SOURCE=/absolute/linux/path/to/aster-core
```

必須是 OpenWrt build environment 可讀取的絕對 Linux path。

## 版本字串

套件版本是日期，例如 `2026.12.27`。`mihomo -v` 顯示的核心版本另外決定：

| 來源 | 版本 |
| --- | --- |
| `PKG_SOURCE_VERSION` 是 40 碼的完整 commit | `alpha-main-<前 7 碼>` |
| `PKG_SOURCE_VERSION` 是分支或 tag，或設定了 `ASTER_CORE_LOCAL_SOURCE` | `alpha-openwrt-<套件版本>` |

可以用 `ASTER_CORE_VERSION` 指定自己的字串。先清掉套件，避免沿用之前編好的檔案：

```sh
make package/aster-core/clean
make package/aster-core/compile V=s ASTER_CORE_VERSION=alpha-openwrt-custom
```

請保留 `alpha-` 開頭，內建更新器才會使用 `Prerelease-main`。更新器只比對字串是否相同，所以字串和發布版不同時，控制台會一直顯示有新版。

## Feed 發布前

Repository recipe 的 `PKG_SOURCE_VERSION:=main` 與 `PKG_MIRROR_HASH:=skip` 只適合開發。

正式 feed：

1. 將 `PKG_SOURCE_VERSION` 固定到 release tag 或完整 commit。
2. 執行 download。
3. 取得 source archive hash。
4. 用實際 hash 取代 `skip`。
5. 更新 package version/release。

## 與既有 Mihomo package 切換

舊型 Nikki 使用獨立的 Mihomo 套件。OpenWrt 25.12 與更新版本使用 apk，只寫實際安裝的那個 Mihomo 套件：

```sh
apk del mihomo-meta
apk add --allow-untrusted ./aster-core-*.apk
apk add nikki luci-app-nikki
```

Nikki 仍需要 `mihomo`，所以第一步可能會保留 `mihomo-meta`，安裝 Aster 時才會換掉。自己編譯的套件沒有路由器信任的簽章，所以要加 `--allow-untrusted`。

仍使用 opkg 的系統：

```sh
opkg remove mihomo-meta mihomo-alpha --force-depends
opkg install ./aster-core_*.ipk
opkg install nikki luci-app-nikki
```

`--force-depends` 只用於短暫移除 concrete provider；必須立即安裝 Aster，恢復 virtual `mihomo` dependency。

新型 Nikki 可能把 core 打包在自身 package，並同時提供 `mihomo`。此時不要刪除 Nikki；安裝 Aster 後由較高 alternatives priority 選擇 Aster，移除 Aster 則恢復 Nikki bundled core。

## 驗證

```sh
readlink -f /usr/bin/mihomo
/usr/bin/mihomo -v
/usr/bin/mihomo -d /etc/nikki/run -t
/etc/init.d/nikki restart
```

預期：

```text
/usr/libexec/aster-core
Mihomo Meta ...
```

`Mihomo Meta` 是刻意保留的相容字串，Nikki LuCI backend 會解析它。

## 不編譯直接安裝

每個 `Prerelease-main` 都有預編檔。先查路由器的套件架構：

```sh
. /etc/openwrt_release; echo "$DISTRIB_ARCH"
```

再對照下載名稱：

| OpenWrt 架構 | 下載名稱 |
| --- | --- |
| `x86_64` | `amd64-v1` |
| `aarch64_*` | `arm64` |
| `arm_cortex-a7*` | `armv7` |
| `mipsel_24kc` | `mipsle-softfloat` |

其他名稱請看 [`.github/build-targets.txt`](https://github.com/Miku0139oao/aster-core/blob/main/.github/build-targets.txt) 中 `linux` 各列的 `output` 欄。

下載並驗證執行檔，`arch` 請改成你的下載名稱：

```sh
cd /tmp
arch=arm64
base=https://github.com/Miku0139oao/aster-core/releases/download/Prerelease-main

wget -O version.txt "$base/version.txt"
wget -O checksums.txt "$base/checksums.txt"
file="aster-core-linux-${arch}-$(cat version.txt).gz"
wget -O "$file" "$base/$file"

grep -F "  ./$file" checksums.txt > aster-core.sha256 && sha256sum -c aster-core.sha256
```

最後一個指令必須顯示 `OK` 才能繼續。BusyBox 的 `sha256sum` 沒有 `--ignore-missing`，所以先用 `grep` 取出這個檔案的那一行。驗證失敗時請重新下載這三個檔案，因為發布內容可能在下載途中換過。

預編檔沒有 UPX 壓縮，安裝前先用 `df -h /overlay` 確認空間。接著安裝執行檔，並讓 `/usr/bin/mihomo` 指向它：

```sh
mkdir -p /usr/libexec
gzip -dc "$file" > /usr/libexec/aster-core.new &&
  chmod 0755 /usr/libexec/aster-core.new &&
  mv /usr/libexec/aster-core.new /usr/libexec/aster-core &&
  ln -sf /usr/libexec/aster-core /usr/bin/mihomo
/usr/bin/mihomo -v
```

解壓縮失敗時，刪除 `/usr/libexec/aster-core.new` 即可，原本的核心還在。

套件管理員不知道這些檔案：

- 請保留原本的 Mihomo 套件或內含核心的 Nikki，才能滿足 `mihomo` 相依性。
- 缺少 Aster 使用的套件時請自行安裝：`ca-bundle`、`ip-full`、`kmod-inet-diag`、`kmod-tun` 與 `kmod-sched-bpf`。
- 之後安裝、升級或移除提供 `/usr/bin/mihomo` 的套件時，連結可能被改寫。請用 `/usr/bin/mihomo -v` 確認，必要時重新執行 `ln -sf`。

## 更新

用套件安裝的核心，建議安裝新版套件來更新。用控制台更新會直接換掉執行檔，套件管理員仍記錄舊版本，之後的套件操作可能把舊檔換回來；新檔也沒有 UPX 壓縮，會多佔 overlay 空間。

用預編檔安裝的核心，請重做上面的步驟或用控制台更新，然後重新啟動 Nikki。

## 類 dae 的 Kernel DIRECT（推薦）

Aster 可以像 dae 一樣，讓判定安全的 DIRECT 連線留在 Linux kernel forwarding/NAT path；代理流量仍由 TUN 處理。推薦組合是 **Kernel DIRECT + nftables + OpenWrt flow offload**。TC eBPF 是另一層實驗性 classifier，不是啟用 Kernel DIRECT 的必要條件，也不保證更快。

下列 `tun_kernel_direct*` UCI 鍵只適用於已安裝對應 mixin 的自訂 Nikki build；`openwrt/aster-core` recipe 與公開的原版 Nikki 不會建立或讀取這些鍵。原版 Nikki 請透過它支援的 profile/mixin 方式寫入本頁後面的 `tun.kernel-direct` YAML，並以 `/etc/nikki/run/config.yaml` 的實際產物驗證。自訂 build 才可以用下列指令開啟 Kernel DIRECT、關閉 Nikki 自己的 transparent proxy，讓 Aster 單獨管理 TUN route/auto-redirect：

```sh
uci set nikki.proxy.enabled='0'
uci set nikki.mixin.dns_mode='redir-host'
uci set nikki.mixin.tun_kernel_direct='1'
uci set nikki.mixin.tun_kernel_direct_ebpf='0'
uci set nikki.mixin.tun_kernel_direct_ebpf_proxy='0'
uci set nikki.mixin.tun_kernel_direct_ebpf_proxy_redirect='0'
uci commit nikki
/etc/init.d/nikki restart
```

Dual-WAN / macvlan / mwan3 環境請保持 `tun.auto-detect-interface: false`。`true` 時 `FindInterfaceName` 會回 `<invalid>`，延遲測試與未綁定介面的節點會失敗；Nikki 的 `mixin.uc` 在開啟 kernel-direct 時不得再覆寫成 `true`。`nikki.init` 在 mixin 之後也應再強制一次 `false`，避免下次重啟把延遲測試打掛。

確認 nftables learned exclude set 與 controller status：

```sh
nft -a list chain inet mihomo prerouting
curl -H "Authorization: Bearer $SECRET" \
  http://192.168.1.1:9090/api/aster/kernel-direct/status
```

status 顯示 `backend: nftables` 是推薦且正常的工作狀態，不代表 eBPF 載入失敗。此模式沒有 TC filter，較容易保留 OpenWrt software/hardware flow offload 的收益。同一個回應還包含 `learned_sets`（含 `max_entries` 與 `evictions`）、`process`、`aster_traffic`。`proxy_traffic` 是已棄用別名，數值等於 `aster_traffic`（所有經 Aster 處理的流量，不是僅代理；被 kernel 繞過的 DIRECT 不計入）。`evictions` 只計 address LRU 因容量上限淘汰的次數，不含 TTL、flush 或 collapse。

所有使用 Kernel DIRECT 的 client DNS 都必須經過 Aster；未被觀察的 DoH/DoT 或舊 DNS cache 無法提供網域判定，尤其共享 CDN IP 不能保證符合 domain rule。已由 Aster 判定為 `DIRECT`／`Compatible` 的 live flow 也可在後續連線中學習純 IP 目的地，**包含選擇器／URLTest／fallback 目前選到 DIRECT 的情況**（例如 `漏網之魚` → `DIRECT`）；只看最外層 group 類型會讓這些目的位址永遠留在 TUN。fake-IP、private、loopback、link-local 與其他非 global 位址不會學習。建議使用 redir-host/mapping DNS，或把希望 bypass 的網域放進 `fake-ip-filter`。規則、proxy、mode 或 provider 更新時 learned set 會先清空，再由新 DNS 或 live flow 保守重建。

## 迴圈防護（不要丟 inbound SYN）

`auto-redirect` 會把 Aster 自己打出去的 DIRECT SYN 再導回 REDIR／TUN。這時封包只剩這一份：

- **不要**在 `handleTCPConn` 看到本機來源的 REDIR／TUN SYN 就直接 return。那會把 DIRECT 和未綁定介面的節點一起黑洞（延遲測試全掛、網頁打不開）。
- 迴圈防護放在三處：`DIRECT.CheckConn` 只拒絕 **已登記的 outbound AddrPort**（connMap）；`ObserveFlow` 在 dial 前把可安全判定的 DIRECT 目的位址寫進 nftables exclude；每五秒檢查一次的 30 秒零位元組 TCP reaper 清掉透明代理路徑（REDIR／TPROXY／TUN）沒有 payload 的殘留 tracker。
- Reaper **只關透明代理 TCP**。一般 HTTP／SOCKS／VLESS server-first 連線、UDP（含 ePDG / Wi‑Fi 通話的 `500`／`4500`）與仍有上下載的連線不會被關。Bulk `DELETE /connections` 已移除；不要以 controller mass-close 取代正常 idle cleanup。

遊戲或必須釘在單一 WAN 的埠級流量，mark 本身擋不住 auto-redirect。要嘛把目的位址學進 exclude set，要嘛在 Aster 的 `dstnat + 1` 之前做 identity DNAT／`exclude-dst-port`，讓封包根本不進 TUN。

## 實驗性 TC eBPF classifier

TC eBPF 可在 LAN ingress 以 IPv4/IPv6 LPM 和 5-tuple LRU 預先分類 DIRECT／PROXY，更接近 dae 的封包掛鉤方式；但它是逐封包路徑，而且 ingress TC 可能阻止或繞過 OpenWrt flow offload。在一台實際 OpenWrt 路由器、同一 Speedtest server 的測試中，TC 開啟只有約 **692 Mbps**，卸載後為 **1,647 Mbps**，持久關閉並重啟後仍為 **1,644 Mbps**。這是該硬體的實測反例，不應推廣成所有 eBPF 都較慢。

只有在同一伺服器做過 A/B 後才考慮啟用：

```sh
uci set nikki.mixin.tun_kernel_direct_ebpf='1'
uci -q delete nikki.mixin.tun_kernel_direct_ebpf_interfaces
uci add_list nikki.mixin.tun_kernel_direct_ebpf_interfaces='br-lan'
uci set nikki.mixin.tun_kernel_direct_ebpf_proxy='1'
uci set nikki.mixin.tun_kernel_direct_ebpf_proxy_redirect='1'
uci commit nikki
/etc/init.d/nikki restart
```

status 的 `fast_paths[].interfaces` 是 bridge 解析後實際掛載的 ports。`packets`／`bytes` 是 DIRECT 計數；PROXY 另見 `proxy-packets`／`proxy-bytes`。要快速回到推薦模式：

```sh
uci set nikki.mixin.tun_kernel_direct_ebpf='0'
uci set nikki.mixin.tun_kernel_direct_ebpf_proxy='0'
uci set nikki.mixin.tun_kernel_direct_ebpf_proxy_redirect='0'
uci commit nikki
/etc/init.d/nikki restart
```

緊急 A/B 可對 status 列出的每個 interface 執行 `tc filter del dev <interface> ingress`；這只適合暫時測試，重啟 Nikki 會依設定重新掛載。若 kernel 沒有 BPF/TC classifier 能力，預設自動保留 nftables Kernel DIRECT；不要開啟 `tun_kernel_direct_ebpf_required`，除非你確實希望 TC 失敗時阻止 TUN 啟動。

## split-WAN IPv6 節點

有些 OpenWrt WAN6 只有 `default from <delegated-prefix> via <gateway>`，而代理 core 建立的 IPv6 socket 尚未選定 source，route lookup 可能掉回 TUN，或 auto-detect 誤選 IPv4 WAN device。症狀通常是路由器 IPv6 正常，但 IPv6 literal／IPv6-only 節點 timeout。

「Split-WAN IPv6 Outbound Fix」同樣是本 repository 沒有提供的自訂 Nikki 擴充，原版 Nikki 不讀取下列 UCI 鍵。只在已安裝該擴充且確實遇到上述拓撲時啟用；它會從選定 WAN6 取得實際 device、補一條 generic IPv6 default route，並把 IPv6-only proxy endpoint 綁到該 device：

```sh
uci set nikki.mixin.ipv6_outbound_fix='1'
uci set nikki.mixin.ipv6_outbound_interface='wan6'
uci set nikki.mixin.ipv6_outbound_route_metric='512'
uci commit nikki
/etc/init.d/nikki restart
```

先用 `ubus call network.interface.wan6 status`、`ip -6 route show table main default` 和節點 delay test 驗證。multi-WAN／自訂 policy routing 不應直接套用；請先確認新增 generic default 不會越過既有策略。

## Profile 相容

保留：

- Redirect
- TProxy
- TUN
- DNS hijack
- Controller API
- SIGHUP reload
- Mihomo VLESS XHTTP 格式

不支援：

- `type: relay` proxy group

改用 `dialer-proxy` chain。

## Kernel DIRECT 設定原理

OpenWrt 24.10+ 使用 firewall4/nftables 時，可以讓 Aster 規則判定安全的 `DIRECT` 目的位址保留在 kernel forwarding path：

```yaml
tun:
  enable: true
  auto-route: true
  auto-redirect: true
  auto-detect-interface: false
  kernel-direct: true
  kernel-direct-max-entries: 4096
  dns-hijack:
    - any:53
```

`kernel-direct-max-entries` 是 learned address set 容量上限，預設 4096，最大 65536；`0` 代表使用預設值。

不要設定 `DISABLE_NFTABLES=1`。建議啟用前清除 client DNS cache，先停用 flow offload 驗證分流、DNS、TCP、UDP、IPv4/IPv6 與 reload，再重新啟用 software/hardware flow offload 並確認 DIRECT throughput。`nft list table inet mihomo` 可檢查 `inet4_route_exclude_address_set`／`inet6_route_exclude_address_set`。繞過的 DIRECT 流量不會出現在 Aster connection／traffic 統計中。

## XHTTP 範例

```yaml
proxies:
  - name: vless-xhttp
    type: vless
    server: proxy.example.com
    port: 443
    uuid: 00000000-0000-0000-0000-000000000000
    udp: true
    tls: true
    servername: proxy.example.com
    client-fingerprint: chrome
    network: xhttp
    xhttp-opts:
      path: /xhttp
      mode: auto
```

## Router 測試清單

- [ ] Compatibility path 正確。
- [ ] Profile `-t` 通過。
- [ ] Redirect TCP。
- [ ] TProxy TCP。
- [ ] TProxy UDP。
- [ ] TUN。
- [ ] DNS hijack。
- [ ] `kernel-direct` 的 DIRECT 不出現在 Aster connections，代理網域仍正常進入 Aster。
- [ ] 規則 reload 後 learned DIRECT set 先清空再重新學習。
- [ ] IPv4。
- [ ] IPv6。
- [ ] LuCI Controller。
- [ ] Restart/reload 後 rules/providers 正常。
- [ ] Overlay 空間足夠。

更完整的 package-level 說明仍可參閱 repository 的 [`openwrt/README.md`](https://github.com/Miku0139oao/aster-core/blob/main/openwrt/README.md)。
