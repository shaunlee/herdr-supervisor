# sup：herdr agent 團隊的 supervisor

每個 repo 配一個協調者 agent，由它跟你溝通。具體工作交給 coder、reviewer、writer、researcher、qa、designer、ux-audit 等 worker，worker 都開在 herdr 的 pane 裡，每種角色一個 tab。`sup` 是中間那一層：它拉 tracker 上的 issue、按 CPU 和記憶體決定開幾個 agent、盯著每個 agent 的狀態，把需要判斷的事交給協調者，直到所有 issue 和 PR 都關掉。

```
你 ⇄ 協調者 (claude, coordinator tab)
          ⇅ sup answer / tell / spawn …     ⇅ [supervisor] 訊息摘要
      sup daemon ── herdr socket ── coder tab: dev-1 dev-2 …
          │                         reviewer tab: rev-1 …
          └─ gh / gt / glab / Jira   writer tab, researcher tab …
```

## 安裝

```sh
scripts/build.sh                         # 產生 bin/sup，版本號是「建置日期.git revision 數」，例如 261124.11
ln -sf "$PWD/bin/sup" ~/.local/bin/sup   # worker 會直接呼叫 `sup`
```

`scripts/build.sh` 把版本號寫進執行檔（revision 數是 `git rev-list --count HEAD`），並用「寫到暫存檔再 rename」的方式換上新檔。直接 `go build` 出來的執行檔，版本會顯示成 `dev-<內容雜湊>`。

需要 herdr 0.9.5 以上，以及對應 tracker 的 CLI：GitHub 用 `gh`，Gitea 用 `gt`，GitLab 用 `glab`。Jira 走 REST API，要設定 `JIRA_URL`、`JIRA_EMAIL`、`JIRA_API_TOKEN`。

## 開始使用

在 herdr 裡打開 repo 的 shell pane：

```sh
sup init      # 寫 .supervisor/config.toml，tracker 由 git remote 自動判斷
sup doctor    # 檢查 tracker 輸出、herdr、容量、PATH
sup start     # 開 coordinator tab（claude + 角色說明）和 supervisor tab（daemon）
```

如果你已經在某個 pane 跟 claude 聊著，讓它跑 `sup up`。這會把這個 pane 裡的 agent 設為協調者、啟動 daemon，並印出協調者說明給它讀。daemon 已經在跑時，會直接改用這個協調者，確認 daemon 真的換過去才回報成功。協調者已經在別的 pane 跑著時，`sup up` 會拒絕，請先結束那一個，或直接到那個 pane 跟它說話。

這些都不用設定，sup 自己判斷：

- **team 名稱**取自 repo 的目錄名。這台機器上已經有別的 repo 用了同一個名字（例如兩個都叫 `app` 的目錄）時，自動在後面加上由路徑算出的短碼，例如 `app-3fa2`。哪個 repo 用哪個名字記在 `~/.local/state/sup/names/`，repo 被刪掉後名字就空出來。
- **分頁開在哪個 herdr workspace**：開 agent 的當下才問 herdr 協調者在哪個 workspace；找不到協調者時用 daemon 所在的 workspace；兩個都找不到就先不開，用通知請你執行 `sup start`。herdr 的 workspace 和 pane 編號會變，所以 sup 不記這些編號。

之後只要跟協調者說話，或直接在 tracker 開 issue。

### 重開協調者（例如升級 coding agent）

協調者退出期間，worker 照常工作，開 PR、review、合併、清理都由 daemon 推動。要協調者決定的事會排隊，有訊息在等時會通知你。

- **`sup start` 不會重複啟動。** 協調者還在就不再開新的，daemon 已經在跑也不再開。每個 repo 只有一個 daemon，靠 socket 和檔案鎖保證。協調者退出後再跑 `sup start`，會回到它原本的 pane 重開並接回原本的對話，不另開 tab。claude 用 `--resume <session>`；沒有說過話的 session 接不回來，會改開新的 session 並告訴你。
- **手動重開也行。** 在協調者的 pane 退出 claude、升級，再在同一個 pane 打 `claude`，daemon 會認出它，恢復名字並繼續送訊息。supervisor 用 pane 加 herdr 的 terminal id 認它：pane id 會被重新分配，所以兩個都要對得上，而且只接手還沒有名字、也不是 worker 的 agent。
- **`sup coordinator restart [--upgrade]`** 交給 daemon 處理：
  1. 等協調者閒下來，而且輸入框沒有你打到一半的字；
  2. 送 `exit_command` 讓它退出（claude 是 `/exit`）；
  3. 加 `--upgrade` 時，在它的 pane 裡跑設定好的 `upgrade_cmd`（claude 預設 `command claude update`），輸出留在畫面上；
  4. 在同一個 pane 重開，接回對話。

  這段期間：
  - 訊息先暫停送出。裝了新版 sup 時，daemon 的自動升級會等重開結束才進行，不會在等待期間停止派工。
  - 任何一步失敗都會通知你，並說明協調者現在有沒有在跑。
  - 升級指令只從設定檔讀，不接受從請求帶進來的指令；worker 也不能執行這個命令。

  只有 `sup start` 啟動的協調者能這樣重開。用 `sup up` 設定的協調者是你自己啟動的，supervisor 只會在你手動重開後接回它。claude 以外的 agent 沒有預設 `exit_command`，要用時自己在 `[agents.<kind>]` 設定，這部分沒有實測過。

## 一個 issue 怎麼走完

