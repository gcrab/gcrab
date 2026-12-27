package migrate

import "regexp"

// Credential shapes worth catching on import. Each is a vendor-documented
// prefix with a length floor, not a generic "looks random" heuristic: a false
// positive here silently mangles an agent's memory, so the patterns are
// narrow on purpose and anything they miss is caught by review, not by
// widening them until they bite ordinary prose.
//
// None of these patterns carries a word-boundary anchor, and that is
// deliberate. `\b` needs a word/non-word transition, so a leading `\b` stops
// the pattern matching a token glued to a word character — GOOGLE_API_KEY_AIza…,
// or the digits in ".../bot123456789:AA…" — and a trailing `\b` stops it
// matching a token that ends in a character `\b` does not count as a word
// character, such as a Google key ending in "-" before a space. Those are the
// shapes a credential actually takes in an exported config or a chat log, and
// a miss leaves a live key in the imported memory while the report says none
// was found. The length floors, not the boundaries, are what keep these off
// ordinary prose; TestCredentialPatternsLeaveOrdinaryTextAlone holds that line.
var credentialPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"openrouter key", regexp.MustCompile(`sk-or-v1-[A-Za-z0-9]{32,}`)},
	{"anthropic key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{32,}`)},
	{"openai project key", regexp.MustCompile(`sk-proj-[A-Za-z0-9_-]{32,}`)},
	{"github token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`)},
	{"github token", regexp.MustCompile(`github_pat_[A-Za-z0-9_]{36,}`)},
	{"google api key", regexp.MustCompile(`AIza[A-Za-z0-9_-]{35}`)},
	{"aws access key id", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"telegram bot token", regexp.MustCompile(`[0-9]{8,10}:AA[A-Za-z0-9_-]{33,}`)},
	{"slack token", regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]{10,}`)},
	// Legacy OpenAI keys have no vendor infix: "sk-" and 48 alphanumerics. It
	// runs after the sk-or-/sk-ant-/sk-proj- patterns, whose matches are
	// already gone by then, and the length floor keeps it off ordinary words.
	{"openai key", regexp.MustCompile(`sk-[A-Za-z0-9]{40,}`)},
	// A private key is the whole block, not its first line. Matching only the
	// BEGIN marker left the key body in the imported text with a notice above
	// it saying the key had been removed.
	{"private key block", regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----.*?-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`)},
	// A block with no END marker (cut off, or pasted without its footer): take
	// the BEGIN line and every following line that is only key material.
	{"private key block", regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----(?:[ \t\r]*\n[ \t>]*[A-Za-z0-9+/=]{16,}[ \t\r]*)*`)},
}

// redactCredentials removes credential-shaped strings from text and reports how
// many of each kind were removed.
//
// It returns counts, never values. Nothing here writes a secret to a report, a
// log, a config or the migrated memory — the whole point is that an operator
// learns a credential was in their memory files without the tool making a
// second copy of it while telling them.
//
// The placeholder is visible rather than silent: an agent reading its own
// migrated memory should be able to tell that something was removed, instead
// of finding a sentence that no longer makes sense.
func redactCredentials(text string) (string, map[string]int) {
	found := map[string]int{}
	for _, p := range credentialPatterns {
		n := 0
		text = p.re.ReplaceAllStringFunc(text, func(string) string {
			n++
			return "[REDACTED: " + p.kind + " removed on import]"
		})
		if n > 0 {
			found[p.kind] += n
		}
	}
	return text, found
}
