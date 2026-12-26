package migrate

import "regexp"

// Credential shapes worth catching on import. Each is a vendor-documented
// prefix with a length floor, not a generic "looks random" heuristic: a false
// positive here silently mangles an agent's memory, so the patterns are
// narrow on purpose and anything they miss is caught by review, not by
// widening them until they bite ordinary prose.
// The Telegram pattern has no word-boundary anchors: in ".../bot123456789:AA..."
// there is no boundary before the digits, and a token may end in "-".
var credentialPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"openrouter key", regexp.MustCompile(`sk-or-v1-[A-Za-z0-9]{32,}`)},
	{"anthropic key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{32,}`)},
	{"openai project key", regexp.MustCompile(`sk-proj-[A-Za-z0-9_-]{32,}`)},
	{"github token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`)},
	{"github token", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{36,}\b`)},
	{"google api key", regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}\b`)},
	{"aws access key id", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"telegram bot token", regexp.MustCompile(`[0-9]{8,10}:AA[A-Za-z0-9_-]{33,}`)},
	{"slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}\b`)},
	// Legacy OpenAI keys have no vendor infix: "sk-" and 48 alphanumerics. It
	// runs after the sk-or-/sk-ant-/sk-proj- patterns, whose matches are
	// already gone by then, and the length floor keeps it off ordinary words.
	{"openai key", regexp.MustCompile(`\bsk-[A-Za-z0-9]{40,}\b`)},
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
