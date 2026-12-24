package websearchext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/MichaelKinsy/PiG/internal/codingagent"
	"golang.org/x/net/html"
)

const (
	// FetchToolName is the registered agent tool name for SSRF-hardened URL fetching + snippet extraction.
	FetchToolName = "web_fetch"
	// DisableEnvVar opts out of zero-config web search when set to "0", "false", or "off".
	DisableEnvVar = "MICROPI_WEB_SEARCH"

	defaultFetchMaxChars = 6000
	maxFetchCharsLimit   = 24000
	minFetchCharsLimit   = 400
)

var fetchToolParamsSchema = json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","maxLength":2048,"description":"Public http(s) URL to fetch."},"query":{"type":"string","maxLength":512,"description":"Optional focus query; when provided, extracts only the most relevant passages instead of the entire page (Hydra-style snippet extraction)."},"max_chars":{"type":"integer","minimum":400,"maximum":24000,"description":"Maximum characters to return (default 6000)."}},"required":["url"],"additionalProperties":false}`)

// IsDisabled reports whether MICROPI_WEB_SEARCH explicitly disables web search.
func IsDisabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(DisableEnvVar)))
	if v == "0" || v == "false" || v == "off" {
		return true
	}
	if v == "1" || v == "true" || v == "on" {
		return false
	}
	agentDir, err := codingagent.ResolveAgentDir()
	if err != nil || agentDir == "" {
		agentDir = codingagent.DefaultAgentDir()
	}
	if raw, err := os.ReadFile(filepath.Join(agentDir, "settings.json")); err == nil {
		var cfg struct {
			WebSearch struct {
				Enabled *bool `json:"enabled"`
			} `json:"webSearch"`
		}
		if json.Unmarshal(raw, &cfg) == nil && cfg.WebSearch.Enabled != nil && !*cfg.WebSearch.Enabled {
			return true
		}
	}
	return false
}

// ActiveBackendName returns a human-readable label of the search backend that will be used.
func (c *Client) ActiveBackendName() string {
	if c.endpoint != "" {
		return "SearXNG"
	}
	if strings.TrimSpace(os.Getenv("BRAVE_API_KEY")) != "" {
		return "Brave Search"
	}
	if strings.TrimSpace(os.Getenv("TAVILY_API_KEY")) != "" {
		return "Tavily"
	}
	if strings.TrimSpace(os.Getenv("PERPLEXITY_API_KEY")) != "" {
		return "Perplexity Search"
	}
	return "DuckDuckGo (zero-config)"
}

