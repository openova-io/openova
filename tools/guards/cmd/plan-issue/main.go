// Command plan-issue makes the row of each new task from its issue: one run reads the open
// issues that use the form .github/ISSUE_TEMPLATE/task.md, commits the missing rows under
// docs/ledger/plan/issues to main, writes the identifier in front of the title of the issue,
// and answers an issue that cannot be read. internal/planissue holds the rules.
//
// Usage (from tools/guards):
//
//	go run ./cmd/plan-issue          makes the rows
//	go run ./cmd/plan-issue check    judges the rows of this checkout and changes nothing; the check round runs it
//
// It pushes to main and writes on issues, so it is run by the one place that may do that. It
// needs a checkout with the whole history of main, a committer (git config, or
// GIT_AUTHOR_NAME, GIT_AUTHOR_EMAIL, GIT_COMMITTER_NAME and GIT_COMMITTER_EMAIL), the
// command gh, signed in, and PARTNER_REDACT_REGEX, the names of .github/workflows/redact-guard.yml:
// it stops when that is not set.
//
// Exit 0 when every issue was handled, also one that got an answer; 1 when something failed,
// and the next run does what is left; 2 on wrong usage. Of check: 0 when every row keeps the
// rules, 1 when one does not, 2 when the plan cannot be read.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/openova-io/openova/tools/guards/internal/planissue"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "check" {
		os.Exit(check())
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: plan-issue [check]")
		os.Exit(2)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plan-issue:", err)
		os.Exit(1)
	}
}

func check() int {
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Println("plan-issue: cannot find the repository root:", err)
		return 2
	}
	files, faults, err := planissue.Check(strings.TrimSpace(string(root)))
	if err != nil {
		fmt.Println("plan-issue:", err)
		return 2
	}
	for _, f := range faults {
		fmt.Println("plan-issue:", f)
	}
	fmt.Printf("plan-issue: %d fault(s) in %d row(s) made from issues\n", len(faults), files)
	return min(len(faults), 1)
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
