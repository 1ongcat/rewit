# 路線 A2 — 跨 Agent 飛航黑盒子與 Session Replay Diff 規劃書（`rewit` 擴充）

> **日期**：2026-12-28  
> **工作區**：`/Volumes/XG6/rewit`  
> **狀態**：**設計定案（待拍板開放項目後進入 Phase 1 實作）**  
> **脈絡定位**：承接 `handmade/docs/plan_hdmd5.md` 的 `#3`（不另開新 repo，直接擴充 `rewit`），並與路線 A1（`/Volumes/XG6/handmade/docs/evalfine.md`）組成 **「平行評測抓退化 → 黑盒子開盒驗屍」** 閉環。

---

## 1. 背景與實碼資產盤點（2026-12-28 清點紀錄）

`rewit` 核心引擎維持 **純 Go、零 CGO**。經 `tokei` 與 `cmd/rewit/` 符號級清點，路線 A2 已有 **11 個 Go 檔 / 1,982 LOC** 的相關底座就位（完成度約 **60%**）：

| 既有檔案 | 已實作能力 | 清點發現與目前缺口 |
| :--- | :--- | :--- |
| `internal/telemetry/agent_data.go` | OTel GenAI 標準 `AgentData`、`AgentTurn`、`TurnEvent`（含 `CLOCK_UPTIME_RAW` 單調時鐘）與 `ExperimentRun` | 目前僅在 `cmd_ops.go` 的 `runTrace` 由 `agy-pcp` 單源合成，尚未匯入多源 `transcript.jsonl` 與終端事件 |
| `internal/diff/trajectory.go` | 零 LLM 的確定性 `Trajectory`、`ToolCall` 與 6 項軌跡指標（`ExactMatch`、`InOrderMatch`、`AnyOrderMatch`、`Precision`、`Recall`、`ToolParameterKVMatch`） | **已完整實作並通過單元測試，但在 `cmd/rewit/` 尚未接上任何 CLI 子命令（0 處呼叫）** |
| `internal/telemetry/telemetry.go` | `rewit trace` 讀取 `agy-pcp` `telemetry.jsonl` 並以時間窗關聯 `dag.StepNode` | 僅覆蓋 `agy-pcp`，缺少對話層 tool calls 與 `geminy --events` 終端機指令脈絡 |
| `internal/causal/causal.go` | 執行期因果追蹤與 **First Divergence** 演算法 | 聚焦於單次指令的 syscall 層，尚未延伸至跨 Session 對話軌跡層 |
| `internal/replay/replay.go` | M3 `ToolIO` 錄影與 stub 重放（對應 `cmd_ops.go` 的 `runReplay`） | 屬於單工具輸入輸出重放，不覆蓋跨對話時間軸與軌跡差異分析 |

### 清點結論（已就位 vs 淨增量）
- **直接沿用（免重寫）**：OTel `AgentData` / `ExperimentRun`、`EvaluateTrajectory` 6 項指標、`telemetry.Load` / `CorrelateSteps`、以及 `cmd/rewit` 的 Go `flag` 單破折號介面慣例（`-C`、`-causal`、`-json`）。
- **本次淨增量（最後 40%）**：僅需新增 `internal/blackbox/` 完成 **「多源事件匯入 → 單 Session 4 類事故診斷 → 跨 Session Replay Diff」**，並接線至既有 `runTrace` / `runDiff` / MCP。

---

## 2. 核心架構與新增模組（`internal/blackbox/`）

維持純 Go 零外部依賴，新增 `internal/blackbox/` 套件：

```text
internal/blackbox/
├── model.go              # 統一事件模型 BlackboxEvent / SessionTimeline / Anomaly / SessionDiff
├── ingest_transcript.go  # 多家 Agent JSONL 串流解析 (Antigravity / Claude Code / Codex)
├── ingest_geminy.go      # geminy --events JSONL 串流解析 (指令 / OSC 133 exit code / CWD)
├── merge.go              # 跨源時間軸合併與 rewit step / agy-pcp 時間窗關聯
├── diagnose.go           # 零 LLM 確定性 4 類事故自動診斷
├── session_diff.go       # 跨 Session Replay Diff（接線 diff.EvaluateTrajectory + First Trajectory Divergence）
├── format.go             # 人類可讀終端時間軸/摘要渲染與 JSON / AgentData 輸出
└── blackbox_test.go      # 多格式解析、異常偵測與 Session Diff 完整單元測試
```

### 2.1 統一時間軸模型（`model.go`）

