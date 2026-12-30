# 命令列與環境變數

## 子命令與 exit code

不帶子命令時啟動代理核心。第一個參數不是旗標時會當成子命令；打錯名稱會提示最接近的子命令，不會啟動代理。

| 子命令 | 用途 |
| --- | --- |
| `generate <kind>` | [產生 credentials 與 keys](#產生-credentials-與-keys) |
| `age <command>` | [加密或解密設定](#age-設定加密) |
| `convert-ruleset` | [轉換 rule set](#rule-set-轉換) |
| `convert-links` | [轉換分享連結](#分享連結轉換) |
| `help` | 列出所有子命令與旗標 |
| `version` | 顯示版本，與 `-v` 相同 |

| Exit code | 意義 |
| --- | --- |
| 0 | 成功 |
| 1 | 執行或設定失敗 |
| 2 | 用法錯誤，例如未知的子命令、旗標或 `-test-format` 值 |

旗標後面多餘的參數會忽略，並印出警告。

## 主程式 flags

| Flag | 環境變數 | 說明 |
| --- | --- | --- |
| `-d <dir>` | `CLASH_HOME_DIR` | 設定與資料 home directory |
| `-f <file>` | `CLASH_CONFIG_FILE` | 設定檔；`-` 表示 stdin |
| `--config <base64>` | `CLASH_CONFIG_STRING` | Base64 編碼 YAML |
| `--age-secret-key <key>` | `CLASH_AGE_SECRET_KEY` | Age 解密 secret key |
| `--ext-ui <dir>` | `CLASH_OVERRIDE_EXTERNAL_UI_DIR` | 覆寫 external UI directory |
| `--ext-ctl <addr>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER` | 覆寫 HTTP Controller address |
| `--ext-ctl-tls <addr>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_TLS` | 覆寫 HTTPS Controller address |
| `--ext-ctl-unix <path>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_UNIX` | 覆寫 Unix socket |
| `--ext-ctl-pipe <path>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_PIPE` | 覆寫 Windows named pipe |
| `--ext-ctl-routing-mark <n>` | `CLASH_OVERRIDE_EXTERNAL_CONTROLLER_ROUTING_MARK` | Linux Controller socket mark |
| `--secret <secret>` | `CLASH_OVERRIDE_SECRET` | 覆寫一般 Controller secret |
| `--post-up <command>` | `CLASH_POST_UP` | Runtime 啟動後執行 shell |
| `--post-down <command>` | `CLASH_POST_DOWN` | Runtime 關閉時執行 shell |
| `-keep-running` | `CLASH_KEEP_RUNNING` | 預設 `false`。設定正確但套用失敗時繼續執行，可透過 Controller 查看與修正；設定解析失敗仍會結束 |
| `-m` | — | 啟用 geodata mode |
| `-t` | — | [檢查設定](#檢查設定)並離開 |
| `-strict` | — | 搭配 `-t`，有警告也以 exit code 1 結束 |
| `-test-format <text\|json>` | — | 搭配 `-t`，選擇輸出格式，預設 `text` |
| `-v` | — | 顯示版本、平台、Go、build time 與 tags |

::: danger Shell 指令
`--post-up` 與 `--post-down` 直接透過系統 shell 執行。不要讓 API、使用者輸入或不可信設定來源控制這兩個值。
:::

## 設定來源範例

```sh
# 預設 <home>/config.yaml
aster-core

# 指定 home 與 file
aster-core -d /etc/mihomo -f /etc/mihomo/config.yaml

# stdin
aster-core -d /etc/mihomo -f -

# Base64
aster-core --config "$(base64 -w0 config.yaml)"
```

stdin 或 `--config` 的內容是空的時會直接報錯，不會改讀 `config.yaml`。

## 檢查設定

```sh
aster-core -f config.yaml -t
```

`-t` 不會建立設定檔，也不會套用設定；檔案不存在時以 exit code 1 結束。設定用到 geo 資料庫而本機沒有時，仍會下載到 home directory。

文字格式會列出所有錯誤與最多 20 筆警告。警告不影響結果，加上 `-strict` 才會算失敗。

給腳本或編輯器使用時，改用 JSON：

```sh
aster-core -f config.yaml -t -test-format json
```

stdout 只有一份 JSON，日誌改到 stderr。實際輸出是一行，下面為了閱讀而換行：

```json
{
  "valid": false,
  "source": "/path/config.yaml",
  "issues": [
    {
      "severity": "error",
      "path": "proxies[37].type",
      "line": 120,
      "column": 5,
      "message": "…",
      "hint": "…"
    }
  ]
}
```

- `valid` 與 exit code 一致，所以加上 `-strict` 後有警告也是 `false`。
- `issues` 包含全部錯誤與警告，沒有問題時是 `[]`。
- `severity` 是 `error` 或 `warning`；`path`、`line`、`column`、`hint` 不明時省略。
- Age 加密的設定會在 `source` 後面加上 ` (decrypted)`，行列以解密後的內容計算。

## 產生 credentials 與 keys

不帶參數執行 `aster-core generate` 會列出所有種類。結果印在 stdout，錯誤與用法印在 stderr。

### UUID

```sh
aster-core generate uuid
```

### Shadowsocks 密碼

```sh
aster-core generate ss-password 256
```

參數是密碼的位元數，可以是 `128`、`256` 或 `512`。

### REALITY X25519

```sh
aster-core generate reality-keypair
```

輸出 `PrivateKey` 與 `PublicKey`。Server 使用 private key，client 使用 public key。

### WireGuard

```sh
aster-core generate wg-keypair
```

### ECH

```sh
aster-core generate ech-keypair example.com
```

### VLESS Encryption

```sh
aster-core generate vless-mlkem768
aster-core generate vless-x25519
```

可選擇傳入既有 seed/private key，命令會同時輸出 server 與 client 建議設定。

### Sudoku

```sh
aster-core generate sudoku-keypair
```

## Age 設定加密

```sh
# X25519 identity
aster-core age keygen

# ML-KEM-768 + X25519 hybrid identity
aster-core age keygen-pq

# Secret key 轉 public recipient
aster-core age convert <secret-key>

# 加密與解密；source/target 可用 - 表示 stdio
aster-core age encrypt <public-key> <source> <target>
aster-core age decrypt <secret-key> <source> <target>
```

`age decrypt` 新建的輸出檔權限為 `0600`，`age encrypt` 為 `0644`（再受 umask 影響）；既有檔案的權限不變。錯誤與用法印在 stderr。

## Rule set 轉換

```sh
aster-core convert-ruleset <behavior> <format> <source> <target>
```

`behavior` 是 `domain` 或 `ipcidr`，不支援 `classical`。`format` 是來源檔的格式：

| `format` | 轉換 |
| --- | --- |
| `yaml` | YAML 轉成 MRS |
| `text` | 文字轉成 MRS |
| `mrs` | MRS 轉回文字 |

轉換成功才寫入目標檔，轉換失敗時原檔不變。錯誤與用法印在 stderr。

## 分享連結轉換

`convert-links` 把分享連結或 Base64 訂閱轉成 YAML 節點：

```sh
# 從 stdin 貼上連結，避免留在 shell history；貼完按 Ctrl+D（Windows 按 Ctrl+Z 再按 Enter）
aster-core convert-links -

# 從檔案讀取，產生可以直接啟動的完整設定
umask 077
aster-core convert-links -profile links.txt > config.yaml
aster-core -f config.yaml -t
```

來源是檔案或 `-`（stdin），內容可以是每行一條連結的純文字，或整份 Base64 訂閱。選項要放在來源前面。

::: warning 輸出含有節點憑證
輸出包含 UUID、密碼等憑證。存檔前請先確認檔案權限：Linux 與 macOS 可以先執行 `umask 077`，既有的檔案用 `chmod 600`。不要把輸出貼到公開的地方。
:::

- 不加選項時只輸出 `proxies` 段落，可以貼進現有設定。
- `-profile` 輸出完整設定：`mixed-port: 7890`、`allow-lan: false`、全部節點、`select` 群組 `PROXY`，以及規則 `MATCH,PROXY`。不會開啟 Controller。
- 沒有名稱的節點命名為 `<type>-<序號>`，例如 `vless-1`。名稱重複，或與內建名稱（`DIRECT`、`REJECT`、`REJECT-DROP`、`PASS`、`PASS-RULE`、`COMPATIBLE`、`GLOBAL`）相同時加上 `-01` 這類後綴；使用 `-profile` 時 `PROXY` 也一樣。
- 空的選項與核心用不到的選項不會輸出。

訊息印在 stderr，不含連結或憑證。最後一行是總數：

```text
skipped line 3 (snell): unsupported link scheme
skipped node "Tokyo" (vless): invalid REALITY public key
warning: node "Office" (socks5) does not verify the server certificate (skip-cert-verify: true)
2 converted, 2 skipped
```

`converted` 是輸出的節點數，`skipped` 是前面 `skipped` 訊息的筆數，兩者都不是行數。`mierus` 連結的每個埠會各轉成一個節點；只有部分埠無效時，其餘的埠照常輸出，同時仍會列出 `skipped` 訊息，所以兩個數字相加可能大於連結的行數。

行號以 Base64 解碼後的內容計算。錯誤訊息可能帶出節點的選項內容時，只會顯示 `invalid options`。`socks` 與 `http` 類的連結一律會帶 `skip-cert-verify: true`，伺服器憑證有效時可以自行改成 `false`。

| Exit code | 意義 |
| --- | --- |
| 0 | 全部轉換成功，或顯示說明（`-h`） |
| 1 | 讀寫失敗、有項目被略過，或沒有任何連結。能轉換的節點仍會輸出；一個都沒有時 stdout 是空的 |
| 2 | 用法錯誤 |

## 進階環境變數

| 變數 | 用途 |
| --- | --- |
| `XDG_CONFIG_HOME` | 預設 Mihomo 目錄不存在時使用的設定根目錄 |
| `SAFE_PATHS` | 額外允許的檔案根目錄，使用 OS path-list 分隔 |
| `SKIP_SAFE_PATH_CHECK` | 完全停用安全路徑檢查 |
| `DISABLE_EMBED_CA` | 不使用內嵌 CA bundle |
| `DISABLE_SYSTEM_CA` | 不載入系統 CA |
| `DISABLE_SYSTEM_HOSTS` | 不查詢系統 hosts |
| `DISABLE_LOOPBACK_DETECTOR` | 停用 loopback connection detector |
| `FORCE_ANET` | 強制使用 anet path |
| `HOST_PROC` | Linux procfs root，預設 `/proc` |
| `SKIP_SYSTEM_IPV6_CHECK` | 跳過系統 IPv6 能力偵測 |
| `DISABLE_NFTABLES` | TUN auto-redirect 不使用 nftables |
| `DISABLE_OVERRIDE_ANDROID_VPN` | 停用 Android VPN interface override |
| `LISTEN_NAMEDPIPE_SDDL` | Windows named pipe SDDL |
| `QUIC_GO_DISABLE_GSO` | 停用 quic-go GSO |
| `QUIC_GO_DISABLE_ECN` | 停用 quic-go ECN |

## Signals 與結束行為

| Signal | 行為 |
| --- | --- |
| `SIGHUP` | 重新套用設定；檔案模式會重新讀檔 |
| `SIGINT` | 正常關閉 |
| `SIGTERM` | 正常關閉 |

`SIGHUP` 重新套用失敗時只記錄錯誤，核心繼續執行。啟動時設定正確但套用失敗，核心會先收尾再以 exit code 1 結束；加上 `-keep-running` 則繼續執行。

啟動期間收到的 `SIGHUP` 會延到第一次套用（與 `--post-up`）完成後執行。套用設定或執行 `--post-up` 途中收到 `SIGINT` 或 `SIGTERM` 時，最多再等該步驟 2 秒，之後收尾並以 exit code 0 結束；該步驟在 2 秒內做完時照一般流程處理。第一次套用或 `--post-up` 沒做完就被停止時，不會執行 `--post-down`；重新載入途中被停止時照常執行。

正常關閉會執行 runtime shutdown、關閉 listeners、清理自動 iptables、保存 fake-IP，並 flush Aster traffic。