1. **派工。** 新 issue 進來，按 label 選角色：`docs`、`writing`、`blog` 給 writer，`research` 給 researcher，`design`、`design-fix`、`ui`、`ux` 給 designer，`ux-audit` 給 ux-audit，其他給 coder（對應可在 `[policy.role_by_label]` 改）。repo 自己的分類 label（例如 `infra`、`app`）不影響角色，所以協調者和 worker 開給 coder 以外角色的 issue 時，會在這些 label 之外再加上角色 label；repo 還沒有這個 label 就先建，因為 tracker 可能直接丟掉不認得的 label、不報錯。issue 還在等第一個 worker 時改了 label，角色會跟著改；用 `sup assign` 或 `sup spawn` 指定過角色的不受 label 影響。issue 標了「blocked by」別的 issue 時（Gitea、GitHub 的依賴），等那些 issue 都關了才派（見[開著的 issue 都要有著落](#開著的-issue-都要有著落)）。supervisor 先認領 issue（見[認領](#認領單人與多人開發)），為 worker 建一個獨立的 worktree（`.supervisor/worktrees/<agent>`，分支 `sup/issue-N`），在角色的 tab 裡 split 一個 pane，啟動 agent，再送出任務。
2. **開 PR。** worker 開 PR 後執行 `sup report pr --pr N`。supervisor 向 tracker 核對這個 PR（見 [PR 的核對](#pr-的核對)），也檢查它跟 base 有沒有衝突（見[衝突](#衝突)），通過後開 reviewer。reviewer 拿到 PR head 的 detached checkout，任務裡寫明這一輪要審的 commit。
3. **review。** reviewer 把每條 finding 貼成 inline comment，開頭標嚴重度 `[P0]`～`[P3]`，review 摘要第一行寫這一輪的統計，然後 `sup report findings`，附上同樣的統計和每條 finding 的 comment id。supervisor 逐條核對（見 [review 回報的核對](#review-回報的核對)），通過後把 findings 轉給 coder、通知協調者。什麼算 finding 以 issue 為準（見 [review 的範圍](#review-的範圍)）。
4. **修正與重審。** coder 修完，在每條 comment 的討論串裡回覆，再 `sup report pushed`。重審由同一個 reviewer 做，只看上一輪審完之後的改動（見[重審](#重審)）。
5. **合併。** 沒有 findings 時，reviewer 用帶著審過 commit 的指令合併、關 issue、清理它建的測試資源，再 `sup report merged`。supervisor 向 tracker 確認確實已合併（見[合併的核對](#合併的核對)），接著叫 coder 清理。
6. **清理。** coder 拆掉開發和測試用的資源，執行 `sup report cleaned`。supervisor 關掉兩個 pane，照[移除工作目錄](#移除工作目錄attic)的規則移除 worktree 和本地分支，刪掉 origin 上已合併的 `sup/<項目>` 分支。

findings 轉給 coder、重審通知這類交接訊息送不出去時（例如 agent 卡在對話框），supervisor 會把它排進那個 agent 的待送佇列，之後自動補送，回報的回覆也會寫明交接延後了。

`sup/<項目>` 分支是 supervisor 替每個項目開的工作分支，有三個用途：每個 coder 在自己的分支上做事，彼此不會互踩；daemon 重啟後，靠這個分支名找回項目原本的 PR（還要核對是同一個 repo、自己帳號開的）；清理時只動 `sup/` 開頭的分支，你自己的分支不會被誤刪。

coder、writer 和 designer 走 PR 流程，不能用 `sup report done` 直接結掉 issue；只有 researcher、ux-audit 這類不開 PR 的角色，以及用 `-m` 指派、不需要改 repo 的任務可以。修既有 PR 的 coder 一定拿到那支 PR 的分支、而且包含 PR head commit；查不到 PR、或 PR 來自 fork（從這裡推不到 fork 的分支）時，項目會暫停並告訴協調者原因。

### 開著的 issue 都要有著落

每個開著的 issue，要嘛有人在做，要嘛關掉，要嘛明確標成先不做。supervisor 每次同步都會替每個開著的 issue 判斷它在哪一種狀態，`sup status` 會列出沒人在做的那些和原因：

| 狀態 | 是什麼 | supervisor 怎麼做 |
|---|---|---|
| 排隊 | 等名額 | 有名額就派 |
| 等依賴 | 標了「blocked by」，被依賴的還開著 | 被依賴的都關了就派 |
| 停放 | 有 `backlog`、`wontfix`、`sup:skip` 這類 label；做過的 issue 要先 hold，而且沒有 agent 在做、還沒開 PR | 不派、不提醒，只在「沒有工作了」的通知裡列出；做過的工作留著 |
| 等待 | 有 `blocked`、`question` label，或等的是別的 repo 的 issue | 不派；超過 `timing.wait_label`（預設 7 天）就交給協調者 |
| 不是我們的 | `tracker.authors` 以外的人開的、assign 給別人、或被別的 sup 認領 | 不派、不提醒 |
| 待決定 | 被 `include_labels` 擋掉、hold 超過 `timing.stale_claim`（預設 6 小時）、依賴讀不到、等的 issue 沒人會做、依賴繞成一圈 | 交給協調者 |

待決定的 issue 合成一則 QUESTION 送給協調者，逐一寫明原因和怎麼讓它動起來；清單有變才重送。協調者對每一個做決定：讓它開始（例如補上 `include_labels` 要的 label）、附上原因關掉，或標上 `backlog` 留到以後。剛開出來的 issue 先等 10 分鐘，讓開的人有時間補 label。要等別的 issue 的，協調者要記成依賴（`gt issue edit N --add-blocked-by M`），並且當下就照 QUESTION 說的讓它可以開工；sup 等依賴都關了才派工，不用再問一次。協調者只在被叫醒時動作，「等 X 做完我再加 label」這種回答沒有人會觸發，QUESTION 和協調者的說明都要它不要這樣回答。

依賴只在要派工時才讀：supervisor 照派工順序往下讀，讀到夠填滿空出的名額就停，所以每輪讀的次數跟派工數差不多，不是跟 issue 總數。已知在等的 issue，被依賴的 issue 從開著的清單消失時才重讀（另外每小時重讀一次；等別的 repo 的每 15 分鐘）。讀依賴失敗的不派，連續失敗 3 次就交給協調者。整個 repo 都讀不到依賴時（CLI 太舊、server 不支援、repo 關掉了 issue 依賴、token 權限不夠），不會因此停止派工。一個 issue 讀取失敗時，supervisor 會再讀一個之前讀得到的 issue 當對照：對照讀得到，就是這個 issue 自己的問題，照上面的方式擋住；對照也讀不到，而且持續超過 2 分鐘（短暫斷線不算），就當成 tracker 的問題。從來沒有讀成功過、沒有對照時，改看連續 3 個不同的 issue 都失敗（要讀的不到 3 個時，就是每一個都失敗）。判定是 tracker 的問題之後，一小時內照常派工、不等讀不到的依賴，並通知協調者一次（附上錯誤），每小時再試一次。先前已讀到在等的 issue 仍然繼續等，直到它等的 issue 從開著的清單消失。CLI 明確回報不認得依賴欄位時，立刻這樣處理。協調者用 `sup spawn <角色> --issue N` 指定的 issue 不等依賴。

開 issue 的 agent 和協調者會被告知：要等別的 issue 的，就標「blocked by」（`gt issue create --blocked-by N`、`gh issue create --blocked-by N`），不要靠不加 label 擋著。GitLab、Jira 還不讀依賴。

做到一半才發現要等別的 issue 時也一樣：worker 標上「blocked by」，回報 `failed`，協調者用 `sup release` 收掉它。supervisor 當下讀一次依賴，有還開著的就不 hold，issue 改成等依賴；那些都關了，就派新的 worker 從原本的分支接著做，並告訴它前一個人為了等什麼停下、要先把 base 合進來。已經 hold 的、或用 `sup spawn --issue` 指定的 issue，release 之後照舊 hold。開 PR 之前 worker 不見了（release 或當掉）的 issue，派人接手前也會重讀依賴：期間有人標了依賴，就先等。

回報 `failed` 的 worker 會一直等指示，直到協調者 `sup tell` 它或 `sup release` 它；只 `sup ack` 那則 FAILED，supervisor 會在回覆裡提醒它還在等。項目被 hold、worker 又是這樣在等時，supervisor 會報 STALLED。hold 一個這種狀態的項目時，會順便收掉 worker（worktree 留給下一個人）；還在做事的 worker 不受 hold 影響。worker 被收掉時，它送出、協調者已經收到的 FAILED 一併關掉；還沒送到的留著，免得沒人看到原因。

只有所有開著的 issue 都是停放、等待或不是我們的，而且沒有進行中的項目和開著的 PR 時，supervisor 才通知協調者「沒有工作了」，並列出還開著的 issue；完全沒有開著的 issue 時才說「全部都關了」。

`exclude_labels` 自己設過的話，會蓋掉預設清單：想用 `backlog` 停放 issue，要把它也列進去。

## 測試範圍與覆蓋率

- 預設只跑增量測試：新增和改到的測試、改到的套件和直接依賴它的套件、改到的流程的 e2e。全量測試可能要跑幾個小時，還會佔住其他 agent 要用的資源，所以 worker 不會自己決定跑。
- 要跑全量的情況是階段性任務收尾（例如 milestone 的最後一個 issue、發版），或有人明確要求。有兩種方式：
  - 在 issue 加上 `[policy] full_test_labels` 裡的 label，預設是 `full-test`、`release`、`milestone`；
  - 協調者執行 `sup tests <item> full "原因"`。`sup tests <item> incremental` 強制增量（即使有全量 label），`sup tests <item> auto` 取消手動設定，回到看 label。
- supervisor 把測試範圍寫進每個任務。工作進行到一半範圍改了，會馬上通知正在做的 coder 和 reviewer；對方卡在對話框時，通知排隊稍後補送。label 和手動設定分開保存，手動設定優先，label 加上或拿掉都不會蓋掉它。超出列表上限、用 `sup spawn` 指定的 issue，也會讀它的 label。
- 覆蓋率：新增和改到的程式碼，單元測試的行覆蓋率至少要 `[policy] coverage_target`（預設 90%），新的分支和錯誤路徑都要測到。每個新增或改到、使用者看得到的流程都要有 e2e 測試，涵蓋正常情況和主要的失敗情況。
- coder 在 PR 描述裡寫明跑了哪些測試、改動部分的覆蓋率。reviewer 自己量一次，沒達標、新分支沒測到、或改到的流程沒有 e2e，都算 finding（`[P2]`；安全、資料、金流、並行這類風險高的地方算 `[P1]`）。

## 同時開幾個 agent

- `max_agents` 是每個 repo 的上限，只用來限制開新 issue。reviewer 和替補 worker 不受這個數字限制，否則等 review 的 worker 會佔住名額，reviewer 永遠開不出來，整個 team 卡死。新 PR 開出來時，reviewer 排在新 issue 前面，先把在做的事做完、釋放資源。
- 每個角色的上限寫在 `[roles.<角色>] max_agents`，例如 `[roles.reviewer] max_agents = 2`。它限制這個角色同時跑幾個 agent，reviewer 和替補 worker 也算在內；沒寫或寫 0 就不限制。只看角色自己的設定，`[roles.default]` 的 `max_agents` 不會套到其他角色。`sup status` 的 `roles:` 那一行列出每個角色目前幾個 agent、上限多少、幾件在排隊（例如 `coder 2/2 (1 waiting) · writer 1 (no cap)`），設了上限的角色沒人用時也會列出來。某個角色滿了，它的工作只是排隊，不會佔用其他角色的名額，協調者也不會收到「卡住」的通知。唯一的例外：項目的 coder 不在了（pane 關掉或被停放），而它的 reviewer 還在等修正，這時補上的 coder 可以超過上限。否則 reviewer 等 coder、coder 又在等 reviewer 名額，兩邊會互相卡死。
- 全機器的 `max_agents_total` 是總數上限（見[多個 repo](#多個-repo全機器設定與-sup-ls)）。設得很小（例如 1）時，等 review 的 coder 會佔住唯一的名額，reviewer 開不出來。這時 supervisor 會「停放」這個項目閒著的那個 agent：
  - reviewer 被總數擋下時，先關掉等 review 的 coder；修正輪的 coder 被擋下時，先關掉等修正的 reviewer。分支 worktree 保留，輪到它時再開一個新的接手。
  - 被停放的 coder 後面的工作仍歸它：PR 合併（或在流程外被合併、項目被收掉）後，項目進入清理階段，再開一個 coder 接手同一個 worktree 清理資源，而不是直接標成完成。
  - 補派因名額不足延後時，這個標記會保留，直到新的 coder 真正啟動。coder 啟動途中 PR 就被合併的話，它的第一則任務就是清理（送出前會重新讀項目當下的階段）；第一則已經送出後才合併，會再補一則改做清理的指示。
  - 只有總數上限會觸發停放，CPU、記憶體不夠時照常等待。
- 機器資源對所有 agent 都有效，reviewer 也一樣。每次開 agent 前，會先拿一把整台機器所有 sup 共用的鎖（`~/.local/state/sup/capacity.json`），重新取樣 CPU 和記憶體。最近 90 秒內任何 sup 開出的 agent，都按預估成本扣掉（每個 `agent_mem_mb`、0.5 load），因為剛啟動的 agent 還沒長到實際的用量。超過 `max_load` 或 `max_mem` 就延後到下一輪再試，項目不會被暫停。等太久時，看門狗會通知協調者，`sup status` 也會顯示被擋的原因。

## 驗收（qa）

`qa` 角色做驗收。它看的是已經合併的結果，不是單一 PR：在 `origin/<base>` 的 detached checkout 裡逐一核對 issue 的要求，跑全量測試和 e2e，實際操作產品跑過每個流程，也核對文件和實際行為是否一致。qa 不修東西，每個問題各開一個新 issue（標題開頭 `QA: `），交給團隊照常處理。

qa 不會一口氣做完整個範圍，而是先規劃、再分步驟進行：

1. 先列出範圍內的 issue，按流程分成幾組，每組是一個步驟，大約一小時；全量測試另外算一個步驟。每步寫明要驗哪些 issue、怎麼驗、時間上限。計畫寫在 `.supervisor/run/<agent>-acceptance-plan.md`。
2. 一次只做一步：只讀這一組 issue 的細節、只驗這一組，結果寫進報告後再做下一步。每步完成時用 `sup report progress` 回報，會記在 `daemon.log`。qa agent 中途離開、重新開的 agent 會從上一個留下的計畫和報告接著做。
3. 超過時間上限的步驟會停下，記下沒驗到的部分，繼續下一步。沒驗到的要求不算通過；全部步驟做完還有沒驗到的，qa 會用 `sup ask` 問協調者要繼續驗，還是先回報。
4. 最後統一開 issue、完成報告並回報。

驗收分兩種：

- **階段性驗收**：一個 milestone 的 issue 全部完成時自動開始，範圍是這個 milestone 的所有 issue。要擋住驗收的問題，qa 會開進同一個 milestone，所以這些 issue 修完、milestone 再次完成時，會自動開下一輪。下一輪會先重驗上一輪沒過的項目和受影響的流程。
- **完整驗收**：repo 裡已經沒有任何開著的 issue（不在團隊處理範圍內的也算）、也沒有進行中的項目時自動開始，範圍是 repo 的全部 issue（包括已關閉的）。同樣在 qa 開的 issue 修完之後再驗一輪。全部 issue 完成時，先做 milestone 的驗收，再做完整驗收；完整驗收通過之後，才會發出「全部完成」的通知。

手動開始：`sup spawn qa --milestone <title>`、`sup spawn qa --all`，可以加 `-m "…"` 附上額外說明。設定是 `[policy] qa_milestones`、`qa_full`（預設都開）和 `qa_max_rounds`。觸發條件、回報格式和多台機器時的做法見[驗收的規則](#驗收的規則)。

## 設計與 UX 評分（designer、ux-audit）

兩個角色都照 NN/g 的十項可用性原則（Nielsen's 10 heuristics），再加上無障礙（WCAG 2.2 AA）、響應式、空白／載入／錯誤狀態和視覺一致性來評分：

- 每個問題標出違反哪一項，用 Nielsen 的嚴重度分級：0 不算問題、1 外觀、2 小、3 大、4 災難性。
- 每個問題都附截圖當證據，存在 `.supervisor/run/<agent>-shots/`。web UI 用無頭瀏覽器（專案的 Playwright，沒有就用 `npx playwright`）在 390、768、1440 三種寬度拍；原生或手機 app 用模擬器拍。拍不到的畫面記為「沒驗到」，不從程式碼推測打分。截圖也以圖片貼在開出的 issue 上；項目結束時，tracker 確定有同一份的本機截圖由 supervisor 刪掉（見下面的「收尾資源」），其餘留著。agent 被要求不刪不清空這個目錄，重拍時每一輪放一個新的子目錄（`before/`、`after/`、`round-2/` 等），舊圖照樣留著，PR 和 issue 裡的連結不會失效，也不會因為清目錄而停下來等人確認 `rm`。
- 最後按每項原則彙總問題數和最高嚴重度，並寫下驗的 commit，兩次評分可以直接比較。

兩個角色的分工：

- **designer** 負責設計和改 UI，走 PR 流程，跟 coder 一樣經過 review。改之前和改之後各評一次分，PR 附上前後截圖和評分對照。它照專案的設計系統（`DESIGN.md`、design tokens、元件庫）改，沒有 issue 要求的風格改動不做。專案還沒有設計系統時，先把現有的整理成 `DESIGN.md`。需要改業務邏輯、API 或資料時，designer 不自己改，而是開 issue 給 coder。
- **先由人選方向**：designer 不會照自己的判斷直接做到合併。流程是：
  1. 第一個 designer 拍下現況（before），做 2 到 3 個方向的 mockup（圖存在 `.supervisor/run/<agent>-shots/`，不會隨 agent 釋放刪掉），以圖片貼到 issue 上，回報 `sup report options` 後就被釋放，不佔名額。它的 worktree 必須保持乾淨，接手的 designer 從乾淨的狀態開始做。
  2. 項目停在「等人選方向」（`sup status` 顯示 `choosing`），sup 通知你，協調者也會收到一則 `PICK A DESIGN DIRECTION` 訊息。這則訊息算是要你決定的事：之後的提醒發給你，不會一直催協調者（通知發不出去時例外：改由協調者在對話裡告訴你，它也會一直被提醒）；通知發得出去時，`sup ls` 也把它算在要人決定的事項裡。等待期間認領的心跳回報 `choosing`，別台機器的 sup 不會把它當成被丟下的工作。
  3. 你看完 issue 上的圖告訴協調者，由它照你的話執行：`sup pick <item> "選 B，標誌小一點"` 會派新的 designer 照這個方向做；`sup pick <item> --again "都太花，要更簡潔"` 會帶著你的意見重出方向；想保留現在的設計就關掉 issue（已經有 PR 的話連 PR 一起關）。協調者的指示寫明只能轉達你的選擇、不能自己選，`sup answer`、`sup ack`、`sup unhold` 都結不掉這則訊息；但 sup 分不出指令是你還是協調者下的，這一點靠的是指示。
  4. 做的 designer 先看選中的圖，把你選的方向留言到 issue 上留紀錄，再照著實作、開 PR，PR 裡同樣以圖片附上前後截圖和路徑。reviewer 會拿 after 截圖和你選的方向比對，不一致就當成 `[P1]` 退回。`--again` 的意見也由接手的 designer 先留言到 issue 或 PR 上。sup 自己不會在 tracker 上留言。

  沒選方向之前，sup 不會派 reviewer，所以不會被合併：designer 沒出方向就開了 PR、PR 是被認領進來的、或是開這個功能前就已經在做的，都會停下來，把那支 PR 的 before/after 當成唯一的選項等你決定；`--again` 會派 designer 照你的意見改那支 PR，改完再給你看一次。開這個功能前已經在 review 的不受影響。item 結束後還開著、沒人選過的設計 PR，就算開了 `review_external_prs` 也不會被當成外部 PR 審查合併，而是請協調者關掉。用 `sup spawn designer -m` 指派的 task 沒有 issue 可以貼選項，不走這一關。issue 做完後又被重開，會重新出方向、重新選。小改動不需要選方向時，在 issue 加上 `design-fix` label（ux-audit 開的嚴重度 1、2 問題會自己加），或在派工前先 `sup pick <item> "照 issue 描述做"`，designer 就直接照 issue 實作，reviewer 拿 issue 的描述比對；這種情況不會被寫成「人選的方向」。label 只在 issue 還沒派出去時有效：designer 開始出選項之後才貼上的不算（免得 agent 自己貼 label 跳過選方向），這時要免選就用 `sup pick`。給 agent 看的 label 對照表裡不列 `design-fix`，其他 agent 開設計 issue 時不會順手貼上它而跳過選方向。這個關卡是 `[roles.<角色>] pick_direction`，designer 預設開，設 `false` 關掉；其他走 PR 的角色（writer、coder）也可以打開。

  圖片放在 tracker 上，換一台裝置也看得到：Gitea 用 `gt issue attachment upload` 上傳成附件，在留言和 PR 內文裡直接顯示（圖片連結跟 Gitea 其他頁面的連結一樣，用它設定的 `ROOT_URL`）；GitHub 的 `gh` 不能上傳圖片，designer 在自己暫存區裡另開一個 worktree（`$SUP_SCRATCH/shots-wt`），把圖推到另一個分支 `sup-shots/<item>` 再連過去，推完就 `git worktree remove` 掉，讓下一個 designer 能再 checkout 這個分支（未實測），這個分支不會自動刪；其他 tracker 還沒有驗證過的上傳方式，只會列出本機路徑。
- **ux-audit** 在 base 分支的 detached checkout 上評分，什麼都不改。開一個加了 `ux-audit` label 的 issue，寫明要評哪些畫面或流程（或整個產品），就會派給它；也可以用 `sup spawn ux-audit -m "評分範圍"` 直接開。跟 qa 一樣先規劃、再分步驟做，報告寫在 `.supervisor/run/<agent>-ux-audit.md`。問題的開法：
  - 嚴重度 2 以上的，每個問題開一個 `UX: ` issue；
  - 嚴重度 1 的，同一個畫面合成一個 issue；
  - UI 就能修的交給 designer：嚴重度 1、2 加 `design-fix`（修法已經寫清楚，直接做，不用先選方向），嚴重度 3、4 加 `design`（要重新設計，先出方向由你選）。要改邏輯的不加 label，交給 coder。

**skill**：使用者或專案有裝 `ui-ux-pro-max`、`impeccable` 時，兩個角色會優先用它們，其次用其他設計類 skill；都沒有就照角色檔內建的檢查清單做，評分格式不變。

**圖像模型**：需要產生設計稿或素材，但環境裡沒有能用的圖像模型時，agent 先做完不需要圖的部分，再用 `sup ask` 透過協調者向你要。金鑰不會寫進 repo、PR、issue 或報告。

**模型**：這兩個角色跑 claude 時，預設用 opus，不用 `[roles.default]` 的模型；effort 照 `[roles.default]`，沒寫就是 `high`。它們也不帶 `[roles.default]` 裡的 `--disable-slash-commands`（其他參數照常繼承），所以拿得到 skill。在 `[roles.designer]` 或 `[roles.ux-audit]` 自己寫 `model`、`effort`、`args` 就照你寫的；換成別的 agent 時，這些預設都不套用。

## 從出過的狀況學經驗

sup 會記下工作中出過的狀況，定期整理成經驗的提議，你同意的才會交給之後的 agent。你不用設定任何東西。

**記下什麼**：sup 自己看到的事實，不靠 agent 回想。同一個項目上同一種狀況只記一筆，再發生就加次數：

- 被退回的回報（sup 因為離線、還在確認項目歸誰，或暫時讀不到 PR 狀態而退回的不算；其他 tracker 讀取失敗造成的退回目前還是會記下，由 retro 判斷）
- review 找到 P0 或 P1 的問題
- review 進入第三輪
- agent 中途掛掉，或回報 `failed` 說做不下去
- 協調者暫停項目（`sup hold`）或交給你決定（`sup escalate`）
- PR 合併時，有 commit 沒被 review 看過

順利完成的項目什麼都不記。

**什麼時候整理**：自上次整理後有 3 個項目出過狀況，或是有任何狀況而且距上次（第一次則是距最早那筆）已滿一週，sup 就開一個 retro agent。兩次整理至少隔一天；你還沒回答上一批提議時不會開新的；`auto_dispatch` 關掉或 `sup pause` 時也不開。retro 在 base 分支的 detached checkout 上讀程式和 issue、PR，什麼都不改，只寫出提議。協調者不能用 `sup spawn` 或 `sup assign` 叫出這個角色。retro 不等任何人：它回報做不下去、被協調者 release 或 hold、或是重開一次後又意外結束，這次整理就直接結束，不會停在那裡擋住之後的整理；它看過的記錄留給下一次（至少隔一天）。

**提議的規矩**（sup 會檢查，不合格就退回給 retro 改）：

- 每條經驗是給一個角色的一行具體做法，最多 400 字，要寫出能避免那次狀況的指令、檔案或檢查。「要小心」這種空話不收（這一點靠 retro 的指示）。
- 每個提議都要列出來自哪些項目，而且必須是 sup 記錄過的項目。新經驗要在至少 2 個不同項目上發生過；只有「有 commit 沒被 review 看過」這種嚴重的事，1 次就可以提，提議上會標明只發生過 1 次。
- 每個角色最多 8 條。已經滿了，新提議就要寫明它合併或取代哪幾條，收下時一起換掉。
- 一次最多 6 個提議，也可以一個都沒有。
- retro 要檢查每一條已收的經驗：提到的檔案或指令已經不在、跟事實矛盾，或收了之後同樣的事又發生，就提議改寫或刪掉。
- sup 自己造成的問題（檢查、指示、時機）不算經驗，會另外列給協調者轉告你，不用回答。

**你要做的**：協調者收到 `LESSONS TO KEEP?` 訊息時，會把每個提議和理由拿給你看，sup 也會通知你。你用平常的話回答，例如「收 1 和 3」「第 2 條改成…」「都不要」，協調者照你的話執行 `sup lessons keep 1 3`、`sup lessons keep 2 -m "你的說法"`、`sup lessons reject …`。協調者的指示寫明只能轉達、不能替你決定，`sup answer` 和 `sup ack` 都結不掉這則訊息；但 sup 分不出指令是誰下的，這一點靠的是指示。沒回答的提議一直等著，不會自己生效，也不擋任何工作；sup 每天提醒你一次，不會一直催協調者（通知發不出去時，改成每天把這則訊息再交給協調者一次，由它在對話裡告訴你）。想看現在有哪些經驗，或刪掉一條，也是跟協調者說（`sup lessons`、`sup lessons remove L3`）。刪掉的經驗如果還有提議要改寫或刪掉它，那些提議會一起撤回。

**給誰**：之後開的 agent，任務說明的最後會附上它這個角色的經驗。已經在跑的 agent 不會補發。

**存在哪裡**：`.supervisor/lessons.json`，在 sup 自己的目錄裡。專案的 CLAUDE.md、AGENTS.md 和 repo 裡的檔案都不會動。`.supervisor/` 不進 git，所以同一個 repo 在不同機器上各學各的。

## 什麼時候會找協調者，什麼時候找你

supervisor 能自己處理的就不往上報：

- 已知的對話框（例如 claude 的資料夾信任）直接按掉。同一個對話框按了兩次還沒消失，就不再按，改成通知協調者。
- agent 停下來卻沒回報，先催兩次。畫面超過 `timing.stall`（預設 45 分鐘）沒變時，會先檢查這個 pane 底下整棵行程樹的 CPU 時間是否還在增加；還在增加代表測試或建置仍在跑，不算卡住。
- worker 意外退出，自動補一個，沿用同一個 worktree。agent 自己路徑上已經有 checkout 時，只有 git 確認它就在這個項目的分支上才會用；在別的分支上（或查不出分支）就不用也不動，啟動失敗並通知協調者。
- 還不知道自己在 code host 上的帳號（身分查詢失敗）時，如果某個 issue 的 `sup/<項目>` 分支上已經有開著的 PR，supervisor 既不認領也不派 coder，因為那可能是自己的 PR，重做會浪費。它會通知協調者，每分鐘重查身分，確認之後才認領，或當成外部 PR 處理。coder 開工後才認領到它的 PR 時，會告訴 coder 沿用那個 PR。
- 本地的 base 分支（通常是 `main`）自動跟上 origin（見 [base 分支同步](#base-分支同步)）。
- PR 和 base 的衝突提早處理（見[衝突](#衝突)）。

以下情況要協調者決定，supervisor 把它們合併成一則 `[supervisor]` 訊息送過去：

- worker 用 `sup ask` 提問。worker 的問題還沒得到答覆時，它的 PR 不會被審：sup 不派 reviewer，正在審的 reviewer 會被請走。協調者 `sup answer` 之後，答覆可能要 worker 改 PR，所以要等 worker 照答覆做完：推上修改並回報 `pushed`，或沒東西要改就結束這一輪，才派 reviewer；`sup ack` 結案則馬上派（`sup tell` 不算答覆，升級給人後 `sup unhold` 也不會關掉問題；`auto_review` 關掉時，改成那時才請協調者開 review）。已經回報問題、在等修正的 reviewer 會留著，修正在問題答覆前推上來，它才會被請走。手動 `sup spawn reviewer` 也會被拒絕，`sup status` 的 HELD 欄會寫在等哪一則問題。worker 還沒問之前就已經審完合併的擋不住，所以要人確認才能合併的工作，worker 會先 `sup ask` 再 `sup report pr`。
- 不認得的對話框
- agent 卡住或停擺
- review 超過 `max_review_rounds` 輪
- PR 被關掉但沒合併
- 不是 supervisor 管的外部 PR
- 開著卻沒有任何東西會讓它開始的 issue（見[開著的 issue 都要有著落](#開著的-issue-都要有著落)）

協調者用 `sup answer`、`tell`、`keys`、`release`、`spawn` 處理。如果有工作沒做完、卻沒有任何 agent 在跑，或某個項目超過幾分鐘沒有進展，supervisor 也會提醒協調者。沒有 agent 在跑的提醒（IDLE）和待決定的 QUESTION 一樣，原因有變才重發，而且至少隔一個 `timing.remind`（預設 15 分鐘）；已經有別的原因時，機器容量時有時無不算變。協調者沒處理的，照一般訊息的方式再提醒；團隊又有 agent 在跑，或工作都做完了，那則 IDLE 就自動關掉。

用 `-m` 派的臨時任務，worker 被 `sup release` 之後會停在 hold。不要再做的，協調者用 `sup close <task> "原因"` 照現狀結束它：不派新的 worker，也不派人去清 worker 記錄的資源（例如刻意留著在跑的 demo），只告訴協調者還有哪些留著。還有 agent 在做的任務要先 release；issue 和 PR 不用這個指令，到 tracker 上關掉就好。

開了 PR、合併了、review 退回幾項這類 FYI 不需要協調者做什麼，所以不會單獨叫醒它：每叫醒一次，協調者就要帶著它整段越來越長的對話跑一輪。

- FYI 先留著，等下一則需要決定的訊息一起送，或最舊的一則等滿 `timing.fyi_batch`（預設 30 分鐘）才整批送出。
- 需要協調者動手的 FYI 立刻送，例如全部完成、協調者重開、驗收沒有自動開始、兩個 worker 搶同一個 PR。
- 只有 FYI 的那批訊息會註明不必回覆，也不必跑 `sup ack` 或 `sup status`。還沒送出的 FYI 在 `sup inbox` 看得到。
- 設 `fyi_batch = "0"` 會回到每則 FYI 都立刻送的舊行為。

會主動通知你的只有以下幾種情況，都透過 herdr 通知，每 15 分鐘重發一次，直到處理完：

- 協調者執行了 `sup escalate`。這類事情包括需要憑證、會花錢、做不可逆的正式環境操作、牽涉產品方向。被 escalate 的項目會暫停，其他工作照常進行。
- 有經驗的提議等你決定（見[從出過的狀況學經驗](#從出過的狀況學經驗)）。這項不擋任何工作，所以每天才提醒一次，也不算在「決策滯留」裡。
- 有決策滯留超過 30 分鐘。
- 協調者卡在核准框。
- 協調者不在了。

herdr 預設不顯示通知（`[ui.toast] delivery = "off"`）。要收到通知，請在 `~/.config/herdr/config.toml` 加上：

```toml
[ui.toast]
delivery = "system"   # 或 "herdr"（在 herdr 視窗內顯示）
```

通知發不出去時，`sup status` 會顯示警告，`sup escalate` 也會提醒協調者直接在對話裡告訴你。

supervisor 只在協調者閒置、畫面幾秒內沒有變化、輸入框也是空的時候送訊息，免得打斷你打到一半的字。claude 輸入框裡的灰色建議文字（ANSI dim）不算你打的字。

## 指令

**設定與管理**（在 repo 裡執行）：

| 指令 | 作用 |
|---|---|
| `sup init [--tracker auto\|github\|gitea\|gitlab\|jira\|none]` | 寫 `.supervisor/config.toml`；`--print-defaults` 列出所有預設值 |
| `sup init --global` | 寫全機器設定 `~/.config/sup/config.toml` |
| `sup start` / `sup up` | 開協調者和 daemon / 把目前 pane 的 agent 設為協調者 |
| `sup coordinator restart [--upgrade]` | 見[重開協調者](#重開協調者例如升級-coding-agent) |
| `sup down` | 停掉 daemon，worker 繼續跑 |
| `sup daemon` | 在前景跑 daemon |
| `sup guide` | 印出協調者說明 |
| `sup doctor` | 檢查 tracker CLI 的輸出、herdr、容量、PATH |
| `sup ls [--json]` | 列出這台機器上所有 team（不必在 repo 裡執行） |
| `sup version` / `sup upgrade` / `sup reload` | 見[升級 sup](#升級-sup熱升級) |
| `sup roles [export]` | 列出角色解析後的設定 / 把內建角色檔複製出來改 |

**協調者**：`sup status [--json]`、`inbox [--json]`、`answer <id> "…"`、`tell <agent> "…"`、`keys <agent> down enter`、`read <agent> [--lines N]`、`spawn <role> --issue N | --pr N | -m "task" [--keep]`、`assign <N> <role>`、`hold <item> ["原因"]`、`unhold <item>`、`pick <item> "人的選擇" [--again]`、`lessons [keep <n>… [-m "人的說法"] | reject <n>… | remove <L-id>…]`、`release <agent>`、`close <task> ["原因"]`、`ack <id>`、`escalate <id|item> "…"`、`pause`/`resume`、`kick`、`takeover <item> "原因"`、`tests <item> full|incremental|auto`。`sup pause` 只停止派新項目，進行中的工作照常。

**worker**：`sup report pr --pr N [-m "…" | -F file]`（`pr` 一定要帶 PR 編號）、`sup report <pushed|findings|merged|cleaned|done|options|progress|failed> [--pr N] [-m "…" | -F file]`、`sup ask "…"`。要人決定，或有東西做好了要人看、要人確認（例如截圖頁）而工作要等回覆時，用 `sup ask`：`progress` 只記在 `daemon.log`，不會告訴任何人。例外是 sup 當時沒在等這個 worker 回報（例如它的 PR 正在等 review）：這時它送來的 `progress` 會當成問題轉給協調者，協調者的回覆會傳回給它。文字有多行，或含反引號、`$`、引號時，用 `-F file`（`-F -` 從 stdin 讀），免得被 shell 展開。

**離線：`sup offline` / `sup online [--force]`。** 筆電要離開網路（或闔上螢幕帶走）之前執行 `sup offline`，回到有網路的地方再執行 `sup online`。兩個指令預設作用在這台機器上你所有正在跑的 team，`--repo DIR` 只作用在一個。離線期間需要網路的事都停下來，也不打擾任何人；`sup online` 先核對所有權再讓 agent 繼續。細節見[離線與上線](#離線與上線)。

## 認領：單人與多人開發

每個 issue 和 PR 都會被明確認領，這一步由 supervisor 在開 agent 前用程式完成，不靠 agent 自己記得：

- **issue（coder）**：開 coder 之前，先把 issue assign 給目前登入的帳號（`@me`），再留一則認領留言。assign 失敗就不開 coder，延後重試，solo 模式也一樣。留言看得到的部分只有角色、session id 和 agent 用的模型；主機、team、instance 等判斷用的資訊放在隱藏的 `<!-- sup-claim {...} -->` 標記裡，給其他 sup 讀取。模型一開始取自啟動設定（`--model`、`ANTHROPIC_MODEL`、claude 的 settings，都沒設就寫 `default`），agent 回應過之後，心跳和 PR 認領會改成 session 紀錄裡的實際模型 ID。
- **PR（reviewer）**：開 reviewer 之前，先把 PR assign 給自己，再留一則認領留言，附上實作者的 session。assign 或留言失敗就不開 reviewer，延後重試。coder 回報 `report pr` 時不會 assign PR，PR 由 reviewer 認領。
- **結束**：項目完成後留一則釋放留言。

claude 啟動時帶 `--session-id`，session id 由 supervisor 事先決定，所以認領留言寫的就是 agent 的真實 session。其他種類的 agent 改用 herdr 回報的 session。

**reviewer 一定是不同的 session**：帳號可以相同，但每個 agent 都是全新的 session，帶 `--resume`、`--continue` 這類參數會直接被拒絕。reviewer 回報 `findings` 或 `merged` 時，supervisor 會核對它的 session 不在這個項目的實作者 session 清單裡。

兩台機器同時認領同一個 issue 時，以最先留下的認領為準，晚到的那台會留言放手。設定 `[policy] mode`：

| 情況 | `solo`（預設：一個人，可能有多台機器） | `team`（多人） |
|---|---|---|
| issue assign 給別人 | 不碰，通知協調者 | 不碰，通知協調者 |
| issue assign 給自己、但沒有 sup 認領 | 照常派工 | 照常派工 |
| 別的 sup 已認領 | 不碰 | 不碰 |

認領的 sup 每 10 分鐘改寫一次自己的認領留言當心跳。別台機器的認領一律不會自動接手；協調者用 `sup takeover <item> "原因"` 接手，assign 給別人的 issue 也可以這樣接過來。對帳、心跳、換人和哪些認領算數，見[認領的細節](#認領的細節)。

## 多個 repo：全機器設定與 `sup ls`

每個 repo 只會有一個 sup daemon：daemon 一啟動就先拿 repo 專屬的檔案鎖，拿不到就直接結束，不會去動另一個 daemon 的狀態或登記。不同 repo 的 sup 彼此透過兩樣東西協調：

- **全機器設定** `~/.config/sup/config.toml`：用 `sup init --global` 產生。載入順序是內建預設 → 全機器設定 → repo 的 `.supervisor/config.toml`。`[machine]` 只認全機器設定，repo 裡寫了也不算。

  ```toml
  [machine]
  max_agents_total = 10          # 所有 repo 加起來最多幾個 agent（0 表示不設總上限）
  [machine.priority]
  "/Users/me/devel/ledger" = 10  # 資源緊張時優先開 agent；鍵是 repo 的絕對路徑
  [limits]
  max_mem = 0.85                 # 資源門檻寫在這裡，所有 repo 一起適用
  ```

- **team 登記表** `~/.local/state/sup/teams/`：每個 daemon 每隔幾秒寫入自己的狀態，包括 agent 數、在等的 agent 數、開著的項目，以及要協調者決定和要人決定的事項數。開任何 agent 前的全機器檢查會讀這份登記表：總數到了 `max_agents_total` 就不開；剩下的名額不夠分給優先級更高、還在等的 team 時，低優先級的 team 會讓位。daemon 結束時會刪掉自己那一筆；程序意外死掉留下的那一筆，`sup ls` 讀到時會順手清掉。

`sup ls` 列出這台機器上所有 team，最後一行是全機器的 agent 總數、負載、記憶體，以及最近 90 秒開了幾個 agent：

```
TEAM    PRIO  AGENTS  WAITING  OPEN ITEMS  DECIDE  COORDINATOR  TRACKER  REPO
ledger  10    3       1        4           1       idle         gitea    /Users/me/devel/ledger
blog    0     1       0        1           0       working      github   /Users/me/devel/blog

machine: 4 agent(s) (max_agents_total 10) · load 3.20/12 cpu · mem 78% used, 7100 MB free · 1 launch(es) in the last 90s
```

改了全機器設定之後，要對每個 repo 執行 `sup down`，再執行 `sup up` 或 `sup start`，新設定才會生效。

## 升級 sup（熱升級）

重新 build 之後，所有在跑的 sup 會自動換成新版：

1. daemon 每 2 秒檢查一次自己的執行檔。
2. 檔案變了、且穩定 3 秒以上，就先執行 `sup version` 確認新版能跑，並問新版支援哪些交接功能。
3. 新版支援的話，先用新版執行 `sup daemon --check`：載入這個 repo 的設定、角色檔（含樣板）、tracker 和狀態，什麼都不啟動。檢查不過就不換，繼續跑舊版，並通知協調者原因。
4. 停止開新 agent，等正在開的 agent 開完，存好狀態。
5. 用 exec 原地換成新版，PID 和 herdr pane 都不變。新版支援的話，單一實例的檔案鎖會跨過 exec 直接交給新版，中間沒有空檔讓第二個 daemon 擠進來；換成不支援的舊版（降版）時，照舊由新程序重新拿鎖。新版啟動後讀回狀態，繼續管原本在跑的 worker。

新版不能執行時會略過，繼續跑舊版，並寫進 log。想自己控制升級時機，設定 `auto_upgrade = false`。

**部署新版一定要用「寫到暫存檔再 rename」**，例如 `scripts/build.sh`，或 `cp sup ~/.local/bin/sup.new && mv -f ~/.local/bin/sup.new ~/.local/bin/sup`。在 macOS 上，如果舊版正在跑的時候用 `cp` 直接覆蓋原檔，之後執行這個檔案都會被系統直接 kill（shell 顯示 `killed`，exit 137）。daemon 的自動升級也會因此失敗，只在 log 留下 `new sup binary rejected: ... signal: killed`，繼續跑舊版。遇到時用 rename 的方式重新安裝一次，再執行 `sup upgrade`。

- `sup version`：顯示這個執行檔的版本號，例如 `sup 261124.11`。
- `sup upgrade`：手動要求所有 repo 的 sup 換成新版，輸出像 `ledger  261124.10 -> 261124.11`。是不是同一版，看的是執行檔內容的雜湊，不是版本號字串。
- `sup reload`：重載這個 repo 的設定與角色檔。

已經在跑的 agent 沿用啟動時的角色說明，之後新開的 agent 才拿到新版的。協調者也一樣，要重開才會讀到新的說明。

## 設定

`.supervisor/config.toml` 只寫跟預設不同的值，完整預設值用 `sup init --print-defaults` 查看。常用的幾項：

```toml
[tracker]
authors = ["your-login"]        # 公開 repo 一定要設：worker 是 bypass 權限
claim_authors = ["teammate"]    # 除了自己和 assignee，也採信這些帳號的認領留言
include_labels = ["agent"]      # 只派有這些 label 的 issue（其他的交給協調者決定）
exclude_labels = ["backlog", "sup:skip", "wontfix", "blocked", "question"]  # 預設值：不派

[limits]
max_agents = 4
max_mem = 0.85

[roles.default]                 # 所有 agent，包含協調者
agent = "claude"
model = "sonnet"
effort = "high"

[roles.coder]
agent = "codex"
model = "gpt-6.2-sol"

[roles.reviewer]
model = "opus"
effort = "max"
```

`[policy]` 裡的流程開關（預設都開）：`auto_dispatch` 自動派新 issue，`auto_review` PR 開好就自動派 reviewer（關掉時由協調者用 `sup spawn reviewer --pr N` 決定），`claims` 認領，`sync_base` 同步本地 base 分支，`rerere` 打開 git rerere，`delete_merged_branches` 刪掉已合併的遠端 `sup/` 分支。

### Coding agent、模型和 thinking level

`[roles.<角色>]` 指定每個角色用哪個 coding agent、哪個模型、多高的 thinking level。`[roles.default]` 套用到所有 agent，包含協調者；`[roles.coordinator]` 和各角色名（`coder`、`reviewer`、`writer`、`researcher`、`qa`、`designer`、`ux-audit`、`retro`，或你自己加的角色）覆蓋它。designer 和 ux-audit 有自己的預設，見[設計與 UX 評分](#設計與-ux-評分designerux-audit)。

- `agent`：herdr 能啟動的 agent 種類，例如 `claude`、`codex`、`pi`、`agy`、`grok`、`gemini`、`opencode`、`amp`、`copilot` 等等（完整清單見 `herdr agent start --help`）。
- `model`：傳給那個 CLI 的模型名稱，格式依 CLI 而定。pi 在多個 provider 都有同名模型時，要寫 `anthropic/claude-haiku-5-5` 這種形式。
- `effort`：thinking level，例如 `low`、`medium`、`high`、`xhigh`、`max`，能用哪些值依 CLI 而定。
- `max_agents`：這個角色最多同時幾個 agent，0 或沒寫就不限制（見[同時開幾個 agent](#同時開幾個-agent)）。不從 `[roles.default]` 繼承。
- `pick_direction`：先出方向、由人選定後才實作和 review（見[設計與 UX 評分](#設計與-ux-評分designerux-audit)）。designer 預設開，其他角色預設關；只對走 PR 的角色有效，寫在不走 PR 的角色或 `[roles.default]` 會在 `sup status` 警告。不從 `[roles.default]` 繼承。
- `args`：額外加給 worker 的 CLI 參數，接在 agent 種類的 `args` 和角色檔的 `args` 後面。只用在 worker，協調者用的是 `[agents.<種類>] coordinator_args`。跟 `model` 一樣，只有 agent 跟 default 相同時才繼承 `[roles.default]` 的 `args`；角色自己寫了 `args` 就整組取代 default 的，寫 `args = []` 等於不加。帶有接回舊對話的參數（`--resume`、`--continue` 等）時，worker 不會啟動。

繼承規則：

- `agent`：角色自己的設定 → 角色檔 front matter 的 `kind` → `[roles.default]` → `claude`。
- `model` 和 `effort`：角色自己的設定 → 角色檔 `args` 裡的參數 → `[roles.default]`。只有 agent 跟 default 相同時才會繼承 default 的模型和 thinking level，因為模型名稱是各家專用的（codex 不認得 `sonnet`）。
- 全機器設定 `~/.config/sup/config.toml` 也可以寫 `[roles.*]`，repo 的設定逐欄覆蓋它。例如 repo 只寫 `effort`，就沿用全機器設定的 agent 和模型。

**省 token**：每個 claude worker 開場都會帶上你所有的 skill 清單。worker 用不到時，可以在全機器設定加：

```toml
[roles.default]
args = ["--disable-slash-commands"]   # worker 不載入 skill 和指令，協調者不受影響
```

在 suptest 用同樣 3 個 issue 實測（全部 sonnet，約 50 個使用者 skill）：每次呼叫的開場內容從約 40K 降到約 35K token，每個 worker 第一次呼叫要寫進快取的量從約 24K 降到約 13K。代價是 worker 用不到 skill；某個角色需要時，給它自己的 `args`（例如 `[roles.coder] args = []`）。designer 和 ux-audit 本來就會留著 skill。

內建支援、已實測的 agent：

| agent | 跳過確認 | 角色說明 | session id | 模型 | thinking |
|---|---|---|---|---|---|
| claude | `--dangerously-skip-permissions` | `--append-system-prompt-file` | `--session-id` | `--model` | `--effort` |
| codex | `-c approval_policy=never -c sandbox_mode=danger-full-access` | 跟第一則訊息一起送 | herdr 回報 | `--model` | `-c model_reasoning_effort=` |
| pi | 不需要 | `--append-system-prompt` | `--session-id` | `--model` | `--thinking` |
| agy | `--dangerously-skip-permissions` | 跟第一則訊息一起送 | herdr 回報 | `--model` | `--effort` |
| grok | `--permission-mode bypassPermissions` | 跟第一則訊息一起送 | `--session-id` | `--model` | `--reasoning-effort` |

codex 和 grok 不用 `--dangerously-bypass-approvals-and-sandbox`、`--always-approve`：這兩個 CLI 不接受同一個參數出現兩次，而很多人會在 shell 設定裡包一層 function 自動加上它們。herdr 是在互動式 shell 裡輸入指令，這些 function 會生效。codex 和 agy 首次進入一個資料夾時會問是否信任，supervisor 會自動確認。

其他 agent 種類沒有內建設定。用之前要在 `[agents.<種類>]` 補上 `args`（跳過確認的參數）、`model_flag`、`effort_flag`，沒補的話 worker 可能停在確認提示，`sup status` 也會出現警告。

其他說明：

- 協調者只在你跟它說話、或收到 supervisor 的訊息時才動作，處理完就結束這一輪，不會自己輪詢、等待或巡視 worker。claude 協調者啟動時就拿掉了能讓它自己開始新一輪的功能：背景指令（Bash 的 `run_in_background`）、排程與 `/loop`、workflow、subagent、Monitor、ScheduleWakeup、RemoteTrigger，以及傳訊息給其他 session。這些用 `--disallowedTools` 和 `--settings` 的 env（`CLAUDE_CODE_DISABLE_BACKGROUND_TASKS`、`CLAUDE_CODE_DISABLE_CRON`、`CLAUDE_CODE_DISABLE_WORKFLOWS`）關掉，在 claude 2.1.330 上確認過。
- 協調者不帶 worker 的跳過確認參數，因為它要讀不可信的 issue 內容。claude 協調者只開放 `sup` 和 tracker 的指令；其他 agent 當協調者時，預設每個指令都要你確認，想放寬就設 `[agents.<種類>] coordinator_args`。
- 生效時機：新開的 worker 才會用新設定。改完執行 `sup reload` 讓 daemon 重讀設定；協調者要重開（`sup down` 後再 `sup up`）。已經在跑的 agent 不會換。
- `sup status` 有 CLI、MODEL、THINKING 三欄；`sup roles` 列出每個角色解析後的設定。角色名拼錯、agent 種類 herdr 不認得、或缺少設定時，`sup status` 會出現警告。
- agent 啟動後馬上結束（參數錯、沒登入、模型名稱有歧義），supervisor 會在幾秒內判定失敗，把畫面內容附在訊息裡交給協調者，不會等滿啟動逾時。
- 認領留言會寫出 agent、模型和 thinking level；claude 的模型在 agent 回應過之後，會換成實際的模型 ID。

### 角色檔

角色說明在 `internal/roles/defaults/*.md`。執行 `sup roles export` 會把它們複製到 `.supervisor/roles/`，改那裡的版本就會覆蓋內建的。角色的 front matter 可以設定 `kind`（沒寫就照 `[roles.*]`）、`args`、`tab` 和 `worktree`。`worktree` 有四種值：`branch` 開新分支，`pr` 用 PR head，`base` 用 base 分支的 detached checkout，`repo` 直接用主 checkout，不建議使用。沒寫時預設 `base`，也就是每個 agent 都有自己的 checkout。

## 細節規則

這一節是上面各步驟背後的完整規則，供需要確認行為時查閱。

### PR 的核對

`sup report pr` 時，supervisor 向 tracker 確認：這個 PR 存在、不是 fork 來的、是自己的帳號開的、head 分支就是這個 worker 的分支，而且沒有被其他項目登記過（一個 PR 只能結一個 issue）。

- daemon 重啟後找回 PR 也一樣：分支名叫 `sup/<項目>` 不算數，一定要是同一個 repo、自己帳號開的 PR 才會接回來，其他的一律當外部 PR。
- PR 比 issue 先出現、先被當成外部 PR 的，等 issue 出現、通過同樣的核對後，會改接到這個 issue，審查也一起轉過去，不會再派 coder。

reviewer 的 checkout：

- 先抓 PR 自己的 ref（GitHub、Gitea 是 `refs/pull/N/head`，GitLab 是 `refs/merge-requests/N/head`，fork 的 PR 也拿得到），再找 origin 上的 head 分支。checkout 出來的 commit 必須等於 tracker 回報的 head commit。
- tracker 沒回報 head commit 時，只接受成功抓到的 PR 專屬 ref，同名的 origin 分支不算。tracker 回報的完整 head commit 本地已經有時，直接用，不必等 fetch。
- 拿不到或對不上時，不開 reviewer，交給協調者處理，絕不拿 base 分支或別的 ref 代替。
- agent 名稱不會重複，所以路徑上已經有 checkout 一定是之前留下的：一律不沿用，照[移除工作目錄](#移除工作目錄attic)的規則搬走再重建（git 不肯搬的就不開始，交給協調者）。要先確定拿得到 PR 的 head commit 才會動既有的 checkout；拿不到時原本的 checkout 照樣留著。

### review 回報的核對

reviewer 照這個順序做，讓所有數字都出自同一份清單：先寫好回報檔，每條 finding 一行；從這份檔案數出統計（例如 `P1x3 P2x2`），寫在檔案第一行；再發 review，每條 finding 一則 inline comment，開頭的嚴重度跟檔案裡那行相同，review 摘要第一行直接抄檔案裡的統計，摘要裡不放 finding；最後把每則 comment 的 id 補到對應的行尾，例如 `1. [P1] a.go:3, …, 怎麼修 (comment:9762)`，再 `sup report findings`。問題的實際位置不在 diff 裡時（缺測試、改了簽名弄壞的呼叫端、衝突），inline comment 貼在造成它的那一行改動上，內文寫明實際位置。

supervisor 先自己數一次：有 finding 沒標嚴重度、或統計對不上，就退回要 reviewer 補正。接著向 tracker 列出 PR 上的 inline comment 逐條核對，下列情況也退回：

- 沒附 id，或 id 不是這個 PR 上的 inline comment；
- 引用的是上一輪的討論串，而這一輪沒在裡面回覆（重審時沒修好的舊 finding，要在原串回覆）；
- 兩條 finding 引用同一則 comment；GitHub 上兩條 finding 引用同一個討論串；
- 這一輪貼出的 comment 不夠分：每則只能撐一條 finding，所以引用同一行上較早的 comment 不能多算一條；
- 嚴重度跟 inline comment 開頭寫的不一致。以這一輪撐這條 finding 的那則 comment 為準（重審時在回覆開頭寫新等級，就能調整沒修好的舊 finding）；它沒寫，看 finding 引用的那則；再沒有，看討論串的第一則。同一行上有好幾條 finding 都在用這一輪的回覆時，分不出哪則回覆屬於哪一條，只看它們各自引用的 comment。

「同一個討論串」的判斷：GitHub 用回覆連結（`in_reply_to_id`），同一行上的兩個討論串分得開；Gitea 沒有回覆連結，同一行上的 comment 都算同一串。GitHub 和 Gitea 會檢查；其他 tracker 列不出 inline comment，或 API 出錯時，只記 log 不擋。

回報裡的 `Out of scope:` 段落列出 reviewer 為範圍外問題開的新 issue。supervisor 逐一確認這些 issue 存在、還開著、不是目前這個 issue，否則退回；通過後通知協調者，新 issue 跟其他 issue 一樣自動派工（設了 `tracker.authors` 的話，要把自己的帳號也列進去）。

通過後，supervisor 把 findings 連同統計轉給 coder、通知協調者。supervisor 不在 PR 上另外發統計，PR 上看到的是 reviewer 摘要裡的那一行。

### review 的範圍

範圍以 issue 為準。finding 只能是：

- PR 沒做到 issue 要求的事；
- PR 的改動造成的問題：bug、回歸、安全、資料遺失、壞掉的 build 或測試，包括依賴它的程式碼；
- PR 新增、改動的程式碼沒有測試；
- PR 新增或改動的註解能改用程式碼表達：重複程式碼在做什麼、該改名或抽函式才清楚、描述改動過程、被註解掉的程式碼。這類算 `[P3]`；說明「為什麼」的註解不算。

每條 inline comment 要寫出它違反 issue 的哪一條要求，或是哪一行改動造成的。跟這個 issue 無關的問題（PR 沒動到的既有程式碼、issue 沒要求而且改動也沒造成的加固或 edge case、重構、風格）不算 finding，也不擋合併：reviewer 每個都另開一個新 issue，列在回報的 `Out of scope:` 段落。coder 認為某條 finding 超出範圍時，在那條討論串回覆理由，由 reviewer 確認後開新 issue。coder 實作時發現的無關問題也一樣另開 issue，不擴大 PR。

### 重審

同一個 reviewer 已經看過整個 PR，所以重審只看上一輪審完的 commit 之後改了什麼（`git diff <上一輪> <新 head>`）、改動碰到的程式碼，以及 coder 在討論串裡的回覆，不再從頭讀一次。

- 起點一定是某一輪真正審完（回報了 findings）的 commit，不是只通知過 reviewer 的 commit。reviewer 卡住時 coder 連續推了兩次，第二則通知的起點仍是上一輪審完的那個，不會漏掉中間那段。
- 一輪審查進行中又有新的推送時，不知道 reviewer 看到哪裡，這一輪回報後起點維持不變。
- 上一輪的 commit 不明，或歷史被改寫（上一輪的 commit 不是新 head 的祖先）時，照舊整個重審。
- 增量起點只給審完那一輪的同一個 reviewer 用，以 agent、它的 session，以及 herdr 回報的 CLI session 是否換過來辨識。換了新的 reviewer，或同名 reviewer 的 CLI 重開成新的 session，在它自己審完一整輪之前，每次重審都是整個重審。
  - herdr 回報的 session 跟啟動時不同，或第一次看到就已經不同，都算換了。
  - coder 回報推送時，會先向 herdr 查一次 reviewer 目前的 session，不等下一次輪詢。查不到、或 herdr 這次沒附上它之前回報過的 session，都當作可能換過，整個重審。
  - 已經排在待送佇列裡的增量審查通知，送出時 reviewer 若已換過，會改成整個重審。
  - 目前 herdr 不回報 claude 的 session，這部分只對會回報的 CLI 有效。
- `pushed` 必須是這個項目的 PR，而且 PR head 跟上一輪審過的 commit 不同，沒推新東西就回報會被退回。

重審不會重開審查。上一輪審完之後就沒人改過的程式碼，這一輪只能開 P0、P1 的新 finding，而且要在這個 PR 裡修好，不改開後續 issue；P2、P3 改開後續 issue，不擋合併。

- supervisor 核對每個新開的 P2、P3 inline 討論串：位置要落在上一輪審完的 commit 之後改過的行上（`git diff <上一輪> <新 head>`），不然就退回，請 reviewer 改開後續 issue、在討論串回覆 issue 編號並關掉討論串、修正統計，再重新回報。
- 舊討論串裡的回覆（上一輪沒修好的 finding）不受限制。新改動弄壞了沒改過的程式碼時，finding 貼在造成它的那一行改動上。
- coder 合併進來的 base 改動不算這個 PR 的，那些行上也不能開新的 `[P2]`／`[P3]`。
- 這條限制寫在重審通知和 reviewer 的任務裡，換了 reviewer 也一樣適用；只有收到這段說明的 reviewer 才會被核對（舊版本送出的重審不算）。
- 判斷不了時不擋：審查進行中又有推送、找不到 commit 或歷史被改寫、留言貼在刪掉的行上，或 tracker 列不出 inline comment。

### 合併的核對

- reviewer 的合併指令帶著審過的 commit（`gh`、`gt` 用 `--match-head-commit`，`glab` 用 `--sha`），審完之後才推上去的東西不會被一起合進去。
- supervisor 只認這個項目自己登記的 PR（`--pr` 帶別的編號會被拒絕），並向 tracker 確認確實已合併。合併時的 head 若不是審過的那個 commit，合併已經無法撤回，會通知協調者去看多出來的 commit。
- PR 在流程外被合併時也一樣：合併的 head 跟審過的不同，就通知協調者。reviewer 還在等回報時，合併的 head 若不是審過的那個，不等它；若是，最多等 10 分鐘讓它自己回報 `merged`。
- issue 若還開著就替它關掉，接著叫 coder 清理資源。關 issue 失敗時會記下來重試，不會因為 issue 還開著就把它當成重開、重新派工。
- 合併後，supervisor 刪掉 origin 上的 `sup/<項目>` 分支（`delete_merged_branches`，預設開）。用 `--force-with-lease` 刪，只在分支還指著合併的那個 commit 時才刪；合併後又有人推了東西就保留。fork 來的 PR、不是 `sup/` 開頭的分支都不碰。

### 衝突

每次合併之後和每 5 分鐘，supervisor 會 fetch `origin/<base>`，用 `git merge-tree` 把每個還沒合併的 PR 在記憶體裡合一次，不碰任何 checkout。

- 等 review 的 PR 合不進去，就退回 coder，附上衝突的檔案，解完才派 reviewer。coder 已經退出時，補上的 coder 也會收到這些檔案。
- coder 正在修 finding 時，supervisor 會補一則訊息，請它推之前先把 base 合進來。
- 正在 review 的那一輪不打斷，衝突跟這一輪的 finding 一起交給 coder。
- coder 開 PR（`sup report pr`）或推修正（`sup report pushed`）時，supervisor 先在本機檢查。還有衝突的 PR 不送 review：`pr` 照樣登記，但直接退回 coder；`pushed` 直接拒收。
- 同一個 PR head 只通知一次。檢查不了的情況（commit 不在本機、git 早於 2.38）不擋流程，只記在 log。
- 還沒有 review 過的 PR，rebase 或 merge 都行。review 過一輪之後只能 merge `origin/<base>`：rebase 會改寫 reviewer 已經看過的 commit，重審就沒辦法只看增量。
- daemon 啟動時，如果各層 git 設定都沒設過 `rerere.enabled`，會為這個 repo 打開 git rerere，同一種衝突解過一次之後就會自動套用。不要的話，設 `rerere = false`，或自己設定 `rerere.enabled`。

### 關 pane 和清理

- herdr 會把 pane ID 重新分給別的終端，所以每次關 pane 前都會確認裡面還是 agent 啟動時的那個終端；確認不了就不關，只通知一次。daemon 重啟、agent 意外退出、釋放 agent 時也一樣。
- 重試關 pane 時，換成別人的終端就不關，直接當作已關閉。舊紀錄沒有記下終端時，只有 pane 裡還是那個 agent（名字相同）才關，否則不關，請協調者自己確認。
- 重試時若無法確認 pane 裡是誰，pane 不關，這筆清理紀錄保留下來，之後每輪安靜地再檢查一次（只通知一次）。在那之前，它的 worktree 和 scratch 都不刪，同一分支要再派工時也不會把這個 checkout 交給新的 worker（每小時提醒一次）。等那個 pane 消失、或確認換成別的終端，清理就照常進行。舊版本留下的同類標記也照樣認得。
- 關 pane 或刪 worktree 失敗時記在 state 裡重試，連續失敗三次才通知協調者。
- 刪 worktree 在背景進行，要等這筆紀錄確實寫進磁碟上的 state 才開始刪（存檔失敗時就先不刪），成功才移除紀錄，所以 daemon 刪到一半重啟，下次也會再刪一次。
- 還在等刪、正在刪或等重試的 worktree 不會分給新的 agent，派工延後到刪完為止；別的 agent 正在用的 worktree 也不會被刪。pane 關不掉時，它的 worktree 要等 pane 確實關掉才刪，因為 agent 可能還在裡面工作。
- 刪 worktree 只碰 `.supervisor/worktrees/` 下一層、而且 git 認得的 worktree。
- 暫存檔：每個 agent 有自己的暫存目錄 `$SUP_SCRATCH`（`.supervisor/run/scratch/<agent>/`，在 worktree 外面），回報檔、PR 和 issue 內文等暫存檔都寫在這裡，不寫 `/tmp`。agent 被釋放時 supervisor 刪掉這個目錄，所以 reviewer 回報 `merged` 後馬上被收掉、來不及自己清也沒關係。agent 的指示也明寫不要自己刪這個目錄或裡面的檔案（需要空目錄就另建一個新的子目錄）：收尾時跑 `rm -rf $SUP_SCRATCH/*` 這類指令，每次都會停下來等人確認。另外，指示要求 `rm` 直接寫出要刪的路徑，不准先 `cd` 再刪 `./*` 這類相對路徑（`cd` 失敗就會刪到自己的 worktree）；路徑來自變數時寫成 `rm -rf "${DIR:?}"`：變數是空的就直接失敗，不會變成從 `/` 開始刪。這些規則適用於每一個 `rm`，包括 agent 寫進腳本裡的（例如截圖前先清掉舊圖）；腳本裡的 `rm` 停下來等確認過一次，就要先改腳本再重跑，不然每跑一次都會再停一次：自己寫的腳本直接改；專案裡的腳本在 PR 範圍內就在 PR 裡改，不在範圍內就開 follow-up issue，同時自己照正確寫法跑那一行。要乾淨的目錄時，路徑由 agent 自己決定的就另建新的（新子目錄，或在 `$SUP_SCRATCH` 底下 `mktemp -d`），不清空舊的，舊的等收尾時再刪；路徑由工具固定的（build 產物、`test-results/`）才用完整路徑刪掉那個目錄。`$SUP_SCRATCH` 裡什麼都不刪，截圖收尾時也保留。coordinator 拒絕 worker 的 `rm` 確認時，也照同樣的寫法要求它重寫；為了重複使用而清空目錄、或刪截圖的 `rm`，不管怎麼寫都拒絕，叫它改開新的子目錄；`rm` 來自 worker 自己寫的腳本時，叫它改腳本，不開 issue，也不問人。pane 關不掉時（agent 可能還在跑），目錄保留到 pane 確實關掉才刪。啟動時目錄一定是空的；啟動失敗或 daemon 當掉留下的，由每小時的掃描刪掉，但要目錄裡所有檔案 24 小時都沒有變動（只改寫既有檔案也算變動），而且沒有還關不掉、或無法確認身分的 pane 可能還在用它，才會刪。
- 收尾資源：目標是開發和測試留下的東西一用完就清掉，而且不誤刪。
  - **記錄**：同一台機器上同時有好幾個 agent，所以 agent 建立容器、compose 專案、資料庫、測試帳號時，名字要帶上自己的 agent 名，建好就馬上記一行到 `.supervisor/run/<agent>-resources.md`（是什麼、怎麼移除：容器或專案名、路徑，port 只用來辨認；行程記 `ps -p <pid> -o pid=,lstart=,command=` 印出的那一行）。移除後在那行開頭加 `[removed]`；移除不了就加 `[left: <原因>]`，之後會轉告人。
  - **怎麼刪**：停止和移除只照記下來的 PID 或名字做，不用名稱比對或 port 去找（`pkill -f node`、`kill $(lsof -ti :3000)`、`docker rm -f $(docker ps -aq)` 這類會停到別的 agent 的服務）。行程結束後 PID 會被重用，所以停之前要再跑一次同樣的 `ps` 比對啟動時間和指令，不一樣就表示原行程已經不在，只標 `[removed]`，什麼都不停。coordinator 遇到用名稱比對或 port 找目標的停止或刪除，或刪共用快取的確認，一律拒絕；這類指令出自腳本時，跟 `rm` 一樣叫它先改腳本。
  - **port 和共用快取**：起服務時用空的 port（讓工具自己挑，或先檢查），並記下 port；port 被佔了就換一個，不去停佔著的行程；專案把 port 寫死的（e2e 設定、compose 檔），只在這次執行用環境變數或參數覆寫，不 commit，覆寫不了就等一下再試，試幾次不行就 `sup ask`。共用的快取和工具不算自己的資源，就算是自己下載的也不記、不刪：Playwright 的瀏覽器、npm、pip 等套件快取、拉下來的 docker image。放在 `$SUP_SCRATCH` 裡的東西（venv、log）也不記，supervisor 會在釋放時刪掉。
  - **回報前要清完**：agent 回報工作結束（`cleaned`、`done`、`merged`、`options`）時，supervisor 會檢查它的記錄檔，以及它接手的、已經不在的 agent 的記錄檔，只要還有沒標記的行就退回，要它先清完再回報。
  - **沒收尾就結束的 agent**：項目會記下每個在它上面做過事的 agent（worker 和 reviewer 分開記）。之後在同一個位置上接手的 agent（出選項之後做實作的 designer、替補的 worker 或 reviewer），以及收到清理通知的 worker，都會收到前面已經不在的 agent 的記錄檔路徑，記錄裡沒標記的由它一起收。項目要結束時如果還有沒標記的行（agent 中途掛掉），supervisor 不直接結束，而是開一個 agent（用 base 的 detached checkout，不碰原本的分支；issue 已經關了，所以不認領）照記錄去清，清完才結束；這只試一次，那個 agent 起不來或中途掛掉，項目照樣結束。項目被暫停（hold）、被別的 sup 認領、或認領還在確認時不會開這個 agent，直接結束並發 FYI。清理階段開的 agent 一律不認領 issue（工作已經做完，issue 通常已關）。記錄裡沒有的不刪，寫進回報；完全沒有記錄時，只移除確定屬於這項工作的東西（以它的 agent 名或分支命名、在它的 worktree 裡），其餘寫進回報。
  - **supervisor 自己刪的**：項目結束時，每一行都標了 `[removed]` 的記錄檔由 supervisor 刪掉；還有沒標記或 `[left: …]` 的行，記錄檔留著，發一則 FYI 給 coordinator 列出來，請它轉告人。截圖只有在 tracker 確定有同一份時才刪：項目結束時，supervisor 向 tracker 列出項目的 issue、PR 和報告裡提到的 issue 上的附件，本機的截圖檔名和大小都對得上才刪（symlink 一律不刪），刪完再移除變空的子目錄；問不到 tracker、或對不上的都保留。目前只有 Gitea 能這樣核對（`gt issue/pr attachment list`），其他 tracker 的截圖都保留。designer、qa、ux-audit 都把截圖以圖片放到 issue 或 PR 上，所以通常都能刪。
  - **agent 不刪的**：`.supervisor/run/` 底下的東西（暫存區、截圖、報告、記錄檔）agent 一律不刪，收尾時也一樣；記錄檔只加標記。coordinator 遇到刪這些東西的 `rm` 也會拒絕。報告（研究、qa、ux-audit）是交付的成果，會一直保留。designer 做選項時的原型建在 `$SUP_SCRATCH` 底下的新目錄，由 supervisor 在釋放時刪掉；它回報 `options` 之前要自己停掉開過的伺服器和瀏覽器，因為之後沒有清理階段。
- 孤兒 worktree：每小時掃一次 `.supervisor/worktrees/`。沒有任何 agent 或進行中的項目在用的 worktree 先記下來，24 小時後仍沒人用，才照下面的規則移除，例如舊版本漏掉的、或 daemon 當掉留下的。因為有改動而原地保留的，之後不再自動碰，留給你決定。
- 停放時留下的 worktree：項目結束時（正常完成、在流程外被合併或關掉、被收掉），一起照下面的規則移除。

### 移除工作目錄（attic）

所有移除都照這套規則，包括正常的 `cleaned`、停放後留下的 worktree、孤兒 worktree，以及 qa、reviewer 路徑上留下的舊 checkout。這些目錄都是 supervisor 替 agent 建的；被忽略的檔案（build 產物、`node_modules`、`target`、快取、`.env` 等）是 agent 和測試自己產生、可以重建的東西。

1. **先搬，不刪。** 用 `git worktree move` 把整個 checkout 搬進 `.supervisor/attic/<名稱>-<時間>`。git 照樣認得它，index、進行到一半的 rebase 或 merge、只存在這裡的 commit、未追蹤和被忽略的檔案，全都原封不動。搬過去之後把 HEAD detach，分支就空出來，接手的 agent 可以照常用。
2. **git 不肯搬的就原地保留：** 被 `git worktree lock` 鎖住的（通知裡附上鎖定原因，解鎖後下次就會搬），以及有已初始化 submodule 的（git 無法搬動，請自己處理）。
3. **搬完馬上判斷一次。** 除了被忽略的檔案什麼都沒有的，當場連同這些檔案一起刪掉，用 `git worktree remove`（不加 `--force`，git 自己也會再擋一次）。只要有一點不尋常就保留：
   - 有改動、刪掉或未追蹤的檔案（用明確指定的參數查，不受 `status.showUntrackedFiles` 等設定影響）；
   - 有檔案被 index 標成 assume-unchanged 或 skip-worktree（不管內容或權限有沒有變）；
   - 有已初始化的 submodule；
   - 有進行到一半的 git 操作；
   - 有 worktree 自己的 ref；
   - checkout 的 commit 不在任何 ref 上。這裡的 ref 指本地分支或 tag、origin 上現存的分支、origin 列出的任何 ref（包括 PR 的 ref），或搬進 attic 時記下的合併 PR head。

   判斷不了時（例如連不上 origin）也不刪，留到下次。保留的會通知協調者，附上 attic 裡的路徑；通知寫明這是人的事，協調者只轉告，不自己刪，也不叫 worker 刪（留著的分支、留在原處的 worktree 和 pane 也一樣）。
4. **attic 不設等待天數。** 留在 attic 的都是真的有東西的，一直保留到你看過、自己刪掉。每小時的定期清理會在當下重新判斷一次，不沿用先前的結果，通過的才刪；保留的只通知協調者一次。
   - git 列不出 worktree 清單時（例如 daemon 正在停止、git 逾時），這一輪什麼都不刪。
   - 有 `.git`、但 git 沒列出的目錄，或 git 列出、卻讀不到 `.git` 的，都保留並說明原因。
   - 舊版本留下的 attic 內容（只有被忽略檔案、沒有 `.git`、git 也沒列出的普通目錄）在下一次定期清理時刪掉。舊版本搬到一半的 `.supervisor/attic/.removing-*` 不會被定期清理刪掉，下次重試這筆清理時會先搬回原位，再照這套規則處理。
5. **本地分支**要確定 commit 已經存在別處、而且沒有任何 checkout 用著它，才刪：分支頂端正好是合併的 PR head（或在它之前），或在另一個本地分支或 tag 上，或在 origin 現存的分支上。
   - origin 現在有哪些分支，以 supervisor 自己抓的一份完整副本為準（`refs/sup/origin/*`，每次判斷前用 `fetch --prune` 更新，不受 `remote.origin.fetch` 的設定影響），不看 `origin/...` 追蹤 ref：refspec 只涵蓋部分分支時，追蹤 ref 可能早已過期卻不會被清掉。其他 remote 的 ref 一律不算。
   - 刪分支時確認分支還指著剛才檢查過的 commit，檢查之後又有新 commit 就保留。否則保留分支，通知協調者。
   - 連不上 origin、本地又沒有 ref 保住這個 commit 時，不做判斷，留到下次重試。

### 不同 branch 的 issue

issue 可以各自屬於不同的 branch，例如有的做在 `main`、有的做在 `dev`。依據是 Gitea issue 的 `ref`（issue 頁面右側選的 branch，或 `gt issue create --ref dev`）；沒有 ref 的，就是 base 分支（`base_branch`）的工作。PR 項目以 PR 合進的 branch 為準。

- **工作從那個 branch 開始，也合進那個 branch。** worktree 從 `origin/<branch>` 建，即使 `remote.origin.fetch` 沒涵蓋它也會另外抓；origin 上沒有這個 branch 就不開始，不會改用 base 分支。worker 的說明、review 的 diff 與範圍、接手時要合進來的 branch，都用這個 branch。worker 登記的 PR 不是合進它時，supervisor 拒絕登記，請它改 PR 的 base（只在 issue 有 ref，或設定了 `bases` 時檢查；沒選過 branch 的 repo 照舊，因為沒設 `base_branch` 時 base 分支可能是猜的）。
- **後續 issue 沿用同一個 branch。** 每個 worker 的說明裡，開 issue 的指令已經帶好 `--ref <它的 branch>`，並要求不能省略、不能指定別的。
- **用到多個 branch 時，在設定裡宣告：** `[tracker] bases = ["main", "dev"]`。這時沒有 ref、ref 是 tag（`refs/tags/…`）、或 ref 不在清單裡的 issue 不派工，列進待決定的 QUESTION，請協調者補上 branch（`gt issue edit N --ref <branch>`）。沒宣告時，沒有 ref 的 issue 一律當成 base 分支的工作。用不用多個 branch 只看設定，不從當下開著的 issue 推測，否則最後一支 dev 的 PR 關掉後，沒標 ref 的 issue 就會被當成 main 的工作。
- **開始做之後才改 ref，交給協調者。** 還沒有 worker 開過分支時，項目跟著 issue 的 ref 走；開過分支之後 ref 才改，工作已經是從舊的 branch 長出來的，所以不再派人，等協調者把 ref 改回來，或關掉 issue、為另一個 branch 重開一個。
- **驗收只看 base 分支。** milestone 裡有 issue 做在別的 branch 時，不自動開始驗收，通知協調者（要驗可以 `sup spawn qa --milestone <title>`）；完整驗收會略過做在別的 branch 上的 issue。
- 項目用到的其他 branch，每次同步 base 時（每 5 分鐘和每次合併後，`sync_base` 關掉也一樣）都從 origin 抓一次，`clone --single-branch` 這類 repo 也不會拿到過期的 `origin/<branch>`。衝突的提早檢查還只對合進 base 分支的 PR 做；合進其他 branch 的 PR 有衝突時，由 tracker 在合併時擋下。本地只有 base 分支會自動 fast-forward。
- gt 太舊、不認得 issue 的 `ref` 欄位時，照常列出 issue，只是沒有 branch 資訊（都當成 base 分支的工作）；設定了 `bases` 時，issue 改為不派工，並說明要升級 gt。
- GitHub、GitLab、Jira 的 issue 沒有 ref 欄位，一律是 base 分支的工作，`bases` 不生效。

### base 分支同步

本地的 base 分支（通常是 `main`）會自動跟上 origin（`sync_base`，預設開）。worktree 都是從 `origin/<base>` 建的，本地 `main` 落後不影響 agent 的工作；會受影響的是你的主 checkout（檔案是舊的），以及拿本地 `main` 做比較的指令。例如 `git diff main...HEAD` 會把別人已經合併的 commit 也算進這個 PR，所以角色說明一律改用 `origin/<base>`。

每次合併之後和每 5 分鐘，supervisor 會 fetch 一次，而且只做 fast-forward：主 checkout 停在 `main` 上而且沒有改動時，執行 `git merge --ff-only`；`main` 沒被 checkout 時，只移動分支指標。下列情況一律不碰，只記在 log：

- 有沒提交的改動；
- 更新會寫到主 checkout 裡沒被 git 追蹤的檔案（包括被 ignore 的檔案，git 平常會直接蓋掉這種檔案）；
- `main` 在別的 checkout 上；
- 本地有還沒推的 commit；
- base 分支不明，例如沒設 `base_branch`、也沒有 `origin/HEAD`；否則可能把目前的開發分支當成 base 去移動。

本地和 origin 分岔時，通知協調者手動處理，一天最多一次。不想讓它動，設 `sync_base = false`。

### 認領的細節

**認領對帳**：每則認領留言在寫入當下都會先對照本地狀態確認一次，但寫入和網路之間總有空隙，例如 issue 在留言送出途中被關掉、released 晚於 active 才落地、tracker 暫時拒絕寫入。所以送出 active 認領之前，supervisor 會先把這個 issue 記進 state。之後每次 reconcile（tracker 讀得到、而且在線上），只要這個 issue 已經不是這台機器正在做的項目（已結束、被收掉、已關閉，或已經是別人的），就去讀它的認領留言：這台機器最新的那則若還是 active，就補一則 released，下一輪再讀一次確認，確認不是 active 了才從清單移除。正在做的項目不碰，由它自己的心跳和結束流程處理；離線時什麼都不寫。

**心跳**：認領 issue 的 sup 只要還在跑，就每 10 分鐘（`timing.heartbeat`）改寫自己那則認領留言，寫入時間和狀態：working、held 或 waiting。改寫不會產生新留言，也不會發通知。別台機器靠心跳判斷對方是否還活著，所以不論任務跑多久，只要心跳還在，就不會被當成放棄。

**換人**：issue 已被認領、卻沒有 agent 在做時，supervisor 依證據處理：

- 認領的 sup 在本機、程序已經不在（登記表裡沒有它的紀錄）、認領是自己帳號的，而且沒有新鮮的 working 心跳：自動接手。新的認領留言會標明取代舊的認領，並通知協調者。登記表裡還有紀錄、只是很久沒更新（例如 daemon 正在等很慢的 tracker 呼叫），代表程序還在，改看心跳判斷，不會自動接手。同一台機器上別的 OS 帳號的 sup 看不到它的登記表，所以只要不是自己帳號的認領，一律不自動接手。
- 心跳仍在、狀態是 working：不處理。對方跑幾小時的全量測試也一樣。
- 心跳仍在，但狀態是 held 或 waiting，且超過 `timing.stale_claim`（預設 6 小時）：交給協調者決定。
- 心跳停了，超過 `timing.heartbeat_timeout`（預設 45 分鐘）沒更新：代表那台機器或它的 sup 多半已經停了，附上證據交給協調者。team 模式下若是別人的認領，會提醒先跟對方確認。
- 舊版 sup 留下、沒有心跳的認領：看認領時間和 issue 更新時間，超過 `stale_claim` 才交給協調者。

被 `sup takeover` 接手的那台 sup 每 `timing.owner_check`（預設 5 分鐘）重新核對一次認領，發現已被取代時，釋放手上的 agent，分支保留。

**哪些認領算數**：任何人都能在 issue 下貼一段 `sup-claim` 標記，所以 supervisor 只採信這幾種帳號留下的認領：自己目前登入的帳號、issue 目前的 assignee（能 assign 代表有寫入權限），以及 `[tracker] claim_authors` 列出的帳號。其他人貼的標記一律忽略，冒用本機 instance、或冒用別人 instance 的標記也一樣。查不到自己的登入帳號時（`whoami` 失敗），只採信 `claim_authors`，而且暫停認領新 issue、也不判斷別人的認領，等查到帳號再繼續。心跳改寫留言時會保留「取代哪個認領」的資訊，接手不會在下一次心跳後被撤銷。

**派工前**再核對一次 assignee：排隊之後才被 assign 給別人的 issue，不會自動派出去（`sup spawn`、`sup takeover` 這類明確指令除外）。認領留言要讀完整，留言太多、讀不完時當成這一輪無法判斷，不會只看前幾頁就下結論。留言貼出去之後，要重新讀回、確認自己贏得認領並拿到留言 id（心跳靠它），才會開 agent；讀不回來就延後，solo 模式也一樣。

### 離線與上線

離線期間：

- 需要網路的事都停下來，包括讀 tracker、認領和心跳、同步 base 分支、查身分、刪遠端分支、派新工作（包括優先項目和替補 worker）。
- 不打擾任何人：不催 agent、不發卡住警報、不提醒「項目沒在動」、不把訊息送給協調者，因為 agent 和協調者也都連不上網路。訊息照樣記下來，`sup inbox` 看得到。
- 需要 tracker 的回報（`pr`、`pushed`、`findings`、`merged`，以及要關 issue 的 `done`）會被退回，請 agent 保留內容、恢復上線後再回報。要轉給其他 agent 的指示先排進待送佇列，不馬上送。
- 本地的事照做：追蹤 agent 狀態、自動按掉已知的對話框、關 pane。刪 worktree 可能要查 origin，所以先排著，恢復上線後再做；開啟 claims 時，`cleaned` 也要等上線（結束項目要釋放 tracker 上的認領）。啟動到一半的 agent 會停下來，恢復上線後再派。agent 不會被中斷，只跑本地測試或 build 的 agent 可以繼續做。
- 離線狀態寫在 state 裡，daemon 重啟或熱升級之後仍然是離線。`sup status` 顯示 `[OFFLINE since …]`，`sup ls` 顯示 `(offline)`。
- 離線的 team 不會為了等待中的工作佔住全機器的名額，優先級再高也一樣；它已經在跑的 agent 照樣算在總數裡。

`sup online` 依序做這些事：

1. 先確認讀得到 tracker。讀不到就維持離線、說明原因；確定要恢復的話用 `sup online --force`。
2. 離線期間累積的計時一律歸零，不會一回來就把幾個小時的閒置算成卡住、連催好幾次，或通知你。
3. 重查身分，核對每個項目的認領。離線期間別台機器可能已經接手，被接手的項目會釋放這邊的 agent，不叫它繼續。
4. 更新心跳。這段期間 daemon 自己的例行核對和心跳會先停著，確保順序不亂。
5. 從第 2 步存下「已上線」的那一刻起，所有還有 agent 在跑、所有權還沒確認的項目都先標成等待核對。等所有權確認後才處理：
   - daemon 在核對完成前重啟，也不會先送出待送訊息。核對期間項目的 agent 有變動、結果作廢時，等待標記保留，下一次例行核對再判斷。
   - 等待期間，這些項目的 worker 主動送來的 `pr`、`pushed`、`findings`、`merged`、`done`、`cleaned` 回報一律退回（請它稍後再送），不會關 issue 或推進項目。
   - supervisor 自己也一樣：在 tracker 上看到這些項目的 PR 已合併或 issue 已關閉，不會替它關 issue、進入清理或收掉項目；之前關 issue 失敗、等著重試的也先不重試；不會為它開替補的 worker 或 reviewer，不會把同分支上的 PR 接到它身上，不會續寫它的認領心跳，正在啟動的 worker 也不會收到任務（啟動取消，確認後重新派工）。
   - 這些判斷在每次寫入 tracker 的前一刻再確認一次（指派、認領留言、每一筆心跳），所以批次進行到一半才進入等待（或已經結案）的項目，也不會被寫入；被跳過的心跳不算數，確認後的下一輪就會補寫。新 agent 的第一則任務也是在組好之後、送出之前再確認一次。
   - 項目的 agent 都已經離開時，例行核對照樣會檢查它，等待不會卡住。
   - 被斷線打斷的 agent（還在等它回報、而且已經停下來的），各送一則「網路恢復了，失敗的指令或推送重試一次，然後繼續」。還在忙的、卡在對話框的，以及在等協調者回答的，都不送。所有權核對不了的項目也不送，例如讀不到認領，或用 `--force` 時 tracker 還連不上；這些交給之後的例行核對，結果訊息會列出有幾個沒送。在例行核對確認所有權之前，這些項目的 agent（包括還在忙、不需要通知的）都不會收到待送訊息，也不會被催；這個標記存在 state 裡，daemon 重啟後仍然有效，`sup status` 會把它們標成 `owner check`。
6. 恢復派工，並把累積的訊息送給協調者。

`sup online` 還在等 tracker 時執行 `sup offline`，這次上線會取消，維持離線。`sup resume` 也會讓這個 repo 恢復上線。

### 驗收的規則

- **checkout**：checkout 前一定要成功 fetch，fetch 失敗就不開始、稍後重試，不會拿本地可能過時的副本來驗收。base 分支取自 origin 現在的分支（supervisor 自己抓的 `refs/sup/origin/*`，不受 `remote.origin.fetch` 影響）。同名的 checkout 已經存在時，必須是 supervisor 登記過的 worktree（主 checkout 底下的普通目錄一律不碰），而且不沿用：照[移除工作目錄](#移除工作目錄attic)的規則搬走，再重新建立。受保護的路徑（可能還有 agent 在用、或正在清理）在準備 checkout 之前就先擋下，不會先動到它。origin 上已經沒有這個分支時（例如預設分支改名後刪掉了 `main`），也不會退回本地的同名分支，而是不開始並說明原因，請你設定 `base_branch` 或執行 `git remote set-head origin --auto`。
- **觸發條件**：只有 sup 在執行期間看過還有未完成 issue 的 milestone 才會觸發。第一次啟動時就已經完成的 milestone 不會補做。
- **確認完成**：milestone 是否真的完成，會另外向 tracker 查這個 milestone 還有沒有開著的 issue，查詢失敗就不算完成。另外，這個 milestone 的項目必須都已結束，例如 PR 合併後還在清理的項目也要等。
- **完整驗收看整個 repo**：開著的 issue 由 tracker 另外計算整個 repo，不依賴派工用的 issue 清單，因為那份清單可能被查詢條件（Jira 的 `jira_jql`）篩過或被筆數上限截斷。Jira 的「整個專案」只認 `tracker.jira_project`（多個專案用逗號分隔，例如 `"APP, WEB"`），不會從 `jira_jql` 或看過的 issue 去猜，因為篩選條件之外的專案可能有從未出現過的 issue。沒設 `jira_project` 時，完整驗收不會自動開始，並通知協調者一次（可用 `sup spawn qa --all` 手動開）。milestone 驗收在 Jira 上也一樣算整個專案，不受 `jira_jql` 篩選。
- **回報格式**：qa 用 `sup report done` 回報，內容要有 `Result: PASS` 或 `Result: FAIL`，並在 `Issues:` 下列出它開的 issue。supervisor 會核對：
  - FAIL 至少要有一個 issue；
  - 每個 issue 都存在、開著，而且在團隊的處理範圍內（不會被 `authors`、label 過濾掉）；
  - milestone 驗收的 FAIL issue 必須在這個 milestone 裡。

  PASS 可以附非阻擋的後續 issue，但不能開在這個 milestone 裡。不符合規則的回報會被退回。結果、驗收時的 commit 和報告會轉給協調者；完整報告寫在 `.supervisor/run/<agent>-acceptance.md`，截圖存在 `.supervisor/run/<agent>-shots/`（每個驗收步驟一個子目錄，agent 不刪也不清空），也以圖片貼在開出的 issue 上；驗收結束時，tracker 確定有同一份的本機截圖由 supervisor 刪掉。
- **輪數上限**：連續 `qa_max_rounds` 輪（預設 3）都還在開 issue，下一輪會暫停，等協調者決定（`sup unhold`）。只要有一輪 PASS 而且沒開任何 issue，計數就歸零。
- **多台機器**：team 模式下，或有別的 supervisor 在這個 repo 上工作（看到別人的認領）時，不會自動開始驗收，只通知協調者在其中一台機器上手動開始。否則每台機器都會各開一個 qa，各自開出重複的 issue。
- **暫停和離線**：暫停或離線時不會開始驗收，恢復後才開始。
- **tracker 支援**：milestone 用 tracker 的 milestone 欄位，Jira 用第一個 fix version。

## 已知限制

- Gitea（`gt`）完整實測過。GitHub 只驗證過讀取的解析（`SUP_LIVE_GITHUB=cli/cli go test ./internal/tracker -run Live`），關 issue、merge 等寫入操作還沒實測。GitLab 和 Jira 只寫好介面，完全沒測。認領的信任判斷要靠留言作者、`whoami` 和 assignee 三者的帳號字串一致，這點只在 Gitea 和 GitHub 上確認過；Jira 的 issue 只能有一個 assignee，兩個帳號同時認領時，雙方都可能以為自己贏了。
- 判斷輸入框是否為空，目前只針對 claude 的畫面調整過。其他 agent 只靠「畫面停住」來判斷。
- agent 狀態每 3 秒輪詢一次 `agent.list`，沒有用事件訂閱。
- 一次只啟動一個 agent，每個約 5 秒。
- daemon 跑在 supervisor tab 的 pane 裡，那個 pane 被關掉就停了，沒有自動重啟。重新執行 `sup start` 或 `sup up` 即可；狀態存在 `.supervisor/state.json`，正在跑的 worker 會被重新接上。
- tracker 每次最多讀 500 個 issue 和 300 個 PR，超過的部分要等前面的關掉才會被看到。
- 只用 fake 測過、沒有實跑的路徑：轉發不認得的對話框、自動回答按兩次仍沒關掉對話框時改為通知、催促沒回報的 agent、worker 死掉後補人、review 輪數上限、GitLab 和 Jira 的留言分頁與欄位、Jira 和 GitLab 先關 issue 再留言、Jira 的 code host 帳號比對、herdr 把 pane ID 分給別的終端時不關它（真的 herdr 上只驗證過一般情況下 pane 會照常關掉）、熱升級後從輪詢補記 agent 的終端。
- 有已初始化 submodule 的 agent 工作目錄不會自動清掉：git 無法搬動含 submodule 的 worktree，所以它會一直留在原處（通知你一次），要自己處理。
- Jira 的 issue 作者和 assignee 是 Jira 的 account id，所以用 Jira 時 `tracker.authors` 要寫 account id。PR 作者則跟 code host（GitHub、Gitea、GitLab）的登入帳號比對。
- 身分檢查：每個 worker 的 pane 有自己的 `SUP_TOKEN`，`sup report` 和 `sup ask` 要帶對 token 才算數，worker 也不能執行協調者的指令。這是防止 agent 誤用別人的身分，不是安全邊界：同一個 OS 帳號下的程式讀得到 `.supervisor/state.json`，也能改掉自己的環境變數。升級前就在跑的 worker 沒有 token，照舊接受。
- `.supervisor/`、狀態檔、daemon log 和角色說明檔只有自己能讀（目錄 0700、檔案 0600），舊版留下的檔案會在 daemon 啟動時改權限。
- 狀態存檔失敗（磁碟滿、權限錯）時，supervisor 會通知協調者和你，之後每次存檔都重試；這段期間改狀態的指令會回報失敗，說明「已套用但還沒存檔，不要重送」。
- 設定值會在載入時檢查：`timing.poll`、`timing.reconcile` 必須大於 0，`input_line` 要能編譯、而且要有一個 capture group，`auto_keys` 的 `match` 要能編譯。
- 協調者若不是 bypass 模式，`sup start` 會把 `sup` 以及 tracker 的 issue/PR 指令加進 claude 的 `--allowedTools`。其他指令仍會跳出核准框；協調者卡在核准框時，supervisor 會通知你。
