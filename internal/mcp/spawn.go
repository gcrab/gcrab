package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// FindProgram reports where command would be found: the path itself when it
// names one, otherwise the first match on PATH. found is false when there is
// no such executable. It exists so `gcrab doctor` can check a server's
// command without os/exec, which a -tags=noexec build does not link. On
// Windows, where executability is a matter of file extension, it only says
// "unknown" (checked false).
func FindProgram(command string) (path string, found, checked bool) {
	if runtime.GOOS == "windows" {
		return "", false, false
	}
	isExec := func(p string) bool {
		// #nosec G703 -- a stat, nothing more, of a path built from the
		// operator's own config (the server command) and the PATH gcrab was
		// started with. No model- or server-supplied text reaches it.
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
	}
	if strings.ContainsRune(command, filepath.Separator) {
		return command, isExec(command), true
	}
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		if p := filepath.Join(dir, command); isExec(p) {
			return p, true, true
		}
	}
	return "", false, true
}

// Spec is how to start one server: a program and its arguments, run directly
// (never through a shell), with an environment gcrab builds from scratch.
type Spec struct {
	Command string
	Args    []string
	// Env is added to the minimal base environment. It is the operator's
	// place for whatever the server itself needs (a token, a browser path).
	Env map[string]string
	// Dir is the working directory.
	Dir string
}

// baseEnv is the environment every server starts from. As with exec, gcrab's
// own environment is NOT inherited: it holds the model API key and the bot
// token, and a tool server has no business with either.
func baseEnv() []string {
	keep := []string{"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR"}
	env := make([]string, 0, len(keep)+2)
	for _, k := range keep {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	if os.Getenv("PATH") == "" {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	return env
}

// buildEnv is baseEnv plus the operator's entries, which win on a clash.
func buildEnv(extra map[string]string) []string {
	env := baseEnv()
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		kept := env[:0]
		for _, e := range env {
			if !strings.HasPrefix(e, k+"=") {
				kept = append(kept, e)
			}
		}
		env = append(kept, k+"="+extra[k])
	}
	return env
}

// tail keeps the last few KB written to it: a server's stderr, for the
// operator's log when the server fails to start. It never reaches a model.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

const tailMax = 4 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailMax {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-tailMax:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// StderrTail is implemented by a Conn that keeps the end of its server's
// stderr.
type StderrTail interface{ StderrTail() string }
