# MiBot Lite

[简体中文](README.md) | [English](README.en.md) | **繁體中文** | [日本語](README.ja.md)

一個省記憶體的 Telegram UserBot：一個靜態 Go 執行檔，指令編譯在程式裡，狀態存成 JSON 檔案。

它是 [MiBox](https://github.com/MiCat-S/Mi-Box) 的輕量替身：帳號、工作階段、`config.json` 和指令名稱都一樣，
可以從 MiBox 直接切換過來，設定也能用一條指令搬走。拿掉的是外掛系統：沒有 JavaScript 執行環境，
沒有 SQLite，常駐記憶體不到 Node 版 MiBox 的一半。

| | MiBox（Node） | MiBot Lite |
|---|---|---|
| 常駐記憶體（RSS） | 約 125 MB | **約 30–50 MB** |
| 安裝體積 | node_modules，約 237 個套件 | **一個約 21 MB 的檔案** |
| 外掛執行環境 | V8 | 無 |
| 資料儲存 | better-sqlite3 | JSON 檔案 |
| 影像處理 | sharp（libvips） | 標準函式庫 + `golang.org/x/image` |
| 新增指令 | `.tpm install` | 改程式碼、重新編譯 |

記憶體是在同一台正式環境機器上實測的：剛連上約 30 MB，連續執行幾小時後約 50 MB，其中近 20 MB 是
執行檔本身映射進來的分頁。產生貼圖時臨時啟動的 ffmpeg 子行程不算在內（見[設計取捨](#設計取捨)）。

## 安裝

在伺服器上執行（Linux amd64 / arm64，systemd，root）：

```sh
bash <(curl -fsSL https://raw.githubusercontent.com/MiCat-S/mibot-lite/main/scripts/install.sh)
```

下載、校驗、登入、安裝成服務一步完成；重新執行就是升級，之後也可以在 Telegram 裡傳 `.update run`。
分步流程、設定項目和記憶體限額見 [INSTALL.md](INSTALL.md)（簡體中文）。

- **ffmpeg**：`.eatgif`、`.eat`、`.eat2`、`.t` 需要，`.yvlu` 引用影片時也需要；沒裝不影響其他指令。
  `apt install -y ffmpeg`。
- **從 MiBox 遷移**：ai、sum、whois、別名、前綴等設定可以直接搬過來：

  ```sh
  ./mibot-lite --import-mibox /root/mibot --root /root/mibot-lite
  ```

  同一個帳號可以在兩套程式之間來回切換，但**不能同時執行**：Telegram 會讓同一帳號的兩個連線互相擠掉。
- **重灌系統或換機器**：在 Telegram 裡傳 `.bf`，設定會備份到「儲存的訊息」；新機器在安裝腳本後面加上
  `--restore 備份檔`，原樣還原，不用重新登入。見 [INSTALL.md 第 10 節](INSTALL.md#10-备份与恢复重装系统换机器)。

## 指令

預設前綴是 `.`、`。` 和 `$`，可以用 `.prefix` 修改。每條指令的詳細用法請傳 `.help 指令`，
或在指令後面加上 `--help`。

「可借」一欄指的是能不能透過 [`.sudo` / `.sure`](#借用帳號sudo-和-sure) 借給別人使用：
✓ 是整條指令都能借；**部分**是只能借用查詢、使用的那部分，修改設定的子指令只限本人；空白是只限本人。

**執行與維護**

| 指令 | 作用 | 可借 |
|---|---|---|
| `.ping [網域\|IP]` | Telegram 或某個網站的延遲 | ✓ |
| `.status` | 執行狀態卡片（CPU、記憶體、磁碟、Swap） | ✓ |
| `.memory` | 行程記憶體 | ✓ |
| `.sysinfo` | 詳細系統資訊 | |
| `.service [服務名稱]` | systemd 服務的狀態、執行時間、記憶體與 CPU | |
| `.version` `.ver` | 版本資訊 | ✓ |
| `.help` `.h` | 指令列表或單條指令說明 | ✓ |
| `.update [check\|run\|rollback\|auto]` | 檢查、更新或回滾程式，預設每天自動更新 | |
| `.restart` | 重新啟動服務 | |
| `.log` | 匯出執行日誌（已去除敏感資訊） | |
| `.bf` | 備份設定到「儲存的訊息」 | |
| `.prefix` `.alias` | 修改指令前綴、為指令取別名 | |
| `.privacy` | 設定輸出裡 IP 位址的遮蔽方式 | |

**查詢與工具**

| 指令 | 作用 | 可借 |
|---|---|---|
| `.calc 算式` | 四則運算 | ✓ |
| `.rate 貨幣 [目標] [數量]` | 匯率與換算 | ✓ |
| `.tr [語言] 文字` | Google 翻譯，不用設定 | 部分 |
| `.gt [en] 文字` | AI 翻譯 | ✓ |
| `.whois 網域` | 網域註冊資訊，支援批次查詢 | 部分 |
| `.domain` | 免費網域續期提醒：記下到期日，到了可續期時每天提醒 | |
| `.ip [IP\|網域]` | IP 的位置與電信業者 | ✓ |
| `.dig 網域 [類型] [@伺服器]` | DNS 記錄，附 IP 位置與 AS | ✓ |
| `.bgp [dns] [IP\|前綴\|AS]` | IP、前綴或 AS 的 BGP 路由：起源、上游與反向解析 | ✓ |
| `.ddg 關鍵字` `.duckduckgo` | 網頁搜尋（DuckDuckGo，被擋時改用 Firecrawl） | ✓ |
| `.b64encode` `.b64decode` `.urlencode` `.urldecode` `.encode` | Base64、URL 編碼與解碼 | ✓ |
| `.subinfo [txt] 訂閱連結` `.cha` | 訂閱的節點、協定、地區與流量到期，後者為精簡版 | |
| `.bin 卡號前 6–8 碼` | 卡號對應的發卡銀行 | ✓ |
| `.ids` `.dc` | 使用者或對話的資料、所有啟用的使用者名稱及所在資料中心 | ✓ |
| `.speedtest` `.st` | 伺服器測速（Ookla 官方 CLI） | 部分 |

**AI**

| 指令 | 作用 | 可借 |
|---|---|---|
| `.ai [search] 問題` | AI 對話與連網搜尋 | 部分 |
| `.sum [數量]` | 群組訊息摘要，可設定排程。使用 Anthropic API 時，思考和正文合計上限為 8192 個 token | 部分 |
| `.checkapi [check\|speed\|compare] 標籤` | 檢測 AI 指令裡設定的 API：模型、測試提問、測速與比較 | |

在 Telegram 收藏夾裡設定 OpenAI 或相容閘道。把下列網址、Key 和模型 ID 換成服務商提供的值，每行分開傳送。

```text
.ai config add main https://api.openai.com/v1 你的APIKey openai-compatible
.checkapi models main
.ai model chat main 模型ID
.ai 你好
```

新設定預設使用 Chat Completions。傳送 `.ai config set main responses on` 可切換到 Responses，新增完整的 `/responses` 網址時會自動開啟。閘道網址可包含路徑前綴與查詢參數。完整的 Anthropic `/messages` 或 Gemini `:generateContent` 端點也能自動辨識。若只有閘道基底網址，可指定 `anthropic` 或 `gemini`。`.ai config set main stream on` 開啟串流傳輸，Telegram 會在收到完整回答後顯示結果。連網搜尋需要所選模型和閘道支援該協定的搜尋功能。

**訊息與貼圖**

| 指令 | 作用 | 可借 |
|---|---|---|
| `.yvlu` | 把訊息做成語錄貼圖、圖片或限時動態 | 部分 |
| `.eatgif 名稱` | 用雙方大頭貼合成動態貼圖 | 部分 |
| `.eat` `.eat2` | 用大頭貼或圖片產生梗圖貼圖 | 部分 |
| `.sticker` | 把貼圖存進自己的貼圖包 | ✓ |
| `.t 文字` `.ts` `.tk` | 文字轉語音（`.ts` 選角色，`.tk` 在收藏夾設定 API Key） | |
| `.re [訊息數] [次數]` | 複讀回覆的訊息 | ✓ |
| `.so 關鍵字` `.search` | 在已加入的頻道搜尋影片並傳到目前對話 | |
| `.aff [序號]` | 儲存並一鍵送出機場 Aff 推廣文字 | |
| `.save 連結` | 儲存或轉傳訊息，禁止轉傳的也可以 | |
| `.dme 數量` | 刪除自己的訊息，也可以設觸發詞：別人發出時自動刪 | |
| `.da` | 批次刪除群組訊息 | |
| `.acron 類型 Cron 對話` | 按含秒的六段 Cron 定時傳送、複製、轉傳、收集、刪除、置頂訊息或執行指令 | |
| `.trace [表情…]` | 追蹤指定用戶或關鍵詞，自動給他們的訊息按表情 | |

排程使用 Asia/Shanghai 時區（UTC+8）。`.acron ls all 2` 查看所有工作的第 2 頁，每頁 10 個。
`.acron edit 1 2 time 08:30 09:00` 將工作 1 和 2 分別改為每天 8:30 和 9:00 執行。
`on`、`off`、`rm` 也能一次指定多個 ID，刪除後其餘工作的編號不變。
執行回報預設關閉。`.acron setreceipt all me` 將現有和新工作的回報傳到「已儲存的訊息」，`.acron setreceipt 2 off` 只關閉工作 2 的回報。

`.acron collect 0 0 8 * * * me @source @alice,@bob 5` 每天早上 8 點從 `@source` 轉傳最多 5 則新訊息到「已儲存的訊息」。
從新增或更換來源後開始算，每次只看最近 100 則，從舊到新轉傳，不足時不重複傳送。
最多指定 5 個傳送者，只收最近 24 小時的訊息。將傳送者換成 `*` 就收一般使用者的訊息，不限 24 小時。
來源很活躍時，超出範圍的訊息可能會遺漏。更多用法請看 `.help acron`。

**群組管理**

| 指令 | 作用 | 可借 |
|---|---|---|
| `.ban` `.unban` `.kick` `.mute` `.unmute` | 在目前群組封鎖、踢出、禁言 | ✓ |
| `.sb` `.unsb` | 在所有管理的群組裡封鎖、解除封鎖 | |
| `.refresh` | 重新整理管理群組快取（快取一天，過期後下次用到時重掃） | |
| `.aban` | 以上幾條的說明 | |
| `.keyword` | 關鍵詞自動回覆，可刪訊息、封鎖或禁言 | |
| `.clean_member 模式` | 依上線時間、發言或註銷狀態搜尋或移出群組成員 | |
| `.guestban [on\|off]` | 自動刪掉訪客機器人的廣告並在本群封鎖那個機器人 | |

**帳號**

| 指令 | 作用 | 可借 |
|---|---|---|
| `.acn` `.autochangename` | 依時間、天氣自動改暱稱 | |
| `.checkin` | 每天定時向機器人簽到，可以點回調按鈕，發彙總 | |
| `.autoextend` | 盯著機器人的到期通知，關機前自動點「延長」按鈕 | |
| `.sudo` `.sure` | 把指令借給名單裡的人，見下文 | |

### 借用帳號：.sudo 和 .sure

兩者都是讓名單裡的人透過你的帳號執行指令：對方在群組裡傳訊息，帳號以你的身分在同一個對話裡
送出指令、回覆同一個目標。`.sudo` 讓對方直接傳指令；`.sure` 範圍更窄，對方的訊息要符合你設定的規則，
還能改寫，例如把群友傳的 `/sb` 變成 `.ban`。

和 MiBox 不同，**能借出去的是一份白名單**，也就是上面表格裡的「可借」一欄。MiBox 讓名單裡的人
執行任何指令，包括 `.sudo add` 本身，被授權的人可以再去授權別人。這裡依照別名展開之後的
真實指令判斷，取個別名也繞不過去；日後新增的指令預設借不出去。「部分」的指令裡，`.sum` 和
`.speedtest` 只放行列出的那幾種用法，日後新增的子指令也借不出去；其餘幾條只把修改設定的子指令留給
本人，其他子指令（包括日後新增的）都能借。名單裡的人傳了不能借的指令，帳號只會回一句沒有權限。

名單存在 `data/sudo.json` 和 `data/sure.json`，`.bf` 備份時會一起帶上。

### IP 遮蔽：.privacy

和 MiBox v2 一樣，帳號送出和編輯的每則訊息裡，IP 位址都會被遮蔽：預設 IPv4 遮蔽後 2 段、
IPv6 遮蔽後 4 段，指向 IP 的連結會被移除，檔名裡的 IP 也一樣。`.privacy ip mask 2 4` 修改遮蔽幾段，
`.privacy ip hide` 整個換成「[IP已隐藏]」。

遮蔽在連線層處理，所有指令的輸出都會經過它。替別人代發的指令（`.sudo`、`.sure`）不遮蔽，
那些位址本來就是對方自己打出來的。

## 設計取捨

### 為什麼不要外掛系統

MiBox 的主程式要載入任意 TypeScript 外掛，所以它必須常駐一個 JS 引擎、一個 SQLite 和一整套
外掛生命週期，這是它記憶體占用的主要來源。MiBot Lite 換掉的就是這個前提：指令不再是可以熱安裝的
元件，而是編譯進執行檔的 Go 函式。代價是新增指令要重新編譯；換來的是更小的常駐記憶體，和一份
不需要沙盒的程式碼。

### 影像與影片

`.yvlu` 和 `.eatgif` 要合成圖片。MiBox 用的是 sharp，它綁定 libvips：一個共用函式庫、一份影像快取和
一個執行緒池，為了一天用幾次的功能常駐在整個行程裡。這裡換成標準函式庫的 `image/draw` 加上
`golang.org/x/image` 的縮放器，執行檔只多 0.7 MB，閒置時不占記憶體。

唯一的外部相依是 ffmpeg：Telegram 的影片貼圖必須是 VP9，用純 Go 編碼不切實際。ffmpeg 是子行程，
不執行時不占記憶體，但**執行時要一百多 MB**。所以 systemd 單元把 `MemoryMax` 設在 512M，
而不是貼著常駐值設定，並且**不設** `MemoryHigh`。後者超過時不會失敗，只會反覆強制回收，把行程
拖慢：一次編碼裡觸發了一萬四千多次，編碼還沒跑完就撞上自己的逾時，也沒留下任何錯誤訊息。

和 MiBox 的兩處差異：

- **eatgif 不再先編碼成 GIF**。原本的實作先把影格編碼成 GIF 再轉成 VP9，中間那一步會把每一格壓到
  256 色。這裡直接把 PNG 影格序列交給 ffmpeg，省掉一次有損的中轉。
- **yvlu 的 tgs 動態貼圖由渲染服務轉換**。原實作在本機用 Python 的 `rlottie-python` 轉；這裡把原檔交給
  自建的 quote-api 畫，主機不用裝東西。其餘行為都對照原版逐條對齊過：多則訊息走真實的歷史紀錄而不是
  連續 ID、轉傳歸屬原作者、部分引用、管理員頭銜、emoji 狀態、大頭貼大圖備援。

## 開發

```sh
go test ./...          # 全部測試
go vet ./...
bash scripts/build.sh  # 帶版本號建置
```

連上真實帳號自我檢查（往「儲存的訊息」傳一組唯讀指令、核對回覆、再刪掉）。同一個帳號不能同時連線兩次，
所以要先停掉服務：

```sh
./mibot-lite --verify --root /部署目錄
```

用真實素材驗證影像合成（預設略過）：

```sh
MIBOT_EATGIF_ASSETS=/path/to/eatgif go test ./internal/imaging/ -run RealAnimation -v
```

程式碼結構：

| 位置 | 內容 |
|---|---|
| `cmd/mibot-lite` | 進入點 |
| `internal/app` | 連線與更新分派 |
| `internal/bot` | Telegram 封裝，包括限流重試和 IP 遮蔽這些連線層中介軟體 |
| `internal/command` | 指令註冊與分派 |
| `internal/commands/<指令>/` | 指令實作，一個目錄一條指令，或共用一套資料的一組指令 |
| `internal/commands/kit` | 指令共用的小工具 |

一個目錄裡有幾條指令的：`aban` 是全部群組管理指令，`ids` 含 `.dc`，`sudo` 含 `.sure`，
`eatgif` 含 `.eat`、`.eat2`，`tts` 是 `.t`、`.ts`、`.tk`，`encode` 含 Base64 和 URL 的四條，
`subinfo` 含 `.cha`，`.status` 等基本指令在 `core`。
簡寫（`.st`、`.h` 這些）是註冊時的別名，和本名在同一個目錄。

指令回到聊天裡的文字（標題、失敗提示、用法、用詞、標點）依照 [STYLE.md](STYLE.md)（簡體中文）撰寫，
`TestCommandTextStyle` 會檢查其中能由程式檢查的部分。

新增一條指令：建立一個 `internal/commands/xxx/` 目錄，寫一個 `Register(a *app.App)`，在裡面呼叫
`a.Registry.Register(&command.Command{...})`，再到 `internal/commands/register.go` 的 `RegisterAll`
裡掛上。要讓它能借給別人，還得加進 `internal/commands/sudo/sudo.go` 的白名單。

儲存庫裡的測試只涵蓋不依賴外部環境的純邏輯。用假 Telegram 跑的行為測試、快照測試和連到真實服務的
測試（檔名 `*_local_test.go`，連同 `internal/commands/testkit` 和各指令的 `testdata`）只留在
維護者本機，已寫進 `.gitignore`。

## 授權

LGPL-2.1，與 MiBox 相同。

狀態卡片用的字型是 Noto Sans SC 的子集（`internal/statuscard/NotoSansSC-status-subset.ttf`），
依 SIL Open Font License 1.1 散布，授權條款見同目錄的 `NotoSansSC-OFL.txt`。