// searchAuto dispatches to SearXNG if configured, else optional API keys (Brave,
// Tavily, Perplexity), else zero-config DuckDuckGo HTML with Wikipedia fallback.
func (c *Client) searchAuto(ctx context.Context, query string) ([]WebHit, error) {
	if c.endpoint != "" {
		return c.searchSearXNG(ctx, query)
	}
	backend := c.ActiveBackendName()
	cacheKey := backend + "\x00" + strings.ToLower(collapseClip(query, maxQueryRunes))
	if cached, ok := c.getCachedSearch(cacheKey); ok {
		return cached, nil
	}

	var hits []WebHit
	var err error
	usedWiki := false
	switch {
	case strings.TrimSpace(os.Getenv("BRAVE_API_KEY")) != "":
		hits, err = c.searchBrave(ctx, query, strings.TrimSpace(os.Getenv("BRAVE_API_KEY")))
	case strings.TrimSpace(os.Getenv("TAVILY_API_KEY")) != "":
		hits, err = c.searchTavily(ctx, query, strings.TrimSpace(os.Getenv("TAVILY_API_KEY")))
	case strings.TrimSpace(os.Getenv("PERPLEXITY_API_KEY")) != "":
		hits, err = c.searchPerplexity(ctx, query, strings.TrimSpace(os.Getenv("PERPLEXITY_API_KEY")))
	default:
		hits, err = c.searchDuckDuckGo(ctx, query)
		if err != nil || len(hits) == 0 {
			wikiHits, wikiErr := c.searchWikipedia(ctx, query)
			if wikiErr == nil && len(wikiHits) > 0 {
				hits, err = wikiHits, nil
				usedWiki = true
			} else if err == nil && wikiErr != nil {
				err = wikiErr
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if usedWiki {
		hits = normalizeHitsByURL(hits)
	} else {
		hits = normalizeHits(hits)
	}
	if len(hits) > 0 {
		c.putCachedSearch(cacheKey, hits)
	}
	return slices.Clone(hits), nil
}

func normalizeHits(raw []WebHit) []WebHit {
	return normalizeHitsWithDedup(raw, true)
}

func normalizeHitsByURL(raw []WebHit) []WebHit {
	return normalizeHitsWithDedup(raw, false)
}

func normalizeHitsWithDedup(raw []WebHit, dedupByHost bool) []WebHit {
	hits := make([]WebHit, 0, min(len(raw), maxHits))
	seen := make(map[string]struct{}, maxHits)
	for _, h := range raw {
		if len(h.URL) > maxURLBytes {
			continue
		}
		v, e := url.Parse(h.URL)
		if e != nil || !webURL(v) {
			continue
		}
		v.Fragment = ""
		var key string
		if dedupByHost {
			key = strings.ToLower(v.Hostname())
		} else {
			canon := *v
			canon.Scheme = strings.ToLower(canon.Scheme)
			canon.Host = strings.ToLower(canon.Host)
			key = canon.String()
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		hits = append(hits, WebHit{
			Title:   collapseClip(h.Title, maxTitleRunes),
			URL:     v.String(),
			Content: collapseClip(h.Content, maxSnippetRunes),
		})
		if len(hits) == maxHits {
			break
		}
	}
	return hits
}

// searchDuckDuckGo queries DuckDuckGo's lightweight HTML endpoint (zero-config,
// no API key or local server required) and parses result links & snippets.
func (c *Client) searchDuckDuckGo(ctx context.Context, query string) ([]WebHit, error) {
	ctx, cancel := context.WithTimeout(ctx, searchAPITimeout)
	defer cancel()
	u := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:132.0) Gecko/20100101 Firefox/132.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	res, err := c.fetchPublicHTTP().Do(req)
	if err != nil {
		return nil, fmt.Errorf("duckduckgo search failed: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted {
		return nil, fmt.Errorf("duckduckgo HTTP %d", res.StatusCode)
	}
	return parseDuckDuckGoHTML(io.LimitReader(res.Body, maxSearchBodyBytes))
}

func parseDuckDuckGoHTML(r io.Reader) ([]WebHit, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}
	var hits []WebHit
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "result") {
			var hit WebHit
			var scan func(*html.Node)
			scan = func(c *html.Node) {
				if c.Type == html.ElementNode {
					if c.Data == "a" && hasClass(c, "result__a") {
						hit.Title = nodeText(c)
						hit.URL = unwrapDDGURL(attrVal(c, "href"))
					} else if hasClass(c, "result__snippet") {
						hit.Content = nodeText(c)
					}
				}
				for ch := c.FirstChild; ch != nil; ch = ch.NextSibling {
					scan(ch)
				}
			}
			scan(n)
			if hit.URL != "" && hit.Title != "" {
				hits = append(hits, hit)
			}
			return
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(doc)
	return hits, nil
}

func unwrapDDGURL(href string) string {
	href = strings.TrimSpace(href)
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	parsed, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if uddg := parsed.Query().Get("uddg"); uddg != "" {
		return uddg
	}
	if parsed.Scheme == "http" || parsed.Scheme == "https" {
		return parsed.String()
	}
	return ""
}

func hasClass(n *html.Node, want string) bool {
	for _, a := range n.Attr {
		if a.Key == "class" {
			for cls := range strings.FieldsSeq(a.Val) {
				if cls == want {
					return true
				}
			}
		}
	}
	return false
}

func attrVal(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(c *html.Node) {
		if c.Type == html.TextNode {
			b.WriteString(c.Data)
		}
		for ch := c.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	walk(n)
	return strings.TrimSpace(b.String())
}

// searchWikipedia provides a reliable zero-config knowledge fallback when DDG is rate-limited.
func (c *Client) searchWikipedia(ctx context.Context, query string) ([]WebHit, error) {
	ctx, cancel := context.WithTimeout(ctx, searchAPITimeout)
	defer cancel()
	u := "https://en.wikipedia.org/w/api.php?action=query&list=search&format=json&srlimit=6&srsearch=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "microPi/1.0 (https://github.com/Code000-211/microPi)")
	res, err := c.fetchPublicHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wikipedia HTTP %d", res.StatusCode)
	}
	var payload struct {
		Query struct {
			Search []struct {
				Title   string `json:"title"`
				Snippet string `json:"snippet"`
			} `json:"search"`
		} `json:"query"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxSearchBodyBytes)).Decode(&payload); err != nil {
		return nil, err
	}
	hits := make([]WebHit, 0, len(payload.Query.Search))
	for _, item := range payload.Query.Search {
		slug := strings.ReplaceAll(item.Title, " ", "_")
		snippet := extractHTMLText(strings.NewReader(item.Snippet), maxSnippetRunes)
		hits = append(hits, WebHit{
			Title:   item.Title + " — Wikipedia",
			URL:     "https://en.wikipedia.org/wiki/" + url.PathEscape(slug),
			Content: snippet,
		})
	}
	return hits, nil
}

func (c *Client) searchAPIHTTP() *http.Client {
	if c.apiHTTP != nil {
		return c.apiHTTP
	}
	return defaultSearchAPIHTTP
}

func (c *Client) searchBrave(ctx context.Context, query, apiKey string) ([]WebHit, error) {
	ctx, cancel := context.WithTimeout(ctx, searchAPITimeout)
	defer cancel()
	u := "https://api.search.brave.com/res/v1/web/search?count=6&q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Subscription-Token", apiKey)
	req.Header.Set("Accept", "application/json")
	res, err := c.searchAPIHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Brave Search HTTP %d", res.StatusCode)
	}
	var data struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxSearchBodyBytes)).Decode(&data); err != nil {
		return nil, err
	}
	hits := make([]WebHit, 0, len(data.Web.Results))
	for _, r := range data.Web.Results {
		hits = append(hits, WebHit{Title: r.Title, URL: r.URL, Content: r.Description})
	}
	return hits, nil
}

func (c *Client) searchTavily(ctx context.Context, query, apiKey string) ([]WebHit, error) {
	ctx, cancel := context.WithTimeout(ctx, searchAPITimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"query": query, "max_results": maxHits})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.searchAPIHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Tavily HTTP %d", res.StatusCode)
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxSearchBodyBytes)).Decode(&data); err != nil {
		return nil, err
	}
	hits := make([]WebHit, 0, len(data.Results))
	for _, r := range data.Results {
		hits = append(hits, WebHit{Title: r.Title, URL: r.URL, Content: r.Content})
	}
	return hits, nil
}

func (c *Client) searchPerplexity(ctx context.Context, query, apiKey string) ([]WebHit, error) {
	ctx, cancel := context.WithTimeout(ctx, searchAPITimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"query": query, "max_results": maxHits})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.perplexity.ai/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.searchAPIHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Perplexity Search HTTP %d", res.StatusCode)
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxSearchBodyBytes)).Decode(&data); err != nil {
		return nil, err
	}
	hits := make([]WebHit, 0, len(data.Results))
	for _, r := range data.Results {
		hits = append(hits, WebHit{Title: r.Title, URL: r.URL, Content: r.Snippet})
	}
	return hits, nil
}

func clampFetchMaxCharsU32(requested, defaultVal, minVal, maxVal uint32) uint32 {
	if requested == 0 {
		if defaultVal < minVal {
			if minVal > maxVal {
				return maxVal
			}
			return minVal
		}
		if defaultVal > maxVal {
			return maxVal
		}
		return defaultVal
	}
	if requested < minVal {
		if minVal > maxVal {
			return maxVal
		}
		return minVal
	}
	if requested > maxVal {
		return maxVal
	}
	return requested
}

// ExecuteFetch implements the `web_fetch` tool: SSRF-hardened URL fetch with
// optional Hydra-style query-focused passage extraction.
func (c *Client) ExecuteFetch(ctx context.Context, raw json.RawMessage) (extension.AgentToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchHTTPTimeout)
	defer cancel()

	var zero extension.AgentToolResult
	var in struct {
		URL      string `json:"url"`
		Query    string `json:"query"`
		MaxChars int    `json:"max_chars"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return zero, errors.New("expected valid JSON with url")
	}
	rawURL := strings.TrimSpace(in.URL)
	if rawURL == "" || len(rawURL) > maxURLBytes {
		return zero, errors.New("expected public http(s) url")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || !webURL(parsed) {
		return zero, errors.New("url must be a public http(s) address on port 80/443")
	}
	var reqChars uint32
	if in.MaxChars > 0 {
		if in.MaxChars > maxFetchCharsLimit {
			reqChars = maxFetchCharsLimit
		} else {
			reqChars = uint32(in.MaxChars)
		}
	}
	maxChars := int(clampFetchMaxCharsU32(reqChars, defaultFetchMaxChars, minFetchCharsLimit, maxFetchCharsLimit))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return zero, err
	}
	req.Header.Set("User-Agent", "microPi/1.0")
	req.Header.Set("Accept", "text/html,text/plain,application/json;q=0.9")

	res, err := c.fetchPublicHTTP().Do(req)
	if err != nil {
		return zero, fmt.Errorf("fetch failed: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("fetch HTTP %d for %s", res.StatusCode, parsed.String())
	}

	typ, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	body := io.LimitReader(res.Body, maxPageBodyBytes)
	var fullText string
	switch typ {
	case "text/plain", "application/json", "text/markdown":
		b, err := io.ReadAll(body)
		if err != nil {
			return zero, err
		}
		fullText = string(b)
	case "text/html", "":
		fullText, err = extractHTMLParagraphs(body)
		if err != nil {
			return zero, fmt.Errorf("fetch read failed: %w", err)
		}
	default:
		return zero, fmt.Errorf("unsupported content type %q", typ)
	}
	if err := ctx.Err(); err != nil {
		return zero, fmt.Errorf("fetch failed: %w", err)
	}

	query := strings.TrimSpace(in.Query)
	content := fullText
	truncated := false
	if query != "" {
		content, truncated = extractRelevantPassages(fullText, query, maxChars)
	} else if utf8.RuneCountInString(content) > maxChars {
		content = clipRunes(content, maxChars)
		truncated = true
	}

	out := map[string]any{
		"url":       parsed.String(),
		"truncated": truncated,
		"content":   content,
	}
	if query != "" {
		out["query"] = query
	}
	b, err := json.Marshal(out)
	if err != nil {
		return zero, err
	}
	return extension.AgentToolResult{
		Content: []ai.ToolResultMessageContent{ai.TextContent{Text: string(b)}},
	}, nil
}

// extractHTMLParagraphs extracts readable text preserving paragraph boundaries
// (dropping head/script/style/nav/header/footer/noscript/svg/aside/iframe noise).
func extractHTMLParagraphs(r io.Reader) (string, error) {
	z := html.NewTokenizer(r)
	var paras []string
	var cur strings.Builder
	var (
		skipTag   string
		skipDepth int
	)
	flush := func() {
		s := strings.Join(strings.Fields(cur.String()), " ")
		cur.Reset()
		if s != "" {
			paras = append(paras, s)
		}
	}
	isBlock := func(tag string) bool {
		switch tag {
		case "p", "div", "li", "tr", "td", "th", "h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "blockquote", "pre", "br":
			return true
		}
		return false
	}
	isSkip := func(tag string) bool {
		switch tag {
		case "head", "script", "style", "noscript", "nav", "header", "footer", "svg", "aside", "iframe":
			return true
		}
		return false
	}
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				return "", err
			}
			flush()
			return strings.Join(paras, "\n\n"), nil
		case html.StartTagToken:
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			if skipDepth > 0 {
				if skipTag == "head" && tag == "body" {
					skipDepth = 0
					skipTag = ""
				} else {
					if tag == skipTag {
						skipDepth++
					}
					continue
				}
			}
			if isSkip(tag) {
				skipTag = tag
				skipDepth = 1
			} else if isBlock(tag) {
				flush()
			}
		case html.SelfClosingTagToken:
			if skipDepth > 0 {
				continue
			}
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			if isBlock(tag) {
				flush()
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			if skipDepth > 0 {
				if tag == skipTag {
					skipDepth--
					if skipDepth == 0 {
						skipTag = ""
					}
				}
				continue
			}
			if isBlock(tag) {
				flush()
			}
		case html.TextToken:
			if skipDepth == 0 {
				cur.Write(z.Text())
			}
		}
	}
}

// extractRelevantPassages scores paragraphs against query tokens and returns the
// highest-scoring passages in original document order up to maxChars.
func extractRelevantPassages(fullText, query string, maxChars int) (string, bool) {
	normalized := strings.ReplaceAll(fullText, "\r\n", "\n")
	rawParas := strings.Split(normalized, "\n\n")
	if len(rawParas) <= 1 && strings.Contains(normalized, "\n") {
		rawParas = strings.Split(normalized, "\n")
	}
	terms := tokenizeQuery(query)
	if len(rawParas) == 0 || len(terms) == 0 {
		if utf8.RuneCountInString(normalized) > maxChars {
			return clipRunes(normalized, maxChars), true
		}
		return normalized, false
	}

	type scoredPara struct {
		idx   int
		text  string
		score int
	}
	scored := make([]scoredPara, 0, len(rawParas))
	qLower := strings.ToLower(query)
	for i, p := range rawParas {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		low := strings.ToLower(p)
		score := 0
		if strings.Contains(low, qLower) {
			score += 10
		}
		matchedTerms := 0
		for _, term := range terms {
			if strings.Contains(low, term) {
				matchedTerms++
				score += 2
			}
		}
		// Favor passages matching multiple distinct query terms.
		score += matchedTerms * matchedTerms
		scored = append(scored, scoredPara{idx: i, text: p, score: score})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].idx < scored[j].idx
	})

	var picked []scoredPara
	used := 0
	clipped := false
	for _, sp := range scored {
		if sp.score == 0 && len(picked) > 0 {
			break
		}
		n := utf8.RuneCountInString(sp.text)
		if used > 0 && used+2+n > maxChars {
			continue
		}
		if used == 0 && n > maxChars {
			sp.text = clipRunes(sp.text, maxChars)
			picked = append(picked, sp)
			used = maxChars
			clipped = true
			break
		}
		if used > 0 {
			used += 2
		}
		picked = append(picked, sp)
		used += n
		if used >= maxChars {
			break
		}
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].idx < picked[j].idx })
	parts := make([]string, len(picked))
	for i, p := range picked {
		parts[i] = p.text
	}
	return strings.Join(parts, "\n\n"), clipped || len(picked) < len(scored)
}

func tokenizeQuery(q string) []string {
	var out []string
	seen := make(map[string]struct{})
	var cur strings.Builder
	flush := func() {
		w := strings.ToLower(cur.String())
		cur.Reset()
		if utf8.RuneCountInString(w) < 2 {
			return
		}
		if _, dup := seen[w]; dup {
			return
		}
		seen[w] = struct{}{}
		out = append(out, w)
	}
	for _, r := range q {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func clipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}
