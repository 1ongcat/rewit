package search

// synonymGroups provides lightweight zero-dependency cross-lingual (EN/ZH) and
// domain synonym expansion for common software engineering and rewit concepts.
var synonymGroups = [][]string{
	{"rollback", "rewind", "revert", "undo", "restore", "回溯", "還原", "回滾", "復原"},
	{"snapshot", "clone", "clonefile", "cow", "apfs", "快照", "備份"},
	{"decision", "choice", "rationale", "adr", "決策", "決定", "選擇"},
	{"claim", "truth", "fact", "evidence", "memory", "事實", "記憶", "聲明", "證據"},
	{"lesson", "pinned", "rule", "pitfall", "教訓", "經驗", "規範"},
	{"branch", "fork", "worktree", "counterfactual", "try", "分支", "分叉", "實驗"},
	{"merge", "apply", "patch", "conflict", "合併", "套用", "衝突"},
	{"search", "find", "query", "lookup", "fuzzy", "semantic", "搜尋", "搜索", "檢索", "模糊", "語意"},
	{"lock", "flock", "mutex", "concurrent", "鎖", "並發", "併發"},
	{"cache", "lcp", "token", "telemetry", "trace", "快取", "緩存", "追蹤"},
	{"watch", "kqueue", "reconcile", "converge", "daemon", "監控", "收斂", "同步"},
	{"stale", "invalid", "invalidate", "drift", "superseded", "過期", "失效", "過時", "漂移"},
	{"test", "verify", "verified", "green", "lint", "check", "測試", "驗證", "通過"},
	{"error", "fail", "failed", "bug", "fix", "crash", "錯誤", "失敗", "修復"},
	{"handoff", "summarize", "summary", "commit", "pr", "交接", "摘要", "總結"},
	{"gc", "prune", "clean", "archive", "cold", "清理", "回收", "歸檔"},
}

var synonymIndex = buildSynonymIndex()

func buildSynonymIndex() map[string][]string {
	idx := make(map[string][]string)
	for _, grp := range synonymGroups {
		for _, term := range grp {
			for _, other := range grp {
				if other != term {
					idx[term] = append(idx[term], other)
				}
			}
		}
	}
	return idx
}

func expandQueryTerms(tokens []string) map[string]float64 {
	weights := make(map[string]float64, len(tokens)*2)
	for _, t := range tokens {
		weights[t] = 1.0
	}
	for _, t := range tokens {
		if syns, ok := synonymIndex[t]; ok {
			for _, syn := range syns {
				if _, exists := weights[syn]; !exists {
					weights[syn] = synonymW
				}
			}
		}
	}
	return weights
}
