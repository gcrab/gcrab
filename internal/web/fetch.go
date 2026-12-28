package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// MaxURLBytes bounds a model-supplied URL. A URL is the one thing a fetch
	// SENDS, so its length is the size of the channel a prompt-injected model
	// has for carrying data out in a query string. It is also short enough to
	// show an operator in full in an approval prompt.
	MaxURLBytes = 1024

	defaultMaxBody  = 2 << 20 // bytes read from a response, after decompression
	defaultTimeout  = 20 * time.Second
	maxRedirects    = 5
	defaultUA       = "gcrab (+https://gcrab.com)"
	maxHeaderBytes  = 64 << 10
	tlsHandshakeMax = 10 * time.Second
)

// Options configures a Fetcher. The zero value is usable.
type Options struct {
	Timeout time.Duration // whole request, redirects included; 0 = 20s
	MaxBody int64         // bytes read from the body; 0 = 2 MiB
	// AllowHosts, when non-empty, is the complete list of hosts a model may
	// fetch. DenyHosts always wins over it. An entry matches the host itself
	// and its subdomains: "example.com" covers "docs.example.com".
	AllowHosts []string
	DenyHosts  []string
}

// Fetcher retrieves pages for a model, under the guard.
type Fetcher struct {
	opts   Options
	allow  []string
	deny   []string
	client *http.Client

	// exempt lets tests reach httptest servers on loopback. Never set outside
	// _test files; there is deliberately no exported way to set it.
	exempt func(netip.AddrPort) bool
}

// Page is a fetched document reduced to text.
type Page struct {
	URL         string // final URL, after redirects
	Status      int
	ContentType string
	Title       string
	Text        string
	Truncated   bool // the body was larger than MaxBody and was cut
}

// NewFetcher builds a Fetcher.
func NewFetcher(o Options) *Fetcher {
	if o.Timeout <= 0 {
		o.Timeout = defaultTimeout
	}
	if o.MaxBody <= 0 {
		o.MaxBody = defaultMaxBody
	}
	f := &Fetcher{opts: o, allow: NormalizeHosts(o.AllowHosts), deny: NormalizeHosts(o.DenyHosts)}
	f.client = f.newClient()
	return f
}

func (f *Fetcher) newClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		// The guard. Reads f.exempt at dial time so a test can set it after
		// construction.
		Control: func(network, address string, c syscall.RawConn) error {
			return dialControl(f.exempt)(network, address, c)
		},
	}
	tr := &http.Transport{
		// No proxy, ever. A proxy from the environment would make the request
		// from somewhere else, and the address the guard checked would be the
		// proxy's, not the destination's.
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSHandshakeTimeout:    tlsHandshakeMax,
		ResponseHeaderTimeout:  f.opts.Timeout,
		MaxResponseHeaderBytes: maxHeaderBytes,
		// One request per connection: no pooled connection to a host that was
		// public when it was dialed is reused after the answer could change.
		DisableKeepAlives: true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   f.opts.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errTooManyRedirects
			}
			// Every hop is a new model-reachable URL and gets the same checks
			// as the first. The dial guard covers the address; this covers the
			// scheme, the port and the operator's host rules.
			if err := f.CheckURL(req.URL.String()); err != nil {
				var be *BlockedError
				if errors.As(err, &be) || errors.Is(err, ErrHostNotAllowed) {
					return err // keep its type: the caller tells these apart
				}
				return fmt.Errorf("%w: %v", errRedirectRefused, err)
			}
			return nil
		},
	}
}

// NormalizeHosts lowercases host rules and strips the decoration people add
// ("*.example.com", "https://example.com/", a trailing dot).
func NormalizeHosts(in []string) []string {
	var out []string
	for _, h := range in {
		if n := NormalizeHost(h); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// NormalizeHost normalizes one host rule, returning "" for an entry that
// names no host. Config validation rejects such entries: a rule that silently
// matches nothing would turn an allowlist the operator wrote into "any host".
func NormalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+3:]
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	h = strings.TrimPrefix(h, "*.")
	h = strings.Trim(h, ".")
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	// "[2606:4700::1111]" is how an IPv6 host is written in a URL; the rule
	// is compared against the bare address.
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if !validHostname(h) {
		return ""
	}
	return h
}

func hostMatches(host string, rules []string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, r := range rules {
		if host == r || strings.HasSuffix(host, "."+r) {
			return true
		}
	}
	return false
}

// ErrHostNotAllowed is returned for a host the operator's rules exclude.
var ErrHostNotAllowed = errors.New("host is not allowed by operator policy")

