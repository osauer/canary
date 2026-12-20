---
translation-of: docs/docs/start/install.md
source-revision: 98176b9742656dd6e3c3ca117a84b67122d9c9ed
nav-title: 安裝與首次運行
summary: 先決條件、各種安裝方式，以及證明閘道可達的第一批指令。
description: 把 Canary 接上盈透證券（Interactive Brokers）帳戶：連線前必須運行甚麼、在 macOS 或 Linux 上選擇哪種安裝方式、如何解讀狀態健康檢查，以及二進位檔、設定、狀態和日誌寫到哪裏。
---

# 安裝與首次運行 {#install-and-first-run}

更新：2026-12-17 09:00 CET

讀完本頁，Canary 已安裝妥當，並連上你自己的 IB Gateway 或 TWS 工作階段，你也看得懂 `canary status`。`canary` 是一個二進位檔：終端機 CLI、供 AI 助理使用的本機 MCP 伺服器，以及保持經紀商連線的背景守護程序（daemon）。沒有任何部分是託管的。

## 開始之前 {#before-you-start}

- **IB Gateway 10.37 或更新版本，或 TWS，已運行並登入。** 模擬帳戶和真實帳戶都可以。
- **已在該應用程式中啟用 API socket 存取**，位置在 Global Configuration → API → Settings。沒有啟用的話，通訊埠會接受連線，但永遠不會回應。
- **一個 IBKR Pro 帳戶。** IBKR Lite 沒有 TWS API 存取。帳戶由哪個 IBKR 實體持有並無影響；[香港及新加坡帳戶](ibkr-hong-kong-singapore.md)說明基礎貨幣和交易所日曆。
- **macOS 或 Linux，arm64 或 amd64。** 沒有 Windows 版本；在 Windows 上請於 WSL 內按 Linux 的方式安裝。
- **與閘道同一部機器。** Canary 只在本機尋找閘道。閘道在另一部機器的話，請在 `~/.config/ibkr/config.toml` 設定 `[gateway].host`。

## 選擇安裝方式 {#pick-an-install-path}

