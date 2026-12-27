package web

import (
	"html"
	"net/url"
	"strconv"
	"strings"
)

// ExtractText reduces an HTML document to readable text and returns it with
// the page title.
//
// It is a small hand-written tokenizer rather than a full HTML5 parser,
// because gcrab takes no dependencies and a parser tree is not needed to get
// text out. It errs on the side of dropping content:
//
//   - <script>, <style>, comments, <noscript>, <template>, <svg>, <iframe> and
//     similar are removed with everything inside them;
//   - elements a browser would not show — the hidden attribute (with any
//     value), aria-hidden="true", and inline styles such as display:none — are
//     removed with everything inside them. Text a human visitor cannot see is
//     the cheapest place to hide instructions for a model, so it does not
//     reach the model. This is best effort: a page can also hide text with a
//     CSS class, an external stylesheet, colour or position, which this cannot
//     see;
//   - where the page is ambiguous, it follows what a browser does and
//     otherwise drops: "<div hidden/>" does not close the div (a browser
//     ignores the slash on HTML elements), so what follows stays hidden;
//   - image alt text and title attributes are not emitted, for the same
//     reason;
//   - site navigation (<nav>, role="navigation") is removed: on most pages it
//     is several screens of menu before the content starts, and a model reads
//     a page a few kilobytes at a time;
//   - links are kept as [text](url), resolved against base, because an agent
//     reading a page needs to know where its links go.
//
// The result still has to pass through Sanitize and Frame before a model sees
// it; this function only decides which characters were page content.
func ExtractText(doc string, base *url.URL) (title, text string) {
	// Output is bounded by the input. Markup normally shrinks to text; the
	// one thing that grows is a relative link expanding to an absolute URL,
	// and a page made of nothing but links must not turn 2 MiB into 30.
	e := &extractor{s: doc, base: base, max: len(doc) + 4096}
	e.run()
	return collapseLine(html.UnescapeString(e.title)), tidy(string(e.out))
}

type extractor struct {
	s    string
	base *url.URL
	out  []byte
	max  int // stop producing output past this many bytes

	title string

	// skipTag/skipDepth: inside a removed element. Depth counts nested
	// elements of the same name so the matching end tag is the one that
	// leaves skip mode.
	skipTag   string
	skipDepth int

	preDepth int // inside <pre>: whitespace is kept

	// One pending link at a time (anchors do not nest).
	linkStart int
	linkHref  string
	inLink    bool
}

// rawText elements contain text that a browser does not parse as markup and
// does not display; their content runs to the matching end tag and is dropped
// whole. (<noscript> is in this group because gcrab's readers are compared
// with a browser that runs scripts, where its content is never shown.)
var rawText = map[string]bool{
	"script": true, "style": true, "noscript": true, "noframes": true,
	"noembed": true, "iframe": true,
}

// dropped elements are removed with their subtree.
var dropped = map[string]bool{
	"template": true, "svg": true, "math": true,
	"object": true, "canvas": true, "audio": true,
	"video": true, "select": true, "datalist": true, "dialog": true,
	"nav": true,
}

// foreign elements are the only ones where "/>" really closes a tag.
var foreign = map[string]bool{"svg": true, "math": true}

// void elements have no end tag, so they can never open a skipped subtree.
var void = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

// block elements break the line.
var block = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "header": true,
	"footer": true, "main": true, "aside": true, "ul": true,
	"ol": true, "table": true, "tr": true, "blockquote": true, "pre": true,
	"form": true, "fieldset": true, "figure": true, "figcaption": true,
	"details": true, "summary": true, "address": true, "dl": true,
	"dt": true, "dd": true, "body": true, "html": true, "head": true,
}

// spaced elements get a blank line after them; the other block elements only
// end the line. Without the distinction every nested <div> would add a blank
// line and a page would be mostly air.
var spaced = map[string]bool{
	"p": true, "ul": true, "ol": true, "table": true, "blockquote": true,
	"pre": true, "dl": true, "figure": true,
}

type tag struct {
	name      string
	end       bool
	selfClose bool
	attrs     map[string]string
}

