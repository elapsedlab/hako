# hako

極度輕量的網頁檔案管理器。一個 Go 執行檔，沒有資料庫，直接使用的第三方套件只有加密用的 [age](https://github.com/FiloSottile/age) 和讀 PDF 用的 [gopdf](https://github.com/Detective-XH/gopdf)。

功能：瀏覽、上傳（可拖曳、多檔）、下載、預覽、新增資料夾、拖曳移動、改名、刪除、儲存空間用量、多帳號、加密備份（可每天自動執行）、操作紀錄，以及給本地 AI 使用的 MCP。

## 啟動

```sh
cp .env.example .env     # 填入 HAKO_PASSWORD，並設定 HAKO_DATA
mkdir -p data config backups  # 先用自己的帳號建立，避免被 Docker 建成 root 所有
docker compose up -d --build
```

開啟 <http://localhost:8080>，用帳號 `admin` 和 `HAKO_PASSWORD` 登入。

出現「沒有權限」，或記錄顯示 `HAKO_STATE is not writable` 時，把 `.env` 的 `HAKO_UID`、`HAKO_GID` 改成這些資料夾擁有者的值。

## 設定

| 變數 | 預設 | 說明 |
|---|---|---|
| `HAKO_PASSWORD` | compose 必填 | 管理員 `admin` 的密碼，至少 8 個字元 |
| `HAKO_DATA` | `./data` | 要管理的資料夾 |
| `HAKO_CONFIG` | `./config` | 存放帳號資料和操作紀錄，不能放在 `HAKO_DATA` 裡 |
| `HAKO_UID` / `HAKO_GID` | `1000` | 執行身分 |
| `HAKO_BIND` | `127.0.0.1` | 開放給區網時設為 `0.0.0.0` |
| `HAKO_PORT` | `8080` | 對外的連接埠 |
| `HAKO_BACKUP_PASSPHRASE` | 無 | 自動備份、用指令備份和還原時的密語，至少 12 個字元 |
| `HAKO_BACKUP_AT` | 無 | 每天自動備份的時間，例如 `03:00`；不設定就不自動備份 |
| `HAKO_TZ` | `UTC` | 時區，例如 `Asia/Taipei` |
| `HAKO_BACKUP_KEEP` | `7` | 保留最近幾份自動備份 |
| `HAKO_BACKUPS` | `./backups` | 自動備份的存放位置，不能放在 `HAKO_DATA` 裡 |
| `HAKO_READONLY` | `0` | `1` 為所有帳號唯讀 |
| `HAKO_SECURE_COOKIE` | `0` | 使用 HTTPS 時設為 `1` |

不用 Docker 時，執行檔讀取 `HAKO_ROOT`（預設為目前目錄）、`HAKO_STATE`（預設為使用者設定目錄下的 `hako`）、`HAKO_BACKUP_DIR`（自動備份的位置）、`TZ` 和 `HAKO_ADDR`（預設 `127.0.0.1:8080`）。

## 帳號

`admin` 登入後按「帳號」管理，按「新增帳號」建立。每個帳號可以限制在一個資料夾，也可以設為唯讀；唯讀或可寫之後能在列表直接切換。

| | 登入方式 | 用途 |
|---|---|---|
| `admin` | 密碼 | 全部檔案、管理帳號、備份、查看紀錄 |
| 一般帳號 | 密碼 | 網頁 |
| 服務帳號 | token | MCP 和 HTTP API，不能登入網頁 |

兩個帳號設同一個資料夾，就能共用檔案。刪除帳號不會刪除檔案。

## 操作

介面和 Finder 類似：左邊是資料夾樹，中間可以切換圖示或列表，底部是路徑。

| 動作 | 方式 |
|---|---|
| 打開 | 連按兩下；手機點一下 |
| 展開子資料夾 | 按左邊資料夾前的箭頭；鍵盤用 → 展開、← 收合 |
| 多選 | Shift 或 ⌘／Ctrl 加點選，⌘／Ctrl+A 全選 |
| 搜尋 | 在右上角輸入檔名的一部分，會找目前的資料夾和所有子資料夾，不搜尋檔案內容 |
| 移動 | 拖到資料夾、左邊的資料夾樹或底部的路徑；或在選單選「移動到…」 |
| 改名 | F2（Mac 也可以按 Enter） |
| 刪除 | Delete（Mac 按 ⌘⌫） |
| 上一層 | ⌘／Ctrl+↑ |
| 其他動作 | 按右鍵；手機按項目旁的「⋯」 |

檔案可以直接從電腦拖進視窗，或拖到某個資料夾上傳。上傳中可以按「取消上傳」：還沒傳完的檔案不會留下，原本的同名檔案也不變，已經傳完的會保留。容量以 1000 為單位計算，和 Finder 相同。

## MCP

1. 新增服務帳號，限制在需要的資料夾。預設為唯讀。
2. 把畫面上的網址和 token 填進 AI 工具。token 只顯示一次。

各工具的設定格式略有不同，但都需要這兩項：網址 `http://<主機>:8080/mcp`，以及標頭 `Authorization: Bearer <token>`。只支援 Streamable HTTP，不支援 stdio。

| 工具 | 需要可寫 |
|---|---|
| `list_files`、`search_files`（只搜尋檔名）、`read_file`（文字檔如 txt、md、csv，以及 Word 的 docx 和 PDF）、`storage_info` | |
| `write_file`、`create_folder`、`move` | ✓ |

- Word 和 PDF 只會讀出文字，不含圖片；Word 也不含頁首和頁尾。舊的 `.doc` 要先另存成 `.docx`。掃描的 PDF 和需要密碼的 PDF 讀不到。
- 中文文字檔請存成 UTF-8；Big5 的內容會變成亂碼。
- 沒有刪除工具。覆蓋既有檔案必須明確指定 `overwrite`，舊內容無法復原。
- 每次呼叫都會寫進 `docker compose logs`；讀寫檔案另外會出現在操作紀錄。
- 同一個 token 也能使用 HTTP API，可寫的帳號在那裡可以刪除檔案。不要把 token 本身交給 AI 讀取。
- AI 讀過的內容會進入它的對話。使用雲端模型時，內容會離開你的機器。

## 備份與還原

備份包含所有檔案、資料夾、權限、修改時間和帳號，不包含 `.env` 和操作紀錄。**忘記密語就無法解開。**

### 自動備份

在 `.env` 設定後，重新執行 `docker compose up -d`：

```sh
HAKO_BACKUP_PASSPHRASE='至少 12 個字元的密語'
HAKO_BACKUP_AT=03:00
HAKO_TZ=Asia/Taipei
HAKO_BACKUP_KEEP=7
HAKO_BACKUPS=/Volumes/Backup/hako    # 先建立這個資料夾
```

- 第一次啟用會立刻備份一次，可以馬上確認設定正確。結果在網頁的「備份」裡。
- 到了時間電腦在睡眠或 hako 沒有執行，會在恢復後補做。
- 失敗時每小時重試一次，側邊欄的「備份」會標示「失敗」。舊的備份只在新的成功後才刪除。
- 只會刪除名稱是 `hako-auto-日期-時間.tar.gz.age` 的檔案，不動其他檔案。
- 備份時需要多一份的空間。例如保留 7 份，要準備 8 份的空間。
- 密語存在 `.env` 裡，能登入這台機器的人看得到。請另外保存一份；更換密語後，舊的備份仍要用舊密語解開。
- 使用外接硬碟時，沒接上的話 Docker 可能會在原本的路徑建立空資料夾，備份就會存到內建硬碟。請偶爾確認檔案真的在外接硬碟上。

### 手動備份

網頁：`admin` 按「備份」，輸入密語後下載。

指令（先在 `.env` 設定 `HAKO_BACKUP_PASSPHRASE`，並重新執行 `docker compose up -d`），可以放進 cron：

```sh
docker compose exec -T hako /hako backup > hako.tar.gz.age
```

指令失敗時會回傳非零的結束碼，留下的檔案不完整，不能使用。備份檔請放到另一台機器或硬碟。

還原只能還原到空的資料夾，不會覆蓋任何東西。先停止 hako，把 `.env` 的 `HAKO_DATA` 和 `HAKO_CONFIG` 指向兩個新的空資料夾，再執行（自動備份的檔案在 `HAKO_BACKUPS`）：

```sh
docker compose down
docker compose run --rm -T hako restore < hako.tar.gz.age
docker compose up -d
```

沒有 hako 時，也能用 [age](https://github.com/FiloSottile/age) 解開：

```sh
age -d hako.tar.gz.age | tar xz
```

- 備份期間有檔案正在改變時，備份內容不是同一瞬間的快照；檔案在讀取途中變短會使備份失敗。
- 開始備份和還原時，會短暫使用約 256 MB 記憶體。
- 裝置、socket 等特殊檔案會略過，並寫進記錄。

## 操作紀錄

`admin` 按「紀錄」查看，預設顯示最近 7 天。

- **時間分布圖**：看什麼時候特別多或失敗特別多。點長條或拖曳一段，就只看那段時間。
- **篩選**：左邊列出結果、動作、帳號、來源和 IP，以及各有幾筆。勾選是只看，「排除」是不看，可以同時用好幾個。上方的「常用」是現成的條件，例如登入失敗。
- **搜尋**：路徑、帳號或 IP 的一部分。
- **細節**：點一筆展開，可以從任何一欄繼續篩選，看前後 5 分鐘的所有紀錄，或看同一個檔案的所有紀錄。「回到上一個條件」可以一步步退回。
- **排序**：點欄位標題，再點一次反向。排序的是所有符合的紀錄，不只是畫面上的。

- **會記錄**：登入和登出、讀取、下載、上傳、覆蓋、新增資料夾、移動、刪除、帳號管理、備份和還原，包括失敗的。每筆有時間、帳號、IP、來源（網頁、API、MCP、指令）和完整路徑。
- **不會記錄**：檔案內容、密碼、token，以及瀏覽資料夾和搜尋。從外部直接改動 `HAKO_DATA` 的檔案，hako 也不會知道。
- 紀錄存在 `HAKO_CONFIG` 的 `audit.jsonl`，一行一筆 JSON。每 10 MB 換一個檔案，保留最近 6 個，更早的會刪除。
- 任何 hako 帳號都不能修改或刪除紀錄，但能登入這台機器的人可以。需要防竄改時，請把檔案持續送到另一台機器。
- 分段讀取（例如播放影片）算一次。登入失敗每分鐘最多寫 10 筆，超過的合併成一筆，避免有人用大量失敗擠掉其他紀錄。
- 在反向代理後面，或使用 Mac 和 Windows 的 Docker Desktop 時，IP 會是代理或 Docker 的位址。
- 磁碟寫滿時檔案操作不會因此停止，寫不進去的紀錄會改寫到 `docker compose logs`。

## 安全

- 每個帳號的檔案操作都經過 Go 的 `os.Root`，`..` 和符號連結都無法離開它的資料夾。
- 密碼以 PBKDF2 儲存，token 只存雜湊值。重設密碼或 token 後，舊的登入立即失效。
- Session 存在伺服器的記憶體，登出立即失效；重新啟動會登出所有人。
- HTML 和 SVG 一律以下載方式提供，不會在瀏覽器裡執行。
- 沒有執行指令的功能，也不打算加入。
- hako 本身不提供 HTTPS。沒有 HTTPS 時，密碼和 token 在網路上是明文；要從外網連線，請放在 HTTPS 反向代理或 VPN 後面。

## 已知限制

- 刪除是永久的，沒有資源回收筒。
- 每次都是完整備份，沒有增量備份。自動備份只能每天一次。
- 上傳不能續傳，取消或中斷後要重新上傳。
- 不能拖曳整個資料夾上傳，也不顯示圖片縮圖。
- 一般帳號不能自己改密碼，由 `admin` 重設。
- 沒有分享連結、線上編輯和資料夾打包下載。

## 開發

```sh
go test ./...
HAKO_ROOT=/some/dir go run .
```
