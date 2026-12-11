# `rewit` 專案規劃（Causal Epistemic Runtime）

> **來源**：抽離並延伸自 `pcp-concept/plan/pcp-ext.md` 之「組合一（`1 + 3 + 5`）」。  
> **建立日期**：2026-12-11  
> **專案路徑**：`/Volumes/XG6/rewit`  
> **核心心智模型**：**「兩個 Git Commit 之間的 Agent 微歷史 ＋ 執行現場 Rewind（`rewind` + `git` / `re-wit`）」**——Git 負責管理「跨 commit」的正式版本歷史，`rewit` 則專注於「單次 commit 週期內（上一個 `post-commit` baseline 到下一次 `git commit`）」的因果時間線與工作區暫存演化。透過獨立 Shadow Store（`.rewit`）＋ APFS COW `clonefile`，在不碰觸 `.git` 的前提下將每一步封裝為 `(fs_snapshot, tool_io, trace_id, epistemic_claims)` 因果節點，提供 `step -> rewind -> fork -> diff -> checkpoint/gc` 一級操作。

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
  - 透過 `golang.org/x/sys/unix` 原生呼叫 macOS `Clonefile` / UDS / process group，編譯為單一零依賴執行檔（`~/.local/bin/rewit`）。
  - 目前以無 CGO 依賴的 `oplog.jsonl` + 記憶體索引作為輕量開局，保留 `Store` 介面以便日後視需要替換為 SQLite。
  - **熱快照 vs 冷壓縮（XNU / APFS 原生路徑，零 CGO）**：熱快照維持 `clonefile(2)` COW 零拷貝；冷歷史快照透過 `/usr/bin/ditto --hfsCompression`（APFS 透明壓縮 `UF_COMPRESSED`，仍可隨時 `clonefile` 還原）與 `/usr/bin/aa archive -a lzfse`（Apple Archive LZFSE `.aar` 封存）處理，不引入 CGO 依賴。
  - **命名空間與 ID 邊界**：快照目錄維持扁平 `.rewit/snapshots/<snapshot_id>`（利於跨分支共享與 GC）；`conversation_id`、`session_id` 與 `trace_id` 則記錄於 M2 `StepNode` / `oplog.jsonl` 索引欄位中。
- **上層整合彈性**：
  - 若需複雜 AST / 符號解析或快速接 MCP / LLM SDK，透過 CLI pipe 或外部外掛（`difft`、`ast-grep`、輕量 Bun sidecar）處理，不將重型 runtime 綁死在核心快照層。
- **系統邊界（與 `agy-pcp`、`組合二` 解耦）**：
  - **`agy-pcp`**：維持純粹的 HTTP/3 代理、前綴穩定（`stabilizer.rs` 凍結）與遙測取證；`rewit` 發出的 LLM 請求透過 `agy-pcp` 轉發，僅以 `x-trace-id` / `snapshot_id` header 做鬆耦合關聯。
  - **可選沙盒策略（Tool Runner Edge）**：日常互動開發不強制套用常駐沙盒；僅在 `--unattended` / `--untrusted` 時於 Tool Runner 邊緣掛載 macOS Seatbelt / worktree 隔離。
  - **組合二（`4 + 6` Ambient Gate + Governor）**：當多條平行分支同時重播需要 GPU/ANE/統一記憶體仲裁時，交由 `aapl_kit` 生態（`aapl_reactor` + `aapl_sched`）延伸的資源治理層控管。

---

## 4. 模組拆解與漸進實作路線（M1 → M5）

```text
M1: snapshot  ──▶  M2: dag  ──▶  M3: replay  ──▶  M4: diff  ──▶  M5: truth
(APFS COW)       (時間線樹)     (I/O 錄影/重播)    (平行分支比對)   (失效標記/GC)
```

| 階段 | 套件 | 職責 | 目前進度 |
| :--- | :--- | :--- | :--- |
| **M1** | `internal/snapshot` | APFS `clonefile` 零拷貝工作區快照（排除 `.git` / `.rewit`） | `Store`、`Compress`/`Archive` 與 CLI 已完成並通過測試 |
| **M2** | `internal/dag` | 因果節點模型與 append-only `oplog.jsonl`（`step` / `rewind` / `fork`） | `FileStore`、`oplog.jsonl`、CLI（`step`/`rewind`/`fork`/`log`）已完成並通過測試 |
| **M3** | `internal/replay` | Tool I/O 錄影與存根重播（`ModeRecord` / `ModeStub`） | `FileStore`、`Runner`（含 `SetLiveStep`）與 CLI 已完成並通過測試 |
| **M4** | `internal/diff` | 平行時間線（`branch_a` vs `branch_b`）檔案與 Typed Delta 比對 | `CompareSnapshots`、`CompareToolIO`、`CompareNodes` 與 `rewit diff` CLI 已完成並通過測試 |
| **M5** | `internal/truth` | 沿因果邊標記 `active` / `stale` / `superseded` 與未達快照 GC | `FileStore`、`Reconcile`、`GC`（含 `.aar` 歸檔）與 CLI 已完成並通過測試 |

---

## 5. 外部生態參考

- **VCS / Oplog 模型**：`Jujutsu (jj)`（無 staging area、`oplog` 全局操作日誌、`undo` / `op restore`）。
- **本地 COW 工作區**：`furrow`（本地檔案 COW 不可變時間線與即時 fork）、`SafeSandbox`、`camelFS`。
- **LLM 時間旅行除錯**：`agentoptics/rewind`、`OrcaReplay`、`LangGraph` / `Burr`。
- **系統層／耐用執行**：`DeltaBox` / `NitroBox`、`rr`、`Temporal` / `Restate`。
