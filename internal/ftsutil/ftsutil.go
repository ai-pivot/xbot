package ftsutil

import "strings"

const maxQueryTokens = 24

// SafeAndQuery converts a raw user query into an AND-combined SQLite FTS5 MATCH
// expression where every token is safely double-quoted.
func SafeAndQuery(raw string) string {
	return strings.Join(Tokens(raw), " AND ")
}

// OrQuery converts a raw user query into an OR-combined SQLite FTS5 MATCH
// expression for BM25 recall ranking.
func OrQuery(raw string) string {
	return strings.Join(Tokens(raw), " OR ")
}

// PrefixOrQuery builds an OR-combined FTS5 query where alphanumeric tokens of
// length >= 2 also match prefixes (`"tok"*`), while single-character CJK tokens
// stay exact string literals (`"字"`).
func PrefixOrQuery(raw string) string {
	rawTokens := RawTokens(raw)
	if len(rawTokens) == 0 {
		return `""`
	}
	parts := make([]string, 0, len(rawTokens))
	for _, tok := range rawTokens {
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		if len(tok) >= 2 && isPureASCIIWord(tok) {
			parts = append(parts, `"`+escaped+`"*`)
		} else {
			parts = append(parts, `"`+escaped+`"`)
		}
	}
	return strings.Join(parts, " OR ")
}

// RawTokens extracts up to maxQueryTokens distinctive unquoted tokens after
// CJK run spacing and stopword filtering.
func RawTokens(raw string) []string {
	spaced := SpaceCJKRuns(raw)
	fields := strings.Fields(spaced)
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(fields), maxQueryTokens))
	for _, f := range fields {
		if len(out) >= maxQueryTokens {
			break
		}
		if IsStopToken(f) {
			continue
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return []string{fields[0]}
	}
	return out
}

// Tokens applies CJK spacing, stopword filtering, token capping, and FTS5
// double-quote literal escaping. Returns `[]string{"\"\""}` when input is blank.
func Tokens(raw string) []string {
	rawTokens := RawTokens(raw)
	if len(rawTokens) == 0 {
		return []string{`""`}
	}
	quoted := make([]string, len(rawTokens))
	for i, f := range rawTokens {
		escaped := strings.ReplaceAll(f, `"`, `""`)
		quoted[i] = `"` + escaped + `"`
	}
	return quoted
}

// IsStopToken reports whether a token is a common noise word that adds no
// retrieval value.
func IsStopToken(tok string) bool {
	switch tok {
	case "的", "了", "吗", "呢", "吧", "啊", "么", "着", "过":
		return true
	}
	for _, r := range tok {
		if IsCJKRune(r) {
			return false
		}
	}
	switch strings.ToLower(tok) {
	case "the", "a", "an", "is", "are", "was", "were", "be", "been", "to", "of",
		"in", "on", "at", "for", "with", "and", "or", "but", "this", "that",
		"it", "you", "i", "we", "they", "he", "she", "can", "could", "would",
		"should", "do", "does", "did", "have", "has", "had", "not", "no", "yes":
		return true
	}
	return false
}

// SpaceCJKRuns inserts spaces between adjacent CJK ideographs and across
// CJK↔ASCII-word boundaries so FTS5's unicode61 tokenizer treats each CJK
// character as an individual token without fusing adjacent ASCII identifiers.
func SpaceCJKRuns(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + len(s)/4)
	prevIsCJK := false
	prevIsASCIIWord := false
	for _, r := range s {
		isCJK := IsCJKRune(r)
		isASCIIWord := IsASCIIWordRune(r)
		if isCJK && prevIsCJK {
			sb.WriteByte(' ')
		}
		if (isCJK && prevIsASCIIWord) || (isASCIIWord && prevIsCJK) {
			sb.WriteByte(' ')
		}
		sb.WriteRune(r)
		prevIsCJK = isCJK
		prevIsASCIIWord = isASCIIWord
	}
	return sb.String()
}

func isPureASCIIWord(s string) bool {
	for _, r := range s {
		if !IsASCIIWordRune(r) {
			return false
		}
	}
	return true
}

// IsASCIIWordRune reports whether r is an ASCII letter or digit.
func IsASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// IsCJKRune reports whether r is a CJK Han ideograph across Unified, Ext A-D,
// and Compatibility planes.
func IsCJKRune(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF:
		return true
	case r >= 0x3400 && r <= 0x4DBF:
		return true
	case r >= 0xF900 && r <= 0xFAFF:
		return true
	case r >= 0x20000 && r <= 0x2A6DF:
		return true
	case r >= 0x2A700 && r <= 0x2B73F:
		return true
	case r >= 0x2B740 && r <= 0x2B81F:
		return true
	}
	return false
}
