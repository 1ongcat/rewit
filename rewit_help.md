# `rewit` 設定與使用說明

> **Causal Epistemic Runtime for Agents** — 以 APFS COW `clonefile(2)` 為底座的零拷貝工作區快照、因果時間線（DAG）、Tool I/O 存根重播與記憶失效 GC 工具。

---

## 1. 建置與安裝

於 `/Volumes/XG6/rewit` 執行：

```sh
just check     # 依序執行 gofmt / go vet / staticcheck / go test
just install   # 編譯並安裝 ~/.local/bin/rewit 與 ~/.local/libexec/rewit/librewit_trace.dylib
```

安裝後確認執行檔已在 `PATH` 中：

```sh
command -v rewit
```

---

## 2. 一鍵初始化、健檢與 Agent Hooks 掛載

於任何目標專案直接執行：

```sh
rewit init -C /path/to/repo     # 初始化 .rewit、設定 .git/info/exclude、安裝 Git Hooks 與 .agents/hooks.json，並輸出 MCP 設定片段
rewit doctor -C /path/to/repo   # 驗證 APFS clonefile(2)、Hooks、difft/ast-grep/jaq 與 agy-pcp 遙測日誌
```

`rewit init` 預設會將 `.agents/hooks.json` 指向 `rewit hook -inject-context`：
- **`SessionStart`**：拍下基準快照，並將目前 commit 週期內的狀態、活躍使用者決策（`decisions`）與釘選教訓（`lessons.md`）以 Antigravity `injectSteps` 格式自動注入對話上下文。
- **`PostToolUse`**：每次 `edit_file`、`write_file`、`run_command` 或 MCP 工具（`call_mcp_tool` / `term_*` / `vtx_*`，含 `geminy` / `vtxse` / `vtxpack` 精簡摘要提取）完成後自動記錄因果節點、增量快照與 Tool I/O（回傳 `{}` 不干擾工具輸出）。

（若需手動參考範本，見 [hooks/hooks.example.json](hooks/hooks.example.json) 與 [hooks/rewit-hook.sh](hooks/rewit-hook.sh)。）

### Git Hooks（兩個 Commit 之間的生命週期）
- **`prepare-commit-msg`**（[hooks/prepare-commit-msg.sh](hooks/prepare-commit-msg.sh)）：互動式 `git commit` 時，自動以 `rewit summarize -format commit` 預填微歷史摘要草稿。
- **`post-commit`**（[hooks/post-commit.sh](hooks/post-commit.sh)）：每次 `git commit` 後自動執行 `rewit checkpoint -note "post-commit"` 重釘基準線、清理 commit 前快照並同步 `.rewit/lessons.md`。

---

## 3. 常用 CLI 指令速查

所有指令皆支援 `-C <workspace>`（預設為目前目錄 `.`）與 `-json` 輸出。

### 時間線與快照（M1 + M2）

```sh
# 捕捉目前工作區快照並寫入一條因果節點（可加 -green 標記為通過驗證的安全點）
rewit step -C /path/to/ws -conv <conversation_id> -session <session_id> -note "before refactor"
rewit step -C /path/to/ws -green -note "tests green"

# 檢視目前 commit 週期內的時間線狀態（分支、步數、last_green、快照與 pinned 教訓數）
rewit status -C /path/to/ws

# 檢視目前活躍分支自最新 checkpoint 起的步驟（加上 -all 檢視全量歷史）
rewit log -C /path/to/ws
rewit log -C /path/to/ws -all

# 輸出因果時間線樹狀圖（預設從最新 checkpoint 起算、純 7-bit ASCII；-all 看全量）
rewit tree -C /path/to/ws
rewit tree -C /path/to/ws -format mermaid -o timeline.mmd
rewit tree -C /path/to/ws -lineage <step_id> -max-hops 4 -max-nodes 1000 -json
rewit tree -C /path/to/ws -branch-scope main.try_a -include-children

# 時光倒流：還原至指定 step，或一鍵退回最近一個綠燈安全點（保留 .git 與 .rewit）
rewit rewind -C /path/to/ws <step_id>
rewit rewind -C /path/to/ws -last-green

# 從指定歷史節點開出平行分支（加上 -dir 可同時建立獨立 APFS 工作區複本）
rewit fork -C /path/to/ws -dir /path/to/alt-ws <from_step_id> alt

# 將實驗分支（相對於 LCA / checkpoint）的淨差異套用回目前工作區（支援三方合併、-conflict markers|fail|ours|theirs、-path 與 -dry-run）
rewit apply -C /path/to/ws alt
rewit apply -C /path/to/ws -conflict fail -path pkg/foo.go,internal/ -dry-run alt

# 將兩個 commit 之間的微歷史提煉為 commit message / PR Markdown / JSON 摘要
rewit summarize -C /path/to/ws -format commit
rewit summarize -C /path/to/ws -format pr -title "feat: ..."

# 重設 commit baseline 並清理過渡快照（同時同步 .rewit/lessons.md）
rewit checkpoint -C /path/to/ws -note "post-commit"
```

