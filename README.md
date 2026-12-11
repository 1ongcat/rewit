# rewit

> **Causal Epistemic Runtime for Agents** — 專注於**兩個 Git Commit 之間**的 Agent 微歷史與執行現場 Rewind（APFS COW Zero-Copy + Causal DAG）。

Git 負責管理「跨 commit」的正式版本，`rewit` 則負責「單次 commit 週期內（`post-commit` baseline → 下一次 `git commit`）」的因果時間線、平行實驗分支（`step` / `rewind` / `fork` / `diff`）與局部樹狀圖（`rewit tree` 預設從最新 `checkpoint` 開始繪製）。當改動收斂並完成 `git commit` 後，可透過 `hooks/post-commit.sh` 自動執行 `rewit checkpoint` 重設基準線並清理 commit 前的過渡快照。

本專案將功能拆分為 5 個正交模組，依序推進（M1 → M5）：

```text
M1: snapshot  ──▶  M2: dag  ──▶  M3: replay  ──▶  M4: diff  ──▶  M5: truth
(APFS COW)       (時間線樹)     (I/O 錄影/重播)    (平行分支比對)   (失效標記/GC)
```

## 模組拆解

| 階段 | 套件 | 職責 | 狀態 |
| :--- | :--- | :--- | :--- |
| **M1** | `internal/snapshot` | APFS `clonefile` 零拷貝工作區快照（排除 `.git` / `.rewit`） | 已完成（含 `Store`、APFS 冷壓縮與 CLI） |
| **M2** | `internal/dag` | 因果節點模型與 append-only `oplog.jsonl`（`step` / `rewind` / `fork`） | 已完成（含 `FileStore` 與 CLI） |
| **M3** | `internal/replay` | Tool I/O 錄影與存根重播（凍結非目標隨機變數） | 已完成（含 `FileStore`、`Runner` 與 CLI） |
| **M4** | `internal/diff` | 平行時間線（`branch_a` vs `branch_b`）檔案與 Typed Delta 比對 | 已完成（含檔案/ToolIO diff 與 CLI） |
| **M5** | `internal/truth` | 沿因果邊標記 `stale` / `superseded` 記憶，與未達快照 GC | 已完成（含 `Reconcile`、`GC` 與 CLI） |

## 常用指令

```sh
just --list
just check
```