將 4 種異質事件源正規化為同一種 `BlackboxEvent`：
- `Timestamp`（UTC）與可選 `MonotonicNs`
- `Source`：`transcript` | `geminy` | `agy_pcp` | `rewit_step`
- `Kind`：`turn` | `tool_call` | `tool_result` | `usage` | `shell_cmd` | `prefix_drift` | `step`
- `TurnIndex`、`ToolName`、`ToolInput`（保留精簡 map 供 `diff.ToolCall` 比對）、`InputHash`（SHA-256 前 12 碼）
- `ExitCode`、`IsError`、`InputTokens`、`OutputTokens`、`CacheReadTokens`、`CacheWriteTokens`、`CacheHitRatio`
- `StepID` / `FilesTouched`（來自 `rewit` `dag.StepNode`）

### 2.2 多源串流匯入器（`ingest_transcript.go` / `ingest_geminy.go` / `merge.go`）

1. **Agent Transcripts**：自動偵測 JSONL schema（Antigravity `transcript.jsonl`、Claude Code、Codex），使用大緩衝 `bufio.Scanner`（支援超長單行 tool output）並對殘缺行採寬容降級（記錄 warning 而不中斷）。
2. **`geminy --events`**：讀取無頭終端機事件流，擷取指令字串、OSC 133 精準 `exit_code`、執行耗時與 CWD 變化。
3. **`agy-pcp` `telemetry.jsonl`**：直接複用 `telemetry.Load()` 載入 `prefix_drift` 與 cache 命中率。
4. **`rewit` Steps**：直接讀取當前 workspace 的 `dag.StepNode` 與 `oplog.jsonl`，依時間窗對齊每個檔案快照錨點。

### 2.3 單 Session 事故自動診斷（`diagnose.go`）

零 LLM 呼叫、純確定性規則，直接揪出 4 種最耗成本與時間的 Agent 異常：

| 異常類型 | 觸發條件（可調預設閾值） | 輸出歸因資訊 |
| :--- | :--- | :--- |
| **`loop_thrashing`** | 連續 ≥ 3 次相同 `(tool_name, input_hash)`，或同一檔案反覆修改卻持續 `exit != 0` | 起始/結束 turn、重複次數、涉及 tool/檔案 |
| **`cache_cliff`** | 單輪 `cache_hit_ratio` 驟降 ≥ 25%（或 `agy-pcp` 報 `prefix_drift`） | 發生 turn、驟降幅度、緊鄰前置的 tool/檔案變更事件 |
| **`token_spike`** | 單輪 token 消耗 > 該 session 中位數 `2.0x`（且高於最低門檻） | 異常 turn、倍率、前一大包輸出的元兇 `tool_result` |
| **`failed_chain`** | 連續 ≥ 3 次失敗的 `tool_result` / `geminy` 非 0 指令 | 失敗指令鏈、exit code 序列、對應最近的 `rewit step`（可直接 `rewind`） |

### 2.4 跨 Session Replay Diff（`session_diff.go`）

直接比對兩次對話（Session A = baseline / 成功版 vs Session B = candidate / 異常版）：

1. **接線既有 `diff.EvaluateTrajectory`**：
   - 從 A 與 B 的時間軸各抽出 `diff.Trajectory`（`[]diff.ToolCall`），直接呼叫 `internal/diff/trajectory.go` 算 `ExactMatch`、`InOrderMatch`、`AnyOrderMatch`、`Precision`、`Recall`。
2. **First Trajectory Divergence（首個軌跡分岔點）**：
   - 比照 `rewit diff -causal` 的設計哲學，逐一比對 A / B 的 tool call 序列，精準定位第一個分岔的 `turn`、工具名稱差異或參數鍵值差異（呼叫既有 `ToolNameMatch` / `ToolParameterKeyMatch` / `ToolParameterKVMatch`）。
3. **資源與健康度對比表**：
   - 並列比較：總 turns、tool calls、異常事件數（loops / cache cliffs / spikes）、平均 `cache_hit%`、總 tokens、`tokens/turn`、總耗時。

---

## 3. CLI 介面與 MCP 整合設計

沿用 `rewit` 標準 Go `flag` 單破折號風格（與既有 `-C`、`-causal`、`-json` 一致）：

### 3.1 擴充 `rewit trace`（單 Session 黑盒子視角）

```sh
# 結合當前 workspace 的 rewit steps + agy-pcp + transcript + geminy 事件，並自動診斷異常
rewit trace -C <ws> \
  -transcript /path/to/transcript.jsonl \
  -geminy /path/to/geminy-events.jsonl \
  -diagnose

# 輸出結構化 JSON 或匯出標準 OTel AgentData
rewit trace -C <ws> -transcript /path/to/transcript.jsonl -diagnose -json
rewit trace -C <ws> -transcript /path/to/transcript.jsonl -export-agent-data /tmp/agent_data.json
```

