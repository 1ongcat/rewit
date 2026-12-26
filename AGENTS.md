# AGENTS.md — `rewit`

> **Causal Epistemic Runtime for Agents**（Go / macOS Apple Silicon / APFS COW `clonefile`）  
> 規格與路線圖見 [plan/rewit_porj.md](plan/rewit_porj.md)，任務入口見 [justfile](justfile)。

## 專案工具清單

### 1. Go 核心工具鏈與建置檢查
| 工具 | 用途 | 備註 |
| :--- | :--- | :--- |
| `just` | 專案任務入口 | 優先使用 `just --list` recipes；提交/驗證必跑 `just check` |
| `go` | 編譯、格式化、測試與 `vet` | 本機為 `darwin/arm64`（`GOARM64=v9.2,lse,crypto`） |
| `staticcheck` | 進階靜態分析 | 已整合進 `just lint` 與 `just check` |
| `govulncheck` | Go 依賴與標準庫漏洞掃描 | 透過 `just vuln` 執行 |
| `gopls` | Go Language Server | 編輯器補全、跳轉與診斷 |

### 2. 架構整合與資料檢視工具（對應 M1–M5）
| 工具 | 用途 | 對應模組 / 場景 |
| :--- | :--- | :--- |
| `difft` | 結構化語法 diff | M4 `internal/diff` 平行分支比對外掛 |
| `ast-grep` | AST / 符號級變更比對與重構 | M4 Typed State Handoff 符號 delta |
| `jaq` | JSON / JSONL 查詢與驗證 | M2 `oplog.jsonl`、M3 `tool_io` 錄影檔檢查 |
| `bun` | 輕量 sidecar / MCP 橋接（選配） | 上層整合外掛（核心引擎維持純 Go 零外部 runtime 依賴） |

### 3. 日常開發檢索輔助
| 工具 | 用途 |
| :--- | :--- |
| `fd` | 檔案搜尋（取代 `find`） |
| `rg` | 內容搜尋（取代 `grep`） |
| `bat` | 檔案檢視（`--paging=never`，取代 `cat`） |

## 開發與驗證規範

1. **驗證指令**：提交前由 `just preflight`（`.githooks/pre-commit`，`SKIP_PREFLIGHT=1` 可略過）自動把關；完整檢查一律執行 `just check`（依序執行 `gofmt -l`、`go vet ./...`、`staticcheck ./...`、`go test -v ./...`），並可視需要搭配 `just test-race` 與 `just vuln`。
2. **架構決策**：修改核心架構前先查閱 `docs/decisions.md`（Why-NOT 決策紀錄）；反直覺實作請在上方加註 `// WHY:`。
3. **編譯與安裝**：使用 `just build`（已帶 `-trimpath -ldflags="-s -w"` 產出 `bin/rewit`），或使用 `just install` 編譯並更新至 `~/.local/bin/rewit`。
3. **APFS `clonefile(2)` 與忽略邊界**：
   - `CloneWorkspace` / `RestoreWorkspace` 的來源與目標必須位於**同一 APFS volume**（跨 volume 會觸發 `EXDEV`）。
   - 所有快照與還原操作**不得**修改或覆寫頂層 `.git` 與 `.rewit`（永遠保護，不可被取消忽略）。
   - 快照、還原、Fork 與 Diff 透過 `IgnoreMatcher` 自動忽略內建建置／快取目錄（`target/`、`node_modules/`、`.build/`、`.venv/`、`__pycache__/`、`.DS_Store` 等）、`.git/info/exclude`、`.gitignore`（含子目錄巢狀規則）與 `.rewitignore`（支援 `!pattern` 反向覆寫）；還原時必須保留頂層與巢狀被忽略的路徑。
4. **依賴原則**：核心引擎（`cmd/rewit`、`internal/*`）維持純 Go（僅依賴 `golang.org/x/sys/unix` 等輕量套件，不引入 CGO）。
