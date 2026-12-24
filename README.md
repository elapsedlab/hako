# hako

極度輕量的網頁檔案管理器。一個 Go 執行檔，沒有第三方套件，沒有資料庫。

功能：瀏覽、上傳（可拖曳、多檔）、下載、預覽、新增資料夾、拖曳移動、改名、刪除、儲存空間用量、多帳號，以及給本地 AI 使用的 MCP。

## 啟動

```sh
cp .env.example .env     # 填入 HAKO_PASSWORD，並設定 HAKO_DATA
mkdir -p data config     # 先用自己的帳號建立，避免被 Docker 建成 root 所有
docker compose up -d --build
```

開啟 <http://localhost:8080>，用帳號 `admin` 和 `HAKO_PASSWORD` 登入。

出現「沒有權限」，或記錄顯示 `HAKO_STATE is not writable` 時，把 `.env` 的 `HAKO_UID`、`HAKO_GID` 改成這兩個資料夾擁有者的值。

## 設定

| 變數 | 預設 | 說明 |
|---|---|---|
| `HAKO_PASSWORD` | compose 必填 | 管理員 `admin` 的密碼，至少 8 個字元 |
| `HAKO_DATA` | `./data` | 要管理的資料夾 |
| `HAKO_CONFIG` | `./config` | 存放帳號資料，不能放在 `HAKO_DATA` 裡 |
| `HAKO_UID` / `HAKO_GID` | `1000` | 執行身分 |
| `HAKO_BIND` | `127.0.0.1` | 開放給區網時設為 `0.0.0.0` |
| `HAKO_PORT` | `8080` | 對外的連接埠 |
| `HAKO_READONLY` | `0` | `1` 為所有帳號唯讀 |
| `HAKO_SECURE_COOKIE` | `0` | 使用 HTTPS 時設為 `1` |

不用 Docker 時，執行檔讀取 `HAKO_ROOT`（預設為目前目錄）、`HAKO_STATE`（預設為使用者設定目錄下的 `hako`）和 `HAKO_ADDR`（預設 `127.0.0.1:8080`）。

## 帳號

`admin` 登入後按「帳號」管理。每個帳號可以限制在一個資料夾，也可以設為唯讀。

| | 登入方式 | 用途 |
|---|---|---|
| `admin` | 密碼 | 全部檔案、管理帳號 |
| 一般帳號 | 密碼 | 網頁 |
| 服務帳號 | token | MCP 和 HTTP API，不能登入網頁 |

兩個帳號設同一個資料夾，就能共用檔案。刪除帳號不會刪除檔案。

## MCP

1. 新增服務帳號，限制在需要的資料夾。預設為唯讀。
2. 把畫面上的設定貼到 AI 工具的 MCP 設定裡。token 只顯示一次。

各工具的設定格式略有不同，但都需要這兩項：網址 `http://<主機>:8080/mcp`，以及標頭 `Authorization: Bearer <token>`。只支援 Streamable HTTP，不支援 stdio。

| 工具 | 需要可寫 |
|---|---|
| `list_files`、`search_files`（只搜尋檔名）、`read_file`（只限文字檔）、`storage_info` | |
| `write_file`、`create_folder`、`move` | ✓ |

- 沒有刪除工具。覆蓋既有檔案必須明確指定 `overwrite`，舊內容無法復原。
- 每次呼叫都會寫進記錄：`docker compose logs`。
- 同一個 token 也能使用 HTTP API，可寫的帳號在那裡可以刪除檔案。不要把 token 本身交給 AI 讀取。
- AI 讀過的內容會進入它的對話。使用雲端模型時，內容會離開你的機器。

## 安全

- 每個帳號的檔案操作都經過 Go 的 `os.Root`，`..` 和符號連結都無法離開它的資料夾。
- 密碼以 PBKDF2 儲存，token 只存雜湊值。重設密碼或 token 後，舊的登入立即失效。
- Session 存在伺服器的記憶體，登出立即失效；重新啟動會登出所有人。
- HTML 和 SVG 一律以下載方式提供，不會在瀏覽器裡執行。
- 沒有執行指令的功能，也不打算加入。
- hako 本身不提供 HTTPS。沒有 HTTPS 時，密碼和 token 在網路上是明文；要從外網連線，請放在 HTTPS 反向代理或 VPN 後面。

## 已知限制

- 刪除是永久的，沒有資源回收筒。
- 還沒有備份功能，請自行備份 `HAKO_DATA` 和 `HAKO_CONFIG`。
- 上傳不能續傳，中斷後要重新上傳。
- 拖曳移動一次一個項目；手機請用「改名」修改路徑。
- 一般帳號不能自己改密碼，由 `admin` 重設。
- 沒有分享連結、線上編輯和資料夾打包下載。

## 開發

```sh
go test ./...
HAKO_ROOT=/some/dir go run .
```
