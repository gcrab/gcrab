//go:build audit

package migrate

import (
	"strings"
	"testing"
)

// Word-boundary anchors on a credential pattern are not free: `\b` needs a
// word/non-word transition, so a pattern anchored at both ends silently stops
// matching when the token is glued to a word character (GOOGLE_KEY_AIza…) or
// when it ends in a character the anchor does not count as a word character
// (a key ending in "-" followed by a space). A miss here is not a cosmetic
// bug: it leaves a live credential in imported memory while the import report
// says zero were found, which is worse than not scanning at all.
//
// The Telegram pattern lost its anchors for exactly this reason. These cases
// pin the rest of the list so the same defect cannot come back one pattern at
// a time.
//
// Fake tokens are assembled at run time so secret scanners do not flag this
// source file.
func TestCredentialPatternsSurviveWordBoundaries(t *testing.T) {
	alnum := func(n int) string { return strings.Repeat("b", n) }

	cases := []struct {
		name  string
		kind  string
		token string
		in    func(tok string) string
	}{
		{
			name: "google key glued to a preceding underscore",
			kind: "google api key", token: "AIza" + alnum(35),
			in: func(tok string) string { return "GOOGLE_API_KEY_" + tok },
		},
		{
			name: "google key ending in a hyphen before a space",
			kind: "google api key", token: "AIza" + alnum(34) + "-",
			in: func(tok string) string { return "key " + tok + " end" },
		},
		{
			name: "google key ending in a hyphen before a slash",
			kind: "google api key", token: "AIza" + alnum(34) + "-",
			in: func(tok string) string { return "https://example.test/" + tok + "/v1" },
		},
		{
			name: "github_pat_ glued to a preceding underscore",
			kind: "github token", token: "github_pat_" + alnum(36),
			in: func(tok string) string { return "GH_TOKEN_" + tok },
		},
		{
			name: "ghp_ glued to a preceding underscore",
			kind: "github token", token: "ghp_" + alnum(36),
			in: func(tok string) string { return "GH_TOKEN_" + tok },
		},
		{
			name: "aws key id glued to a preceding underscore",
			kind: "aws access key id", token: "AKIA" + strings.Repeat("B", 16),
			in: func(tok string) string { return "AWS_ACCESS_KEY_ID_" + tok },
		},
		{
			name: "slack token glued to a preceding underscore",
			kind: "slack token", token: "xoxb-" + alnum(12),
			in: func(tok string) string { return "SLACK_TOKEN_" + tok },
		},
		{
			name: "legacy openai key glued to a preceding underscore",
			kind: "openai key", token: "sk-" + alnum(40),
			in: func(tok string) string { return "OPENAI_API_KEY_" + tok },
		},
		{
			name: "telegram token inside a bot URL",
			kind: "telegram bot token", token: "123456789:AA" + alnum(33),
			in: func(tok string) string { return "https://api.telegram.org/bot" + tok + "/getMe" },
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, found := redactCredentials(c.in(c.token))
			if strings.Contains(out, c.token) {
				t.Errorf("the credential survived redaction: %q", out)
			}
			if found[c.kind] == 0 {
				t.Errorf("redaction reported no %q; counts were %v", c.kind, found)
			}
		})
	}
}

// Dropping the anchors must not start eating ordinary prose. A length floor,
// not a word boundary, is what keeps these patterns off normal text.
func TestCredentialPatternsLeaveOrdinaryTextAlone(t *testing.T) {
	for _, s := range []string{
		"The AIza prefix identifies a Google API key.",
		"github_pat_ tokens are the fine-grained kind.",
		"AKIA is the prefix of an access key id.",
		"We use sk-ant- keys here, see the docs.",
		"xoxb- is a Slack bot token prefix.",
		"Call 1234567890 and ask for AA.",
	} {
		out, found := redactCredentials(s)
		if out != s {
			t.Errorf("ordinary text was redacted:\n in: %q\nout: %q\n   %v", s, out, found)
		}
	}
}
