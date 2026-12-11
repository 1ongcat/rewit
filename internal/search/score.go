package search

import (
	"math"
	"strings"
)

func scoreBM25(docs []document, qTerms map[string]float64) ([]float64, [][]string) {
	n := len(docs)
	scores := make([]float64, n)
	matched := make([][]string, n)
	if n == 0 || len(qTerms) == 0 {
		return scores, matched
	}

	var totalLen int
	df := make(map[string]int, len(qTerms))
	for _, d := range docs {
		totalLen += d.tokenLen
		for term := range qTerms {
			if d.titleTokens[term] > 0 || d.bodyTokens[term] > 0 {
				df[term]++
			}
		}
	}
	avgDL := float64(totalLen) / float64(n)
	if avgDL < 1 {
		avgDL = 1
	}

	for i, d := range docs {
		dl := float64(d.tokenLen)
		if dl < 1 {
			dl = 1
		}
		var sum float64
		for term, qWeight := range qTerms {
			tf := float64(d.titleTokens[term])*titleBoost + float64(d.bodyTokens[term])
			if tf <= 0 {
				continue
			}
			docFreq := float64(df[term])
			idf := math.Log(1.0 + (float64(n)-docFreq+0.5)/(docFreq+0.5))
			denom := tf + bm25K1*(1.0-bm25B+bm25B*(dl/avgDL))
			sum += qWeight * idf * (tf * (bm25K1 + 1.0)) / denom
			if qWeight >= 0.99 {
				matched[i] = append(matched[i], term)
			}
		}
		scores[i] = sum
	}
	return scores, matched
}

func scoreNGramCosine(docs []document, qNGrams map[string]int) []float64 {
	n := len(docs)
	scores := make([]float64, n)
	if n == 0 || len(qNGrams) == 0 {
		return scores
	}

	df := make(map[string]int, len(qNGrams))
	for _, d := range docs {
		for g := range d.ngrams {
			df[g]++
		}
	}

	idf := func(g string) float64 {
		c := float64(df[g])
		return math.Log(1.0 + (float64(n)-c+0.5)/(c+0.5))
	}

	var qNormSq float64
	qVec := make(map[string]float64, len(qNGrams))
	for g, cnt := range qNGrams {
		w := (1.0 + math.Log(float64(cnt))) * idf(g)
		qVec[g] = w
		qNormSq += w * w
	}
	qNorm := math.Sqrt(qNormSq)
	if qNorm == 0 {
		return scores
	}

	for i, d := range docs {
		if len(d.ngrams) == 0 {
			continue
		}
		var dot, dNormSq float64
		for g, cnt := range d.ngrams {
			w := (1.0 + math.Log(float64(cnt))) * idf(g)
			dNormSq += w * w
			if qw, ok := qVec[g]; ok {
				dot += qw * w
			}
		}
		if dot > 0 && dNormSq > 0 {
			scores[i] = dot / (qNorm * math.Sqrt(dNormSq))
		}
	}
	return scores
}

func scoreFuzzy(docs []document, qUnits []string) ([]float64, [][]string) {
	n := len(docs)
	scores := make([]float64, n)
	matched := make([][]string, n)
	if n == 0 || len(qUnits) == 0 {
		return scores, matched
	}

	for i, d := range docs {
		var total float64
		hits := 0
		for _, u := range qUnits {
			best := fuzzyUnitScore(u, d)
			if best > 0 {
				total += best
				hits++
				matched[i] = append(matched[i], u)
			}
		}
		if hits > 0 {
			avg := total / float64(len(qUnits))
			if avg >= 0.25 {
				scores[i] = avg
			}
		}
	}
	return scores, matched
}

func fuzzyUnitScore(unit string, d document) float64 {
	if strings.Contains(d.fullLower, unit) {
		return 1.0
	}
	uRunes := []rune(unit)
	uLen := len(uRunes)
	if uLen < 2 {
		return 0
	}

	isASCII := isASCIIAlnum(unit)
	maxDist := 1
	if uLen >= 7 {
		maxDist = 2
	}

	var best float64
	for _, w := range d.rawWords {
		if strings.HasPrefix(w, unit) {
			if 0.90 > best {
				best = 0.90
			}
			continue
		}
		if isASCII && uLen >= 3 && isASCIIAlnum(w) {
			wLen := len(w)
			diff := uLen - wLen
			if diff < 0 {
				diff = -diff
			}
			if diff <= maxDist {
				dist := damerauLevenshtein(unit, w, maxDist)
				if dist <= maxDist {
					denom := uLen
					if wLen > denom {
						denom = wLen
					}
					sc := 0.85 * (1.0 - float64(dist)/float64(denom))
					if sc > best {
						best = sc
					}
				}
			}
			if sc := subsequenceScore(uRunes, []rune(w)); sc > best {
				best = sc
			}
		}
	}

	// For CJK phrases (len >= 2), allow partial subsequence match across full text.
	if !isASCII && uLen >= 2 {
		if sc := subsequenceScore(uRunes, []rune(d.fullLower)); sc > best {
			best = sc
		}
	}

	return best
}

// subsequenceScore checks if needle is a compact ordered subsequence of haystack.
func subsequenceScore(needle, haystack []rune) float64 {
	nLen := len(needle)
	hLen := len(haystack)
	if nLen < 2 || hLen < nLen {
		return 0
	}
	first := -1
	ni := 0
	last := -1
	for hi := 0; hi < hLen && ni < nLen; hi++ {
		if haystack[hi] == needle[ni] {
			if first == -1 {
				first = hi
			}
			last = hi
			ni++
		}
	}
	if ni < nLen {
		return 0
	}
	span := last - first + 1
	maxSpan := nLen*2 + 3
	if span > maxSpan {
		return 0
	}
	sc := 0.75 * (float64(nLen) / float64(span))
	if first == 0 {
		sc += 0.05
	}
	if sc > 0.85 {
		sc = 0.85
	}
	return sc
}

// damerauLevenshtein computes the optimal string alignment distance for ASCII
// strings, short-circuiting if it exceeds maxDist.
func damerauLevenshtein(a, b string, maxDist int) int {
	la, lb := len(a), len(b)
	if la-lb > maxDist || lb-la > maxDist {
		return maxDist + 1
	}
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}

	prev2 := make([]int, lb+1)
	prev1 := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev1[j] = j
	}

	for i := 1; i <= la; i++ {
		curr[0] = i
		rowMin := curr[0]
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev1[j] + 1
			ins := curr[j-1] + 1
			sub := prev1[j-1] + cost
			v := del
			if ins < v {
				v = ins
			}
			if sub < v {
				v = sub
			}
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				trans := prev2[j-2] + 1
				if trans < v {
					v = trans
				}
			}
			curr[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > maxDist {
			return maxDist + 1
		}
		prev2, prev1, curr = prev1, curr, prev2
	}
	return prev1[lb]
}
