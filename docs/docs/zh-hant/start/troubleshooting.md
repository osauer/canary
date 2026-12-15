---
translation-of: docs/docs/start/troubleshooting.md
source-revision: 452a8d635063c95481b5c9684b06d49c0555162f
nav-title: 故障排除
summary: 閘道無法連接、報價過時、守護程序無法啟動，以及解答每個問題的日誌。
description: Canary 以症狀為先的修復方法：閘道探測和握手錯誤、無法啟動的守護程序、延遲或凍結的報價、市場廣度和 Gamma 的狀態、MCP 主機接線，以及日誌的位置。
---

# 故障排除 {#troubleshooting}

更新：2026-12-06 09:58 CET

在下面找出你遇到的症狀；每一節都指出原因和修復方法。先執行 `canary status`：它印出 `READY`、`STARTING`、`ATTENTION` 或 `OFFLINE`，而 Canary 離線時，`Last attempt` 行會引用本頁其中一則訊息。輸入缺失或過時的話，執行 `canary data health`。

## `Gateway setup` 行說某項設定不同 {#the-gateway-setup-row-says-a-setting-differs}

每次連線後，Canary 會讀取一次 TWS 或 IB Gateway 的 API 設定，並就每項需要更改的設定印出一句，所用的名稱與應用程式的標籤相同。Canary 從不更改設定：請在應用程式中修正，然後執行 `canary status --details` 重新讀取。這些設定除另有註明外，都在 Global Configuration → API → Settings（IB Gateway：Configure → Settings → API → Settings）：

