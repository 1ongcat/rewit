# `rewit` 專案規劃（Causal Epistemic Runtime）

> **來源**：抽離並延伸自 `pcp-concept/plan/pcp-ext.md` 之「組合一（`1 + 3 + 5`）」。  
> **建立日期**：2026-12-11（架構現況校準：2026-12-12）  
> **專案路徑**：`/Volumes/XG6/rewit`  
> **核心心智模型**：**「兩個 Git Commit 之間的 Agent 微歷史 ＋ 執行現場 Rewind（`rewind` + `git` / `re-wit`）」**——Git 負責管理「跨 commit」的正式版本歷史，`rewit` 則專注於「單次 commit 週期內（上一個 `post-commit` baseline 到下一次 `git commit`）」的因果時間線與工作區暫存演化。透過獨立 Shadow Store（`.rewit`）＋ APFS COW `clonefile`，在不碰觸 `.git` 的前提下將每一步封裝為 `(fs_snapshot, tool_io, trace_id, epistemic_claims, decisions)` 因果節點，提供 `step -> rewind -> fork/try -> diff -> handoff/summarize -> checkpoint/gc` 一級操作，並以跨 commit 存活的 `pinned lessons` 與結構化 `Decision` 承接長期專案記憶。

> **為何收斂於「兩個 Commit 之間」**：
> - **視覺化可控**：`rewit tree` 預設只繪製最新 `checkpoint`（`post-commit`）之後的步驟與分支（需看全量才加 `-all`），避免長期累積導致圖面過於複雜。
> - **GC 邊界明確**：每次 `git commit` 都是天然的收斂點，透過 `hooks/post-commit.sh` 執行 `rewit checkpoint` 重釘基準線並釋放 commit 前的過渡快照。
> - **記憶與分支生命週期直覺**：被 `rewind` 或放棄的 `fork` 自然標記為 `stale` / `superseded`，被採納的改動則透過 `git commit` 固化進長期歷史。

---

## 1. 解決的核心問題（三大方向收斂）

`rewit` 以「APFS COW 快照為底座的因果有向無環圖（Causal DAG）」一次收斂三個系統層問題：

1. **Deterministic Replay & Causality Debugging（決定性重播與因果除錯）**
   - 將每一步 tool call 的外部副作用（檔案系統變更、env、subprocess/網路回傳）連同因果節點一併納入快照。
   - 支援從任意歷史步驟 `step k` fork 出新分支，替換單一輸入或 prompt 後重播，並直接比較分支差異。
2. **Truth Maintenance & Memory GC（長期記憶的衝突消解與主動遺忘）**
   - 每筆記憶附帶來源證據（Provenance）與快照世代（`snapshot_id`）。
   - 當新快照推翻舊檔案狀態、或切換主線後某重播分支被放棄時，沿因果邊自動將舊記憶標記為 `superseded` / `stale` 並執行 GC。
3. **Typed State Handoff（多 Agent 之間的結構化狀態交接）**
   - Subagent 交接時不需複製整份檔案或長篇自然語言摘要，只需傳遞 `base_snapshot -> target_snapshot` 與結構化 AST / 符號 diff、失敗測試集合與確定性斷言清單。

---

## 2. 平行時間線與運算量控制（為何因果隨機變數不會爆炸）

在一般執行環境中，隨機變數（LLM 取樣、外部工具回傳、環境狀態）一旦執行就坍縮為單一結果並原地覆寫，開發者只能走其中一條線、看不到其他平行時間線。`rewit` 透過三項機制讓平行時間線「同時看得到，且運算量可控」：

1. **平行時間線並存且可橫向對照**
   - 每次 `fork` 都在 APFS 上建立獨立的 COW 目錄複本，所有實驗分支同時保留在 Causal DAG 中，可直接以 `diff` 並排比對。
