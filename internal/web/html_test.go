package web

import (
	"net/url"
	"strings"
	"testing"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestExtractTextBasics(t *testing.T) {
	doc := `<!DOCTYPE html><html><head><title> Hello &amp; welcome </title>
<style>body{color:red} .x::after{content:"STYLE-TEXT"}</style>
<script>var s = "SCRIPT-TEXT </div>"; if (a < b) {}</script></head>
<body><!-- COMMENT-TEXT --><h1>Main   title</h1>
<p>First&nbsp;para with <b>bold</b> and a <a href="/docs/page?x=1#frag">relative link</a>.</p>
<ul><li>one</li><li>two</li></ul>
<p>5 &lt; 6 and a < b</p>
<pre>line 1
  indented
line 3</pre>
<noscript>NOSCRIPT-TEXT</noscript><template>TEMPLATE-TEXT</template>
<svg><text>SVG-TEXT</text></svg>
</body></html>`
	title, text := ExtractText(doc, mustURL(t, "https://example.com/a/b"))
	if title != "Hello & welcome" {
		t.Errorf("title = %q", title)
	}
	for _, gone := range []string{"STYLE-TEXT", "SCRIPT-TEXT", "COMMENT-TEXT", "NOSCRIPT-TEXT", "TEMPLATE-TEXT", "SVG-TEXT", "color:red"} {
		if strings.Contains(text, gone) {
			t.Errorf("%s leaked into the text:\n%s", gone, text)
		}
	}
	for _, want := range []string{
		"# Main title",
		"[relative link](https://example.com/docs/page?x=1)",
		"- one\n- two",
		"5 < 6 and a < b",
		"line 1\n  indented\nline 3",
		"with bold and a",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}

// Text a visitor cannot see is where a page hides instructions for a model.
func TestExtractTextDropsHiddenElements(t *testing.T) {
	hidden := []string{
		`<div hidden>SECRET</div>`,
		`<div hidden="">SECRET</div>`,
		`<div hidden="until-found">SECRET</div>`,
		`<span aria-hidden="true">SECRET</span>`,
		`<span ARIA-HIDDEN="TRUE">SECRET</span>`,
		`<div style="display:none">SECRET</div>`,
		`<div style="color:red; DISPLAY : NONE !important">SECRET</div>`,
		`<p style='visibility:hidden'>SECRET</p>`,
		`<span style="font-size:0">SECRET</span>`,
		`<span style="font-size: 0px">SECRET</span>`,
		`<span style="opacity:0">SECRET</span>`,
		`<span style="opacity: 0.0">SECRET</span>`,
		// Nested same-name elements: the OUTER end tag ends the skip.
		`<div hidden><div>a</div>SECRET<div><div>SECRET</div></div></div>`,
		// Hidden content containing things that look like tags closing it.
		`<div hidden><p>SECRET</p><span>SECRET</span></div>`,
		// Entity-encoded style value.
		`<div style="display&#58;none">SECRET</div>`,
		// hidden is a presence attribute: "false" still hides in a browser.
		`<div hidden="false">SECRET</div>`,
		// A slash does not close an HTML element; a browser ignores it.
		`<div hidden/>SECRET</div>`,
		`<script/>SECRET</script>`,
		`<style/>SECRET</style>`,
		// "</" + non-letter is a bogus comment, swallowed up to ">".
		`</ SECRET >`,
		`</!SECRET>`,
		// Shown only to browsers without frames/embeds, i.e. to nobody.
		`<noframes>SECRET</noframes>`,
		`<noembed>SECRET</noembed>`,
		`<noscript><p>SECRET</p></noscript>`,
		`<iframe src="x">SECRET</iframe>`,
		// CSS spellings of the same thing.
		`<div style="display:none ! important">SECRET</div>`,
		`<div style="display:/**/none">SECRET</div>`,
		`<div style="display:n/* */one; visibility: hidden /* x */">SECRET</div>`,
		// The attribute value contains ">", which must not end the tag early.
		`<div title=">" hidden>SECRET</div>`,
	}
	for _, h := range hidden {
		_, text := ExtractText("<p>before</p>"+h+"<p>after</p>", nil)
		if strings.Contains(text, "SECRET") {
			t.Errorf("hidden text leaked from %s:\n%s", h, text)
		}
		if !strings.Contains(text, "before") || !strings.Contains(text, "after") {
			t.Errorf("visible text lost around %s:\n%q", h, text)
		}
	}
	// And the look-alikes that are NOT hidden must survive.
	visible := []string{
		`<span aria-hidden="false">SHOWN</span>`,
		`<span style="font-size:0.9em">SHOWN</span>`,
		`<span style="opacity:0.5">SHOWN</span>`,
		`<span style="display:block">SHOWN</span>`,
		`<span style="font-size:10px">SHOWN</span>`,
		`<input hidden><span>SHOWN</span>`, // a void element cannot open a hidden subtree
		`<br hidden>SHOWN`,
	}
	for _, v := range visible {
		if _, text := ExtractText(v, nil); !strings.Contains(text, "SHOWN") {
			t.Errorf("visible text dropped from %s: %q", v, text)
		}
	}
}

func TestExtractTextIgnoresAltAndTitleAttributes(t *testing.T) {
	_, text := ExtractText(`<p>see <img src="x.png" alt="ALT-INJECTION"> <abbr title="TITLE-INJECTION">abbr</abbr></p>`, nil)
	if strings.Contains(text, "ALT-INJECTION") || strings.Contains(text, "TITLE-INJECTION") {
		t.Errorf("attribute text leaked: %q", text)
	}
}

func TestExtractTextLinks(t *testing.T) {
	base := mustURL(t, "https://example.com/dir/page.html")
	cases := []struct{ in, want, notWant string }{
		{`<a href="other.html">Other</a>`, "[Other](https://example.com/dir/other.html)", ""},
		{`<a href="//cdn.example.net/x">CDN</a>`, "[CDN](https://cdn.example.net/x)", ""},
		{`<a href="#top">Top</a>`, "Top", "("},
		{`<a href="javascript:alert(1)">JS</a>`, "JS", "javascript"},
		{`<a href="mailto:a@b.c">Mail</a>`, "Mail", "mailto"},
		{`<a href="data:text/html,hi">Data</a>`, "Data", "data:"},
		{`<a href="/x"><img src="i.png"></a>after`, "after", "[]"},
		// Link text cannot break out of its brackets with a newline.
		{"<a href=\"/x\">two\nlines</a>", "[two lines](https://example.com/x)", ""},
		// A URL with a parenthesis could end the markdown link early: dropped.
		{`<a href="/a)b">Paren</a>`, "Paren", "]("},
	}
	for _, c := range cases {
		_, text := ExtractText(c.in, base)
		if !strings.Contains(text, c.want) {
			t.Errorf("%s: want %q in %q", c.in, c.want, text)
		}
		if c.notWant != "" && strings.Contains(text, c.notWant) {
			t.Errorf("%s: did not want %q in %q", c.in, c.notWant, text)
		}
	}
}

// Malformed input must never panic or loop: the parser reads hostile pages.
func TestExtractTextMalformed(t *testing.T) {
	inputs := []string{
		"", "<", "<<<<", "<>", "</>", "< p>text", "<a", "<a href", "<a href=", `<a href="`, `<a href="x`,
		"<!--", "<!-- never closed", "<!", "<?", "<script>never closed", "<style>", "<title>t",
		"<div hidden>never closed", "</div></div></div>", "<p></p></p>", "<a><a><a>", "</a>",
		"<div style=\"", "<pre>", "</pre>", strings.Repeat("<div>", 5000), strings.Repeat("<", 10000),
		"<p>ok</p><script", "text<br/>more<br />end", "<IMG SRC=x>", "<p\x00>nul</p>",
		"<a href='x' href='y'>dup</a>", "<div hidden></div hidden>", "\xff\xfe<p>bad utf8</p>",
	}
	for _, in := range inputs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic on %q: %v", in, r)
				}
			}()
			ExtractText(in, nil)
			ExtractText(in, mustURL(t, "https://example.com/"))
		}()
	}
	// In SVG, "/>" really does close a tag, so a self-closed inner <svg/> must
	// not leave the extractor waiting for a second </svg>.
	if _, text := ExtractText(`<svg><svg/><text>x</text></svg>visible`, nil); text != "visible" {
		t.Errorf("nested self-closing svg: %q", text)
	}
}

