package search

import (
	"strings"
	"unicode"
)

func tokenize(s string) []string {
	var out []string
	runes := []rune(s)
	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case unicode.Is(unicode.Han, r):
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			seg := runes[start:i]
			for j := 0; j < len(seg); j++ {
				out = append(out, string(seg[j]))
				if j+1 < len(seg) {
					out = append(out, string(seg[j:j+2]))
				}
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) && !unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			word := runes[start:i]
			parts := splitCamelCase(word)
			if len(parts) > 1 {
				full := strings.ToLower(string(word))
				if len(full) <= 32 {
					out = append(out, full)
				}
			}
			for _, p := range parts {
				lp := strings.ToLower(p)
				if lp == "" {
					continue
				}
				out = append(out, lp)
				if stem := lightStem(lp); stem != "" && stem != lp {
					out = append(out, stem)
				}
			}
		default:
			i++
		}
	}
	return out
}

func splitCamelCase(word []rune) []string {
	if len(word) == 0 {
		return nil
	}
	var parts []string
	start := 0
	for i := 1; i < len(word); i++ {
		prev := word[i-1]
		curr := word[i]
		isBoundary := (unicode.IsLower(prev) && unicode.IsUpper(curr)) ||
			(unicode.IsLetter(prev) && unicode.IsDigit(curr)) ||
			(unicode.IsDigit(prev) && unicode.IsLetter(curr)) ||
			(i+1 < len(word) && unicode.IsUpper(prev) && unicode.IsUpper(curr) && unicode.IsLower(word[i+1]))
		if isBoundary {
			parts = append(parts, string(word[start:i]))
			start = i
		}
	}
	parts = append(parts, string(word[start:]))
	return parts
}

func lightStem(w string) string {
	if len(w) < 5 || !isASCIIAlnum(w) {
		return ""
	}
	switch {
	case strings.HasSuffix(w, "ies") && len(w) >= 5:
		return w[:len(w)-3] + "y"
	case strings.HasSuffix(w, "ing") && len(w) >= 6:
		return w[:len(w)-3]
	case strings.HasSuffix(w, "ed") && len(w) >= 5:
		return w[:len(w)-2]
	case strings.HasSuffix(w, "es") && len(w) >= 5:
		return w[:len(w)-2]
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w) >= 5:
		return w[:len(w)-1]
	default:
		return ""
	}
}

func countTokens(tokens []string) map[string]int {
	m := make(map[string]int, len(tokens))
	for _, t := range tokens {
		m[t]++
	}
	return m
}

func extractNGrams(s string) map[string]int {
	out := make(map[string]int)
	runes := []rune(strings.ToLower(s))
	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case unicode.Is(unicode.Han, r):
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			seg := runes[start:i]
			if len(seg) == 1 {
				out[string(seg)]++
			} else {
				for j := 0; j+1 < len(seg); j++ {
					out[string(seg[j:j+2])]++
				}
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) && !unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			seg := runes[start:i]
			if len(seg) == 1 {
				continue
			}
			padded := make([]rune, 0, len(seg)+2)
			padded = append(padded, '_')
			padded = append(padded, seg...)
			padded = append(padded, '_')
			for j := 0; j+3 <= len(padded); j++ {
				out[string(padded[j:j+3])]++
			}
		default:
			i++
		}
	}
	return out
}

func extractRawWords(s string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(w string) {
		w = strings.ToLower(w)
		if len([]rune(w)) < 2 || seen[w] {
			return
		}
		seen[w] = true
		out = append(out, w)
	}

	runes := []rune(s)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if unicode.Is(unicode.Han, r) {
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			add(string(runes[start:i]))
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) && !unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			word := runes[start:i]
			add(string(word))
			for _, p := range splitCamelCase(word) {
				add(p)
			}
		} else {
			i++
		}
	}
	return out
}

func extractFuzzyUnits(query string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(w string) {
		w = strings.ToLower(strings.TrimSpace(w))
		if w == "" || seen[w] {
			return
		}
		seen[w] = true
		out = append(out, w)
	}

	runes := []rune(query)
	i := 0
	for i < len(runes) {
		r := runes[i]
		if unicode.Is(unicode.Han, r) {
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			seg := runes[start:i]
			add(string(seg))
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) && !unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			seg := runes[start:i]
			if len(seg) >= 2 {
				add(string(seg))
			}
		} else {
			i++
		}
	}
	return out
}

func isASCIIAlnum(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}
