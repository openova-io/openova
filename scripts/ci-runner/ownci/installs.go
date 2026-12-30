package main

// ownci installs: the install checks of host-jobs.txt, the lines whose third word is "install".
// The install-after-merge rule (README.md) judges them on main after merges: on a pull request
// they are skipped and ci-gate leaves them out. A pull request that changes one's own inputs is
// the exception: the check runs on its head and ci-gate judges it there, since nothing else
// proves that change before it merges. The own inputs of an install check are its workflow file
// (.github/workflows/<file>) and the GitHub path filters after the word "install" on its line:
//
//	<workflow file> <job id> install [<path filter>...]
//
// With -changed it prints the install checks whose own inputs a changed path matches
// (run-pr.sh writes them to the run's install-own.txt, which run-pr.sh, poll.sh and
// stop-installs.sh read); without it, every install check (run-main.sh -install).

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

func runInstalls(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("installs", flag.ContinueOnError)
	fl.SetOutput(stderr)
	hostFile := fl.String("host-jobs", "", "host-jobs.txt")
	changedFile := fl.String("changed", "", "file with the changed paths of a pull request, one per line")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *hostFile == "" || fl.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: ownci installs -host-jobs <host-jobs.txt> [-changed <file>]")
		return 2
	}
	lines, err := readLines(*hostFile)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "ownci installs:", err)
		return 1
	}
	var changed []string
	if *changedFile != "" {
		if changed, err = readLines(*changedFile); err != nil {
			_, _ = fmt.Fprintln(stderr, "ownci installs:", err)
			return 1
		}
	}
	for _, wf := range installChecks(lines, changed, *changedFile != "") {
		_, _ = fmt.Fprintln(stdout, wf)
	}
	return 0
}

// installChecks returns the workflow files of the install lines of host-jobs.txt, each once, in
// the order of the file: all of them, or with own only those whose own inputs a changed path
// matches.
func installChecks(hostJobs, changed []string, own bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range hostJobs {
		f := strings.Fields(l)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") || f[2] != "install" || seen[f[0]] {
			continue
		}
		if own && !ownInputChanged(append([]string{".github/workflows/" + f[0]}, f[3:]...), changed) {
			continue
		}
		seen[f[0]] = true
		out = append(out, f[0])
	}
	return out
}

func ownInputChanged(patterns, changed []string) bool {
	for _, p := range changed {
		if matchList(patterns, p) {
			return true
		}
	}
	return false
}