### Tool I/O 錄影與存根重播（M3）

```sh
# 現場執行並錄製指令輸出與 exit code（支援 4-tuple 級聯快取鍵與故障/延遲模擬注入）
rewit replay record -C /path/to/ws -step <step_id> -- go test ./...
rewit replay record -C /path/to/ws -pipeline ci -cache-dir ./internal -- go test ./...
rewit replay record -C /path/to/ws -inject-latency 200ms -inject-error "HTTP 503" -- curl ...

# 計算 4-tuple 級聯快取鍵（結合 APFS getattrlistbulk 目錄指紋）
rewit replay cache-key -C /path/to/ws -pipeline ci -cache-dir ./internal -- go test ./...

# 存根重播（不實際執行指令，直接回傳已錄製結果；未命中回傳 ErrStubMiss）
rewit replay stub -C /path/to/ws -step <step_id> -- go test ./...

# 列出已錄製的 tool I/O
rewit replay list -C /path/to/ws -step <step_id>
```

### 平行反事實實驗（`rewit try`）與 Typed State Handoff

```sh
# 平行 APFS COW 分支實驗（支援 -warm-cache 零拷貝借用 target/.build/node_modules 等熱快取、
# -causal 透過 librewit_trace.dylib 擷取執行期讀寫/getenv/spawn/net 並輸出 First Divergence、
# macOS Seatbelt 沙盒、斷網隔離、PGID 超時清理與 Shared-Rubric 評分）
rewit try -C /path/to/ws -warm-cache -causal -seatbelt -deny-network -timeout 30s -promote auto \
  -case a="go test ./..." -case b="go test -race ./..."

# 指定特定快取目錄（含巢狀路徑，自動啟用 -warm-cache）
rewit try -C /path/to/ws -warm-cache-dirs "target,tools/macui/.build" \
  -case swift="(cd tools/macui && just check)"

# 產出跨代理 Typed State Handoff（支援 EventActions 轉交控制與 APFS inline xattr STRUCTURED_PROFILE）
rewit handoff -C /path/to/ws -transfer-to reviewer -transfer-reason "ready for audit" \
  -profile-scope dev -profile-schema agent_v1 -profile-set owner=main
```

### 平行分支與 Typed Delta 比對（M4）

```sh
# 比對兩個 step_id 或分支名稱的檔案差異、Tool I/O 變化與確定性 Trajectory 指標
rewit diff -C /path/to/ws main alt

# 比對兩次執行紀錄的 Runtime Causality 並直接輸出 First Divergence（env / file_read / subprocess / net）
rewit diff -C /path/to/ws -causal try-a try-b

# 啟用 difft 結構化語法比對並以 JSON 輸出（供 Typed State Handoff 使用）
rewit diff -C /path/to/ws -structural -causal -json <left_step_or_branch> <right_step_or_branch>
```

### 混合檢索與 26 類 Loss Pattern Taxonomy（Search）

```sh
# 混合關鍵字/語意檢索（支援 DNF filter_groups：多個 -filter-group 為 OR，群內逗號為 AND）
rewit search -C /path/to/ws -filter-group "branch=main,kind=lesson" -filter-group "kind=decision" "clonefile"

# 列出或依 26 類標準化 Loss Pattern Taxonomy 過濾教訓
rewit search -C /path/to/ws -loss-patterns
rewit search -C /path/to/ws -loss-pattern "Tool Failure"
```

### 記憶失效標記與快照 GC（M5）