| 方式 | 做法 | 適用情況 |
| --- | --- | --- |
| Claude Desktop 套件 | 以 Claude Desktop 開啟 [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb) | Claude Desktop 是你唯一的主機。套件自帶二進位檔；[Claude Desktop 安裝頁面](../../claude-desktop-interactive-brokers/index.html)列出每個步驟。 |
| Shell 安裝程式 | `curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh \| sh` | 你想要一個經 GPG 核對、放在 `~/.local/bin` 的二進位檔，供終端機和每個 MCP 主機共用。 |
| Homebrew | `brew install osauer/tap/canary` | 你用 Homebrew 管理 macOS 或 Linux 的 CLI 二進位檔。它安裝標準版本的二進位檔（絕不會是 `canary-trading`），並以 SHA-256 核對。 |
| npx（MCP 主機） | `npx -y @osauer/canary-mcp` | 你以 Node 20 或更新版本直接設定一個 stdio MCP 主機。它下載標準版本的二進位檔（絕不會是 `canary-trading`），以 Ed25519 核對後存入快取，適用於 macOS、Linux 及 WSL。 |
| 發行版 tarball | 從[最新發行版](https://github.com/osauer/canary/releases/latest)下載 `canary-vX.Y.Z-<os>-<arch>.tar.gz`，並對照 `SHA256SUMS` 核對 | 你手動核對下載檔案。 |
| 從 Go 原始碼構建 | `go install github.com/osauer/canary/v4/cmd/canary@latest` | 你想從原始碼構建 CLI。它未經簽署，也不能落單。 |

Shell 安裝程式需要 `gpg`。它下載發行版及其簽署，以指紋為 `D98426D48FED85EFA33904694D922A4F922B7D7D` 的發行金鑰核對簽署，再核對 SHA-256 校驗碼，任何一項不符即停止。它安裝到 `~/.local/bin`，或你設定的 `CANARY_INSTALL_DIR`，並在 shell 的 `PATH` 缺少該目錄時加上。完成後請開一個新的終端機。

想先閱讀安裝程式再執行：

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh -o install.sh
less install.sh
sh install.sh
```

`canary --help` 顯示你已安裝的版本有哪些指令。

## 檢查是否成功：`canary status` {#check-it-worked-canary-status}

```sh
canary status
```

不需要設定檔。Canary 在本機嘗試通訊埠 `4001`（Gateway 真實）、`4002`（Gateway 模擬）、`7496`（TWS 真實）和 `7497`（TWS 模擬），按此次序採用第一個有回應的，從閘道讀取帳戶，並以 API 客戶端 `15` 連線。健康的安裝會印出類似以下的內容，數值均為虛構：

```text
Canary  READY
Trading        disabled

Broker
  Session        DU0000000 (PAPER) via 127.0.0.1:4002, client 15
  Market data    Live
  Gateway setup  as expected · read 09:02

Trading
  Executions     other-client fills not yet observed · required TWS Master API
                 client ID: 15

Canary
  Version        v3.42.0, up 30m42s
  Services       all 3 ready
  Data health    12 of 12 sources current
```

- **第一行。** `READY`、`STARTING`、`ATTENTION` 或 `OFFLINE`。不是 `READY` 時，下方的 `Reason` 行會指出原因，[故障排除](troubleshooting.md)解釋每一則訊息。閘道未連上時，指令以 1 結束。
- **Trading。** `disabled` 是預設值：Canary 讀取你的帳戶，不會落任何訂單。只有在你安裝交易版本並設定 `[trading].mode` 之後才會改變；見[設有關卡的訂單與交易版本](../operate/orders.md)。
- **Session。** 帳戶、它是模擬還是真實帳戶，以及通訊埠。請確認這是你想用的帳戶。
- **Gateway setup。** `as expected`，或者每項 Canary 需要你更改的 TWS 或 Gateway 設定各一句。Canary 從不自行更改設定。
- **Executions。** TWS 只會把你手動輸入的訂單及其成交回報給它的主 API 客戶端。在你把 Global Configuration → API → Settings → Master API client ID 設為 Canary 的客戶端 ID 之前，Canary 的成交報告會漏掉這些成交。見到第一筆這類成交後，這一行會顯示 `all clients (proven HH:MM)`。
- **Market access。** 當 IBKR 因你的帳戶沒有訂閱而拒絕提供數據（IBKR 代碼 354）時出現，並列出代號。訂閱在 IBKR Client Portal 管理。
- **Broker statements。** 全新安裝且尚未設定 IBKR Flex 報表前，`canary status` 會顯示 `Broker statements: Not set up · run canary setup reporting`。即時帳戶、持倉、市況階段、壓力測試及規則手冊檢查無需此設定亦可運作；完成[設定經紀商報表](reporting.md)後，即可啟用結單表現、對帳、Canary Edge、匯率貢獻及經紀商現金利率。

`canary status --details` 會加上經紀商的 API 設定，並說明通訊埠是 `discovered`（探測所得）還是在設定中 `pinned`（固定）。`canary status --json` 為腳本提供同一個判斷。

## 第一個小時會見到甚麼 {#what-to-expect-in-the-first-hour}

- **守護程序會自行啟動。** 第一個需要經紀商的指令會啟動它，一個守護程序同時服務 CLI 和每個 MCP 主機。沒有客戶端、也沒有背景工作達 15 分鐘後，它會退出；`[daemon].idle_timeout` 可更改這個時間。
- **在 macOS 上，守護程序由 launchd 管理。** 第一次 `canary restart` 或 `canary update` 之後便是如此，所以啟動它的應用程式退出後它仍然運行，崩潰後也會重新啟動。它會在「系統設定」中顯示為背景項目（`com.osauer.canary-daemon`），並在登入時啟動。`canary stop` 仍然可以停止它，而且在你執行 `canary restart` 之前它會保持停止。要移除 launchd 項目，先執行 `canary stop`，再執行 `canary daemon --remove-agent`。
- **標普 500 市場廣度首次建立需要超過一小時。** Canary 以每隻成分股的日線計算，而 IBKR 限制索取這些數據的速度。在此之前 `canary status` 顯示 `breadth:computing`。這並非故障，其後的更新很快。

## 檔案放在哪裏 {#where-things-land}

| 路徑 | 內容 |
| --- | --- |
| `~/.local/bin/canary` | 二進位檔 |
| `~/.config/ibkr/config.toml` | 選用的設定；預設不存在。每個鍵都列於[設定參考](../reference/config.md) |
| `~/.config/ibkr/policies/` | 你的政策檔案。Canary 以自己的預設值寫入，每個檔案開頭都是 `Canary defaults, not yet reviewed`。更新從不取代它們。[交易政策](../understand/policy.md#policy-files-canary-writes-for-you)解釋每個檔案 |
| `~/.local/state/ibkr/daemon.db` | Canary 儲存的狀態 |
| `~/.local/state/ibkr/ibkr-daemon.log` | 守護程序日誌：有東西無法啟動時首先查看的地方 |

`XDG_CONFIG_HOME`、`XDG_STATE_HOME` 和 `XDG_CACHE_HOME` 會搬移這些目錄；[設定參考](../reference/config.md)列出搬移個別檔案的 `CANARY_*` 變數。

## 下一步 {#next}

1. [設定經紀商報表](reporting.md)：對帳、結單權益和 Canary Edge 都需要它。
2. [連接 MCP 主機](hosts.md)，在 AI 助理中使用 Canary。
3. [首次使用](first-session.md)帶你走一遍各個讀取指令。
4. [更新](updating.md)讓二進位檔保持最新。
5. 在假設 Canary 能向經紀商發出甚麼之前，請先閱讀[設有關卡的訂單與交易版本](../operate/orders.md)。
