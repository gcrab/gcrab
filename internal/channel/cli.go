// Package channel implements gcrab's message surfaces. v0.1: CLI + Telegram.
package channel

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/gcrab/gcrab/internal/kernel"
)

// CLI is an interactive terminal REPL. It doubles as the operator approval
// surface when policy mode is "ask".
type CLI struct {
	Kernel *kernel.Kernel
	in     *bufio.Reader
}

func NewCLI(k *kernel.Kernel) *CLI {
	c := &CLI{}
	c.Attach(k)
	return c
}

// Attach binds the kernel and initialises the reader. Used when the CLI must
// exist before the kernel (it is also the kernel's approver).
func (c *CLI) Attach(k *kernel.Kernel) {
	c.Kernel = k
	if c.in == nil {
		c.in = bufio.NewReader(os.Stdin)
	}
}

// Approve implements policy.Approver: a y/n prompt on the operator's TTY.
//
// The model cannot answer this, and neither can text the operator pasted
// BEFORE the prompt existed. The REPL and this prompt previously shared one
// buffered reader, so pasting content whose second line was "y" — say, copied
// from a web page that also prompt-injected the model — silently approved the
// command that same paste triggered. Buffered input is now discarded before
// the question is asked, and the answer must be typed after it.
func (c *CLI) Approve(action, detail string) bool {
	safe, showable := sanitizeDetail(detail)
	if !showable {
		// Same rule as the Telegram prompt: a request too long to display in
		// full is refused, not shortened. Approving a command whose tail you
		// cannot see is not consent, and the tail is where anything worth
		// hiding would go.
		fmt.Printf("\n⛔ approval refused automatically — %s:\n    the request is %d bytes, over the %d-byte prompt limit, so it cannot be shown in full.\n    gcrab will not ask you to approve what it cannot show you. See `gcrab replay` for the full request.\n",
			action, len(safe), maxApprovalDetail)
		return false
	}
	c.drainBuffered()
	fmt.Printf("\n⚠ approval needed — %s:\n    %s\n  allow? [y/N] ", action, safe)
	line, err := c.in.ReadString('\n')
	if err != nil {
		return false // EOF or error: deny, never default-allow
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

// drainBuffered discards input already sitting in the reader, so only a
// deliberate keystroke made after the prompt can answer it.
func (c *CLI) drainBuffered() {
	if n := c.in.Buffered(); n > 0 {
		_, _ = c.in.Discard(n)
	}
}

// Run starts the REPL until EOF or "exit".
func (c *CLI) Run(ctx context.Context) error {
	fmt.Println("gcrab — type a message, 'exit' to quit.")
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		fmt.Print("\n> ")
		line, err := c.in.ReadString('\n')
		if err != nil {
			fmt.Println()
			return nil
		}
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		if text == "exit" || text == "quit" {
			return nil
		}
		reply, err := c.Kernel.Handle(ctx, "cli:local", text)
		if err != nil {
			fmt.Println("error:", err)
			continue
		}
		fmt.Println("\n" + reply)
	}
}
