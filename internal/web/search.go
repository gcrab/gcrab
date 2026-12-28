package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxQueryBytes bounds a search query: long enough for any real search, short
// enough to show an operator in full and to be a poor channel for carrying
// data out.
const MaxQueryBytes = 400

// MaxResults is the most results one search returns.
const MaxResults = 10

// SearchResult is one hit. Every field is third-party text.
type SearchResult struct {
	Title   string
	URL     string
	Snippet string
}

// SearchOptions configures a Searcher.
type SearchOptions struct {
	// Provider is "brave" (Brave Search API, needs APIKey) or "searxng" (a
	// SearXNG instance the operator runs, needs BaseURL, no key).
	Provider string
	APIKey   string
	// BaseURL overrides the provider's endpoint. Required for searxng.
	BaseURL string
	Timeout time.Duration
}

// Searcher runs web searches against one operator-configured provider.
//
// The endpoint comes from the operator's config, not from the model, so it is
// not subject to the dial guard: a SearXNG instance on 127.0.0.1 is the
// normal way to run one. Only the query is model-supplied.
type Searcher struct {
	provider string
	key      string
	base     *url.URL
	client   *http.Client
}

const braveEndpoint = "https://api.search.brave.com"

// NewSearcher validates the options and builds a Searcher.
func NewSearcher(o SearchOptions) (*Searcher, error) {
	s := &Searcher{provider: strings.ToLower(strings.TrimSpace(o.Provider)), key: o.APIKey}
	base := strings.TrimSpace(o.BaseURL)
	switch s.provider {
	case "brave":
		if s.key == "" {
			return nil, errors.New("web.search.provider is brave but no API key is set (web.search.api_key or GCRAB_BRAVE_API_KEY)")
		}
		if base == "" {
			base = braveEndpoint
		}
	case "searxng":
		if base == "" {
			return nil, errors.New("web.search.provider is searxng but web.search.base_url is not set")
		}
	default:
		return nil, fmt.Errorf("web.search.provider must be brave or searxng, got %q", o.Provider)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("web.search.base_url %q is not an http(s) URL", base)
	}
	s.base = u
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	s.client = &http.Client{
		Timeout: o.Timeout,
		// Never follow a redirect. The API key travels in a request header,
		// and net/http only strips Authorization and Cookie when a redirect
		// leaves the original host — a custom header such as
		// X-Subscription-Token would be forwarded to wherever the redirect
		// points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return s, nil
}

// Provider names the configured provider.
func (s *Searcher) Provider() string { return s.provider }

// Search returns up to count results for query.
func (s *Searcher) Search(ctx context.Context, query string, count int) ([]SearchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("empty query")
	}
	if len(query) > MaxQueryBytes {
		return nil, fmt.Errorf("query is %d bytes, over the %d-byte limit", len(query), MaxQueryBytes)
	}
	if count <= 0 {
		count = 5
	}
	if count > MaxResults {
		count = MaxResults
	}

	u := *s.base
	q := url.Values{}
	q.Set("q", query)
	switch s.provider {
	case "brave":
		u.Path = strings.TrimSuffix(u.Path, "/") + "/res/v1/web/search"
		q.Set("count", strconv.Itoa(count))
	case "searxng":
		u.Path = strings.TrimSuffix(u.Path, "/") + "/search"
		q.Set("format", "json")
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("could not build the search request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", defaultUA)
	if s.provider == "brave" {
		req.Header.Set("X-Subscription-Token", s.key)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		// The model gets a fixed sentence. The detail (which names the
		// operator's endpoint and resolver) is for the event log only.
		return nil, &Error{Public: "the search request failed", Detail: scrubURLError(err).Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The body is not echoed: an error page is third-party text, and some
		// providers repeat the request, key included, in theirs.
		return nil, &Error{Public: fmt.Sprintf("the search provider answered HTTP %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &Error{Public: "reading the search response failed", Detail: err.Error()}
	}

	var out []SearchResult
	switch s.provider {
	case "brave":
		var r struct {
			Web struct {
				Results []struct {
					Title       string `json:"title"`
					URL         string `json:"url"`
					Description string `json:"description"`
				} `json:"results"`
			} `json:"web"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, &Error{Public: "the search response was not the expected JSON"}
		}
		for _, x := range r.Web.Results {
			out = append(out, SearchResult{Title: x.Title, URL: x.URL, Snippet: x.Description})
		}
	case "searxng":
		var r struct {
			Results []struct {
				Title   string `json:"title"`
				URL     string `json:"url"`
				Content string `json:"content"`
			} `json:"results"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, &Error{Public: "the search response was not the expected JSON",
				Detail: "is format=json enabled in SearXNG's settings?"}
		}
		for _, x := range r.Results {
			out = append(out, SearchResult{Title: x.Title, URL: x.URL, Snippet: x.Content})
		}
	}

	clean := out[:0]
	for _, r := range out {
		r.URL = cleanResultURL(r.URL)
		if r.URL == "" {
			continue // a result an agent could not fetch is noise
		}
		r.Title = clip(plain(r.Title), 160)
		r.Snippet = clip(plain(r.Snippet), 320)
		clean = append(clean, r)
		if len(clean) == count {
			break
		}
	}
	return clean, nil
}

// plain strips markup (providers bold the matched words) and hidden
// characters from a title or snippet and puts it on one line.
func plain(s string) string {
	// No fallback to the raw string when extraction comes back empty: empty
	// means everything in it was markup or hidden, and that is the answer.
	_, text := ExtractText(s, nil)
	return strings.Join(strings.Fields(Sanitize(text)), " ")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 { // do not split a rune
		cut--
	}
	return s[:cut] + "…"
}

// cleanResultURL keeps only http(s) URLs of a sane length, on one line.
func cleanResultURL(raw string) string {
	raw = strings.TrimSpace(Sanitize(raw))
	if raw == "" || len(raw) > 500 || strings.ContainsAny(raw, " \t\n") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

// FormatResults renders results as a numbered list.
func FormatResults(rs []SearchResult) string {
	if len(rs) == 0 {
		return "No results."
	}
	var b strings.Builder
	for i, r := range rs {
		if i > 0 {
			b.WriteString("\n")
		}
		title := r.Title
		if title == "" {
			title = "(no title)"
		}
		fmt.Fprintf(&b, "%d. %s\n   %s\n", i+1, title, r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", r.Snippet)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
