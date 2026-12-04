# sup 開發說明

給在這個 repo 裡改程式的人和 agent。使用方式見 `README.md`。

## 建置與部署

- 一律用 `scripts/build.sh` 建置：它會寫入版本號 `YYMMDD.N`（建置日期加上 git revision 數 `git rev-list --count HEAD`，例如 261124.11），再把新的 binary 一次換上去。
- 不要用 `go build -o bin/sup` 直接覆寫：在 macOS 上原地覆寫正在執行的 binary，之後啟動它的行程會被系統殺掉，而且沒有版本號。
- `~/.local/bin/sup` 是指向 `bin/sup` 的 symlink，建置完就是部署完。開了 `auto_upgrade` 的 daemon 會自己熱升級。
- 改程式後檢查：`gofmt -l internal cmd`、`go vet ./...`、`go test ./...`，並發相關的再跑 `go test -race ./internal/engine ./internal/gitwt ./internal/tracker ./internal/daemon`。

## 測試

- 單元測試用 fake herdr、fake tracker、fake WT（`internal/engine/engine_test.go`）。gitwt 的測試用真的 git，在暫存目錄裡建 repo。
- 修 bug 時，新測試要先確認會抓到問題：把修正暫時改回去，測試要失敗；改回來，連跑 10 次都要通過（`-count=10`）。
- 不要建立 findings 帳本檔（例如 `FINDINGS-STATUS.md`）；修了什麼直接在回覆裡說明。

### Live 測試（真的 herdr、claude 和 Gitea）

只在隔離的 herdr session `suptest` 裡跑，絕不碰使用者預設的 herdr session，也不改使用者的 herdr 設定。流程：

1. 建暫存目錄 `E=$(mktemp -d /tmp/supasg.XXXX)`，把 `bin/sup` 複製到 `$E/bin/sup`（用 cp 加 mv）。測還沒部署的改動時，改用 `go build -o $E/bin/sup.new ./cmd/sup` 再 mv：`scripts/build.sh` 會讓使用者正在跑的 daemon 熱升級。
2. 在 Gitea 建暫存 repo（`gt repo create sup-asg-e2e`）並 clone 到 `$E/repo`。在 repo 內設定本地身分 `git config user.name "sup e2e"`、`git config user.email "sup-e2e@localhost"`，不改全域 git 設定。放一個小專案和一個 issue（目前用 Python 小計算機加 `sub`）。
3. 啟動隔離的 herdr：先 `env -u HERDR_SOCKET_PATH -u HERDR_ENV -u HERDR_PANE_ID -u HERDR_TAB_ID -u HERDR_WORKSPACE_ID -u SUP_AGENT -u SUP_TOKEN`，帶上 `SUP_STATE_DIR=$E/state SUP_CONFIG_HOME=$E/cfg PATH=$E/bin:$PATH`，再 `herdr --session suptest server`。pane 的環境來自 herdr server，不是你的 shell；server 沒帶這些變數，sup 在 pane 裡開的 daemon 和 agent 就會用到預設的 `~/.local/state/sup/`。使用者的 zsh 設定會把 `~/.local/bin` 排到 PATH 最前面，pane 裡的 `sup` 就變成已安裝的那一個：另建 `$E/zdot/.zshenv`、`.zprofile`、`.zshrc`，各自先載入 `$HOME` 底下的同名檔，`.zshrc` 最後再加 `export PATH=$E/bin:$PATH`，啟動 server 時帶上 `ZDOTDIR=$E/zdot`。在 pane 裡跑 `which sup` 確認是 `$E/bin/sup`；daemon.log 的 `sup ...` 那一行也要是 `$E/bin/sup`。不改使用者自己的 shell 設定。
4. 環境變數：`HERDR_SOCKET_PATH=~/.config/herdr/sessions/suptest/herdr.sock`、`SUP_STATE_DIR=$E/state`、`SUP_CONFIG_HOME=$E/cfg`，並把 `$E/bin` 放到 PATH 最前面；清掉 `HERDR_PANE_ID` 等 pane 變數和 `SUP_AGENT`、`SUP_TOKEN` 等 agent 變數。
5. 寫 `$E/repo/.supervisor/config.toml`（tracker 用 gitea，開 `auto_dispatch`、`auto_review`、`claims`，關 `auto_upgrade`；不寫 workspace，sup 不存 herdr 的編號）。`herdr workspace create --cwd $E/repo` 取得它的 root pane，用 `herdr pane run <pane> "cd $E/repo && sup daemon"` 在那個 pane 裡跑 daemon：沒有協調者時，agent 開在 daemon 所在的 workspace。daemon.log 第一行的 socket 路徑必須在 `$E` 底下，不是的話立刻停掉 daemon，並清理 `~/.local/state/sup/` 裡這次產生的檔案。
6. 等 `.supervisor/daemon.log` 出現 "All issues and PRs are closed"，再檢查結果（`sup status`、`git worktree list`、log）。