2. **凍結非目標隨機變數（Stub Replay）＋ 共享前綴**
   - 不窮舉所有隨機空間，而是將分岔點之前的步驟凍結：檔案狀態已存在於 APFS clone 中，LLM 上下文前綴亦共享 `agy-pcp` 的 LCP 前綴快取，已錄製的 `tool_io` 預設直接回放存根，僅針對反事實節點 `do(X = x')` 重新執行。
3. **以時間線樹取代昂貴邏輯衝突推理**
   - 當某分支被放棄或主線切換時，舊分支上產生的 `epistemic_claims` 可沿樹狀因果邊直接標記為 `stale` / `superseded`，無需額外喚醒大模型推理衝突。

---

## 3. 技術選型與系統邊界

- **核心引擎（Go）**：
  - 透過 `golang.org/x/sys/unix` 原生呼叫 macOS `Clonefile` / `flock` / `kqueue` / UDS / process group，編譯為單一零 CGO 依賴執行檔（`~/.local/bin/rewit`）。
  - 以無 CGO 依賴的 `oplog.jsonl`（含按日期與 64KiB 分片歸檔機制）+ 記憶體索引作為輕量儲存，保留 `Store` 介面以便日後視需要替換為 SQLite。
  - **熱快照 vs 冷壓縮（XNU / APFS 原生路徑，零 CGO）**：熱快照維持 `clonefile(2)` COW 零拷貝；冷歷史快照透過 `/usr/bin/ditto --hfsCompression`（APFS 透明壓縮 `UF_COMPRESSED`，仍可隨時 `clonefile` 還原）與 `/usr/bin/aa archive -a lzfse`（Apple Archive LZFSE `.aar` 封存）處理，不引入 CGO 依賴。
  - **命名空間與 ID 邊界**：快照目錄維持扁平 `.rewit/snapshots/<snapshot_id>`（利於跨分支共享與 GC）；`conversation_id`、`session_id` 與 `trace_id` 記錄於 M2 `StepNode` / `oplog.jsonl` 索引欄位中。
  - **搜尋與記憶邊界（只存指標，不吞原始對話）**：`internal/search` 為零外部依賴、無 embedding 模型的純 Go 混合搜尋（BM25 + 字元 n-gram TF-IDF + 有界 Damerau-Levenshtein + RRF），專注檢索 `step`、`decision`、`claim`、`lesson` 並預設過濾 `stale` / `superseded` 項目。**不索引原始 conversation transcript**：命中後透過 `conversation_id` / `session_id` 指標交由外部 harness 回溯，避免將聊天雜訊與特定 client 格式耦合進 `.rewit`。
- **上層整合彈性**：
  - 透過內建 MCP Server（`internal/mcp`）、CLI pipe 或外部外掛（`difft`、`ast-grep`、輕量 Bun sidecar）對接 Agent 與語法分析，不將重型 runtime 綁死在核心快照層。
- **系統邊界（與 `agy-pcp`、`組合二` 解耦）**：
  - **`agy-pcp`**：維持純粹的 HTTP/3 代理、前綴穩定（`stabilizer.rs` 凍結）與遙測取證；`rewit` 透過 `internal/telemetry` 關聯 `agy-pcp` `telemetry.jsonl`（`x-trace-id` / `snapshot_id` / `prefix_drift` / cache hit）。
  - **可選沙盒策略（Tool Runner Edge）**：日常互動開發不強制套用常駐沙盒；僅在 `--unattended` / `--untrusted` 時於 Tool Runner 邊緣掛載 macOS Seatbelt / worktree 隔離。
  - **組合二（`4 + 6` Ambient Gate + Governor）**：當多條平行分支同時重播需要 GPU/ANE/統一記憶體仲裁時，交由 `aapl_kit` 生態（`aapl_reactor` + `aapl_sched`）延伸的資源治理層控管。

---

## 4. 模組分層與實作現況

`rewit` 區分為**核心原語層（M1–M5 + 併發鎖）**與**上層 Agent 整合層**：核心層維持高穩定與零外部依賴，外圍整合層只消費核心資料，不反向污染快照與 DAG 狀態機。

