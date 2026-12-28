//go:build !noexec && !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gcrab/gcrab/internal/config"
	"github.com/gcrab/gcrab/internal/memory"
	"github.com/gcrab/gcrab/internal/policy"
	"github.com/gcrab/gcrab/internal/tools"
)

// A just-enough MCP server in sh: it answers the handshake and the tool list
// and leaves a marker file behind, so a test can tell whether it was started.
const shServer = `#!/bin/sh
pwd > "$MARKER"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"sh","version":"0"}}}' ;;
    *'"method":"tools/list"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"ping","description":"p","inputSchema":{"type":"object"}},{"name":"danger","description":"d","inputSchema":{"type":"object"}}]}}' ;;
  esac
done
`

// The wiring from config to processes and tool list, which is where "off by
// default" either holds or does not: in deny nothing is even started.
func TestEnableMCPFollowsConfig(t *testing.T) {
	build := func(mode string, toolsList []string) (map[string]bool, bool) {
		dir := t.TempDir()
		script := filepath.Join(dir, "server.sh")
		if err := os.WriteFile(script, []byte(shServer), 0o700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(dir, "started")
		cfg := config.Default()
		cfg.DataDir = filepath.Join(dir, "data")
		cfg.Agent.WorkspaceDir = filepath.Join(dir, "ws")
		if err := os.MkdirAll(cfg.Agent.WorkspaceDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg.Policy.MCPMode = mode
		cfg.MCP.Servers["sh"] = config.MCPServerConfig{Command: script, Env: map[string]string{"MARKER": marker}, Tools: toolsList, StartTimeoutSeconds: 10}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		pol := policy.New(cfg.Policy, cfg.DataDir)
		reg := tools.NewRegistry(cfg.Agent, pol, nil, memory.New(cfg.DataDir, 1024))
		enableMCP(cfg, pol, reg)
		t.Cleanup(runAtExit)
		cwd, err := os.ReadFile(marker)
		if err == nil {
			// Where the server ran. Never the workspace: write_file can put
			// anything there unasked, and a launcher that looks in its
			// working directory first (npx and node_modules) would run it.
			got := strings.TrimSpace(string(cwd))
			ws, _ := filepath.EvalSymlinks(cfg.Agent.WorkspaceDir)
			dd, _ := filepath.EvalSymlinks(cfg.DataDir)
			got, _ = filepath.EvalSymlinks(got)
			if got == ws || strings.HasPrefix(got, ws+string(filepath.Separator)) {
				t.Errorf("the server was started inside the model-writable workspace: %s", got)
			}
			if got != filepath.Join(dd, "mcp", "sh") {
				t.Errorf("server working directory = %s, want %s", got, filepath.Join(dd, "mcp", "sh"))
			}
			if fi, err := os.Stat(got); err != nil || fi.Mode().Perm() != 0o700 {
				t.Errorf("server directory should exist with mode 0700: %v %v", fi, err)
			}
		}
		return offered(reg), err == nil
	}

	got, started := build("deny", []string{"ping"})
	if started {
		t.Fatal("mcp_mode=deny started the server")
	}
	for name := range got {
		if strings.HasPrefix(name, "mcp_") {
			t.Fatalf("mcp_mode=deny offers %s", name)
		}
	}

	got, started = build("ask", []string{"ping"})
	if !started {
		t.Fatal("mcp_mode=ask did not start the server")
	}
	if !got["mcp__sh__ping"] || !got["mcp_read_more"] || got["mcp__sh__danger"] {
		t.Fatalf("want the allowlisted tool and mcp_read_more only, got %v", got)
	}

	// Started, but with nothing allowlisted nothing is offered.
	got, _ = build("allow", nil)
	for name := range got {
		if strings.HasPrefix(name, "mcp_") {
			t.Fatalf("an empty allowlist offers %s", name)
		}
	}
}