// Trimming trailing spaces used to cut below the recorded start of a link,
// after which closing the link sliced out of range: a web page could crash
// the agent. Found in review.
func TestExtractTextLinkTrimDoesNotPanic(t *testing.T) {
	base := mustURL(t, "http://example.com/")
	cases := map[string]string{
		`x<td><td><td><a href="/a"><br></a>`:                "",
		`<pre>foo     <a href="http://x/"><br>y</a>`:        "[y](http://x/)",
		`foo <td><a href="/a"><hr>z</a>`:                    "[--- z](http://example.com/a)",
		`a   <a href="/a">   </a>   b`:                      "a b",
		`<li>  <a href="/a"><div>  </div><p>t</p></a></li>`: "[t](http://example.com/a)",
	}
	for in, want := range cases {
		_, text := ExtractText(in, base)
		if want != "" && !strings.Contains(text, want) {
			t.Errorf("%q: got %q, want it to contain %q", in, text, want)
		}
	}
}

// A page made of nothing but links must not turn 2 MiB of input into tens of
// megabytes of output.
func TestExtractTextOutputIsBounded(t *testing.T) {
	base := mustURL(t, "https://example.com/"+strings.Repeat("a", 200)+"/")
	doc := strings.Repeat(`<a href="?">x</a>`, 60000) // ~1 MiB
	_, text := ExtractText(doc, base)
	if len(text) > len(doc)+8192 {
		t.Errorf("output %d bytes from %d bytes of input", len(text), len(doc))
	}
}