### 4.1 核心原語層（M1 → M5 + 基礎設施）

```text
M1: snapshot  ──▶  M2: dag  ──▶  M3: replay  ──▶  M4: diff  ──▶  M5: truth
(APFS COW)       (時間線樹)     (I/O 錄影/重播)    (平行分支比對)   (失效標記/GC)
```

| 階段 / 套件 | 職責 | 目前進度 |
| :--- | :--- | :--- |
| **M1** `internal/snapshot` | APFS `clonefile` 零拷貝工作區快照（排除 `.git` / `.rewit`）、delta 與冷壓縮 | 已完成並通過測試 |
| **M2** `internal/dag` | 因果節點、`oplog.jsonl`（含按日期 64KiB 分片歸檔）、`Decision` 紀錄（intent / opinions / rejected / rationale）與視覺化樹 | 已完成並通過測試 |
| **M3** `internal/replay` | Tool I/O 錄影與存根重播（`ModeRecord` / `ModeStub`、`SetLiveStep`） | 已完成並通過測試（實戰低頻，維持極簡凍結） |
| **M4** `internal/diff` | 平行時間線檔案 diff、Tool I/O diff 與三方合併套用（`apply`） | 已完成並通過測試 |
| **M5** `internal/truth` | 檔案雜湊證據失效判定（`active` / `stale` / `superseded`）、跨 commit `pinned lessons`（`.rewit/lessons.md`）與 GC（`.aar` 歸檔） | 已完成並通過測試 |
| **Lock** `internal/flock` | 跨進程檔案鎖，保護多 Agent 併發讀寫 `.rewit` 狀態 | 已完成並通過測試 |

### 4.2 Agent 整合與工作流層（實戰演化模組）

| 套件 | 職責 | 定位與邊界 |
| :--- | :--- | :--- |
| `internal/mcp` | 提供 Agent 直接呼叫的 MCP Server 工具集 | 消費核心層與整合層操作，與 CLI 共享語意 |
| `internal/setup` | `rewit init` / `rewit doctor`、`.git/info/exclude`、Git hooks 與 `.agents/hooks.json` 初始化 | 零摩擦導入與環境健檢 |
| `internal/matrix` | `rewit try` 平行 APFS COW 工作區實驗與自動晉升首個通過測試的分支 | 把 M1/M4 落地為高頻平行試錯工作流 |
| `internal/handoff` | `rewit handoff`（AST/符號 delta + decisions + active claims）與 `rewit summarize`（commit/PR 草稿） | 取代冗長自然語言交接與手動整理 commit 訊息 |
| `internal/search` | 雙語（CJK + 英文/程式碼）Epistemic-aware 混合模糊語意搜尋（BM25 + n-gram + Damerau-Levenshtein + RRF） | 只搜 `.rewit` 結構化紀錄並回傳 `conversation_id` 指標 |
| `internal/reconcile` | 基於 `kqueue` 的邊緣喚醒監控與 level-triggered 狀態收斂 | 自動維護證據失效與狀態一致性 |
| `internal/telemetry` | `rewit trace` 關聯 `agy-pcp` `telemetry.jsonl`，追蹤 `prefix_drift` 與快取命中率 | 只讀遙測關聯，不介入代理轉發 |

---

## 5. 外部生態參考

- **VCS / Oplog 模型**：`Jujutsu (jj)`（無 staging area、`oplog` 全局操作日誌、`undo` / `op restore`）。
- **本地 COW 工作區**：`furrow`（本地檔案 COW 不可變時間線與即時 fork）、`SafeSandbox`、`camelFS`。
- **LLM 時間旅行除錯**：`agentoptics/rewind`、`OrcaReplay`、`LangGraph` / `Burr`。
- **系統層／耐用執行**：`DeltaBox` / `NitroBox`、`rr`、`Temporal` / `Restate`。
