# hako

極度輕量的單人網頁檔案管理器。一個 Go 執行檔，沒有第三方套件，沒有資料庫。

功能：瀏覽、上傳（可拖曳、多檔）、下載、預覽、新增資料夾、改名／移動、刪除。

## 啟動

```sh
cp .env.example .env     # 填入 HAKO_PASSWORD，並設定 HAKO_DATA
mkdir -p data            # 使用預設資料夾時，先用自己的帳號建立
docker compose up -d --build
```

開啟 <http://localhost:8080>。

出現「沒有權限」時，把 `.env` 的 `HAKO_UID`、`HAKO_GID` 改成資料夾擁有者的值。

## 設定

| 變數 | 預設 | 說明 |
|---|---|---|
| `HAKO_PASSWORD` | compose 必填 | 登入密碼，至少 8 個字元 |
| `HAKO_DATA` | `./data` | 要管理的資料夾 |
| `HAKO_UID` / `HAKO_GID` | `1000` | 執行身分 |
| `HAKO_BIND` | `127.0.0.1` | 開放給區網時設為 `0.0.0.0` |
| `HAKO_PORT` | `8080` | 對外的連接埠 |
| `HAKO_READONLY` | `0` | `1` 為唯讀 |
| `HAKO_SECURE_COOKIE` | `0` | 使用 HTTPS 時設為 `1` |

不用 Docker 時，執行檔直接讀取 `HAKO_ROOT`（預設為目前目錄）和 `HAKO_ADDR`（預設 `127.0.0.1:8080`）。

## 安全

- 所有檔案操作都經過 Go 的 `os.Root`，`..` 和符號連結都無法離開指定的資料夾。
- Session 存在伺服器的記憶體，登出立即失效；重新啟動會登出所有人。
- HTML 和 SVG 一律以下載方式提供，不會在瀏覽器裡執行。
- 沒有執行指令的功能，也不打算加入。
- hako 本身不提供 HTTPS。要從外網連線，請放在 HTTPS 反向代理或 VPN 後面。

## 已知限制

- 刪除是永久的，沒有資源回收筒。
- 上傳不能續傳，中斷後要重新上傳。
- 沒有多使用者、分享連結、搜尋、線上編輯和資料夾打包下載。

## 開發

```sh
go test ./...
HAKO_ROOT=/some/dir go run .
```
