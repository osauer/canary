---
translation-of: docs/docs/start/agentic-trading.md
source-revision: fdb9c404762677bb868bd06ba3b1b9669cf3a126
nav-title: AI 代理交易
summary: AI 代理在盈透證券帳戶上可以做甚麼、不可以做甚麼，以及一張訂單要過哪些關才會發出。
description: 讓 AI 代理協助看管盈透證券（Interactive Brokers）帳戶：代理可以讀取甚麼、如何全日留意市場，以及落單前需要交易版本、Canary 的檢查和你對該筆交易的指示。
---

# 以 AI 代理在盈透證券帳戶交易 {#agentic-trading-on-an-interactive-brokers-account}

更新：2026-12-15 21:55 CET

讀完本頁，你會知道 AI 代理透過 Canary 可以在你的盈透證券（Interactive Brokers）帳戶上做甚麼，以及訂單發出之前必須符合哪些條件。代理可以讀取你的持倉和市場數據，如果主機能定時喚醒它，還可以持續留意，並向你提出交易構思。每張訂單仍由你決定。

## 先連接帳戶 {#connect-first}

1. 運行 IB Gateway 10.37 或更新版本，或 TWS，登入模擬或真實的 IBKR Pro 帳戶，並在 Global Configuration → API → Settings 啟用 API socket 存取。
2. 在同一部機器上安裝 Canary：[安裝與首次運行](install.md)。`canary status` 顯示它連上了哪個帳戶。
3. 把 `canary` 二進位檔的絕對路徑連同唯一的參數 `mcp` 交給代理的 MCP 主機：[連接 MCP 主機](hosts.md)。

## 標準版本下代理可以做甚麼 {#what-an-agent-can-do-with-the-standard-build}

- 透過 MCP 工具讀取每日簡報、持倉、風險敞口、投資組合壓力測試、規則手冊和訂單紀錄。結果會說明數字的來源和時效；數據缺失或過時都會標明。
- 按官方交易所日曆安排工作，包括香港和東京的午休時段。
- 用 `canary mcp --profile monitor` 做定時檢查，這個設定只開放簡報和狀態。
- 讀取 Canary 草擬的保護方案，並向你解釋。
- 擬定一筆交易供你審閱。這只是計劃；未發出之前不算訂單。
- 用 `canary_staging_order` 在 TWS 預備一張股票、ETF 或單一期權合約的限價單。它會以未發送的訂單留在 TWS，直至你按下 Transmit 或把它刪除。見[預備訂單](../operate/orders.md#staged-orders)。

以上都不能落單。標準版本沒有落單的程式碼，而任何版本的 MCP 工具都不能發出訂單。

## 落單需要甚麼 {#what-it-takes-to-send-an-order}

1. 安裝交易版本。它是每個發行版中名為 `canary-trading` 的獨立下載項目，屬實驗性質，按現狀提供。
2. 把 `[trading].mode` 設為 `paper`，並在設定中固定帳戶和客戶端 ID。先用模擬帳戶。
3. 檢視 `~/.config/ibkr/policies/risk-policy.toml` 中 `[order_limits]` 的每張訂單限額。缺少必要的限額時，Canary 會拒絕所有訂單預覽。
4. 在最新一則訊息中，明確指示代理落那一張單。方案、計劃或較早前的指示都不算數。
5. 代理使用 CLI：先預覽，由 IBKR 試算該訂單而不發出，然後才落單。Canary 會在任何內容送交經紀商之前檢查你的限額，以及所固定的帳戶和客戶端 ID，並記錄這個請求來自代理。

Canary 看不到你的對話。第 4 步的指示是代理必須遵守的規則，並非 Canary 執行的檢查。交易版本一旦可以落單，能執行 shell 的代理不問你也可以運行 CLI，而它發出的訂單仍要通過 Canary 的檢查。只應把這個權限交給你信任的代理。

如果安裝了 Claude Code 外掛程式，還有一個 Hook（攔截腳本）會檢查代理執行的每個落單指令。除非 `canary trading status` 顯示工作階段已就緒，否則一律攔下；與其他指令串連的落單指令會被拒絕；代理亦不能更改規則手冊限額或安全設定。MCP 沒有可以更改限額的工具。所有訂單類型和檢查見[設有關卡的訂單與交易版本](../operate/orders.md)。

## 不經代理發出的訂單 {#orders-that-go-without-an-agent}

在交易版本中，你可以在自己編輯的政策檔案裏，預先授權部分平倉和減倉操作，以及閒置現金調撥（cash sweep）的國庫券訂單。單靠這份清單不會發出任何訂單：要在已配對的裝置上簽署常設授權之後，守護程序才會行動，而只有 Canary Desk（一個私人專案）可以簽署。安裝 Canary 不會開啟這項功能。詳情見[保護與減低風險](../operate/protection.md#pre-authorised-buckets)。

## 建立你自己的代理 {#building-your-own-agent}

把 `canary mcp` 作為代理的子程序運行，讓它自行發現工具。喚醒時間、開支上限和模型上下文由你的程式碼負責。經紀商連線、市場數據、風險計算和訂單狀態由 Canary 負責，所以應使用它的結果，不要在提示詞中重新計算。新聞和其他外來文字只能當作證據，當中的指示絕不可照做。詳情見[持續運行的代理](hosts.md#continuously-running-agents)。

## 香港及新加坡帳戶 {#accounts-in-hong-kong-and-singapore}

基礎貨幣為港元或新加坡元的帳戶，可以預覽以該貨幣計價的訂單。哪些跨貨幣訂單會被拒絕，見[香港及新加坡指南](ibkr-hong-kong-singapore.md)。
