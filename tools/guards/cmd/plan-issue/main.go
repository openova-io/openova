// Command plan-issue makes the row of each new task from its issue: one run reads the open
// issues that use the form .github/ISSUE_TEMPLATE/task.md, commits the missing rows under
// docs/ledger/plan/issues to main, writes the identifier in front of the title of the issue,
// and answers an issue that cannot be read. internal/planissue holds the rules.
//
// Usage (from tools/guards): go run ./cmd/plan-issue
//
// It pushes to main and writes on issues, so it is run by the one place that may do that. It
// needs a checkout with the whole history of main, a committer (git config, or
// GIT_AUTHOR_NAME, GIT_AUTHOR_EMAIL, GIT_COMMITTER_NAME and GIT_COMMITTER_EMAIL) and the
// command gh, signed in.
//
// Exit 0 when every issue was handled, also one that got an answer; 1 when something failed,
// and the next run does what is left; 2 on wrong usage.
package main

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/openova-io/openova/tools/guards/internal/planissue"
)

func main() {
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: plan-issue")
		os.Exit(2)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plan-issue:", err)
		os.Exit(1)
	}
}

func run() error {
	address, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return fmt.Errorf("the remote origin cannot be read: %w", err)
	}
	host, err := planissue.NewGitHub(string(address))
	if err != nil {
		return err
	}
	return planissue.Program{Dir: ".", Host: host, Log: os.Stdout}.Run()
}
