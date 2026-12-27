package config

import (
	"strings"
	"testing"
)

func validMCP() Config {
	c := Default()
	c.Agent.WorkspaceDir = "/tmp/gcrab-test-ws"
	c.DataDir = "/tmp/gcrab-test-data"
	c.MCP.Servers = map[string]MCPServerConfig{
		"browser": {Command: "npx", Args: []string{"@playwright/mcp@0.0.72", "--headless"}, Tools: []string{"browser_navigate", "browser_snapshot"}},
	}
	return c
}

func TestMCPDefaultsAreOff(t *testing.T) {
	c := Default()
	if c.Policy.MCPMode != "deny" || len(c.MCP.Servers) != 0 {
		t.Fatalf("defaults: mcp_mode=%q servers=%d", c.Policy.MCPMode, len(c.MCP.Servers))
	}
	// A config written before mcp_mode existed has it empty, and must load.
	c.Policy.MCPMode = ""
	c.Agent.WorkspaceDir, c.DataDir = "/tmp/gcrab-test-ws", "/tmp/gcrab-test-data"
	if err := c.Validate(); err != nil {
		t.Fatalf("empty mcp_mode must validate: %v", err)
	}
}

func TestMCPValidation(t *testing.T) {
	if c := validMCP(); c.Validate() != nil {
		t.Fatalf("a plain server block must validate: %v", c.Validate())
	}
	cases := map[string]func(*Config){
		"policy.mcp_mode":   func(c *Config) { c.Policy.MCPMode = "yes" },
		"valid server name": func(c *Config) { c.MCP.Servers["Bad_Name"] = c.MCP.Servers["browser"] },
		"command is empty":  func(c *Config) { s := c.MCP.Servers["browser"]; s.Command = " "; c.MCP.Servers["browser"] = s },
		"NUL": func(c *Config) {
			s := c.MCP.Servers["browser"]
			s.Args = []string{"a\x00b"}
			c.MCP.Servers["browser"] = s
		},
		"environment variable": func(c *Config) {
			s := c.MCP.Servers["browser"]
			s.Env = map[string]string{"A=B": "x"}
			c.MCP.Servers["browser"] = s
		},
		"not a tool name": func(c *Config) {
			s := c.MCP.Servers["browser"]
			s.Tools = []string{"browser.click"}
			c.MCP.Servers["browser"] = s
		},
		"twice": func(c *Config) {
			s := c.MCP.Servers["browser"]
			s.Tools = []string{"a", "a"}
			c.MCP.Servers["browser"] = s
		},
		"too long": func(c *Config) {
			s := c.MCP.Servers["browser"]
			s.Tools = []string{strings.Repeat("t", 60)}
			c.MCP.Servers["browser"] = s
		},
		"relative path": func(c *Config) {
			s := c.MCP.Servers["browser"]
			s.Command = "bin/server"
			c.MCP.Servers["browser"] = s
		},
		"pin":             func(c *Config) { s := c.MCP.Servers["browser"]; s.Pin = "abc123"; c.MCP.Servers["browser"] = s },
		"timeout_seconds": func(c *Config) { s := c.MCP.Servers["browser"]; s.TimeoutSeconds = 601; c.MCP.Servers["browser"] = s },
		"the limit is": func(c *Config) {
			for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
				c.MCP.Servers[n] = c.MCP.Servers["browser"]
			}
		},
	}
	for want, mutate := range cases {
		c := validMCP()
		mutate(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error mentioning %q, got %v", want, err)
		}
	}
	// Validation runs in deny mode too: a typo surfaces when it is written.
	c := validMCP()
	c.Policy.MCPMode = "deny"
	c.MCP.Servers["x"] = MCPServerConfig{}
	if c.Validate() == nil {
		t.Error("a server with no command must be refused even while MCP is off")
	}
	// An absolute path is accepted, as a bare name is.
	c = validMCP()
	abs := c.MCP.Servers["browser"]
	abs.Command = "/usr/local/bin/some-mcp-server"
	c.MCP.Servers["browser"] = abs
	if err := c.Validate(); err != nil {
		t.Errorf("an absolute command must validate: %v", err)
	}
	// A 64-hex pin is accepted.
	c = validMCP()
	s := c.MCP.Servers["browser"]
	s.Pin = strings.Repeat("ab", 32)
	c.MCP.Servers["browser"] = s
	if err := c.Validate(); err != nil {
		t.Errorf("a well-formed pin must validate: %v", err)
	}
}
