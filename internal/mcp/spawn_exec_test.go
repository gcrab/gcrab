//go:build !noexec && !windows

package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gcrab/gcrab/internal/mcp/mcptest"
)

// The test binary doubles as an MCP server: started with GCRAB_MCP_FAKE set,
// it serves the fake on its stdin and stdout instead of running tests. That
// puts a real process, real pipes and a real process group under Spawn.
func TestMain(m *testing.M) {
	if mode := os.Getenv("GCRAB_MCP_FAKE"); mode != "" {
		if mode == "stderr-then-exit" {
			_, _ = os.Stderr.WriteString("fatal: cannot find browser\x1b[31m\n")
			os.Exit(3)
		}
		s := &mcptest.Server{Tools: []mcptest.Tool{{Name: "env"}, {Name: "hang"}, {Name: "echo", Schema: mcptest.DefaultSchema()}}}
		s.Serve(os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func selfSpec(mode string) Spec {
	return Spec{Command: os.Args[0], Env: map[string]string{"GCRAB_MCP_FAKE": mode, "SERVER_TOKEN": "for-the-server"}, Dir: os.TempDir()}
}

func TestSpawnedServerEndToEnd(t *testing.T) {
	h := NewHost("test", []ServerConfig{{Name: "self", Spec: selfSpec("serve"), Tools: []string{"echo", "env"}}})
	defer h.Close()
	if st := h.Start(context.Background()); st[0].Err != nil {
		t.Fatalf("start: %v (stderr: %s)", st[0].Err, st[0].StderrTail)
	}
	res, err := h.Call(context.Background(), "mcp__self__echo", map[string]any{"text": "héllo"})
	if err != nil || res.Text != `echo {"text":"héllo"}` {
		t.Fatalf("echo over a real process: %q, %v", res.Text, err)
	}
}

// The server gets an environment gcrab builds: a short base list plus what
// the operator put in the server's env block. gcrab's own environment, where
// the model API key and the bot token live, is not inherited.
func TestSpawnedServerDoesNotInheritGcrabEnvironment(t *testing.T) {
	t.Setenv("GCRAB_ANTHROPIC_API_KEY", "sk-ant-secret-do-not-leak")
	t.Setenv("OPENROUTER_API_KEY", "or-secret-do-not-leak")
	t.Setenv("GCRAB_TELEGRAM_BOT_TOKEN", "123:secret-do-not-leak")

	h := NewHost("test", []ServerConfig{{Name: "self", Spec: selfSpec("serve"), Tools: []string{"env"}}})
	defer h.Close()
	if st := h.Start(context.Background()); st[0].Err != nil {
		t.Fatal(st[0].Err)
	}
	res, err := h.Call(context.Background(), "mcp__self__env", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "do-not-leak") {
		t.Fatalf("the server inherited gcrab's credentials:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "SERVER_TOKEN=for-the-server") || !strings.Contains(res.Text, "PATH=") {
		t.Fatalf("the server should see its configured env and PATH:\n%s", res.Text)
	}
}

// Closing the connection ends the process, and a timeout does too: a server
// that stopped answering is not left running with whatever it was doing.
func TestCloseAndTimeoutEndTheProcess(t *testing.T) {
	conn, err := Spawn(selfSpec("serve"))
	if err != nil {
		t.Fatal(err)
	}
	pid := conn.(*procConn).cmd.Process.Pid
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("server process should be alive: %v", err)
	}
	_ = conn.Close()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("server process %d should be gone after Close, kill(0) says %v", pid, err)
	}

	h := NewHost("test", []ServerConfig{{Name: "self", Spec: selfSpec("serve"), Tools: []string{"hang"}, CallTimeout: 200 * time.Millisecond}})
	defer h.Close()
	if st := h.Start(context.Background()); st[0].Err != nil {
		t.Fatal(st[0].Err)
	}
	h.servers["self"].mu.Lock()
	hung := h.servers["self"].client.conn.(*procConn).cmd.Process.Pid
	h.servers["self"].mu.Unlock()
	_, err = h.Call(context.Background(), "mcp__self__hang", nil)
	var ce *CallError
	if !errors.As(err, &ce) || ce.Kind != "timeout" {
		t.Fatalf("want a timeout, got %v", err)
	}
	if err := syscall.Kill(hung, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("the hung server %d should have been killed, kill(0) says %v", hung, err)
	}
}

// A server that dies at start-up leaves the operator its last words, cleaned:
// stderr is for the log, and a log line must not carry terminal escapes.
func TestStartFailureReportsCleanStderr(t *testing.T) {
	h := NewHost("test", []ServerConfig{{Name: "self", Spec: selfSpec("stderr-then-exit"), Tools: []string{"x"}, StartTimeout: 5 * time.Second}})
	defer h.Close()
	st := h.Start(context.Background())[0]
	if st.Err == nil {
		t.Fatal("a server that exits at start must be reported")
	}
	if !strings.Contains(st.StderrTail, "cannot find browser") || strings.ContainsRune(st.StderrTail, 0x1b) {
		t.Fatalf("stderr tail = %q", st.StderrTail)
	}
	if len(h.Tools()) != 0 {
		t.Error("a failed server offers nothing")
	}
}

// Close kills the server's whole process group. A browser server starts a
// browser; ending the server and leaving the browser running would not do.
func TestCloseKillsTheServersChildren(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// The "server" starts a long-lived child, records its pid, then ignores
	// its stdin closing, so only the group kill can end either of them.
	script := "sleep 300 & echo $! > " + pidFile + "; trap '' HUP; while :; do sleep 1; done"
	conn, err := Spawn(Spec{Command: "/bin/sh", Args: []string{"-c", script}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var child int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &child); err == nil && child > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if child == 0 {
		t.Fatal("the server never started its child")
	}
	start := time.Now()
	_ = conn.Close()
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("Close took %s", took)
	}
	// Reaped by init, not by us, so allow it a moment to disappear.
	for i := 0; i < 100; i++ {
		if err := syscall.Kill(child, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the server's child %d is still running after Close", child)
}

func TestSpawnMissingProgram(t *testing.T) {
	_, err := Spawn(Spec{Command: "/nonexistent/gcrab-no-such-mcp-server"})
	if err == nil {
		t.Fatal("want an error for a program that does not exist")
	}
}

func TestFindProgram(t *testing.T) {
	if _, found, checked := FindProgram(os.Args[0]); !checked || !found {
		t.Errorf("the test binary itself should be found by path")
	}
	if _, found, _ := FindProgram("sh"); !found {
		t.Errorf("sh should be on PATH")
	}
	if _, found, _ := FindProgram("gcrab-no-such-program-xyz"); found {
		t.Errorf("a made-up program should not be found")
	}
	if _, found, _ := FindProgram(os.TempDir() + "/"); found {
		t.Errorf("a directory is not a program")
	}
}

func TestBuildEnvOperatorEntriesWin(t *testing.T) {
	t.Setenv("HOME", "/home/gcrab")
	env := buildEnv(map[string]string{"HOME": "/srv/browser-home", "X": "1"})
	joined := "\n" + strings.Join(env, "\n") + "\n"
	if !strings.Contains(joined, "\nHOME=/srv/browser-home\n") || strings.Contains(joined, "\nHOME=/home/gcrab\n") || !strings.Contains(joined, "\nX=1\n") {
		t.Fatalf("env = %q", env)
	}
}
