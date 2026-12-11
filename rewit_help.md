# `rewit` 設定與使用說明

> **Causal Epistemic Runtime for Agents** — 以 APFS COW `clonefile(2)` 為底座的零拷貝工作區快照、因果時間線（DAG）、Tool I/O 存根重播與記憶失效 GC 工具。

---

## 1. 建置與安裝

於 `/Volumes/XG6/rewit` 執行：

```sh
just check     # 依序執行 gofmt / go vet / staticcheck / go test
just install   # 編譯並安裝至 ~/.local/bin/rewit
```

安裝後確認執行檔已在 `PATH` 中：

```sh
command -v rewit
```

---

## 2. Agent Hooks 掛載設定

`rewit` 透過 [hooks/rewit-hook.sh](hooks/rewit-hook.sh) 接收 Agent 傳入 `stdin` 的生命週期 JSON（`cwd`、`conversationId`、`hookEventName`、`toolCall.name`、`toolCall.id`），並自動執行 `rewit step` 記錄當下工作區快照與因果節點。

> **相依工具**：`rewit`、`jaq`（皆須位於 `PATH` 中）。

### 啟用方式
將 [hooks/hooks.example.json](hooks/hooks.example.json) 複製為目標專案的 `.agents/hooks.json`（或合併進全域自訂設定的 `hooks.json`）：

```json
{
  "rewit-timeline": {
    "SessionStart": [
      {
        "type": "command",
        "command": "/Volumes/XG6/rewit/hooks/rewit-hook.sh",
        "timeout": 10
      }
    ],
    "PostToolUse": [
      {
        "matcher": "edit_file|write_file|run_command",
        "hooks": [
          {
            "type": "command",
            "command": "/Volumes/XG6/rewit/hooks/rewit-hook.sh",
            "timeout": 10
          }
        ]
      }
    ]
  }
}
```

- **`SessionStart`**：對話開始時拍下基準線快照。
- **`PostToolUse`**：每次 `edit_file`、`write_file` 或 `run_command` 完成後自動補上一筆因果節點與零拷貝快照。
- 若目標專案不在 APFS 或未安裝 `rewit`/`jaq`，hook 會安全略過（exit `0`），不阻塞 Agent 執行。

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

# 時光倒流：還原至指定 step，或一鍵退回最近一個綠燈安全點（保留 .git 與 .rewit）
rewit rewind -C /path/to/ws <step_id>
rewit rewind -C /path/to/ws -last-green

# 從指定歷史節點開出平行分支（加上 -dir 可同時建立獨立 APFS 工作區複本）
rewit fork -C /path/to/ws -dir /path/to/alt-ws <from_step_id> alt

# 將實驗分支（相對於 LCA / checkpoint）的淨差異套用回目前工作區（可選 -path 篩選與 -dry-run）
rewit apply -C /path/to/ws alt
rewit apply -C /path/to/ws -path pkg/foo.go,internal/ -dry-run alt

# 將兩個 commit 之間的微歷史提煉為 commit message / PR Markdown / JSON 摘要
rewit summarize -C /path/to/ws -format commit
rewit summarize -C /path/to/ws -format pr -title "feat: ..."

# 重設 commit baseline 並清理過渡快照（同時同步 .rewit/lessons.md）
rewit checkpoint -C /path/to/ws -note "post-commit"
```

### Tool I/O 錄影與存根重播（M3）

```sh
# 現場執行並錄製指令輸出與 exit code
rewit replay record -C /path/to/ws -step <step_id> -- go test ./...

# 存根重播（不實際執行指令，直接回傳已錄製結果；未命中回傳 ErrStubMiss）
rewit replay stub -C /path/to/ws -step <step_id> -- go test ./...

# 列出已錄製的 tool I/O
rewit replay list -C /path/to/ws -step <step_id>
```

### 平行分支與 Typed Delta 比對（M4）

```sh
# 比對兩個 step_id 或分支名稱的檔案差異與 Tool I/O 變化
rewit diff -C /path/to/ws main alt

# 啟用 difft 結構化語法比對並以 JSON 輸出（供 Typed State Handoff 使用）
rewit diff -C /path/to/ws -structural -json <left_step_or_branch> <right_step_or_branch>
```

### 記憶失效標記與快照 GC（M5）

```sh
# 綁定一條記憶／斷言至特定步驟（可加 -evidence 綁定檔案雜湊、-pin 跨 commit 保留為永久教訓）
rewit truth add -C /path/to/ws -step <step_id> -evidence auth.go,config.go -summary "API auth passes integration test"
rewit truth add -C /path/to/ws -pin -tags macos,apfs -summary "clonefile requires same APFS volume"

# 釘選／解除釘選既有斷言，或匯出所有有效教訓（同步至 .rewit/lessons.md）
rewit truth pin -C /path/to/ws <claim_id>
rewit truth unpin -C /path/to/ws <claim_id>
rewit truth lessons -C /path/to/ws

# 沿目前主線因果鏈自動更新 active / stale / superseded 狀態
rewit truth reconcile -C /path/to/ws

# 檢視斷言清單（可加 -status active|stale|superseded 或 -pinned）
rewit truth list -C /path/to/ws -pinned

# 預覽或清理已不可達的快照（可選 -archive-dir 在刪除前先封存為 .aar）
rewit truth gc -C /path/to/ws -active-only -dry-run
rewit truth gc -C /path/to/ws -active-only -archive-dir /path/to/archives
```

### 原始快照與冷壓縮管理（M1）

```sh
rewit snapshot list -C /path/to/ws
rewit snapshot compress -C /path/to/ws <snapshot_id>          # 轉為 APFS 透明壓縮 (UF_COMPRESSED)
rewit snapshot archive -C /path/to/ws <snapshot_id> out.aar   # 封存為 Apple Archive (LZFSE)
```

### `agy-pcp` 遙測與 Token 歸因（Trace）

```sh
# 關聯目前 commit 週期內的因果步驟與 agy-pcp telemetry.jsonl（token、LCP 快取命中率、prefix_drift）
rewit trace -C /path/to/ws
rewit trace -C /path/to/ws -step <step_id> -json
rewit trace -C /path/to/ws -log ~/.local/state/agy-pcp/telemetry/telemetry.jsonl -all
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
- **冷熱分層**：日常 `step` / `fork` 維持零拷貝 COW（不額外壓縮）；僅針對歷史冷快照使用 `snapshot compress`（`ditto --hfsCompression`）或 `truth gc -archive-dir`（`aa -a lzfse`）。
