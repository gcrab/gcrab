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
	return &CLI{Kernel: k, in: bufio.NewReader(os.Stdin)}
}

// Approve implements policy.Approver: a y/n prompt on the operator's TTY.
// The model cannot answer this — it is read from stdin, out-of-band.
func (c *CLI) Approve(action, detail string) bool {
	fmt.Printf("\n⚠ approval needed — %s:\n    %s\n  allow? [y/N] ", action, detail)
	line, _ := c.in.ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

// Run starts the REPL until EOF or "exit".
func (c *CLI) Run(ctx context.Context) error {
	fmt.Println("gcrab — type a message, 'exit' to quit.")
	for {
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