```sh
# 綁定一條記憶／斷言至特定步驟（可加 -evidence 綁定檔案雜湊、-pin 跨 commit 保留、-loss-pattern 標記 26 類失敗模式）
rewit truth add -C /path/to/ws -step <step_id> -evidence auth.go,config.go -summary "API auth passes integration test"
rewit truth add -C /path/to/ws -pin -tags macos,apfs -loss-pattern "Tool Failure" -summary "clonefile requires same APFS volume"

# 不可變 MemoryRevision 修訂、Tombstone 刪除（48h 恢復窗）、精準回滾與歷史查詢
rewit truth revise -C /path/to/ws -id <claim_id> -summary "updated fact" -exact-match
rewit truth delete -C /path/to/ws -id <claim_id> -reason "superseded" -retention 48h
rewit truth rollback -C /path/to/ws -id <claim_id> -rev <revision_id>
rewit truth history -C /path/to/ws -id <claim_id>

# 釘選／解除釘選既有斷言，或匯出所有有效教訓（同步至 .rewit/lessons.md）
rewit truth pin -C /path/to/ws <claim_id>
rewit truth unpin -C /path/to/ws <claim_id>
rewit truth lessons -C /path/to/ws

# 沿目前主線因果鏈自動更新 active / stale / superseded 狀態（-drift-threshold >1 啟用多版本防震盪）
rewit truth reconcile -C /path/to/ws -drift-threshold 2

# 檢視斷言清單（可加 -status active|stale|superseded 或 -pinned）
rewit truth list -C /path/to/ws -pinned

# 預覽或清理已不可達的快照（可選 -archive-dir 在刪除前先封存為 .aar）
rewit truth gc -C /path/to/ws -active-only -dry-run
rewit truth gc -C /path/to/ws -active-only -archive-dir /path/to/archives
```

### 原始快照與冷壓縮管理（M1）

```sh
rewit snapshot list -C /path/to/ws
rewit snapshot space -C /path/to/ws [-json]                    # 透過 F_LOG2PHYS_EXT / ATTR_FILE_ALLOCSIZE 統計邏輯、實體與 APFS COW 共享空間
rewit snapshot compress -C /path/to/ws <snapshot_id>          # 轉為 APFS 透明壓縮 (UF_COMPRESSED)
rewit snapshot archive -C /path/to/ws <snapshot_id> out.aar   # 封存為 Apple Archive (LZFSE)
```

### `agy-pcp` 遙測與 Token 歸因（Trace）

```sh
# 關聯目前 commit 週期內的因果步驟與 agy-pcp telemetry.jsonl（支援 OTel AgentData 與 ExperimentRun 三分法匯出）
rewit trace -C /path/to/ws
rewit trace -C /path/to/ws -step <step_id> -json
rewit trace -C /path/to/ws -format agent-data
rewit trace -C /path/to/ws -format experiment
rewit trace -C /path/to/ws -log ~/.local/state/agy-pcp/telemetry/telemetry.jsonl -all
```

### 背景狀態收斂（Edge 喚醒 ＋ Level 收斂 ＋ Precise Deadline）

```sh
# 單次冪等收斂（truth/evidence 校對、lessons.md 同步、孤兒 tmp 清理、冷快照壓縮、冷 oplog LZFSE 封存、48h tombstone GC、非破壞壓縮規劃、E-core QoS）
rewit converge -C /path/to/ws
rewit converge -C /path/to/ws -cold-after 30m -orphan-ttl 10m -bg-qos -compact-tokens 4000 -compact-retain 8 -dry-run

# 啟動零輪詢背景收斂器（預設 Apple CoreServices FSEvents 全樹遞迴監控，自動退回 kqueue 或改接 -gate-socket aapl_gate.sock + AF_UNIX LOCAL_PEERPID hook 攝取）
rewit watch -C /path/to/ws -debounce 500ms -cold-after 30m -keep 32 -fsevents=true -hook-socket /tmp/rewit-hook.sock
```

### MCP Server（Agent 直接整合）

```sh
# 啟動 stdio MCP server（提供 17 個工具：step/rewind/fork/diff/handoff/summarize/apply/status/trace/try/truth_*/tree/checkpoint）
rewit mcp -C /path/to/ws
```

---

## 4. 系統邊界與注意事項

- **同 APFS Volume 限制**：`clonefile(2)` 要求工作區、`.rewit/snapshots` 與 `fork -dir` 目標位於同一顆 APFS volume（跨 volume 會回傳 `ErrCrossVolume` / `EXDEV`）。
- **隔離範圍**：快照與還原操作會自動略過頂層 `.git` 與 `.rewit`，不會污染版本控制歷史。
- **冷熱分層**：日常 `step` / `fork` 維持零拷貝 COW（不額外壓縮）；歷史冷快照透過 `snapshot compress`（`ditto --hfsCompression`）或 `truth gc -archive-dir`（`aa -a lzfse`）處理，旋轉後的冷 `oplog` 封存由 `converge` / `watch` 透過 Apple 原生 `libcompression.dylib` 透明壓縮為 `.jsonl.lzfse`。
