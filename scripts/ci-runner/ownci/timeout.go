package main

// ownci timeout: how long one run of a workflow may take before run-workflow.sh ends it
// (timeout(1) around ownci watch and act). The machine's limit is OWNCI_WORKFLOW_TIMEOUT (4h when
// unset); push-run.txt may state another one for one workflow, on that workflow's run line:
//
//	<workflow file> timeout=<whole number><s|m|h|d>
//
// so a flight of several hours is allowed for that workflow only, up to the tool's bound
// (maxTimeout, runlist.go). A workflow whose line states none, one that push-run.txt does not
// run, and every pull-request run get the machine's limit, as before. In push mode the whole
// list is read with parseRunList, the parser `ownci publishes` uses: a line it refuses (a limit
// timeout(1) would not take or above the bound, another word, a workflow listed twice) refuses
// the run (exit 2).

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// runTimeout prints the limit of one run: the one push-run.txt states for the workflow in push
// mode, otherwise -default. Exit 2 refuses the run; the message is on stderr.
func runTimeout(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("timeout", flag.ContinueOnError)
	fl.SetOutput(stderr)
	list := fl.String("list", "", "push-run.txt")
	wf := fl.String("workflow", "", "the workflow's file name")
	event := fl.String("event-name", "", "the event act plays (pull_request, push or workflow_dispatch)")
	def := fl.String("default", "", "the machine's limit (OWNCI_WORKFLOW_TIMEOUT, 4h)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	refuse := func(msg string) int {
		_, _ = fmt.Fprintln(stderr, msg)
		return 2
	}
	if *list == "" || *wf == "" || *event == "" || *def == "" {
		return refuse("usage: ownci timeout -list <push-run.txt> -workflow <file> -event-name <event> -default <limit>")
	}
	limit := ""
	if pushEvent(*event) {
		f, err := os.Open(filepath.Clean(*list))
		if err != nil {
			return refuse("run-workflow: " + err.Error())
		}
		defer func() { _ = f.Close() }()
		l, err := parseRunList(f, filepath.Base(*list))
		if err != nil {
			return refuse("run-workflow: " + err.Error())
		}
		for _, r := range l.runs {
			if r.workflow == *wf {
				limit = r.timeout
			}
		}
	}
	if limit == "" {
		limit = *def
	} else {
		_, _ = fmt.Fprintf(stderr, "run-workflow: %s may run %s (push-run.txt), in place of the machine's %s\n", *wf, limit, *def)
	}
	if _, err := fmt.Fprintln(stdout, limit); err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	return 0
}
