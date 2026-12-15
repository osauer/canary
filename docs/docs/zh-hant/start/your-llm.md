---
translation-of: docs/docs/start/your-llm.md
source-revision: 7f6e3a9cb515fa05abbfc69d58b04dbb4d4a007a
nav-title: 接入你慣用的 AI
summary: 把盈透證券帳戶接入 Claude、Cursor 或其他 MCP 主機，在對話中直接查詢持倉和風險。
description: 如何把盈透證券（Interactive Brokers）帳戶接入你慣用的大型語言模型：Claude Desktop、Claude Code、Cursor、Zed 或其他 MCP 主機，帳戶資料會去哪裏，以及可以問甚麼。
---

# 把盈透證券帳戶接入你慣用的 AI {#connect-your-interactive-brokers-account-to-the-llm-you-already-use}

更新：2026-12-15 21:55 CET

讀完本頁，你可以在慣用的 AI 助理裏直接問自己的持倉。Canary 本身沒有模型。它在你的電腦上運行一個小型 MCP 伺服器，同一部電腦上的任何 MCP 主機都可以啟動它，用的是主機所設定的模型。

## 你需要甚麼 {#what-you-need}

- 已安裝 Canary，並已連接閘道：[安裝與首次運行](install.md)。
- 同一部電腦上有一個支援 stdio MCP 的桌面或終端機應用程式。瀏覽器分頁裏的對話無法啟動本機伺服器。

## Claude Desktop 和 Claude Code {#claude-desktop-and-claude-code}

**Claude Desktop。** 用 Claude Desktop 打開 [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb)。[Claude Desktop 安裝頁](../../claude-desktop-interactive-brokers/index.html)列出每個步驟。

**Claude Code。** 外掛程式不包含 `canary` 二進位檔，所以也要安裝它。

```sh
claude plugin marketplace add osauer/canary
claude plugin install canary@canary
```

你所在的地區未必可以使用 Claude：2026 年 11 月，Anthropic 的[支援地區列表](https://www.anthropic.com/supported-countries)並未包括香港、澳門或中國內地。CLI 和已配對的應用程式不需要 Claude，其他 MCP 主機也可以配合另一個模型使用同一套工具。

## Cursor、Continue、Zed 及其他主機 {#cursor-continue-zed-and-other-hosts}

把以下項目加入主機的 MCP 設定，然後退出並重新打開主機：

```json
{
  "mcpServers": {
    "canary": {
      "command": "/ABSOLUTE/PATH/TO/canary",
      "args": ["mcp"]
    }
  }
}
```

`which canary` 會顯示路徑。路徑必須是絕對路徑，因為主機不會搜尋你的 `PATH`。設定檔的位置和外層的鍵名因主機而異。其餘內容見[連接 MCP 主機](hosts.md)，包括如何分辨主機問題和閘道問題。

## 你的帳戶資料會去哪裏 {#where-your-account-data-goes}

Canary 不用註冊，也不傳送遙測資料。工具的結果會交給主機及其所用的模型，所以如果用雲端模型，你的持倉和結餘會按該供應商的條款傳送給對方。模型在你自己的電腦上運行，就沒有模型供應商收到這些資料；仍請查看主機本身會傳送甚麼。Canary 亦會按股票代號向 Nasdaq 查詢業績日期，對方可由此推斷你持有該股。[私隱說明](https://github.com/osauer/canary/blob/main/PRIVACY.md)列出所有連線。

## 可以問甚麼 {#what-to-ask}

- 「今天有甚麼需要我留意？」Canary 會以每日簡報回答，並指出任何過時或缺失的數據。
- 「我哪些持倉超出了限額？」這會讀取規則手冊；如果限額仍是未經你審閱的 Canary 預設值，也會說明。
- 「按相關資產計，我的風險敞口是多少？」
- 「港股現在開市嗎？午市幾點開？」
- 「過去一年，我的交易之後價格怎樣走？」這需要先設定[經紀商報表](reporting.md)。它只描述過去，不作預測。

## 訂單 {#orders}

在任何版本中，MCP 工具都不能發出訂單。它們只會讀取，例外的只有 `canary_reporting_setup`（在你的瀏覽器開啟結單設定頁面）和兩個預備訂單的工具：`canary_staging_order` 會在 TWS 預備一張股票、ETF 或單一期權合約的限價單，在你按下 Transmit 之前一直留在那裏；`canary_staging` 則用來開啟或關閉這項預備功能。[AI 代理交易](agentic-trading.md)說明代理可以做甚麼，以及訂單如何發出。
