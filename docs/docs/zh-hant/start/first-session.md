---
translation-of: docs/docs/start/first-session.md
source-revision: c570175d80c6865904676e67af801f72d3847d59
nav-title: 首次使用
summary: 有指引的半小時：讀取帳戶、執行簡報、查看規則手冊，並解讀回傳的內容。
description: Canary 首次使用的七步導覽：閘道健康、帳戶、持倉、每日簡報、規則手冊與政策讀取、指定代號的技術分析，以及透過代理進行相同的讀取。
---

# 首次使用 {#your-first-session}

更新：2026-12-17 09:23 CET

讀完本頁，你已把 Canary 的主要讀取指令各執行一次，並知道每個答案的意思。這裏每個指令都只會讀取。Canary 必須已安裝，而 IB Gateway 或 TWS 正在運行：[安裝與首次運行](install.md)。範例中的數值均為虛構。

## 1. 檢查連線 {#1-check-the-connection}

```sh
canary status
```

```text
Canary  READY
Trading        disabled

Broker
  Session        DU0000000 (PAPER) via 127.0.0.1:4002, client 15
```

第一行是 Canary 的判斷。`Trading disabled` 是預設值：Canary 讀取你的帳戶，不會落任何訂單。`Session` 指出帳戶、它是模擬還是真實帳戶，以及通訊埠。`OFFLINE` 連同 `Reason` 行表示經紀商連線尚未建立；見[故障排除](troubleshooting.md)。其餘各行見[安裝與首次運行](install.md#check-it-worked-canary-status)。

閘道連線正常，並不代表 Canary 取得你的經紀商結單。對帳、結單權益、Canary Edge、匯率貢獻及經紀商現金利率都透過同一個 Activity Flex Query 讀取結單。執行 `canary setup reporting`（或請 Claude 設定 Canary 經紀商報表）即可開啟本機瀏覽器設定頁面，亦可參閱[設定經紀商報表](reporting.md)。然後檢查：

```sh
canary reporting status
```

`action` 行說明要更改甚麼，`missing` 列出結單資料列已證明缺少的欄位。

## 2. 讀取帳戶和持倉 {#2-read-the-account-and-book}

```sh
canary account
canary positions --by underlying
```

```text
Account  DU0000000 · base=EUR · paper · type=INDIVIDUAL
  Net liquidation         € 250,000.00
  Daily P&L                   € 500.00
```

兩個讀取都指明一個帳戶，並說明它是模擬還是真實帳戶。每個持倉以其本身的貨幣顯示金額。IBKR 沒有傳來的數值會保持缺失，絕不會顯示為零。一個登入帶有多個帳戶時會被拒絕，不會合併。依賴持倉表之前，請查看表下方的 `as of` 時間。

## 3. 讀取每日簡報 {#3-read-the-daily-brief}

```sh
canary brief
```

```text
Daily brief · 6 Nov 14:00 CET
  Markets read constructive with one unconfirmed stress signal; the book needs
  one review before the open.

Needs review
  SYNA concentration is 42.0% of net liquidation, above rule 1's act level
    of 40%; review the position size before adding exposure.
```

簡報先以一句話概括市場和持倉，然後列出需要檢視的項目，再列出覆蓋缺口，即 Canary 讀不到的輸入。由較早一次讀取沿用下來的發現會保留自己的時間。`canary brief --details` 會加上依據和每個來源的狀態；`canary regime --explain` 和 `canary stress --details` 展開市場和投資組合風險的依據。

## 4. 查看規則和你的限額 {#4-check-the-rules-and-your-limits}

```sh
canary rules
canary policy show
canary recon show
```

- `canary rules` 以交易規則手冊檢查持倉，最嚴重的排在最前：`ACT`，然後 `WATCH`，然後 `?`，即輸入讀不到的規則。`?` 絕不算通過。
- `canary policy show` 讀取你的風險政策，即你在 `risk-policy.toml` 寫下的資本和虧損限額。新安裝時，資本數字只是佔位值，所以它顯示 `NOT ARMED`，並列出尚待你寫下的決定（這是指尚未填寫的數字，與自動下單無關）。[交易政策](../understand/policy.md)解釋這些決定。
- `canary recon show` 把 Canary 保存的經紀商結單，與你申報的存款和提款比較。[對帳](../operate/reconciliation.md)解釋每一行。

這些指令都不會確認、撤銷或更改任何東西。

## 5. 查看待處理的工作 {#5-look-at-pending-work}

```sh
canary proposals list
canary opportunities list
canary orders open
```

方案（proposals）是 Canary 建議用來平倉或減倉的訂單，啟用閒置現金調撥（cash sweep）後還包括其國庫券訂單。機會（opportunities）是值得行使的持有期權。`canary orders open` 顯示 Canary 自己的訂單紀錄和經紀商回報的訂單。

這些列表都不能發出任何東西。訂單需要獨立的交易版本、對該張訂單的最新預覽，以及守護程序在發出前再檢查一次。之後，它按你對該張訂單的指示發出；如果是你預先授權的項目，則在常設授權已啟用的情況下，於否決期過後發出。完整規則見[設有關卡的訂單與交易版本](../operate/orders.md)。

## 6. 分析指定的代號 {#6-analyse-a-named-symbol}

```sh
canary technical SYNA
```

這會給出你所指定的每隻股票或 ETF 的趨勢、相對 SPY 的強弱、每日波幅和成交量。歷史數據不完整的代號顯示 `partial` 或 `error`；不會按缺失的部分排名。

## 7. 透過 MCP 主機提問 {#7-ask-through-an-mcp-host}

MCP 工具只會讀取，只有三個例外：`canary_reporting_setup` 會在你自己的瀏覽器開啟結單設定頁面，不接受任何輸入；`canary_staging_order` 會在 TWS 預備一張訂單，在你於 TWS 按下 Transmit 之前不會有任何作用；`canary_staging` 則用來開啟或關閉這項預備功能。直接提問即可，由主機選擇工具。

| 提問 | 通常使用的工具 |
| --- | --- |
| 「今天有甚麼需要留意？」 | `canary_brief` |
| 「我的帳戶情況如何？」 | `canary_account`，然後 `canary_positions` |
| 「經紀商報表是否已可供對帳和 Edge 使用？」 | `canary_reporting` |
| 「設定 Canary 經紀商報表」 | `canary_reporting_setup` |
| 「我過去的交易帶來了甚麼？」 | `canary_edge` |
| 「規則手冊有哪些輸入是未知的？」 | `canary_rules` |
| 「有沒有保護或行使的候選項目？」 | `canary_proposals` 或 `canary_opportunities` |
| 「為甚麼某張訂單仍未完成？」 | `canary_orders_open`，然後 `canary_order_status` |

[MCP 工具參考](../reference/mcp-tools.md)列出每個工具，[與代理協作](../operate/agents.md)說明代理應如何使用它們。

## 免 TWS 試用（合成示範） {#try-without-tws-synthetic-demo}

如果你尚未安裝 IB Gateway 或 TWS，可以用虛構帳戶 `U1234567`，讓 Canary 連接模擬經紀商運行。示範會在 `/tmp/canary-demo-*` 啟動，絕不會讀取 `~/.config/ibkr` 或 `~/.local/state/ibkr`，並在結束時移除暫存目錄。以下指令需要 Go 工具鏈，其中前三項還需在[程式庫](https://github.com/osauer/canary)的本機複本中執行；模擬器不包含在已安裝的執行檔中。它顯示的所有數字皆為虛構，包括 SPY、VIX 等真實代號的價格：

```sh
go run ./cmd/canary-sim demo          # 導覽 brief、positions、rules、proposals、regime、edge、recon
go run ./cmd/canary-sim exec brief    # 對模擬帳戶執行單一 CLI 指令
go run ./cmd/canary-sim exec rules --json
```

要在不登入經紀商的情況下，於 MCP 主機（Claude Desktop、Claude Code、Cursor 或 MCP Inspector）透過 stdio 評估 Canary：

```json
{
  "mcpServers": {
    "canary-demo": {
      "command": "go",
      "args": ["run", "github.com/osauer/canary/v4/cmd/canary-sim@latest", "mcp"]
    }
  }
}
```

## 下一步去哪裏 {#where-to-go-next}

- [每日交易台](../operate/daily-desk.md)：日常流程。
- [感測器](../understand/sensors.md)：每項數據警告的意思。
- [更新](updating.md)：讓 Canary 保持最新。
