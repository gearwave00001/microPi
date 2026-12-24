package chatrecallext

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// SearchHit is one ranked match returned by chat_search.
type SearchHit struct {
	Entry   RecallEntry
	Snippet string
	Score   int
	AllHit  bool
}

// SearchResult holds the ranked hits and metadata for a chat_search call.
type SearchResult struct {
	Query        string
	Role         string
	TotalMatched int
	UsedFallback bool
	Hits         []SearchHit
}

func parseRoleFilter(role string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(role))
	switch r {
	case "", "all":
		return "all", nil
	case "user", "assistant", "tool":
		return r, nil
	default:
		return "", fmt.Errorf("invalid role filter %q (expected all, user, assistant, or tool)", role)
	}
}

func matchesRole(filter string, r RecallRole) bool {
	switch filter {
	case "all":
		return true
	case "user":
		return r == RoleUser
	case "assistant":
		return r == RoleAssistant
	case "tool":
		return r == RoleTool
	default:
		return false
	}
}

// tokenizeQuery splits query into lowercased, deduplicated alphanumeric tokens.
func tokenizeQuery(query string) []string {
	var tokens []string
	seen := make(map[string]struct{})
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if _, exists := seen[tok]; !exists {
			seen[tok] = struct{}{}
			tokens = append(tokens, tok)
		}
	}
	for _, r := range strings.ToLower(query) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

// searchRecallRecord searches the derived Recall Record with AND-priority and
// OR-fallback only when zero AND hits exist (matching ChatRecall.searchHits).
func searchRecallRecord(record []RecallEntry, query, role string, requestedLimit int) (SearchResult, error) {
	trimmedQuery := strings.TrimSpace(query)
	if trimmedQuery == "" {
		return SearchResult{}, fmt.Errorf("query must not be empty")
	}
	roleFilter, err := parseRoleFilter(role)
	if err != nil {
		return SearchResult{}, err
	}
	tokens := tokenizeQuery(trimmedQuery)
	if len(tokens) == 0 {
		return SearchResult{}, fmt.Errorf("query must contain at least one searchable term")
	}

	limit := int(clampSearchLimitU32(clampIntToUint32(requestedLimit)))
	lowerPhrase := strings.ToLower(trimmedQuery)

	var andHits []SearchHit
	var orHits []SearchHit

	for _, entry := range record {
		if !matchesRole(roleFilter, entry.Role) {
			continue
		}
		lowerText := strings.ToLower(entry.Text)
		matchedTokens := 0
		totalOccurrences := 0
		firstMatchByte := -1

		for _, tok := range tokens {
			idx := strings.Index(lowerText, tok)
			if idx >= 0 {
				matchedTokens++
				if firstMatchByte < 0 || idx < firstMatchByte {
					firstMatchByte = idx
				}
				totalOccurrences += strings.Count(lowerText, tok)
			}
		}
		if matchedTokens == 0 {
			continue
		}

		phraseIdx := -1
		if len(tokens) > 1 {
			phraseIdx = strings.Index(lowerText, lowerPhrase)
		}
		score := matchedTokens*100 + min(totalOccurrences, 20)*5
		if phraseIdx >= 0 {
			score += 500
			firstMatchByte = phraseIdx
		}
		if entry.Role == RoleUser || entry.Role == RoleAssistant {
			score += 10
		}

		hit := SearchHit{
			Entry:   entry,
			Snippet: extractCenteredSnippet(entry.Text, firstMatchByte, snippetMaxRunes),
			Score:   score,
			AllHit:  matchedTokens == len(tokens),
		}
		if hit.AllHit {
			andHits = append(andHits, hit)
		} else {
			orHits = append(orHits, hit)
		}
	}

	sortHits := func(hits []SearchHit) {
		slices.SortStableFunc(hits, func(a, b SearchHit) int {
			if a.Score != b.Score {
				if a.Score > b.Score {
					return -1
				}
				return 1
			}
			// Prefer more recent turns on tie.
			if a.Entry.Turn > b.Entry.Turn {
				return -1
			}
			if a.Entry.Turn < b.Entry.Turn {
				return 1
			}
			return 0
		})
	}

	var chosen []SearchHit
	usedFallback := false
	if len(andHits) > 0 {
		sortHits(andHits)
		chosen = andHits
	} else if len(orHits) > 0 {
		sortHits(orHits)
		chosen = orHits
		usedFallback = true
	}

	totalMatched := len(chosen)
	if len(chosen) > limit {
		chosen = chosen[:limit]
	}

	return SearchResult{
		Query:        trimmedQuery,
		Role:         roleFilter,
		TotalMatched: totalMatched,
		UsedFallback: usedFallback,
		Hits:         chosen,
	}, nil
}

// extractCenteredSnippet returns a single-line snippet of at most maxRunes runes
// centered around matchByteIdx in text.
func extractCenteredSnippet(text string, matchByteIdx, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	// Collapse runs of whitespace so snippets stay compact and readable.
	clean := collapseWhitespace(text)
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}

	// Approximate rune index from original byte offset.
	matchRune := 0
	if matchByteIdx > 0 {
		if matchByteIdx > len(text) {
			matchByteIdx = len(text)
		}
		prefixClean := collapseWhitespace(text[:matchByteIdx])
		matchRune = len([]rune(prefixClean))
	}

	half := maxRunes / 2
	start := matchRune - half
	if start < 0 {
		start = 0
	}
	if start+maxRunes > len(runes) {
		start = len(runes) - maxRunes
		if start < 0 {
			start = 0
		}
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
	}

	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	b.WriteString(string(runes[start:end]))
	if end < len(runes) {
		b.WriteString("…")
	}
	return b.String()
}

func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace && b.Len() > 0 {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func formatSearchResult(res SearchResult) string {
	if len(res.Hits) == 0 {
		return fmt.Sprintf("No matches in this chat for %q (role=%s).", res.Query, res.Role)
	}
	var b strings.Builder
	modeNote := ""
	if res.UsedFallback {
		modeNote = " (partial-term fallback)"
	}
	fmt.Fprintf(&b, "Found %d match(es) in this chat for %q (showing %d, role=%s)%s:\n",
		res.TotalMatched, res.Query, len(res.Hits), res.Role, modeNote)
	for i, hit := range res.Hits {
		badge := ""
		if hit.Entry.IsCompacted {
			badge = " [compacted]"
		}
		ts := shortTimestamp(hit.Entry.Timestamp)
		if ts != "" {
			ts = " " + ts
		}
		fmt.Fprintf(&b, "%d. id=%s turn=#%d role=%s%s%s\n   %s\n",
			i+1, hit.Entry.ID, hit.Entry.Turn, hit.Entry.Role, badge, ts, hit.Snippet)
	}
	b.WriteString("\nUse chat_read(id=\"...\") to read a full message with its neighboring turns.")
	return b.String()
}

func shortTimestamp(ts string) string {
	if len(ts) >= 16 {
		return ts[:16]
	}
	return ts
}