func (e *extractor) run() {
	s := e.s
	i := 0
	for i < len(s) {
		if len(e.out) > e.max {
			return
		}
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			e.text(s[i:])
			return
		}
		e.text(s[i : i+lt])
		i += lt

		switch {
		case strings.HasPrefix(s[i:], "<!--"):
			end := strings.Index(s[i+4:], "-->")
			if end < 0 {
				return // unterminated comment: the rest of the page is a comment
			}
			i += 4 + end + 3
			continue
		case i+1 < len(s) && (s[i+1] == '!' || s[i+1] == '?'),
			// "</" followed by anything but a letter is a "bogus comment" to a
			// browser: swallowed up to the next ">", never displayed.
			i+2 < len(s) && s[i+1] == '/' && !isNameByte(s[i+2], true):
			end := strings.IndexByte(s[i:], '>')
			if end < 0 {
				return
			}
			i += end + 1
			continue
		}

		t, next, ok := parseTag(s, i)
		if !ok {
			e.text("<") // a literal "<", as in "a < b"
			i++
			continue
		}
		i = next

		// Content of <script>/<style>/<title> is not markup: jump to the end
		// tag. A trailing slash does not change that: "<script/>" opens a
		// script in a browser, so it opens one here.
		if !t.end && (rawText[t.name] || t.name == "title") {
			end := indexEndTag(s[i:], t.name)
			body := s[i:]
			if end >= 0 {
				body = s[i : i+end]
			}
			if t.name == "title" && e.skipDepth == 0 && e.title == "" {
				e.title = body
			}
			if end < 0 {
				return
			}
			i += end // the end tag itself is parsed (and ignored) next
			continue
		}
		e.handle(t)
	}
}

func (e *extractor) handle(t tag) {
	// "/>" closes a tag only on void elements (where it changes nothing) and
	// in SVG/MathML. On any other HTML element a browser ignores the slash, so
	// honouring it would let "<div hidden/>secret</div>" through.
	closesItself := t.selfClose && (foreign[t.name] || foreign[e.skipTag])

	if e.skipDepth > 0 {
		if t.name == e.skipTag {
			switch {
			case t.end:
				e.skipDepth--
			case !closesItself:
				e.skipDepth++
			}
		}
		return
	}

	if !t.end {
		if !void[t.name] && !closesItself && (dropped[t.name] || hiddenByAttrs(t.attrs) ||
			strings.EqualFold(strings.TrimSpace(t.attrs["role"]), "navigation")) {
			e.skipTag, e.skipDepth = t.name, 1
			return
		}
		switch t.name {
		case "br":
			e.nl()
		case "hr":
			e.nl()
			e.write("---")
			e.nl()
		case "li":
			e.freshLine()
			e.write("- ")
		case "td", "th":
			e.write(" ")
		case "h1", "h2", "h3", "h4", "h5", "h6":
			e.nl()
			e.nl()
			e.write(strings.Repeat("#", int(t.name[1]-'0')) + " ")
		case "pre":
			e.freshLine()
			e.preDepth++
		case "a":
			e.closeLink() // anchors do not nest; a new one ends the old
			if href := e.resolve(t.attrs["href"]); href != "" {
				e.inLink, e.linkHref, e.linkStart = true, href, len(e.out)
			}
		default:
			if block[t.name] {
				e.freshLine()
			}
		}
		return
	}

	switch t.name {
	case "a":
		e.closeLink()
	case "pre":
		if e.preDepth > 0 {
			e.preDepth--
		}
		e.freshLine()
		e.nl()
	case "td", "th":
		e.write(" |")
	case "li":
		e.freshLine()
	case "h1", "h2", "h3", "h4", "h5", "h6":
		e.freshLine()
		e.nl()
	default:
		if block[t.name] {
			e.freshLine()
			if spaced[t.name] {
				e.nl()
			}
		}
	}
}

