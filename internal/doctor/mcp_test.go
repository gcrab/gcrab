package doctor

import (
	"os"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/mcp"
	"github.com/gcrab/gcrab/internal/policy"
)

func runMCP(mutate func(*config.Config)) []check {
	cfg := config.Default()
	mutate(&cfg)
	return mcpChecks(cfg, policy.New(cfg.Policy))
}

func TestMCPChecksOff(t *testing.T) {
	cs := runMCP(func(*config.Config) {})
	if len(cs) != 1 || !cs[0].ok || cs[0].warn || !strings.Contains(cs[0].msg, "off") {
		t.Fatalf("MCP off should be one plain pass, got %+v", cs)
	}
	// Configured but denied: still off, and it says nothing was started.
	cs = runMCP(func(c *config.Config) {
		c.MCP.Servers["browser"] = config.MCPServerConfig{Command: "npx", Tools: []string{"a"}}
	})
	if len(cs) != 1 || !strings.Contains(cs[0].msg, "none started") {
		t.Fatalf("got %+v", cs)
	}
}

func TestUnpinnedPackage(t *testing.T) {
	cases := []struct {
		command string
		args    []string
		want    string
	}{
		{"npx", []string{"@playwright/mcp@latest"}, "@playwright/mcp@latest"},
		{"npx", []string{"-y", "@playwright/mcp", "--headless"}, "@playwright/mcp"},
		{"/usr/bin/npx", []string{"some-server"}, "some-server"},
		{"bunx", []string{"some-server"}, "some-server"},
		{"npx", []string{"-y", "@playwright/mcp@0.0.88", "--headless"}, ""},
		{"npx", []string{"some-server@1.2.3"}, ""},
		{"/opt/servers/my-server", []string{"--port", "0"}, ""},
		{"node", []string{"server.js"}, ""},
	}
	for _, c := range cases {
		if got := unpinnedPackage(c.command, c.args); got != c.want {
			t.Errorf("unpinnedPackage(%q, %q) = %q, want %q", c.command, c.args, got, c.want)
		}
	}
}

func TestMCPChecksNameTheRisks(t *testing.T) {
	if !mcp.CanSpawn {
		cs := runMCP(func(c *config.Config) {
			c.Policy.MCPMode = "ask"
			c.MCP.Servers["browser"] = config.MCPServerConfig{Command: "npx", Tools: []string{"a"}}
		})
		if len(cs) != 1 || cs[0].ok {
			t.Fatalf("a noexec build with MCP on must FAIL the check, got %+v", cs)
		}
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	cs := runMCP(func(c *config.Config) {
		c.Policy.MCPMode = "allow"
		c.Policy.MemoryMode = "allow"
		c.MCP.Servers["browser"] = config.MCPServerConfig{Command: self, Args: []string{"@playwright/mcp@latest"}, Tools: []string{"a"}, AllowAfterUntrusted: true}
		c.MCP.Servers["empty"] = config.MCPServerConfig{Command: self}
		c.MCP.Servers["gone"] = config.MCPServerConfig{Command: "/nonexistent/no-such-mcp", Tools: []string{"a"}}
	})
	if c, ok := find(cs, "external tools: browser"); !ok || c.ok || !c.warn ||
		!strings.Contains(c.msg, "not pinned") || !strings.Contains(c.msg, "@latest") {
		t.Errorf("unpinned definitions and @latest must both warn, got %+v", c)
	}
	if c, ok := find(cs, "external tools: empty"); !ok || !c.warn || !strings.Contains(c.msg, "no tools listed") {
		t.Errorf("an empty allowlist must warn, got %+v", c)
	}
	if c, ok := find(cs, "external tools: gone"); !ok || c.ok || c.warn {
		t.Errorf("a missing command must FAIL, got %+v", c)
	}
	var exposure int
	for _, c := range cs {
		if c.name == "external tools exposure" && c.warn && !c.ok {
			exposure++
		}
	}
	if exposure != 2 {
		t.Errorf("allow mode and allow_after_untrusted should each warn, got %d exposure warnings in %+v", exposure, cs)
	}
	if c, ok := find(cs, "external tools + memory"); !ok || !c.warn {
		t.Errorf("memory_mode=allow with MCP on must warn, got %+v", c)
	}

	// The careful setup: ask everywhere, version and definitions pinned.
	cs = runMCP(func(c *config.Config) {
		c.Policy.MCPMode = "ask"
		c.Policy.MemoryMode = "ask"
		c.MCP.Servers["browser"] = config.MCPServerConfig{Command: self, Args: []string{"@playwright/mcp@0.0.72"},
			Tools: []string{"a"}, Pin: strings.Repeat("ab", 32)}
	})
	for _, c := range cs {
		if c.warn || !c.ok {
			t.Errorf("the careful setup should produce no warnings, got %+v", c)
		}
	}
}
