---
title: 更新紀錄
description: Aster Core 自 Mihomo v1.19.29 基準點以來的繁體中文變更紀錄
---

# 更新紀錄

> [!NOTE]
> 本頁是 Aster Core 的 rolling snapshot changelog，最新補充為 `2026-12-26`。內容只涵蓋基準提交 `e26714a1`（Mihomo `v1.19.29`）之後的 Aster 時代變更；日期依提交／review 日期整理，不代表正式版本號。最上方的「未發布」項目在合併進 `main` 且 Prerelease-main 更新前，不應視為已下載版本。

Aster Core 目前尚未發布正式的 Aster `v*` 版本。GitHub 上的 `Prerelease-main` 是持續更新中的預發布版本，使用前請留意它可能隨 `main` 改變。

- [查看 `e26714a1..main` 的完整 GitHub 比較](https://github.com/Miku0139oao/aster-core/compare/e26714a1..main)
- [取得 GitHub `Prerelease-main`](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main)
- [English version](/en/changelog)

完整的功能差異與相容性說明，請看[Aster 與 Mihomo 的差異](/reference/mihomo-differences)；本頁只整理有日期的 Aster 變更重點。

## 未發布｜2026-12-26 Tsubasa v2 outbound 支援

- **Tsubasa v2 outbound：** 新增 `type: tsubasa` 代理（預設內建，可用 `no_tsubasa` build tag 排除），以共用的 session 同時承載 TCP stream 與各目的地位的 UDP datagram；實作 v2 握手與資料封包保護（Argon2id PSK、X25519、AES-256-GCM、ML-KEM-768 金鑰階段、重播視窗）、stream 視窗／重傳／FEC 修復、UDP per-destination flow、可選 `obfs`／`obfs-prefix: tls` 與多路徑 `paths`（1–16）。伺服器需執行 `tsubasa-tun -streams`。
- **完整傳輸模式：** 支援 `transport: udp`、`faketcp`（Linux raw IPv4/IPv6 socket，需 `CAP_NET_RAW`）、`auto`／`faketcp-auto`（先試 UDP，握手 5 秒未完成才退回 fake-TCP，且不會在連線成功後中途切換；與上游依頻寬動態切換的行為不同）與 `look: quic`／`look: tls`（`transport: faketcp`，fake-TCP 段包成 TLS record）；relay 鏈 `via`／`via-password`（外層連到 `server:port` 以 `via` 密碼建立 session，再於其內承載以 `password` 認證的目標伺服器 session，外層可搭 obfs、look 與多路徑）；額外位址 `also`（最多 15 個，僅 `udp`／`auto`／`faketcp-auto`，不可與 `via` 或 `look: tls` 併用；撥號失敗的項目會略過，初始握手會依序嘗試已連線路徑直到有回應並關閉失敗者；look 模式額外路徑 join 以有界時間盡力嘗試、失敗者略過，非 look 模式保留後續路徑作為多路徑，故可撥號但不回應的後續位址仍可能出現在路徑輪替中）；`look` 與 `obfs` 互斥。伺服器需執行 `tsubasa-tun -streams`／`-carry-listen` 或 `tsubasa-middle`，且傳輸、look、obfs、via 設定需與伺服器一致。fake-TCP 僅支援 Linux，其他平台會拒絕 `faketcp`、`look: tls` 與 `auto` 的 fake-TCP fallback；fake-TCP 相關傳輸會拒絕 `dialer-proxy`、`interface-name`、`routing-mark`（raw socket 無法套用）。
- **分享連結與文件：** 代理訂閱轉換接受 `tsubasa://` 連結（明文或 Base64 清單），涵蓋 `transport`、`obfs`、`look`、`sni`／`look-name`、`also`、`via` 參數並略過無效或衝突組合（`look` 為空時忽略 `sni`／`look-name`，與上游一致）；`docs/config.yaml`、README 與 build tag 文件補上設定範例與限制說明。

## 未發布｜2026-12-17 熱路徑、快取與資源上限最佳化

- **Fake-IP／DNS：** 持久化 fake-IP store 加入有界（每池 1024–65536 筆）記憶體 read-through 索引、反向查詢快取與負向快取，常用查詢不再每次進 bbolt；mapping 寫入改為約 10ms write-behind 佇列並以單一 bbolt 交易 `ApplyBatch` 批次提交，關機（`StoreState`）、重載 `CloneTo` 與 `Sync` 前會同步 flush。`Pool` 常用 `Lookup`／`LookBack`／`Exist` 改共享鎖；UDP NAT 已建立的 flow 不再逐封包重做 fake-IP mapping 前檢，只在建立 flow 時檢查，拒收時關閉 sender 並刪除 NAT 項目。DoH client reset 改以實際出錯的 client 為準並合併重設，使用 detached 有界 timeout context，舊查詢的失敗不再關掉其他查詢剛建立的新 client；DNS message cache 以估計大小限制單筆（超過約 4 KiB 不快取），保留 stale-cache 語意；memconservative geodata loader 移除逐清單 `runtime.GC()`；負向快取清除時會壓縮 FIFO 順序避免無界成長，root 查詢不再配置空 host 的 fake-IP，批次寫入略過空 key 等無效操作避免單筆壞資料回滾整批，超過大小上限的刷新會移除同 key 的舊 stale 條目。
- **Rule provider／重載順序：** 相同設定指紋的 file／http rule provider 在重載間重用（最多 256 個；指紋涵蓋 type、behavior、format、解析後 path、url、proxy、header、interval、size-limit、payload、bundle path 與 parse callback），重用時不重啟 watcher、不重讀檔案或 URL；`updateRules` 延後至所有 provider `Initial()` 完成後才原子替換，避免新規則暫時看到空的 RULE-SET provider；TUN 建立也延後至新規則與 rule provider 發布後，讓 route-address-set 能解析已初始化的 provider。重載成功後會從重用登錄移除已不在作用集合中的 provider，避免已移除／替換者連同 watcher／strategy 被保留；一次性的 HTTP provider 初次抓取失敗時會在後續重載重試。
- **TPROXY／UDP NAT：** 以單次無配置走訪 control messages 同時取出 original destination 與 DSCP（IPv4／IPv6，直接讀 sockaddr），移除每封包 DSCP addition、已失效的 `RawDstAddr` 查詢與每封包 `lAddr` 位址配置；透明本地回覆 socket 改透過 `RawConn` 讀取，空閒等待時才不佔用 16 KiB 緩衝區（可讀時取得 pooled buffer，EAGAIN 時歸還），回覆資料較大時才放大 buffer；本地回覆連線 key 改 `netip.AddrPort`，touch callback 直接綁定 socket 而不查找 NAT table；NAT hit slot 改以完整 flow key 雜湊，避免共用來源埠的 client 碰撞；SOCKS5 UDP 的自訂 metadata 路徑也停止寫入已無讀取者的 `RawDstAddr`，與 `inbound.NewPacket` 一致。每 flow `PacketSender` 佇列由 128 降為 32（`with_low_memory` 16）並記錄滿佇列丟棄；新增全表透明本地 UDP socket 上限 2048（低記憶體 1024，含 pending 預留），保留每 flow 256 LRU 與 2 分鐘 idle TTL，超限時丟棄該回覆封包但保留 flow；全域滿載時會先回收此 flow 及其他 flow 的 idle socket，flow 已達每 flow 上限時先在預約前淘汰 LRU，不再先拒絕；idle／LRU 時間改以 table-relative、保留 monotonic 的讀數比較，避免牆鐘校時造成誤淘汰。
- **Kernel DIRECT：** production tunnel 實作 `RuleProviderReferenced`，修正 TUN guard 的型別斷言，未被任何作用中規則引用的 rule-provider 更新不再 flush 已學習狀態；controller 以 decision delta 記錄 DIRECT／PROXY 變化，`IPSet` 建構、排序與比較移到 publishLoop 在 `c.mu` 外執行（合併過期 generation，保留 snapshot fallback）；production TUN 啟用 `ConcurrentClassifier` 讓觀察可並行分類，Close 仍等待所有進行中的 classifier；每個位址 host 上限 256，避免大量 host 共用 CDN／anycast 位址造成無界掃描；eBPF LPM 重用 scratch map、無實際變更不翻 generation，listener 快取上次 DIRECT ranges 避免重複 `Ranges()`。
- **Traffic Control／Aster／API／log：** Traffic Control record admission 改 16 個 shard 計數搭配 retire／resume barrier，不再讓所有 `Session.Record` 共用一個 cache line；report series 依 binding 快取指標並以 detached 標記驗證，quota bucket 快取於 policy state，單一 policy 的 `AllowPacket` 改用 `AllowN`（多 policy 保留 rollback），無 limiter／quota-only 綁定跳過不必要工作；Store.Save 以增量 key／raw length 追蹤取代整桶掃描，快取 store size／uncompressed 計數，週期 `.bak` 快照改在背景以 bbolt 快照執行；Aster 流量 checkpoint 跳過重複 load／validate，primary 每次原子寫入、`.bak` 於首次及每 12 次刷新，結構變更仍驗證並雙寫；Proxy JSON 直接附加 extras 而不 map round-trip，空歷史共用空值；log observable 新增 `SubscribeFiltered`，等級在進入緩衝前過濾，`/logs` 直接讀 subscription，不再多一層 goroutine／channel；flush 後即失效 quota bucket 快取避免重複扣減 rolling，報表淘汰以 dirtySeq 重新驗證掃描後的 candidate 避免丟失並行寫入，log 訂閱先更新等級快門再向 observable 註冊。
- **出站／OpenWrt：** OpenVPN UDP 讀取共用 64 KiB scratch、封包改由 mux 消費者釋放的 pooled buffer，TCP frame payload 改 pooled，AEAD per-epoch 重用 Seal／Open scratch 與 AD（CBC 在回收輸入前 detach，含零長度 plaintext 切片）；AnyTLS SYNACK watchdog 改 `time.AfterFunc`；XHTTP packet-up 直接切分上傳 slice、flush 後釋放超過 64 KiB 的長大緩衝，`with_low_memory` 下 session／global／default upload queue 改 8／32／8 MiB（標準 32／128／32）；Hysteria2 在 `with_low_memory` 且選項為 0 時套用 stream／connection receive window 2／8 MiB 預設（明確選項保留）；MASQUE h2 DATAGRAM 重用 varint reader、接收與傳送緩衝；OpenWrt Makefile 新增 `ASTER_CORE_GO_TAGS`、`ASTER_CORE_LOW_MEMORY`、`ASTER_CORE_UPX` 可覆寫選項（預設 `with_gvisor` 與 UPX）。
- **CI：** race job 納入本次新增並行測試的套件（adapter、fakeip、cachefile、trafficcontrol、tunnel、outbound transports、sing_tun 等）。

### 相容性注意

- 持久化 fake-IP 寫入為 write-behind（約 10ms 合併）；正常關機、重載與 `Sync` 會 flush，但行程在窗內被強制終止可能遺失最後少數新配置。記憶體索引只是快取，冷查詢仍由 bbolt read-through。
- 指紋相同的 rule provider 會跨重載重用，不重新建立 watcher 或重讀檔案／URL；檔案內容或遠端 URL 的後續變更仍由既有 watcher／pull loop 更新。
- 估計超過約 4 KiB 的 DNS 回應不進入 message cache。
- TPROXY 已建立 UDP flow 不逐封包檢查 fake-IP mapping（建立時已檢查且 NAT mapping 固定）；每 flow 送出佇列滿時（預設 32，低記憶體 16）在 dial／處理跟上之前會丟棄新封包並計入 `droppedFull`。透明本地 UDP socket 超過全表 2048（低記憶體 1024）時，新目的地的回覆封包會暫時丟棄直到有 socket 釋放；每 flow 仍限制 256 個。
- Traffic Control 與 Aster 的 `.bak` 不再於每個 checkpoint 同步刷新：Aster 流量 checkpoint 於首次及每 12 次更新 `.bak`（primary 仍每次更新），結構或設定變更仍同步雙寫；Traffic Control 週期備份改為背景執行。
- Hysteria2 低記憶體 receive window 預設只套用於對應選項為 0 時；`with_low_memory` 下 XHTTP 上傳佇列與 NAT／PacketSender 上限較低。

## 未發布｜2026-12-16 長時間執行延遲與記憶體成長修正

- **Kernel DIRECT：** 只有 DIRECT 集合變動才更新 nftables 的 route-exclude set（PROXY-only 觀察不再觸發全量 FlushSet／重加）；純新增以 200ms debounce 合併，移除、清空與撤銷仍同步套用；controller 改用 per-record expiry min-heap 與聚合決策計數，`status()` 改 O(1)，refresh 不再降級成全表掃描；eBPF LPM map 無實際變更時不再翻 generation 清除 flow LRU；未被任何作用中規則引用的 rule-provider 更新不再 flush 全部已學習狀態；host-only 變更不再重建 IPSet。`UpdateRouteAddressSet` 仍在 `ruleUpdateMutex` 內呼叫，完整 async publish barrier 重構留待後續。
- **Traffic Control 與 Aster：** 孤兒 report series 在超過 `orphan-retention` 後清除、series 超過 4096 上限時淘汰最舊者；`Configure` 改為語意相同時只 bump revision，不重寫 store，且先 flush 再以 `recordGate` 僅保護指標交換，不再讓所有 `Session.Record` 等整個 rollup／bbolt save；Store.Save 只編碼 dirty policy／series 並直接新增或刪除 key，重複 checkpoints 不再重寫全部歷史；rollup 改逐 series 加鎖；quota prune 以 `nextCutoff` 跳過未到期掃描；Aster 移除 managed listener 時會刪除其 listener state 與對應 subscription token、`buildRuntimeState` 忽略未管理項目、`Configure` 在設定相同且 listener 實例未變時不重新寫入 store。
- **DNS：** DoT 連線池加入 30 秒閒置淘汰與 2 秒重用逾時，重用連線失敗後強制重新 dial（不再依序嘗試其他池中舊連線）；取消／逾時的 resolver 查詢不再於背景另外展開重試，`LookupIP` 在 `ipv6Timeout` 後取消尚未完成的 AAAA 查詢；DoQ 呼叫端取消只中止自己的 stream，不再關閉共享 QUIC 連線，且錯誤只會關閉實際觀察到故障的那條連線。
- **Fake-IP／cachefile：** `PurgeOutOfRange` 先唯讀掃描，乾淨時不提交寫入交易；4／16 位元組 hostname 不再被誤判為 IP 而刪除，`DelByIP` 只刪仍指向該 IP 的 forward mapping；Pool 分配改單一 `PutPair` 交易合併三筆寫入並移除 bbolt Batch 的固定等待；cachefile 無法開啟時退回記憶體 store，避免每次查詢重新配發並重複記錄寫入失敗。
- **Tunnel／NAT／統計：** UDP NAT 目的地映射加入 5 分鐘閒置 TTL、每分鐘清理與上限 4096 的最舊淘汰（同步清理 reverse map）；TPROXY 每個 flow 的透明本地 UDP socket 改為上限 256 個的 LRU、閒置 2 分鐘回收，讀取封包與寫回時更新活躍時間，淘汰或 flow 結束時立即關閉 socket 讓讀取 goroutine 與緩衝區退出，不再隨目的地位址數量無界累積；`ResolveUDP` 加上 DNS timeout 避免卡住整個關聯的送出迴圈；tracker `reapOnce` 在 reaper 與關閉競爭時不再殘留項目；`log` 訂閱者改記錄最低需求等級，error-only 的 `/logs` 不再讓全域 `Enabled(DEBUG)` 為 true，`logCh` 加上緩衝。
- **API：** `/connections` 以共享 snapshot hub 每個 tick 只建構一次 JSON，慢客戶端只保留最新快照，最短 interval 限制為 250ms；`extra` delay history 改為最多 8 筆的 LRU；`ReCreateServer` 會關閉被 hijack 的 WebSocket 連線，使 traffic／memory／logs／connections handler 與訂閱在 reload 後結束；`/logs` 依請求等級訂閱。
- **出站與 listener：** MASQUE 的 TUN reader 改為每個 outbound 一個長駐 goroutine，重連不再累積被阻塞的 reader 與 pooled buffer；`h3-l4proxy` 在 header 交換失敗、逾時或被拒絕的 CONNECT 時取消並釋放 HTTP/3 stream；`handleContextListener` 對暫時性 Accept 錯誤改為指數退避重試，terminal 錯誤一律回傳包裹 `net.ErrClosed` 的錯誤；SOCKS／HTTP／mixed／Shadowsocks／Snell／AnyTLS／sing 系列／redir／tproxy／Sudoku／tunnel 等 accept 迴圈及 sing-shadowsocks UDP 讀取改用共用退避 helper，不再在持續錯誤下空轉 CPU；OpenVPN control channel 驗證 session 與 key epoch，並把 out-of-order `recvPending` 限制在 64 筆視窗內。

### 相容性注意

- Kernel DIRECT 的純新增會延遲最多 200ms 才反映到 nftables exclude set（eBPF map 仍即時更新）；移除或 proxy-wins 撤銷立即生效。清空或變更路由仍會同步 flush set。
- OpenVPN control channel 會丟棄 session ID 或 key epoch 不符的封包，以及超出預期 MessageID 64 筆視窗的封包；正常重排與重傳不受影響。
- `handleContextListener` 與各 listener accept 迴圈遇到非 `net.ErrClosed` 錯誤會退避重試（5ms 起倍增到 1 秒），不再永久停止接受連線。
- 無效或無變更的 Aster `Configure` 不再重寫 store；待持久化流量仍會在下次 checkpoint 或 `Flush` 寫入。移除 managed listener 會刪除其使用者與訂閱 token 的持久化狀態。
- TPROXY 單一 UDP flow 超過 256 個同時使用中的目的地位址時，會淘汰最久未使用的透明本地 socket；後續封包仍可由一般 TPROXY 路徑重新建立。

## 未發布｜2026-12-16 可靠性、效能與資源邊界修正

- **核心並發與資料結構：** `queue` 的 `Pop`／`Last` 長度檢查移入鎖內；`arc` 的 ghost entry 視為 miss，不再誤減 `len`；`picker` 的 cancel 不再於關閉時寫入 nil；`LruCache` 保留自訂過期時間、`CloneTo` 改深拷貝；`ToStringSlice(nil)` 回傳明確錯誤；整數範圍解析新增寬度檢查；`resolver.DisableIPv6` 改為 atomic getter/setter；`observable`／`log` 的 `Emit` 改非阻塞並累計 dropped；tracker 不再保留 `RawSrcAddr`／`RawDstAddr`，connections snapshot 依連線數預配置；NAT raw-key 快取槽位改分散雜湊。
- **Kernel DIRECT 與 TUN：** 非 eBPF 的 `kernel-direct` 在啟動時探測 nftables，不可用或 Android 未啟用 `kernel-direct-ebpf` 時拒絕啟動；`/kernel-direct/status` 的 fallback backend 依實際探測回報（無法使用時為 `unavailable`）；停用規則時 flush learned set；classifier 略過停用的規則、special proxy 優先於模式判斷；沒有觀察者時略過 flow／DNS 記錄；UDP 讀取緩衝改為右尺寸（≤2 KiB 封包複製後立即歸還 16 KiB slab），tproxy 與 tunnel listener 同步；sing-tun DNS relay 一定歸還 `writeBuff`；AnyTLS 握手加上 10 秒讀取期限；mieru UDP 解碼失敗歸還 buffer；Hysteria2 realm 套用 `alpn`。
- **DNS、規則與 Geodata：** DNS service 改原子發布，nil service 回 SERVFAIL；fake-IP pool 拒絕並清除視窗外的持久化 IP；`FindHostByIP` 移除會取出已過期項目的雙 pool 旁路；EDNS0 Client Subnet 保留既有 OPT 記錄；trie `DataPtr` 提供不可變 alias、domain split 使用 stack buffer；hosts 查詢不再逃逸；GeoSite regex TLD 分桶修正誤判；logic rule 格式支援 regex 字元類別與跳脫；MMDB reader 支援鎖內重載與原子替換（`ReplaceIP`／`ReplaceASN`），ASN 解析修正；geodata 更新先下載到同目錄暫存檔並驗證，成功後才 rename，重試會重新驗證全部路徑。
- **監聽器與傳輸：** HTTP proxy 驗證失敗不再沿用先前使用者名稱、`Proxy-Connection` 在剝除標頭前讀取；Sudoku 回退時保留已緩衝請求，httpmask 對無 tunnel header 的合法 HTTP 請求正確 pass-through；SOCKS／mixed UDP 在設定認證時丟棄未認證 datagram；Snell v6 支援封包 frame 解碼（含伺服端 UDP）；MASQUE 先檢查 capsule 型別、排空未知 capsule 並限制 DATAGRAM payload；SSR 多個 auth 協定補上邊界檢查；AnyTLS session 緩衝與 dieHook 同步；OpenVPN soft-reset 使用伺服端回傳的 key epoch；`with_low_memory` 下 TUIC／ShadowQUIC／Hysteria v1 預設接收視窗降為 stream 2 MiB／connection 8 MiB；shadowaead 短封包回傳 `ErrShortPacket` 而非 panic。
- **Provider、出站群組、CA 與 dialer：** healthcheck 在鎖內快照 proxy 與選項；outboundgroup 的 selected user 改原子存取，dial-failed callback 先解鎖並修正測試鎖死；Sudoku handshake 失敗關閉底層 socket；CA keypair 回傳憑證副本、cert pool 改 copy-on-write；TFO 修正 `Close`／`Dial` 競爭與錯誤傳遞。
- **Traffic Control、API 與設定：** 孤兒清理保留已設定的 policy；portal URL 截斷過長 policy ID；session rebind 不重複計算 report connection；reset 不存在的 policy 回 404（新增 `ErrPolicyNotFound`）；executor 讓解析、完整套用與 PATCH 共用同一把鎖，Traffic Control 設定失敗不再中止其餘套用；config PUT／PATCH 改走同一執行器介面；WebSocket stream handler（traffic／memory／logs／connections）加上讀取 pump、寫入 deadline 與斷線即退出；Aster management snapshot 的 listeners 改結構化摘要並避免整份複製；listener 的 allow-lan／bind-address 改原子存取，TUIC 設定與 ports 讀取加鎖，位址產生改用 `net.JoinHostPort`。

### 相容性注意

- `Observable.Emit` 與 `log` 發送改為非阻塞：慢訂閱者的 buffer 滿時直接丟棄，不再阻塞其他 goroutine；可用 `Observable.Dropped()`／`log.Dropped()` 觀察丟棄數。
- SOCKS／mixed 入站在設定 `users` 或全域認證時，未經認證的 UDP datagram 會被丟棄（socket 仍會綁定）；需要認證 UDP 請改用 TUN、Sudoku 等具認證的傳輸，或不要在該 listener 設定認證。
- `kernel-direct` 非 eBPF 路徑需要可用的 nftables，否則啟動 TUN 會失敗；Android 必須使用 `kernel-direct-ebpf` 或關閉 `kernel-direct`。`/api/aster/kernel-direct/status` 在沒有 eBPF fast path 且 nftables 探測失敗時，`backend` 為 `unavailable`。
- `with_low_memory` build 的 TUIC／ShadowQUIC／Hysteria v1 預設接收視窗縮小為 stream 2 MiB／connection 8 MiB，可用設定檔覆寫；一般 build 不變。
- OpenVPN renegotiation 現在採用伺服端 soft-reset 回傳的 key ID。

## 未發布｜2026-11-25 同步 Mihomo 1.19.34、Xray 安全項

- **可遠端觸發的依賴漏洞：** `klauspost/compress` 1.20.3 在 uTLS 解壓縮伺服器憑證的 zstd 路徑上可被特製 frame 打成 panic，升到 1.20.5；`gobwas/ws` 1.4.0 對對端宣告的 frame 長度無上限配置，升到 1.5.0；`andybalholm/brotli` 1.1.1 對特製壓縮流過度配置，升到 1.3.0。`govulncheck` 對本樹已無可利用項目（原本 3 項，其中 net/http 一項需 Go 1.27.4）。
- **Go 1.27.4：** `net/http` 的 `MaxBytesReader` header race（GO-2026-6859）只在 1.27.4 修正，`go.mod` 與兩個 CI workflow 同步升級。
- **MPTCP：** Go 1.27 在 Linux 上預設對所有監聽器開啟 MPTCP。核心入站與 API 早已由 `inbound-mptcp`（預設 false）統一關閉，但 Linux `redir` 入站與 traffic-control 入口網站（位址可由使用者設為 0.0.0.0）走裸 `net.Listen` 而漏掉；兩者已比照 tproxy 顯式關閉。
- **Vision：** 讀取 TLS 連線 `input`/`rawInput` 的 `unsafe` 位移改為先確認欄位為指標型別，且不再回寫 `*rawInput`（緩衝區屬 TLS 連線，未來版本可能改為 pooled 指標）。現行連結的 tls/utls 仍是值型別，所以不是現行 crash，只是拆掉未來的定時炸彈（Xray #7176）。
- **VLESS/VMess WebSocket：** 升級失敗（`request.Write` 或非 101 回應）時關閉底層 TCP，不再等 GC（Xray #7395）。
- **Snell v6：** 新增出站與入站 v6 支援，`mode`（default／unshaped／unsafe-raw）與 `userkey`（ClientID）；v6 以 PSK 導出的流量塑形取代 simple-obfs，因此 v6 不支援 http／tls obfs。
- **Shadowsocks 多使用者：** 入站支援 `users: {名稱: 密碼}`，命中名稱可用於 IN-USER 規則；2022-blake3-aes-* 以上方 `password` 為伺服端 PSK、使用者密碼為 uPSK（客戶端填 `iPSK:uPSK`），舊 AEAD 需留空 `password` 且每包逐使用者嘗試。另新增 `generate ss-password <128|256|512>`。
- **GOST relay WebSocket：** `gost-relay` 支援 `ws`／`ws-opts`，可組合 relay+wss/mws/mwss；CONNECT 回應改為第一次讀取時才消費，避免 `nodelay=false` 時與目標首包綁在一起造成阻塞。
- **規則大小寫：** GeoSite succinct matcher 的 substring／regex 與其 TLD 索引原本是原始位元組比對，混合大小寫主機名會漏配；現在集合未命中後才折一次大小寫，已是 ASCII 小寫的主機維持零配置。
- **DNS：** 新增 `dns.fake-ip-disable-mapping`，關閉 fake-ip 模式下把真實 IP 反查回網域的行為；預設 fake-ip-filter 的 `msftncsi` 拼字修正。
- **其他上游修正：** ShadowTLS v2 搭配 X25519MLKEM768、utls 隨機指紋權重、mieru 入站 `tcp-idle-timeout`（秒，≥60）、xhttp 重用過期連線、Linux `/proc` 掃描遇到程序結束、Windows 386 `PROCESS_MEMORY_COUNTERS`、age 空 secret key、subscription-userinfo log 格式、HTTP proxy CONNECT 殘留位元組、SSH 底層寫入失敗、httpupgrade 分享連結、TUN 無效 `dns-mode` 改為忽略、`sing`／`sing-tun`／`sing-shadowsocks`／`tfo-go` 依賴更新（tfo-go 修正 Go 1.27.2+ 的 TFO 失效）。

### 相容性注意

- Snell v6 與 v5 以前的 obfs 不相容；`mode` 必須與伺服端一致。
- Shadowsocks 多使用者啟用後，`users` 與舊 AEAD 的單一 `password` 不能同時使用。
- `gost-relay` 的 `ws` 是新增傳輸，舊設定不受影響。

## 未發布｜2026-09-07 記憶體回退修正

- **DNS compact cache：** `getMsgFromCache` 對精簡 A／AAAA 只 `expand` 一次，不再接著 `cloneMsg`。完整訊息 cache hit 回到約 5 allocs／264 B；`LookupIPv4CacheHit` 仍是 88 B／3 allocs。
- **大型 allocator：** 16–128 KiB 改回 `sync.Pool`，另以 atomic 計數限制保留量。Get/Put 不再走 channel；超額 `Put` 仍丟棄。
- **Relay 閒置 buffer：** 備援 `copyConn` 從 4 KiB 起跳，滿讀升級、小讀降級。256 對閒置 `net.Pipe` heap 約 12 KiB/conn（先前固定 32 KiB 時約 68 KiB/conn）。VMess 等 chunked `ReadBuffer` 仍用 `RelayBufferSize`，避免 length prefix 讀完後 buffer 不夠。splice／readWaiter 未改。未重跑 2026-09-05／2026-09-07 整程序 RSS 表。
- **Relay 尊重 writer MTU（review 修正）：** 上一項合併後的 `copyExtendedAdaptive` 在 writer 宣告 `WriterMTU()` 時（sing-shadowsocks2 AEAD 串流為 16 KiB − 1）曾固定讀 `RelayBufferSize`，單筆 payload 超過 MTU 會讓 shadowaead `WriteBuffer` 退回逐塊複製的慢路徑；sing 原本以 `MTU + headroom` 配 buffer。現在 payload 上限改為 `options.MTU`，byte-stream 來源仍從 4 KiB 起跳、最多長到 MTU；chunked 來源固定用 MTU。只影響非 `syscall.Conn` 來源（gVisor tun、TLS／mux／QUIC stream）到 Shadowsocks 出口的方向；splice／readWaiter 路徑不變。
- **Relay headroom 不再撐大 slab（review 修正）：** `copyExtendedAdaptive` 先前把 buffer 配成 `payload + headroom`，`buf.NewSize` 進位到下一個 allocator class，所以 VLESS-vision／WebSocket／gRPC 這類宣告 headroom 但沒有 MTU 的目的端，閒置佔 8 KiB、滿速佔 64 KiB slab（sing 原本是一整塊 32 KiB 再從中切 headroom）。現在依 sing 的做法以 size class 為總量、headroom 在裡面切：byte-stream 來源從 4 KiB slab 起跳（headroom 大時從 8 KiB），上限 `RelayBufferSize`；MTU 目的端維持 `MTU + headroom`，縮小時回到 2 的冪次。實測 WebSocket-like slab 序列 `4096→8192→16384→32768`（修正前 `8192→…→65536`），vision-like（headroom 2424）`8192→…→32768`、滿速 payload 30344。`TestIdlePipeRelayHeapPerConn` 改用 Read 進入訊號取代 `time.Sleep`，數值不變（約 12.6 KiB/conn）。

## 未發布｜2026-09-06 閒置記憶體回收（opt-in）

- **Idle memory scavenge：** 新增 `experimental.idle-memory-scavenge`（預設 `false`）與 `experimental.idle-memory-scavenge-idle`（秒，預設 300）。開啟後，所有連線 tracker 關閉並閒置期滿，會跑一次 `runtime.GC()`；死物件交給背景 scavenger 慢慢還給 OS，不呼叫 `debug.FreeOSMemory()`。每個忙碌週期最多一次，啟動時空載不會觸發。Go 仍有極短 STW，但整理當下不會為了立刻還頁而卡住新配置。規劃書 P0-0 已裁決採用此 opt-in。

## 2026-09-07｜PR #4 記憶體調整與 Linux 驗證

- `c5f553dc` 已合併 [PR #4](https://github.com/Miku0139oao/aster-core/pull/4)：Aster 的 16–128 KiB allocator slabs 改為有上限的 pool，符合條件的純 A／AAAA DNS cache 改存精簡地址資料。
- Windows 與 Linux 一般／低記憶體全套測試、變更範圍 race 與建置通過；新增[記憶體優化交接規劃](/development/memory-optimization-plan)，規劃中的其他優化尚未因此完成。
- 七輪 Linux WSL2 A/B：4,096 筆 DNS cache 的 RSS 中位數 −2.5%，但前後範圍重疊；1,000 條 TCP 沒有省 RAM。大型 pool 操作與完整 DNS 訊息 cache hit 較慢，沒有宣稱全面加速。完整數據、限制與原始資料見[效能驗證](/reference/performance)。
- 此處確認的是核心 commit 與測試結果，不保證目前 `Prerelease-main` 資產已更新到同一 SHA。

## 未發布｜2026-08-24 效能、記憶體與可靠性 review wave

- **Kernel DIRECT hot path：** 未到下一筆 TTL 前跳過全表 expiry scan，共用同 generation 的 apply barrier，並讓常見 1–4 筆 observation 使用 stack buffer。既有 flow refresh 從 15.286 µs／64 B／1 alloc 降至 270.8 ns／0 alloc（同機中位數，約 **56.4×**）。
- **規則與 UDP mapping：** 合併後 100k 個不連續 CIDR 的 miss 恢復二分搜尋，從 2.385 ms 降至 114.7 ns；UDP association 不再每新增一個目的地就複製完整 reverse map，1,000 筆新增從 41.31 ms／46.37 MB 降至 486.3 µs／542.6 KiB，並加入每 association 4,096 筆上限。
- **低記憶體保護：** 大於 128 KiB 的 `bytes.Buffer` 不再回到全域 pool；`with_low_memory` 的每個 DNS cache 預設 1,024 筆，負值設定會被拒絕；TUIC fragment bag、Kernel DIRECT waiter 與 eBPF prefix budget 增加邊界。已設定的 provider／rule-provider `size-limit` 會以 `limit+1` 檢查並拒絕超限內容，不再把截斷資料當成功。
- **DNS 與路由安全：** Kernel DIRECT 只信任 Answer 內從原查詢出發的單一 CNAME／DNAME chain，只接受 terminal owner 的 A/AAAA，alias TTL 會限制地址 TTL，並拒絕 cycle、歧義、錯誤 class／family、截斷與非成功回應。Fake-IP flush、sniffer config publication 與 UDP 二次 fake-IP lookup 的 race／TOCTOU 也已修正。
- **TUN／API：** PATCH 的 TUN snapshot→merge→validate→activate 與 reload 共用鎖；TUN 先於其他 PATCH side effects 套用，activation/rollback 失敗回 5xx，舊 listener close error 不再被忽略。補齊 loopback、IPv4、port exclusion 與 ICMP forwarding 欄位的 equality/schema。
- **協定與生命週期：** 修正 deadline-wrapped sing packet panic、阻塞 Go finalizer 的 pool drain、XTLS Vision 未清零 padding、REALITY + Vision unwrap、VLESS first-buffer ownership、TUIC v5 wire size/fragment cap、kcptun session close、TrustTunnel health-loop close，以及 OpenVPN `IV_VER` override。QUIC CRYPTO coverage 改用有界 bitmap，對齊 Mihomo 1.19.30 的資源修正。
- **Traffic Control：** 修正 compound duration overflow、預設 store path 外洩、ancestor symlink／既有超大資料庫檢查、低速 UDP 永久拒絕、stacked limiter token rollback、status slice alias、無效 granularity 與每次 record 重建 report pair keys。MAC-only policy 目前明確拒絕，必須提供 `source-cidrs`。
- **Benchmark 對照：** Windows 5900X 單核、新程序、交錯 7 輪對 Mihomo 1.19.30：UDP metadata 4.45×、停用 log 96.8×、AnyTLS 1 KiB 2.29×、16 KiB 1.32×；兩項 TCP relay 範圍重疊，只確認 0 allocation，不宣稱顯著桌面加速。完整方法、範圍與 Windows working-set 反例見[效能優化與基準](/reference/performance)。
- **Residual-risk 收尾：** Kernel DIRECT classifier 在 Close 前維持序列化與 quiescent；UDP NAT 以 inbound namespace 分桶，TPROXY local socket 改用 close-once promise，並加上全域 flow 上限。MRS／DomainSet 會拒絕惡意長度與畸形 trie；geosite AC/MPH 不再把未支援位元組當成 `A`。Traffic Control 失敗的 Configure 會保留舊 runtime／store／portal，活躍 session 會重新綁定新 generation。Mekya、XHTTP、TUIC pool 與 rule-provider reload 加上 session／queue／goroutine 邊界，退役 provider 會被關閉。

### 相容性注意

- Traffic Control 的 MAC 欄位可保留作裝置識別，但核心目前沒有 ingress MAC attribution；`devices` 必須提供 `source-cidrs`，不再接受實際上永遠不會命中的 MAC-only policy。
- `PATCH /configs` 的 Kernel DIRECT dependency／容量驗證錯誤維持 400；進入 TUN listener 建立後的裝置、權限、route/nftables、activation 或 restore 錯誤回 500。
- TC eBPF 仍預設關閉；這輪沒有把實驗 backend 改成推薦路徑。

## 已合併 main｜2026-08-19 後續可靠性修正

- **Controller 相容性：** 移除一次關閉全部連線的 `DELETE /connections`；單筆 `DELETE /connections/{id}` 保留。舊客戶端若依賴 mass close，必須改為列出後逐筆關閉。
- **AnyTLS／REALITY：** 修正 frame alignment、wire length、authentication preamble、idle pool、shutdown 後 session、v2 handshake 同步，以及 REALITY unwrap 後的 close semantics。
- **DNS／規則：** 保留 fake-IP clone offset/cycle，補上 AAAA fallback、Hosts alias cycle、IP4P 誤判、rcode request mutation、DIRECT case folding、wildcard 驗證與單行 provider YAML。
- **Listener／封包路徑：** redir/TPROXY UDP 可獨立重試；修正 TPROXY NAT waiter、ancillary TOS、`RawConn.Control` error、TUN close 後 route update 與 packet-sender close 後殘留封包。
- **Controller／release：** 強化 WebSocket interval/upgrade/streaming 與 empty-array schema，限制 storage body，加入 revision validation、release checksum self-check 與 prerelease note/build 修正。

## 核心與 Kernel DIRECT

- **2026-07-29｜Aster 基礎：** 從 Mihomo 基準點建立 Aster Core，定位為客戶端優先的核心，同時加入 Aster 管理、使用者、訂閱與流量統計能力。
- **2026-08-12｜Kernel DIRECT 與流量治理：** 新增 Linux/OpenWrt Kernel DIRECT 路徑與流量治理，讓可安全判定為 `DIRECT` 的流量留在 kernel forwarding/NAT path；nftables + flow offload 是推薦 backend，TC eBPF classifier 保持為預設關閉的實驗功能。
- **2026-08-17–18｜DIRECT 安全界線：** 限制 kernel-direct cache，補上 loop safety、測試與驗證指令；TUN 不再丟棄被攔截的 SYN，並能學習代理群組選出的 `DIRECT`。詳細設定、風險與 OpenWrt 實測請看[OpenWrt 與 Nikki](/deployment/openwrt)。

## 協定與連線

- **2026-07-29｜AnyTLS + REALITY：** 加入 AnyTLS 客戶端與 Aster 入站的 REALITY 設定、uTLS fingerprint、`anytls://` 匯入，以及受管使用者的分享連結輸出。
- **2026-08-15–16｜連線生命週期：** 修正 AnyTLS、VLESS、XTLS Vision 與 Shadowsocks fallback listener 的關閉、雙向狀態同步及併發生命週期問題，讓重載與異常關閉更穩定。
- **2026-08-18｜AnyTLS metadata：** 支援 AnyTLS client metadata，預設不再傳送版本資訊；空 metadata 也有明確的 session 測試覆蓋。
- **2026-08-18｜XHTTP：** `uplink-chunk-size` 預設改為 `0`，並接受 `uplinkHTTPMethod`；原有的 `uplinkHttpMethod` alias 仍可使用。
- **2026-08-18｜Sniff：** 支援 H2C QUICv2 與多輪 sniff，能跨片段組合 TLS、QUIC 和 HTTP/2 handshake；sniff 失敗時保留連線並限制讀取量。
- **2026-08-18｜其他傳輸：** Hysteria2 新增 handshake timeout；RESTLS listener 新增 rate limit；MASQUE QUIC 的 `ConnectionIDLength` 固定為 20；加入 AmneziaWG v3.0 與 v3.1 支援。

## DNS、路由與匹配

- **2026-08-18｜DNS 啟動順序：** `ApplyConfig` 先初始化 DNS，再初始化 NTP，避免重載時序造成 DNS 尚未可用。
- **2026-08-18｜EDNS0 與 UDP 回應：** DNS 回應會回傳 EDNS0 OPT，並依客戶端宣告的大小截斷 UDP response；同時拆分內部 DNS server handler，保留 relay copy-back 的測試覆蓋。
- **2026-08-18｜錯誤與效能：** dns dialer 的 UDP 錯誤改用 adapter `Name()`；`DomainSet.Has` 避免不必要的字串反轉。

## TLS、JLS 與安全

- **2026-08-18｜TLS CVE：** 將 `metacubex/tls` 更新至 `v0.1.8`，對應 CVE-2026-56862 的修正。
- **2026-08-18｜JLS / ShadowQUIC：** JLS FakeRandom 拒絕保留的 TLS suffix；ShadowQUIC 在 QUIC 層強制 JLS authentication，並收緊 camouflage forwarding。
- **2026-07-29–08-16｜核心防護：** 更新器限制 request body、確認下載檔案留在更新目錄內，並改善 listener handle、shutdown flag 與測試中的 race safety。

## Aster 管理、穩定性與效能

- **2026-07-29｜管理功能：** Aster state store、listener 版本控制、使用者/訂閱管理、權限與備份鎖定機制成為可選的服務端管理層；只當客戶端使用時不需要啟用 `aster:`。
- **2026-08-15｜管理重載：** inbound 管理失敗時套用完整設定；失敗 patch 留下不可用 listener 時會重建；沒有儲存狀態的 listener 不會讓使用者列表崩潰。
- **2026-08-15｜統計與 API：** 每條連線批次累加使用者流量，避免 Aster API 重複昂貴工作，overview 也不再為了摘要複製整份使用者資料。
- **2026-08-15–18｜長時間運行：** 強化 listener close 的冪等性、原子狀態與 request size limit，並以真實 tracker、race test 和 transport lifecycle test 覆蓋關鍵路徑。

效能數字、完整相容性差異與不適用的上游歷史，請分別查看[效能優化與基準](/reference/performance)及[Aster 與 Mihomo 的差異](/reference/mihomo-differences)。

## CI、建置與文件

- **2026-07-29｜Aster 工程基礎：** 重整 Aster 的 Build/Test workflow、Docker、systemd 服務名稱與 release note 分組，並建立繁體中文 VitePress 文件站。
- **2026-07-29–30｜文件站：** 補上 AnyTLS + REALITY、架構、教學與客戶端優先定位，並發布至自訂網域。
- **2026-08-12–18｜驗證與工具鏈：** 補充 Kernel DIRECT、OpenWrt trade-off、流量治理與效能文件；加入 race/interop 測試、gci/gofumpt 整理，Build 改用 official Go 並移除不再需要的 Mihomo patched-toolchain matrix。
- **2026-08-18–19｜預發布流程：** 恢復 Build workflow，從 `v1.19.29` 產生 Aster prerelease notes；修正 artifact checkout、Pacman/apt 卡住與沒有 Hub credentials 時跳過 Docker 的流程。

這份頁面本身只記錄上述基準點之後的 Aster 變更；後續 `main` 更新時，請以 [GitHub compare](https://github.com/Miku0139oao/aster-core/compare/e26714a1..main) 與 [Prerelease-main](https://github.com/Miku0139oao/aster-core/releases/tag/Prerelease-main) 為準。
