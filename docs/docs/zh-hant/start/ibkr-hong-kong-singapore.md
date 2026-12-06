---
translation-of: docs/docs/start/ibkr-hong-kong-singapore.md
source-revision: 46a47a1e4b0fb7985fae8f09d708c6c797ffdfdf
nav-title: 香港及新加坡帳戶
summary: 相同的閘道步驟、以港元、新加坡元或日圓計的基礎貨幣、亞洲交易所日曆，以及何時執行簡報。
description: 盈透證券（Interactive Brokers）帳戶設於香港、新加坡、日本或澳洲，持有港股或其他亞洲股票時有何不同：IB Gateway 步驟完全相同、港元、新加坡元與日圓數字如何顯示、港交所、新交所、東京、ASX 與滬深港通的日曆，以及亞洲早上的簡報時段。
---

# 以盈透證券（Interactive Brokers）香港或新加坡帳戶使用 Canary {#canary-with-an-interactive-brokers-hong-kong-or-singapore-account}

更新：2026-12-06 09:58 CET

讀完本頁，你可以透過 Canary 讀取和買賣 SEHK 及 SGX 的股票，並知道帳戶的基礎貨幣是港元、新加坡元或日圓時有甚麼不同。安裝並無分別：不論帳戶由哪個 IBKR 實體持有，API、通訊埠和客戶端 ID 都相同，所以請按[安裝與首次運行](install.md)進行。

香港、新加坡和東京上市證券的市場數據，只有在你的帳戶訂閱了該交易所時才是即時的。否則 Canary 顯示經紀商的延遲數據，並加以標示；見[市場數據](../understand/market-data.md)。

## 基礎貨幣 {#base-currency}

每個帳戶數字都以 IBKR 所報的帳戶基礎貨幣顯示，每個持倉行則帶有自己的貨幣。以下數字均為虛構。

```text
Account  DU0000000 · base=HKD · paper
  Net liquidation         HKD 1,842,310.55

  700
  Stock                      100 sh  HKD 352.60  HKD 401.80  +HKD 380.00 (+0.95%)     HKD 40,180.00   HKD 4,920.00
  D05
  Stock                     1000 sh   SGD 41.10   SGD 43.75  -SGD 250.00 (-0.57%)    SGD 43,750.00   SGD 2,650.00
```

IBKR 的代號會省去港股代號開頭的零，所以 00700（0700.HK）顯示為 `700`。日圓不顯示小數單位。配對應用程式按你裝置的地區設定顯示金額，所以同一個數字在那裏可能顯示為 `HK$1,842,310.55`。其他貨幣的數值按經紀商所報的匯率換算。

## 查詢港股或新加坡股票 {#looking-up-a-hong-kong-or-singapore-share}

請指明市場。除非你的帳戶已持有該股票，否則 Canary 把不帶市場的代號當作美股，所以 `canary technical 700` 會查詢一隻叫 700 的美股，而同時也是美股代號的編號會回傳那間美國公司。

```sh
canary technical 700,5,1299,9988 --market hk
canary technical D05,Z74,ES3 --market sg
canary market --symbol 700 --exchange SEHK --currency HKD --range 1M
canary market --symbol D05 --exchange SGX --currency SGD --range 1M
```

`canary market` 需要寫明交易所和貨幣。IBKR 的自動路由 SMART 拒絕了測試過的每一隻 SEHK 和 SGX 上市證券，所以 `--exchange SMART` 會以 `no security definition` 失敗。東京、悉尼和歐洲的上市證券可以透過 SMART 讀取。

除非你設定 `--benchmark`，否則相對強弱是把股票以其本身貨幣計的回報，與 SPY 以美元計的回報比較，所以匯率變動也包含在數字之內。

## 訂單 {#orders}

- SEHK 或 SGX 股票的訂單會直接送往所屬交易所。預覽會列明交易所，並按該市場的交易時間判斷，包括午休。
- 這些訂單以普通限價單發出。IBKR 的 Adaptive 演算法只在 SMART 上運行，要求使用它會被拒絕並說明原因。
- 如果 IBKR 列明某股票的每手股數，增持股票必須是整手。較小或不成整手的數量會被擱置，並列出每手股數。
- 其餘事項，例如價位，由 IBKR 在回覆預覽時決定。確認之前請先閱讀該回覆。
- 跨貨幣訂單會以 IDEALPRO（IBKR 的外匯市場）的即時報價，對照你的每張訂單限額檢查。IBKR 沒有港元或新加坡元兌紐西蘭元或瑞士法郎的貨幣對，也沒有新加坡元兌加元的貨幣對，所以需要這些貨幣對的訂單會被拒絕，預覽會說明原因。
- Canary 不會替你兌換港元或新加坡元。[現金](../operate/cash.md)中的貨幣兌換涵蓋其他貨幣。

## 交易所日曆 {#exchange-calendars}

```sh
canary calendar --market hk --days 5
canary calendar --market sg --date 2026-02-16
```

| `--market` | 交易所 | 當地交易時段 |
| --- | --- | --- |
| `hk` | 香港現貨股票 | 09:30–12:00、13:00–16:00 |
| `sg` | 新加坡證券 | 09:00–12:00、13:00–17:00 |
| `jp` | 東京現貨股票 | 09:00–11:30、12:30–15:30 |
| `au` | ASX 現貨股票 | 10:00–16:00 |
| `cn` | 中國內地 A 股 | 09:30–11:30、13:00–15:00 |

日曆包含半日市和假期。日曆最後涵蓋日之後的日期顯示 `unknown`，絕不會按星期幾猜測。[市場日曆](../understand/concepts.md#market-calendars)列出每個日曆的終止日期。自 2024 年 9 月 23 日起，香港在颱風和暴雨警告下照常交易，所以這些日子顯示為正常交易日。A 股經滬深港通到達 IBKR 帳戶，只在香港和內地同時開市的日子交易；臨近假期時請查看港交所的滬深港通日曆。

## 亞洲早上的簡報 {#the-brief-at-an-asian-morning}

在你的交易所開市前約十五分鐘執行 `canary brief`。它的交易時段行跟隨佔你股票和期權市值最大的交易所，所以持有 SEHK 和 SGX 股票的帳戶在香港早上會顯示 `session ok hk_hkex · regular`。

那個時候，美國交易時段在數小時前剛結束。市況判讀、標普 500 市場廣度和 SPX 莊家 Gamma 描述的是剛收市的美國市場，而非你的交易所。需要業績日期的規則，遇上業績資料供應商沒有涵蓋的上市證券時顯示 `unknown`，絕不會是 `pass`。投資組合壓力測試、集中度、保護覆蓋，以及規則手冊中的規模和風險敞口規則，適用於任何上市證券，並以你的基礎貨幣計算。

閘道斷線只在交易時間內才算作警告。預設計入美國、Xetra、倫敦、東京和香港的交易時段，持有 SGX、ASX 或滬深港通的倉位會加入該市場的時段。要自行宣告：

```toml
[daemon]
log_markets = ["hk_hkex", "sg_sgx"]
```

## 結單與 AI 主機 {#statements-and-ai-hosts}

[設定經紀商報表](reporting.md)中的 Activity Flex Query 對每個 IBKR 實體都相同，其報表以你的基礎貨幣讀取。`canary mcp` 在這些帳戶上的運作方式相同：見[把帳戶接入你慣用的 AI](your-llm.md)（當中也說明哪些地區未有提供 Claude）和 [AI 代理交易](agentic-trading.md)。

如果某個字眼或數字在你的市場看來不對，請在 GitHub 開一個 issue，並列明交易所和基礎貨幣。
