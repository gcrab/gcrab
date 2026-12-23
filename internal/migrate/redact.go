package migrate

import "regexp"

// Credential shapes worth catching on import. Each is a vendor-documented
// prefix with a length floor, not a generic "looks random" heuristic: a false
// positive here silently mangles an agent's memory, so the patterns are
// narrow on purpose and anything they miss is caught by review, not by
// widening them until they bite ordinary prose.
var credentialPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"openrouter key", regexp.MustCompile(`sk-or-v1-[A-Za-z0-9]{32,}`)},
	{"anthropic key", regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{32,}`)},
	{"openai project key", regexp.MustCompile(`sk-proj-[A-Za-z0-9_-]{32,}`)},
	{"github token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`)},
	{"aws access key id", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"telegram bot token", regexp.MustCompile(`\b[0-9]{8,10}:AA[A-Za-z0-9_-]{33,}\b`)},
	{"slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}\b`)},
	{"private key block", regexp.MustCompile(`-----BEGIN (RSA |EC |OPENSSH |PGP )?PRIVATE KEY-----`)},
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
			found[p.kind] = n
		}
	}
	return text, found
}