func (e *extractor) closeLink() {
	if !e.inLink {
		return
	}
	e.inLink = false
	if e.linkStart > len(e.out) { // cannot happen while trims respect floor(); never index on trust
		e.linkStart = len(e.out)
	}
	inner := strings.TrimSpace(string(e.out[e.linkStart:]))
	e.out = e.out[:e.linkStart]
	if inner == "" {
		return // an image link or an empty anchor: nothing a reader saw
	}
	// Link text is page content; keep it on one line so it cannot break out
	// of the brackets.
	inner = strings.Join(strings.Fields(inner), " ")
	if n := len(e.out); n > 0 && e.out[n-1] == ')' {
		e.write(" ") // two links in a row read as one without a space
	}
	e.write("[" + inner + "](" + e.linkHref + ")")
}

// resolve turns an href into an absolute http(s) URL, or "" for anything an
// agent could not fetch anyway (fragments, javascript:, mailto:, data:).
func (e *extractor) resolve(href string) string {
	href = strings.TrimSpace(html.UnescapeString(href))
	if href == "" || strings.HasPrefix(href, "#") || len(href) > 300 {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if e.base != nil {
		u = e.base.ResolveReference(u)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	u.Fragment = ""
	out := u.String()
	if len(out) > 300 || strings.ContainsAny(out, " \t\r\n()") {
		return ""
	}
	return out
}

func (e *extractor) text(raw string) {
	if raw == "" || e.skipDepth > 0 {
		return
	}
	s := html.UnescapeString(raw)
	if e.preDepth > 0 {
		e.out = append(e.out, strings.ReplaceAll(s, "\r", "")...)
		return
	}
	// Outside <pre>, HTML whitespace is one space however much there is.
	fields := strings.Fields(s)
	if len(fields) == 0 {
		if len(e.out) > 0 && !isSpace(e.out[len(e.out)-1]) {
			e.out = append(e.out, ' ')
		}
		return
	}
	if isSpace(s[0]) && len(e.out) > 0 && !isSpace(e.out[len(e.out)-1]) {
		e.out = append(e.out, ' ')
	}
	e.out = append(e.out, strings.Join(fields, " ")...)
	if isSpace(s[len(s)-1]) {
		e.out = append(e.out, ' ')
	}
}

func (e *extractor) write(s string) { e.out = append(e.out, s...) }

// floor is the lowest index trailing-space trimming may cut back to. Inside a
// link, that is where the link text starts: trimming below it would move the
// output's end behind the recorded start and corrupt (or crash) closeLink.
func (e *extractor) floor() int {
	if e.inLink {
		return e.linkStart
	}
	return 0
}

func (e *extractor) trimTrailingSpaces() {
	f := e.floor()
	for len(e.out) > f && e.out[len(e.out)-1] == ' ' {
		e.out = e.out[:len(e.out)-1]
	}
}

func (e *extractor) nl() {
	// Trailing spaces before a line break are noise.
	e.trimTrailingSpaces()
	e.out = append(e.out, '\n')
}

// freshLine starts a new line unless the output is already at the start of
// one. A line holding only a list marker counts as fresh, so "<li><div>text"
// reads "- text" rather than leaving the marker alone on its line.
func (e *extractor) freshLine() {
	if n := len(e.out); n >= 2 && e.out[n-2] == '-' && e.out[n-1] == ' ' && (n == 2 || e.out[n-3] == '\n') {
		return
	}
	e.trimTrailingSpaces()
	if len(e.out) > 0 && e.out[len(e.out)-1] != '\n' {
		e.out = append(e.out, '\n')
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\n' || c == '\t' || c == '\r' || c == '\f' }

// parseTag parses the tag starting at s[i] == '<'. ok is false when this is
// not a tag at all (a bare "<" in text). next is the index after the tag.
func parseTag(s string, i int) (t tag, next int, ok bool) {
	j := i + 1
	if j < len(s) && s[j] == '/' {
		t.end = true
		j++
	}
	start := j
	for j < len(s) && isNameByte(s[j], j == start) {
		j++
	}
	if j == start {
		return t, i, false
	}
	t.name = strings.ToLower(s[start:j])

	for {
		for j < len(s) && (isSpace(s[j]) || s[j] == '/') {
			if s[j] == '/' && j+1 < len(s) && s[j+1] == '>' {
				t.selfClose = true
			}
			j++
		}
		if j >= len(s) {
			return t, len(s), true // unterminated tag swallows the rest
		}
		if s[j] == '>' {
			return t, j + 1, true
		}
		// attribute name
		ns := j
		for j < len(s) && !isSpace(s[j]) && s[j] != '=' && s[j] != '>' && s[j] != '/' {
			j++
		}
		name := strings.ToLower(s[ns:j])
		for j < len(s) && isSpace(s[j]) {
			j++
		}
		val := ""
		if j < len(s) && s[j] == '=' {
			j++
			for j < len(s) && isSpace(s[j]) {
				j++
			}
			if j < len(s) && (s[j] == '"' || s[j] == '\'') {
				q := s[j]
				j++
				vs := j
				for j < len(s) && s[j] != q {
					j++
				}
				val = s[vs:j]
				if j < len(s) {
					j++
				}
			} else {
				vs := j
				for j < len(s) && !isSpace(s[j]) && s[j] != '>' {
					j++
				}
				val = s[vs:j]
			}
		}
		if name != "" && !t.end {
			if t.attrs == nil {
				t.attrs = map[string]string{}
			}
			if _, dup := t.attrs[name]; !dup { // browsers keep the first
				t.attrs[name] = val
			}
		}
	}
}

func isNameByte(c byte, first bool) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return true
	case first:
		return false
	case c >= '0' && c <= '9', c == '-', c == ':', c == '_':
		return true
	}
	return false
}

// indexEndTag finds the start of "</name" (any case) followed by a tag
// delimiter, or -1.
func indexEndTag(s, name string) int {
	off := 0
	for {
		k := strings.Index(s[off:], "</")
		if k < 0 {
			return -1
		}
		k += off
		rest := s[k+2:]
		if len(rest) >= len(name) && strings.EqualFold(rest[:len(name)], name) {
			if len(rest) == len(name) || rest[len(name)] == '>' || isSpace(rest[len(name)]) || rest[len(name)] == '/' {
				return k
			}
		}
		off = k + 2
	}
}

// hiddenByAttrs reports whether an element's own attributes say a browser
// would not display it.
func hiddenByAttrs(a map[string]string) bool {
	if a == nil {
		return false
	}
	// hidden is a presence attribute: hidden="false" still hides in a browser.
	if _, ok := a["hidden"]; ok {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(a["aria-hidden"]), "true") {
		return true
	}
	if st, ok := a["style"]; ok && styleHides(st) {
		return true
	}
	return false
}

// styleHides reports whether an inline style makes the element invisible:
// display:none, visibility:hidden, zero opacity or a zero font size.
func styleHides(style string) bool {
	style = stripCSSComments(strings.ToLower(html.UnescapeString(style)))
	for _, decl := range strings.Split(style, ";") {
		prop, val, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		prop = strings.TrimSpace(prop)
		// "none !important", "none ! important": the value is what precedes "!".
		val, _, _ = strings.Cut(val, "!")
		val = strings.TrimSpace(val)
		switch prop {
		case "display":
			if val == "none" {
				return true
			}
		case "visibility":
			if val == "hidden" || val == "collapse" {
				return true
			}
		case "opacity":
			if f, err := strconv.ParseFloat(strings.TrimSuffix(val, "%"), 64); err == nil && f == 0 {
				return true
			}
		case "font-size":
			num := strings.TrimRight(val, "abcdefghijklmnopqrstuvwxyz%")
			if f, err := strconv.ParseFloat(num, 64); err == nil && f == 0 {
				return true
			}
		}
	}
	return false
}

// stripCSSComments removes /* ... */ so "display:/**/none" reads as it renders.
func stripCSSComments(s string) string {
	for {
		i := strings.Index(s, "/*")
		if i < 0 {
			return s
		}
		j := strings.Index(s[i+2:], "*/")
		if j < 0 {
			return s[:i]
		}
		s = s[:i] + " " + s[i+2+j+2:]
	}
}

// tidy normalises the assembled text: no trailing spaces, at most one blank
// line in a row, no leading or trailing blank lines.
func tidy(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t")
		if strings.TrimSpace(ln) == "" {
			blank++
			if blank > 1 || len(out) == 0 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, ln)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func collapseLine(s string) string { return strings.Join(strings.Fields(s), " ") }