- `Read-Only API`：`[trading].mode` 為 `paper` 或 `live` 時要關閉；Canary 要在 TWS [預備訂單](../operate/orders.md#staged-orders)之前，亦須先在 TWS 關閉。開啟期間，TWS 不接受任何經 API 送來的訂單，預備的訂單也不例外。
- `Master API client ID`：設為 Canary 的客戶端 ID，否則 TWS 和其他應用程式的訂單及成交都看不到。
- `Download open orders on connection`：開啟。
- `Reject messages above maximum allowed message rate`：關閉。
- `Allow connections from localhost only`：開啟，或把 `127.0.0.1` 加入 Trusted IPs。否則每次重新連線都要等你按一下。
- `Include market data in API log file`：關閉。
- 在 Lock and Exit 下：選擇 `Auto restart`，不要選 `Auto log off`。每日登出之後，Gateway 會停留在未登入狀態。

`not read yet` 之後會附上原因。經紀商沒有回報的設定不算作差異。

## 閘道已連上，但對帳或 Edge 是空的 {#the-gateway-connects-but-reconciliation-or-edge-is-empty}

閘道連線和經紀商結單是兩回事。請完成[設定經紀商報表](reporting.md)，然後執行 `canary reporting status`，按其 `action` 行處理。該頁解釋每個狀態。切勿只為了讓某個報表區段出現而落單或調動現金。

## 每個指令都印出指向 `canary status` 的提示 {#every-command-prints-a-hint-pointing-at-canary-status}

守護程序正在運行，但它背後的經紀商連線沒有建立。執行 `canary status`。`STARTING` 表示連線仍在建立：等幾秒再執行一次。`OFFLINE` 表示嘗試失敗，`Last attempt` 會給出以下三則訊息之一。

## `no IBKR listener found on 127.0.0.1 ports [4001 4002 7496 7497]` {#no-ibkr-listener-found-on-127001-ports-4001-4002-7496-7497}

四個標準通訊埠都沒有回應。

- 如果沒有 IBKR 應用程式在運行，請啟動一個。Canary 會自行重新連線。
- 如果 TWS 正在運行，請檢查 Global Configuration → API → Settings 下的 `Enable ActiveX and Socket Clients` 已開啟、登入已完成（雙重認證提示、日終對話框），以及 socket 通訊埠是標準通訊埠。
- 如果 IB Gateway 正在運行，它仍在登入，或者在監聽另一個通訊埠。
- 使用非標準通訊埠，或閘道在另一部機器時，請在 `~/.config/ibkr/config.toml` 的 `[gateway]` 下設定 `port` 或 `host`。Canary 只在設定中的主機上尋找，預設為 `127.0.0.1`。

## `accepts connections on 127.0.0.1:4001 and resets them before the API handshake` {#accepts-connections-on-1270014001-and-resets-them-before-the-api-handshake}

通訊埠是開啟的，但應用程式立即結束每個連線。訊息會指出是哪個應用程式。請檢查：

- 登入已完成：沒有待處理的雙重認證提示、每日重啟或「existing session」對話框；
- 應用程式視窗中沒有等待處理的連入連線提示；
- API 設定下的 Trusted IPs 包含 `127.0.0.1`，而且沒有設為拒絕；
- 如果是 TWS，`Enable ActiveX and Socket Clients` 已開啟；
- 作業系統的應用程式防火牆容許連入該應用程式（macOS：System Settings → Network → Firewall）。

## `not responding to TWS handshake within 12s` {#not-responding-to-tws-handshake-within-12s}

連線已建立，但 API 沒有回應。這幾乎總是因為 API socket 被停用：開啟 `Enable ActiveX and Socket Clients`，確保 Trusted IPs 包含 `127.0.0.1` 或留空，並完成登入。

`none of N discovered endpoint(s) completed TWS handshake` 表示有多個 IBKR 應用程式開着而全部沒有回應，通常是一個過時的 Gateway 視窗和一個剛登入的 TWS 並存。關閉你不需要的那個。

## `daemon socket did not appear within …` 或 `daemon pid N exited during startup` {#daemon-socket-did-not-appear-within--or-daemon-pid-n-exited-during-startup}

CLI 啟動了守護程序，但它沒有就緒。等待時間隨 Canary 資料庫的大小增加，因為守護程序在接受連線之前會檢查整個資料庫。

1. 閱讀守護程序日誌 `~/.local/state/ibkr/ibkr-daemon.log`。錯誤訊息也會引用它的最後一行。
2. 如果錯誤說某個守護程序 `holds` 鎖定檔 `but never opened the socket`，它已卡住。錯誤會印出要用的 `kill` 指令。
3. 如果所引用的日誌行以 `start:` 開頭，並提到 `daemon authority`、`daemon.db` 或預覽金鑰，表示啟動時的完整性檢查失敗，守護程序是刻意保持停止的。請按[從失敗的啟動檢查中復原](../internals/storage.md#recover-from-a-failed-startup-check)處理。

## 守護程序在啟動時因設定錯誤而停止 {#the-daemon-stops-at-start-with-a-config-error}

訊息包含 `The [gateway] pins and [trading].mode decide which broker account Canary acts on`。Canary 讀不到某個 `[gateway]` 固定值（`host`、`port`、`account`、`client_id`、`tls`）或 `[trading].mode`，或者這些區段中有它不認識的鍵。訊息會指出該鍵和行號。修正 `~/.config/ibkr/config.toml`，然後執行 `canary restart`。

檔案其他部分的錯誤不會令守護程序停止。該部分會以 Canary 的預設值運行，`canary status` 的 `Services` 行顯示 `config:degraded`。當 `[trading]`、`[auto_trade]` 或 `[rulebook]` 以預設值運行時，預先授權的保護訂單會暫停；讀取和你自己落的訂單照常。修正檔案，然後執行 `canary restart`。

## 第二個守護程序無法啟動 {#a-second-daemon-will-not-start}

這是刻意的設計：每個 socket 只運行一個守護程序，第二個會以 `Another daemon is already running` 退出。要取代運行中的守護程序，請用 `canary restart`。

## `daemon authoritative storage reported lost_write; broker writes are blocked` {#daemon-authoritative-storage-reported-lost-write-broker-writes-are-blocked}

Canary 發現資料庫與它剛儲存的內容不再相符（`lost_write`），或者有另一個程式打開了資料庫（`outside_opener`）。它會停止發出訂單，直至重啟為止。讀取仍然正常，`canary status` 顯示 `ATTENTION`。

1. 已在經紀商的訂單會留在那裏。期間請在 TWS 或其他 IBKR 應用程式中更改或取消。
2. 關閉任何打開了 `daemon.db` 的其他程式，例如資料庫瀏覽器或腳本。
3. Canary 會把資料庫檔案複製到 `~/.local/state/ibkr/` 內 `damaged/` 下的一個資料夾。請等到守護程序日誌列出該資料夾；在此之前重啟會失去這份副本。
4. 執行 `canary restart`，然後 `canary status`。

這份副本包含你的帳戶資料。用完後請刪除。

## 另一個程式開啟 `daemon.db` 時出現 `database is locked` {#database-is-locked-when-another-program-opens-daemondb}

這是預期行為：守護程序運行時獨佔 `daemon.db`。要讀取 Canary 的資料，請使用帶 `--json` 的 `canary` 指令，或先以 `canary stop --daemon` 停止守護程序。之後請執行 `canary restart`：其他指令不會啟動你已停止的守護程序。

## `CLI version X does not match daemon version Y`，或 `bad_request` 連同 `unknown field` {#cli-version-x-does-not-match-daemon-version-y-or-bad-request-with-unknown-field}

你安裝了新的二進位檔，但較舊的守護程序或 MCP 外掛程式仍在運行。執行 `canary restart`，並把外掛程式更新到同一版本。如果 `unknown field` 錯誤來自你自己的腳本，訊息會指出要修正的欄位。

## 報價顯示 `delayed`、`frozen` 或 `delayed-frozen` {#quotes-say-delayed-frozen-or-delayed-frozen}

這通常是正確的。你的 IBKR 市場數據訂閱涵蓋該代號時，數據才是即時的。

| 值 | 意思 |
| --- | --- |
| `live` | 即時；你的訂閱涵蓋該代號。 |
| `delayed` | 延遲報價，因為帳戶沒有訂閱該代號。 |
| `frozen` | 市場已收市；這是最後記錄的報價。 |
| `delayed-frozen` | 市場已收市而且沒有訂閱；這是上一個收市價。 |

如果你預期 `live` 卻見到 `delayed`，請在 IBKR Client Portal 加入市場數據訂閱。

## 持有的名稱在隔夜閘道重設後停止更新 {#a-held-name-stopped-updating-after-an-overnight-gateway-reset}

在 IBKR 的每晚重設期間，閘道可能對每個代號都回答「no security definition」，Canary 之後便不再查詢它在這段時間內試過的名稱。執行 `canary restart` 即可清除。

## 市場廣度或 Gamma 顯示 `cold` 或 `computing` {#breadth-or-gamma-reads-cold-or-computing}

兩者都是狀態，不是故障。`canary status --json` 和簡報顯示該狀態，如屬故障則顯示原因。

- 標普 500 市場廣度在新安裝時需要超過一小時建立，因為 IBKR 限制索取成分股歷史數據的速度。一個讀數是某一個交易日的收市情況；有較新的交易日完成後，簡報會把它標為過時。
- Gamma 只在美國期權的正常交易時段更新，所以在時段以外可能保持 cold。如果你的帳戶沒有 SPX 或 SPY 的即時訂閱，結果會標為 `15m delayed`。

## Claude Desktop 沒有列出工具 {#claude-desktop-does-not-list-the-tools}

1. 完全退出 Claude Desktop 再重新打開。只關閉視窗並不足夠。
2. 執行 `canary setup claude-desktop`。它會先備份現有設定，然後把 Canary 的項目寫入 `~/Library/Application Support/Claude/claude_desktop_config.json`。遇到不是有效 JSON 的檔案，它會拒絕寫入並印出路徑。
3. 閱讀 Claude Desktop 自己的日誌 `~/Library/Logs/Claude/mcp-server-canary.log`。

`canary.mcpb` 安裝自帶二進位檔，`canary update` 不會更動它；見[更新](updating.md)。其他主機見[連接 MCP 主機](hosts.md)。

## 以 `canary feedback` 回報錯誤 {#report-a-bug-with-canary-feedback}

```sh
canary feedback --surface cli --error "the message you saw"
```

`--surface` 可以是 `cli`、`mcp`、`app` 或 `install`。這個指令印出一份簡短的診斷報告和一條連結，連結會打開 GitHub 的錯誤回報表格並填好報告。在你提交表格之前，不會傳送任何東西。報告包含 Canary 的版本、你的作業系統、閘道和數據健康狀態，以及你的錯誤文字，當中的帳戶 ID、結餘、持倉、訂單編號、主機名稱、使用者名稱和主目錄路徑都已被替換。以 ``run `canary feedback` `` 結尾的錯誤是 Canary 的缺陷，而不是設定問題。私人或涉及經紀商敏感資料的內容，請改為[以電郵](https://osauer.dev/canary/feedback/#private)傳送。

## 日誌和本機檔案在哪裏 {#where-the-logs-and-local-files-are}

| 路徑 | 內容 |
| --- | --- |
| `~/.local/state/ibkr/ibkr-daemon.log` | 守護程序日誌：連線嘗試、重新連線、錯誤 |
| `~/Library/Logs/Claude/mcp-server-canary.log` | Claude Desktop 對它所啟動的 MCP 伺服器的記錄 |
| `~/.config/ibkr/config.toml` | 選用的設定，包括 `[gateway]` 固定值 |

日誌可能包含帳戶資料。分享之前請先閱讀 [SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md)。