// FuzzExtractText: the extractor reads hostile pages, so it must never panic
// and must stay within its output bound. The seeds run on every `go test`;
// `go test -fuzz=FuzzExtractText ./internal/web` explores further.
func FuzzExtractText(f *testing.F) {
	for _, seed := range []string{
		"", "<", "<a href=\"/a\"><br></a>", "x<td><td><td><a href=\"/a\"><br></a>",
		"<pre>foo     <a href=\"http://x/\"><br>y</a>", "<div hidden/>x</div>", "<script/>x</script>",
		"</ x >", "<!-- x", "<title>t", "<svg><svg/></svg>", "<li><div>a</div></li>", "<a><a><a>x</a>",
		"<p style=\"display:/**/none\">x</p>", "<td> <a href=x>  <hr> </a> </td>", "a\x00<b\x00>",
		"<h1>  <a href='/x'>  <li>  </a>", "<a href=\"/x\">" + strings.Repeat(" <br> ", 50) + "</a>",
	} {
		f.Add(seed)
	}
	base, _ := url.Parse("https://example.com/dir/")
	f.Fuzz(func(t *testing.T, doc string) {
		title, text := ExtractText(doc, base)
		if len(text) > len(doc)+8192 {
			t.Errorf("output %d bytes from %d bytes of input", len(text), len(doc))
		}
		_ = Sanitize(title + text)
	})
}

func TestStyleHides(t *testing.T) {
	yes := []string{"display:none", " display : none ;", "visibility:hidden", "visibility: collapse", "opacity:0", "opacity:0%", "font-size:0", "font-size:0em", "color:red;display:none",
		"display:none!important", "display:none ! important", "display:/**/none", "display:none/* unterminated", "/* a */display/* b */:/* c */none"}
	no := []string{"", "display:inline", "opacity:1", "opacity:0.01", "font-size:12px", "font-size:0.5rem", "background:none", "displayx:none", "visibility:visible"}
	for _, s := range yes {
		if !styleHides(s) {
			t.Errorf("styleHides(%q) = false, want true", s)
		}
	}
	for _, s := range no {
		if styleHides(s) {
			t.Errorf("styleHides(%q) = true, want false", s)
		}
	}
}

func TestExtractTextLayout(t *testing.T) {
	// Navigation is dropped; nested blocks do not strand a list marker or
	// pile up blank lines; adjacent links stay apart.
	doc := `<body><nav><a href="/a">Menu A</a><a href="/b">Menu B</a></nav>
<div role="navigation"><a href="/c">Menu C</a></div>
<div><div><div><p>Para one.</p></div></div></div><div><p>Para two.</p></div>
<ul><li><div><span>Item</span> text</div></li><li><p>Second</p></li></ul>
<p><a href="https://x.example/1">one</a><a href="https://x.example/2">two</a></p>
<footer>Footer text</footer></body>`
	_, text := ExtractText(doc, nil)
	for _, gone := range []string{"Menu A", "Menu B", "Menu C"} {
		if strings.Contains(text, gone) {
			t.Errorf("navigation text %q should be dropped:\n%s", gone, text)
		}
	}
	want := "Para one.\n\nPara two.\n\n- Item text\n- Second\n\n[one](https://x.example/1) [two](https://x.example/2)\n\nFooter text"
	if text != want {
		t.Errorf("layout:\n got: %q\nwant: %q", text, want)
	}
}
