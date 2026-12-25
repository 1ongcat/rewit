// Package search implements a zero-dependency, bilingual (CJK + English/code),
// epistemic-aware hybrid fuzzy-semantic search engine over rewit's causal
// timeline (DAG steps, user decisions, truth claims, and pinned lessons).
//
// Retrieval fuses three complementary scoring channels via Reciprocal Rank
// Fusion (RRF):
//  1. BM25 with field weighting and lightweight cross-lingual synonym expansion
//  2. Character n-gram (trigram for Latin/code, bigram for CJK) TF-IDF cosine
//  3. Fuzzy subsequence and bounded Damerau-Levenshtein edit similarity
package search

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"rewit/internal/dag"
	"rewit/internal/truth"
)

// Kind identifies the category of a searchable rewit record.
type Kind string

const (
	KindStep     Kind = "step"
	KindDecision Kind = "decision"
	KindClaim    Kind = "claim"
	KindLesson   Kind = "lesson"
)

// AllKinds returns all supported searchable record kinds.
func AllKinds() []Kind {
	return []Kind{KindStep, KindDecision, KindClaim, KindLesson}
}

// ParseKinds parses a comma-separated list of record kinds (supporting singular
// and plural forms as well as "all"). An empty string returns nil (all kinds).
func ParseKinds(raw string) ([]Kind, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := make(map[Kind]bool)
	var out []Kind
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		var k Kind
		switch p {
		case "all":
			return nil, nil
		case "step", "steps":
			k = KindStep
		case "decision", "decisions":
			k = KindDecision
		case "claim", "claims":
			k = KindClaim
		case "lesson", "lessons":
			k = KindLesson
		default:
			return nil, fmt.Errorf("search: unknown kind %q (valid: step, decision, claim, lesson, all)", part)
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}

// Options configures a hybrid fuzzy-semantic search query.
type Options struct {
	Query        string
	Kinds        []Kind        // empty means all kinds
	Branch       string        // optional branch filter
	FilterGroups []FilterGroup // optional DNF (OR of ANDs) structured metadata filter
	IncludeStale bool          // if false (default), stale/superseded claims & lessons are excluded
	Limit        int           // maximum hits to return (<= 0 defaults to 10)
	MinScore     float64
}

// Signals records the per-channel retrieval scores contributing to a Hit.
type Signals struct {
	BM25  float64 `json:"bm25,omitempty"`
	NGram float64 `json:"ngram,omitempty"`
	Fuzzy float64 `json:"fuzzy,omitempty"`
	RRF   float64 `json:"rrf"`
}

// Hit represents a single ranked search result.
type Hit struct {
	Kind      Kind      `json:"kind"`
	ID        string    `json:"id"`
	StepID    string    `json:"step_id,omitempty"`
	Branch    string    `json:"branch,omitempty"`
	Status    string    `json:"status,omitempty"`
	Pinned    bool      `json:"pinned,omitempty"`
	Title     string    `json:"title"`
	Snippet   string    `json:"snippet,omitempty"`
	Tags      []string  `json:"tags,omitempty"`
	Evidence  []string  `json:"evidence,omitempty"`
	Score     float64   `json:"score"`
	Signals   Signals   `json:"signals"`
	Matched   []string  `json:"matched,omitempty"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

// Result is the complete response returned by Search.
type Result struct {
	Query         string `json:"query"`
	TotalDocs     int    `json:"total_docs"`
	FilteredStale int    `json:"filtered_stale,omitempty"`
	Hits          []Hit  `json:"hits"`
}

type document struct {
	hit         Hit
	titleText   string
	bodyText    string
	fullLower   string
	titleTokens map[string]int
	bodyTokens  map[string]int
	tokenLen    int
	ngrams      map[string]int
	rawWords    []string
	epistemicW  float64
}

const (
	defaultLimit = 10
	bm25K1       = 1.2
	bm25B        = 0.75
	titleBoost   = 2.0
	rrfK         = 60.0
	rrfWeightBM  = 1.2
	rrfWeightNG  = 1.0
	rrfWeightFZ  = 0.9
	synonymW     = 0.55
)

// Search runs hybrid BM25 + character n-gram + fuzzy subsequence/edit search
// across DAG steps, user decisions, truth claims, and pinned lessons.
func Search(dagStore *dag.FileStore, truthStore *truth.FileStore, opts Options) (Result, error) {
	query := strings.TrimSpace(opts.Query)
	if query == "" {
		return Result{}, errors.New("search: query must be non-empty")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultLimit
	}

	kindAllow := make(map[Kind]bool, 4)
	if len(opts.Kinds) == 0 {
		for _, k := range AllKinds() {
			kindAllow[k] = true
		}
	} else {
		for _, k := range opts.Kinds {
			kindAllow[k] = true
		}
	}

	docs, filteredStale, err := collectDocuments(dagStore, truthStore, kindAllow, opts.Branch, opts.IncludeStale)
	if err != nil {
		return Result{}, err
	}
	if len(opts.FilterGroups) > 0 {
		filtered := make([]document, 0, len(docs))
		for _, d := range docs {
			attrs := map[string]string{
				"kind":   string(d.hit.Kind),
				"id":     d.hit.ID,
				"branch": d.hit.Branch,
				"status": d.hit.Status,
				"tags":   strings.Join(d.hit.Tags, ","),
				"title":  d.hit.Title,
			}
			if MatchesDNF(attrs, opts.FilterGroups) {
				filtered = append(filtered, d)
			}
		}
		docs = filtered
	}

	res := Result{
		Query:         query,
		TotalDocs:     len(docs),
		FilteredStale: filteredStale,
		Hits:          []Hit{},
	}
	if len(docs) == 0 {
		return res, nil
	}

	// Build query representations for all three channels.
	qTerms := expandQueryTerms(tokenize(query))
	qNGrams := extractNGrams(query)
	qUnits := extractFuzzyUnits(query)

	bm25Scores, bm25Matched := scoreBM25(docs, qTerms)
	ngramScores := scoreNGramCosine(docs, qNGrams)
	fuzzyScores, fuzzyMatched := scoreFuzzy(docs, qUnits)

	bm25Ranks := rankMap(bm25Scores)
	ngramRanks := rankMap(ngramScores)
	fuzzyRanks := rankMap(fuzzyScores)

	maxRRF := (rrfWeightBM + rrfWeightNG + rrfWeightFZ) / (rrfK + 1.0)

	type scoredDoc struct {
		idx int
		hit Hit
	}
	var candidates []scoredDoc

	for i, d := range docs {
		var rrf float64
		if r, ok := bm25Ranks[i]; ok {
			rrf += rrfWeightBM / (rrfK + float64(r))
		}
		if r, ok := ngramRanks[i]; ok {
			rrf += rrfWeightNG / (rrfK + float64(r))
		}
		if r, ok := fuzzyRanks[i]; ok {
			rrf += rrfWeightFZ / (rrfK + float64(r))
		}
		if rrf <= 0 {
			continue
		}

		normRRF := rrf / maxRRF
		finalScore := normRRF * d.epistemicW
		if finalScore < opts.MinScore {
			continue
		}

		matched := mergeUniqueStrings(bm25Matched[i], fuzzyMatched[i])
		hit := d.hit
		hit.Score = round4(finalScore)
		hit.Signals = Signals{
			BM25:  round4(bm25Scores[i]),
			NGram: round4(ngramScores[i]),
			Fuzzy: round4(fuzzyScores[i]),
			RRF:   round4(normRRF),
		}
		hit.Matched = matched
		candidates = append(candidates, scoredDoc{idx: i, hit: hit})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].hit.Score != candidates[j].hit.Score {
			return candidates[i].hit.Score > candidates[j].hit.Score
		}
		if !candidates[i].hit.Timestamp.Equal(candidates[j].hit.Timestamp) {
			return candidates[i].hit.Timestamp.After(candidates[j].hit.Timestamp)
		}
		return candidates[i].hit.ID < candidates[j].hit.ID
	})

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	res.Hits = make([]Hit, len(candidates))
	for i, c := range candidates {
		res.Hits[i] = c.hit
	}
	return res, nil
}

// FormatText renders search results in a compact, human-readable CLI format.
func FormatText(res Result) string {
	var b strings.Builder
	if len(res.Hits) == 0 {
		fmt.Fprintf(&b, "no matches for %q (searched %d records", res.Query, res.TotalDocs)
		if res.FilteredStale > 0 {
			fmt.Fprintf(&b, ", %d stale/superseded hidden; pass --include-stale to include", res.FilteredStale)
		}
		b.WriteString(")\n")
		return b.String()
	}

	fmt.Fprintf(&b, "search %q: %d/%d hits", res.Query, len(res.Hits), res.TotalDocs)
	if res.FilteredStale > 0 {
		fmt.Fprintf(&b, " (%d stale/superseded hidden)", res.FilteredStale)
	}
	b.WriteByte('\n')

	for i, h := range res.Hits {
		meta := []string{string(h.Kind)}
		if h.Status != "" {
			meta = append(meta, h.Status)
		}
		if h.Branch != "" {
			meta = append(meta, "branch="+h.Branch)
		}
		fmt.Fprintf(&b, "%d. [%.3f] [%s] %s  %s\n", i+1, h.Score, strings.Join(meta, " "), h.ID, h.Title)
		if h.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", h.Snippet)
		}
		if len(h.Tags) > 0 || len(h.Evidence) > 0 {
			var extras []string
			if len(h.Tags) > 0 {
				extras = append(extras, "tags="+strings.Join(h.Tags, ","))
			}
			if len(h.Evidence) > 0 {
				extras = append(extras, "evidence="+strings.Join(h.Evidence, ","))
			}
			fmt.Fprintf(&b, "   (%s)\n", strings.Join(extras, " | "))
		}
	}
	return b.String()
}

func rankMap(scores []float64) map[int]int {
	type pair struct {
		idx   int
		score float64
	}
	var list []pair
	for i, sc := range scores {
		if sc > 0 {
			list = append(list, pair{idx: i, score: sc})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].idx < list[j].idx
	})
	ranks := make(map[int]int, len(list))
	for i, p := range list {
		if i > 0 && p.score == list[i-1].score {
			ranks[p.idx] = ranks[list[i-1].idx]
		} else {
			ranks[p.idx] = i + 1
		}
	}
	return ranks
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var out []string
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func truncateSnippet(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-1]) + "…"
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