// Error is a failure that happened after a request left for the network.
//
// By then the wording of the failure may be the remote server's: net/http
// quotes a malformed Location header in its error, a Content-Type header is
// whatever the server sent, a DNS error names the resolver. None of that
// belongs in front of the model unframed. So Public is a fixed sentence gcrab
// wrote, and it is all the model sees; Detail is the underlying error, for
// the operator's event log only.
type Error struct {
	Public string
	Detail string
}

func (e *Error) Error() string { return e.Public }

// validHostname reports whether host is a plain DNS name or an IP literal.
//
// The raw URL is already ASCII, but url.Parse percent-DECODES the host, so
// "http://%EF%BD%85vil.com/" arrives here as a full-width "ｅvil.com" that
// matches no host rule and that net/http would then map to "evil.com" before
// dialing. Anything outside the hostname alphabet is refused, so the host the
// rules were applied to, the host an operator approved, and the host that is
// dialed are the same string.
func validHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_':
		default:
			return false
		}
	}
	return true
}

// CheckURL validates a model-supplied URL without touching the network: the
// checks that can be made before anyone is asked to approve it.
//
// It does not resolve the hostname. Whether the host resolves to a public
// address is decided when the connection is made, by the dial guard.
func (f *Fetcher) CheckURL(raw string) error {
	if raw == "" {
		return errors.New("empty URL")
	}
	if len(raw) > MaxURLBytes {
		return fmt.Errorf("URL is %d bytes, over the %d-byte limit", len(raw), MaxURLBytes)
	}
	// ASCII only. An internationalised hostname can be made to look like a
	// different one in an approval prompt; requiring the punycode form means
	// what the operator reads is what gets dialed.
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return errors.New("URL must be printable ASCII with no spaces (use punycode and percent-encoding)")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("URL does not parse")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("only http and https URLs can be fetched")
	}
	if u.User != nil {
		// user:pass@host both leaks a credential and disguises the real host.
		return errors.New("URLs with a username or password are refused")
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("URL has no host")
	}
	if !validHostname(host) {
		return errors.New("the host must be a plain hostname (letters, digits, dots, hyphens) or an IP address")
	}
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		if f.exempt == nil {
			return errors.New("only ports 80 and 443 can be fetched")
		}
	}
	if hostMatches(host, f.deny) {
		return ErrHostNotAllowed
	}
	if len(f.allow) > 0 && !hostMatches(host, f.allow) {
		return ErrHostNotAllowed
	}
	// An IP literal can be refused now, with a clearer message than a failed
	// dial. Hostnames are checked at connect time.
	if addr, err := netip.ParseAddr(host); err == nil {
		exempt := f.exempt != nil && f.exempt(netip.AddrPortFrom(addr, 0))
		if why := BlockedReason(addr); why != "" && !exempt {
			return &BlockedError{Addr: addr.String(), Why: why}
		}
	}
	return nil
}