### 3.2 擴充 `rewit diff`（跨 Session Replay Diff）

```sh
# 比對兩次對話軌跡，直接輸出 EvaluateTrajectory 指標 + First Trajectory Divergence + 成本/異常差異
rewit diff -session run_a.jsonl run_b.jsonl

# 可選同時附掛兩邊的 geminy 事件流與 JSON 輸出
rewit diff -session run_a.jsonl run_b.jsonl \
  -geminy-a geminy_a.jsonl -geminy-b geminy_b.jsonl -json
```

### 3.3 MCP 介面擴充（`internal/mcp` & `cmd/rewit/hook_mcp.go`）

- 擴充既有 `rewit_trace` 支援可選 `transcript_path` / `geminy_events_path` / `diagnose`。
- 新增 `rewit_session_diff`（輸入 `session_a`、`session_b`），讓 Agent 自己也能在除錯或評測後直接開盒比對兩次執行的分岔點。

---

## 4. 與路線 A1（`evalfine`）的閉環整合

| 階段 | 負責工具 | 產出與交接 |
| :--- | :--- | :--- |
| **1. 平行評測抓退化** | `evalfine`（`/Volumes/XG6/handmade/tools/evalfine`） | 跑多組 `task × variant × trial`，抓出 Regression Flip（`baseline` 過、`candidate` 掛）或 token 暴漲，並透過 `--keep-failed` 保留兩邊的 `{transcript}` 與沙盒 |
| **2. 黑盒子開盒驗屍** | `rewit`（路線 A2） | 直接執行 `rewit diff -session <baseline_transcript> <candidate_transcript>`，秒出 First Trajectory Divergence、Loop / Cache Cliff 歸因與對應檔案變更 |

---

## 5. 分階段實作路線與驗證清單

### Phase 1：多源匯入與單 Session 黑盒子診斷
- [ ] 建立 `internal/blackbox/{model,ingest_transcript,ingest_geminy,merge,diagnose,format}.go`。
- [ ] 支援 Antigravity `transcript.jsonl`、Claude Code JSONL、`geminy --events` JSONL，並整合 `telemetry.Load` 與 `dag.StepNode`。
- [ ] 實作 4 類確定性異常偵測（`loop_thrashing`、`cache_cliff`、`token_spike`、`failed_chain`）。
- [ ] 擴充 `cmd/rewit/cmd_ops.go` 的 `runTrace`（新增 `-transcript`、`-geminy`、`-diagnose`、`-export-agent-data`）。
- [ ] 補齊 `internal/blackbox/blackbox_test.go` 單元測試（含殘缺 JSONL、時間窗對齊、4 種異常觸發邊界）。

### Phase 2：跨 Session Replay Diff（啟用既有 `trajectory.go`）
- [ ] 建立 `internal/blackbox/session_diff.go`，串接 `internal/diff/trajectory.go` 的 `EvaluateTrajectory` 並實作 First Trajectory Divergence。
- [ ] 擴充 `cmd/rewit/cmd_diff.go` 的 `runDiff`（新增 `-session`、`-geminy-a`、`-geminy-b`）。
- [ ] 補齊 CLI 整合測試（`cmd/rewit/main_test.go`）。

### Phase 3：MCP、文件與全套驗證
- [ ] 擴充 `internal/mcp` 與 `cmd/rewit/hook_mcp.go`（`rewit_trace` 新參數與 `rewit_session_diff`）。
- [ ] 同步更新 `docs/decisions.md`、usage help 與 `/Users/neix/.gemini/config/skills/rewit/SKILL.md`。
- [ ] 執行 `just check`（`gofmt` + `go vet` + `staticcheck` + `go test -v ./...`）、`just test-race` 與 `just install`。

---

## 6. 動工前待拍板的 3 個細節

1. **CLI 入口選擇**：擴充既有的 `rewit trace` 與 `rewit diff -session`（保持頂層子命令精簡），還是獨立新增 `rewit blackbox` 子命令？（建議：**擴充 `rewit trace` + `rewit diff -session`**，語意最自然、與 `-causal` 一致）
2. **Transcript 格式覆蓋範圍**：Phase 1 先支援 Antigravity `transcript.jsonl` + Claude Code JSONL，還是連 Codex / 通用 JSONL 一次做齊？（建議：**一次做齊自動偵測，純 Go 解析邏輯總計不到 250 行**）
3. **時間軸狀態模式**：黑盒子分析維持純只讀即時計算（不額外寫入 `.rewit/`），還是將解析結果快取至 `.rewit/blackbox/`？（建議：**Phase 1 維持純只讀無狀態，零磁碟汙染**）
