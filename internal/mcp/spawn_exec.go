//go:build !noexec

package mcp

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// CanSpawn reports whether this build can start a server process. False under
// -tags=noexec, where os/exec is not linked and MCP stdio servers cannot run.
const CanSpawn = true

// procConn is a running server process.
type procConn struct {
	cmd     *exec.Cmd
	stdin   *os.File
	stdout  *os.File
	errTail *tail

	waited    chan struct{}
	errDone   chan struct{}
	closeOnce sync.Once
}

// Spawn starts the server described by spec and returns the connection to it.
//
// The program is run directly with the arguments given: no shell, so nothing
// in the config is word-split or expanded. It gets its own process group so
// that Close can end the whole tree (a browser server starts a browser).
func Spawn(spec Spec) (Conn, error) {
	// #nosec G204 -- starting the operator-configured MCP server program is
	// this function's purpose. Command and Args come only from the operator's
	// config file (mode 0600, validated on load); nothing a model or a server
	// says reaches them.
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Env = buildEnv(spec.Env)
	cmd.Dir = spec.Dir
	setProcGroup(cmd)

	// Explicit pipes, as in exec: os/exec then starts no copier goroutines
	// that Wait would block on when a grandchild keeps a descriptor open.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW

	startErr := cmd.Start()
	// The child has its own copies now (or never started).
	_ = inR.Close()
	_ = outW.Close()
	_ = errW.Close()
	if startErr != nil {
		_ = inW.Close()
		_ = outR.Close()
		_ = errR.Close()
		return nil, fmt.Errorf("start %q: %w", spec.Command, startErr)
	}

	p := &procConn{cmd: cmd, stdin: inW, stdout: outR, errTail: &tail{}, waited: make(chan struct{}), errDone: make(chan struct{})}
	go func() {
		// stderr is the server's log. Keep the end of it for the operator,
		// drain the rest so the server never blocks on a full pipe.
		_, _ = io.Copy(p.errTail, errR)
		_ = errR.Close()
		close(p.errDone)
	}()
	go func() {
		_ = cmd.Wait()
		close(p.waited)
	}()
	return p, nil
}

func (p *procConn) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *procConn) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *procConn) StderrTail() string          { return p.errTail.String() }

// Close ends the server the way the MCP stdio transport describes: close its
// stdin and give it a moment to exit, then kill. The kill targets the process
// group and always runs, so a browser the server started does not outlive it.
func (p *procConn) Close() error {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		select {
		case <-p.waited:
		case <-time.After(2 * time.Second):
		}
		killProcGroup(p.cmd)
		<-p.waited
		_ = p.stdout.Close()
		// Let the stderr reader finish so StderrTail has the server's last
		// words. Bounded: a process that escaped the group could hold the
		// pipe open, and Close must still return.
		select {
		case <-p.errDone:
		case <-time.After(250 * time.Millisecond):
		}
	})
	return nil
}