**測完立刻清理**，並逐項確認都不在了：

- `sup down`，結束 daemon 行程；
- `herdr session stop suptest`、`herdr session delete suptest`；
- `gt repo delete <owner>/sup-asg-e2e --yes`；
- 刪掉 `$E`；
- 刪掉 `~/.claude.json` 裡這次測試路徑的 project 記錄，以及 `~/.claude/projects/` 裡對應的目錄；
- 比對測試前後的 `/tmp`，不留下 agent 產生的暫存檔。

不是這次測試建的東西（其他行程、別人的檔案）不要碰。

## 不能退回的設計原則

這些是多輪 review 一直在同一處找到新邊界情況之後，重新設計得到的結論。改到相關程式時請守住，不要退回「逐項判斷」的寫法。

- **清理工作目錄只搬不刪**（`internal/gitwt`）：`RemoveSafely` 用 `git worktree move` 把 checkout 搬進 `.supervisor/attic/`，再 detach HEAD 讓分支空出來。
  - 只有兩個地方會真的刪：搬完當下通過 `purgeGate` 的（被忽略的檔案是可重建的 build 產物，跟著一起刪），以及 `PurgeAttic` 定期重新判斷後通過的。不設等待天數：attic 裡留下的都是真的有東西、一直保留的。
  - 兩者都要先通過 `purgeGate`，在刪除當下重新判斷，不沿用之前的結果。
  - `purgeGate` 遇到任何不尋常的狀態就拒絕刪除，不去評估那個狀態安不安全：改動、未追蹤檔案、index 的 assume-unchanged／skip-worktree 標記、submodule、進行中的 git 操作、worktree 自己的 ref、沒有其他 ref 保住的 commit。
  - 不要依賴 `git worktree remove` 自己的檢查，它會受 `status.showUntrackedFiles` 影響。
  - `Detached`、`PRHead` 不沿用路徑上已有的 checkout：舊的照規則搬走，再重建。
- **認領靠定期對帳收尾**（`internal/engine/claim.go`）：
  - 送出 active 認領前，先把 issue 記進 `St.ClaimSettle` 並存檔。
  - `settleClaims` 在每次 reconcile 時，對已經不是我們在做的 issue 讀回認領；我們最新的一則還是 active，就補 released，讀回確認後才移除。
  - 寫入當下的檢查只是第一道防線，不要再試圖在寫入時把每個空隙都補上。
- **關 pane 一律走 `closePane`**：herdr 會把 pane ID 重新分給別的終端。
  - spawn 時記下終端（`Agent.Terminal`），每次輪詢補記；只有確認 pane 裡還是那個終端才關。
  - 確認不了就不關，交給 `retryLeftovers` 追蹤。
  - 除了 `closePane` 和 `retryLeftovers`（兩者都先用 `paneStillOurs` 確認），不要在其他地方直接呼叫 `Herdr.PaneClose`。
- **同一處連續被 review 找到新的邊界情況，或修正引入回歸時，先提重新設計，不要再補一刀。**
