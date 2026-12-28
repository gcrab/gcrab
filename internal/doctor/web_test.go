package doctor

import (
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/tools"
)

func run(mutate func(*config.Config)) []check {
	cfg := config.Default()
	mutate(&cfg)
	return webChecks(cfg, policy.New(cfg.Policy))
}

func find(cs []check, name string) (check, bool) {
	for _, c := range cs {
		if c.name == name {
			return c, true
		}
	}
	return check{}, false
}

func TestWebChecksOffIsAQuietPass(t *testing.T) {
	cs := run(func(*config.Config) {})
	if len(cs) != 1 || !cs[0].ok || cs[0].warn || !strings.Contains(cs[0].msg, "off") {
		t.Errorf("web off should be one plain pass, got %+v", cs)
	}
}

func TestWebChecksNameTheRiskyCombinations(t *testing.T) {
	cs := run(func(c *config.Config) {
		c.Policy.WebMode = "allow"
		c.Policy.ExecMode = "allow"
		c.Policy.MemoryMode = "allow"
		c.Web.Search.Provider = "brave"
	})
	if c, ok := find(cs, "web search"); !ok || c.ok {
		t.Errorf("brave with no key must FAIL, got %+v", c)
	}
	if c, ok := find(cs, "web exposure"); !ok || !c.warn || c.ok {
		t.Errorf("allow with no host list must warn, got %+v", c)
	}
	if c, ok := find(cs, "web + memory"); !ok || !c.warn || c.ok {
		t.Errorf("memory_mode=allow with web on must warn, got %+v", c)
	}
	if tools.ExecCompiledIn() {
		if c, ok := find(cs, "web + exec"); !ok || !c.warn || c.ok {
			t.Errorf("exec_mode=allow with web on must warn, got %+v", c)
		}
	}

	// The recommended setup produces no warnings at all.
	cs = run(func(c *config.Config) {
		c.Policy.WebMode = "ask"
		c.Policy.ExecMode = "ask"
		c.Policy.MemoryMode = "ask"
		c.Web.Search.Provider = "brave"
		c.Web.Search.APIKey = "BSA-0123456789abcdef"
	})
	for _, c := range cs {
		if !c.ok || c.warn {
			t.Errorf("recommended setup should be clean, got %+v", c)
		}
		if strings.Contains(c.msg, "0123456789abcdef") {
			t.Errorf("doctor printed the API key: %s", c.msg)
		}
	}
	if c, _ := find(cs, "web search"); !strings.Contains(c.msg, "30 searches/day") || !strings.Contains(c.msg, "$0.0050") {
		t.Errorf("search line should show the cap and price: %s", c.msg)
	}
}