// Fetch retrieves raw and returns it as text.
//
// The body is bounded as it is read, so a huge (or compressed-to-tiny)
// response costs at most MaxBody of memory. Only text is returned: HTML is
// reduced with ExtractText, other text types pass through, and anything else
// (PDFs, images, archives) is refused rather than dumped into a prompt.
func (f *Fetcher) Fetch(ctx context.Context, raw string) (Page, error) {
	if err := f.CheckURL(raw); err != nil {
		return Page{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return Page{}, errors.New("URL does not parse")
	}
	req.Header.Set("User-Agent", defaultUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain;q=0.9,application/json;q=0.8,*/*;q=0.5")

	resp, err := f.client.Do(req)
	if err != nil {
		return Page{}, classifyDoError(err)
	}
	defer resp.Body.Close()

	p := Page{URL: resp.Request.URL.String(), Status: resp.StatusCode}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return p, &Error{Public: fmt.Sprintf("the server answered HTTP %d", resp.StatusCode)}
	}

	ct, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	ct = strings.ToLower(ct)
	p.ContentType = ct
	kind := classify(ct)
	if kind == kindOther {
		return p, &Error{Public: "the response is not a text format; only HTML and plain-text formats can be read",
			Detail: "content type " + ct}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, f.opts.MaxBody+1))
	if err != nil && len(body) == 0 {
		return p, &Error{Public: "reading the response failed", Detail: scrubURLError(err).Error()}
	}
	if int64(len(body)) > f.opts.MaxBody {
		body = body[:f.opts.MaxBody]
		p.Truncated = true
	}
	doc, ok := decode(body, params["charset"])
	if !ok {
		// NUL bytes mean this is not text in any encoding gcrab reads. It must
		// not go to the tokenizer: NULs between the characters of a tag hide
		// the tag from it, and stripping them afterwards would hand the model
		// the page's raw source, comments and hidden elements included.
		return p, &Error{Public: "the response is not readable text (binary data or an unsupported encoding)"}
	}

	switch kind {
	case kindHTML:
		title, text, err := safeExtract(doc, resp.Request.URL)
		if err != nil {
			return p, err
		}
		p.Title, p.Text = title, text
	default:
		p.Text = doc
	}
	p.Title = Sanitize(p.Title)
	p.Text = Sanitize(p.Text)
	return p, nil
}

// safeExtract runs ExtractText and turns a panic into an error.
//
// ExtractText parses pages written by people who may want it to fail. It is
// fuzzed and has no known panics, but the consequence of one — a web page
// taking down the agent mid-turn, with a tool call logged and no result — is
// bad enough to pay for a second line of defence.
func safeExtract(doc string, base *url.URL) (title, text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			title, text = "", ""
			err = &Error{Public: "the page could not be parsed", Detail: fmt.Sprint("panic in ExtractText: ", r)}
		}
	}()
	title, text = ExtractText(doc, base)
	return title, text, nil
}

// classifyDoError maps a failed request to an error whose model-facing text
// gcrab wrote. See Error for why.
func classifyDoError(err error) error {
	var be *BlockedError
	if errors.As(err, &be) {
		return be
	}
	if errors.Is(err, ErrHostNotAllowed) {
		return ErrHostNotAllowed
	}
	detail := scrubURLError(err).Error()
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return &Error{Public: "the request timed out", Detail: detail}
	case errors.Is(err, context.Canceled):
		return &Error{Public: "the request was cancelled", Detail: detail}
	case errors.Is(err, errTooManyRedirects):
		return &Error{Public: fmt.Sprintf("stopped after %d redirects", maxRedirects), Detail: detail}
	case errors.Is(err, errRedirectRefused):
		return &Error{Public: "a redirect pointed somewhere that cannot be fetched", Detail: detail}
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return &Error{Public: "the host name could not be resolved", Detail: detail}
	}
	return &Error{Public: "the request failed (could not connect, or the server's answer was not valid HTTP)", Detail: detail}
}

var (
	errTooManyRedirects = errors.New("too many redirects")
	errRedirectRefused  = errors.New("redirect refused")
)

const (
	kindOther = iota
	kindHTML
	kindText
)

func classify(ct string) int {
	switch {
	case ct == "text/html", ct == "application/xhtml+xml":
		return kindHTML
	case ct == "": // no header: treat as HTML and let extraction cope
		return kindHTML
	case strings.HasPrefix(ct, "text/"),
		ct == "application/json", strings.HasSuffix(ct, "+json"),
		ct == "application/xml", strings.HasSuffix(ct, "+xml"),
		ct == "application/yaml", ct == "application/x-yaml",
		ct == "application/javascript", ct == "application/x-ndjson":
		return kindText
	}
	return kindOther
}

// decode returns the body as UTF-8, and false if it is not text gcrab can read.
//
// UTF-16 (by byte-order mark or declared charset) and Latin-1/Windows-1252
// are converted: they are the other encodings common enough to matter and
// simple enough to do with the standard library. Anything else is read as
// UTF-8, with invalid bytes replaced later by Sanitize.
//
// A result containing NUL is refused. Real text has none, and a page that is
// UTF-16 without saying so would otherwise reach the tokenizer as ASCII with
// a NUL after every character, where no tag is recognised as a tag.
func decode(body []byte, charset string) (string, bool) {
	cs := strings.ToLower(strings.TrimSpace(charset))
	var out string
	switch {
	case len(body) >= 2 && body[0] == 0xFF && body[1] == 0xFE:
		out = decodeUTF16(body[2:], false)
	case len(body) >= 2 && body[0] == 0xFE && body[1] == 0xFF:
		out = decodeUTF16(body[2:], true)
	case cs == "utf-16le":
		out = decodeUTF16(body, false)
	case cs == "utf-16be", cs == "utf-16":
		out = decodeUTF16(body, true)
	case cs == "iso-8859-1" || cs == "latin1" || cs == "latin-1" || cs == "windows-1252" || cs == "cp1252":
		if utf8.Valid(body) {
			out = string(body) // mislabelled UTF-8 is more common than real Latin-1
			break
		}
		rs := make([]rune, len(body))
		for i, b := range body {
			rs[i] = rune(b)
		}
		out = string(rs)
	default:
		out = string(body)
	}
	if strings.IndexByte(out, 0) >= 0 {
		return "", false
	}
	return out, true
}

func decodeUTF16(b []byte, bigEndian bool) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		if bigEndian {
			u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
		} else {
			u = append(u, uint16(b[i+1])<<8|uint16(b[i]))
		}
	}
	return string(utf16.Decode(u))
}

// scrubURLError removes the URL that net/http embeds in its errors. The URL is
// already in the event log; repeating it in an error string that goes back to
// the model adds nothing, and after a redirect it is a URL the remote server
// chose.
func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
