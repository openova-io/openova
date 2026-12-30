package main

// ownci secrets: which secrets a workflow receives on this runner, and from which file
// (run-workflow.sh). The list is job-secrets.txt (pull requests) or push-secrets.txt (pushes
// and dispatches of main); each line is
//
//	<workflow file or *> <secret name> <root-only file on the runner> [unless-dry-run]
//
// A line marked unless-dry-run is left out when the workflow is dispatched with the input
// dry_run set to true: such a run needs neither the secret nor its file. Only a line of the cut
// (cutWorkflow, the one workflow with a dry_run input) may carry the mark: on a build's line or
// a "*" line, an event with dry_run true would start that workflow without the secret (a build
// without its signing key) and the check of the secret's file would be skipped, so the list is
// refused. A workflow's own line for a name stands in for the "*" line of that name: the cut's
// marked GITHUB_TOKEN line keeps the API token from a dry cut while every other workflow is
// given it by "*"; a dry cut is handed the registry credential only. Every other line selected
// must have its file, or the workflow does not
// start ("is missing"). A file that holds white space alone, so a line end alone, is missing too:
// the runner reads the value without its line end and would pass on an empty one. The value itself
// is never printed.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// unlessDryRun is the one word a line may carry after its file, and only a line of cutWorkflow.
const unlessDryRun = "unless-dry-run"

// cutWorkflow is the cut of a release candidate, the one workflow with a dry_run input.
const cutWorkflow = "cut-release-candidate.yaml"

var secretNameRE = regexp.MustCompile(`^[A-Z0-9_]+$`)

// secretLine is one line of a secrets list: `ownci secrets` and `ownci publishes` (publish.go)
// both read the list through parseSecrets.
type secretLine struct {
	workflow, name, file string
	line                 int
	unlessDryRun         bool
}

// plannedSecret is one secret a workflow receives: its name and the file act reads it from.
type plannedSecret struct {
	name, file string
}

// parseSecrets reads a secrets list; base names the list in its messages.
func parseSecrets(r io.Reader, base string) ([]secretLine, error) {
	var lines []secretLine
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 3 || len(f) > 4 || (len(f) == 4 && f[3] != unlessDryRun) {
			return nil, fmt.Errorf("bad line %d of %s: %q (<workflow file or *> <secret name> <file> [%s])", n, base, sc.Text(), unlessDryRun)
		}
		if !secretNameRE.MatchString(f[1]) {
			return nil, fmt.Errorf("bad secret name '%s' in %s", f[1], base)
		}
		if len(f) == 4 && f[0] != cutWorkflow {
			return nil, fmt.Errorf("line %d of %s marks %s of %s %s: only a line of %s (the one workflow with a dry_run input) may; on this line an event with dry_run true would start %s without %s and never check %s",
				n, base, f[1], f[0], unlessDryRun, cutWorkflow, f[0], f[1], f[2])
		}
		lines = append(lines, secretLine{workflow: f[0], name: f[1], file: f[2], line: n, unlessDryRun: len(f) == 4})
	}
	return lines, sc.Err()
}

// planSecrets is what the workflow wf receives: every line for wf, and every line for every
// workflow ("*") whose name wf has no line of its own for, less the lines marked unless-dry-run
// on a dry run. A secret whose file is missing or empty refuses the run with the message
// run-workflow.sh has always given, except GITHUB_TOKEN, whose file run-workflow.sh reads
// itself. left is what a dry run is not handed.
func planSecrets(lines []secretLine, wf string, dry bool, present func(string) bool) (plan []plannedSecret, left []string, err error) {
	own := map[string]bool{}
	for _, l := range lines {
		if l.workflow == wf {
			own[l.name] = true
		}
	}
	for _, l := range lines {
		if l.workflow != wf && (l.workflow != "*" || own[l.name]) {
			continue
		}
		if dry && l.unlessDryRun {
			left = append(left, l.name)
			continue
		}
		if l.name != "GITHUB_TOKEN" && !present(l.file) {
			return nil, nil, fmt.Errorf("run-workflow: the secret %s of %s: %s is missing", l.name, wf, l.file)
		}
		plan = append(plan, plannedSecret{name: l.name, file: l.file})
	}
	return plan, left, nil
}

// dispatchedDry tells whether the event dispatches the workflow with dry_run true. act gives a
// boolean input the value (input == "true"), so only the string "true" is a dry run; an event
// that cannot be read is not one, and then every secret is needed.
func dispatchedDry(eventFile string) bool {
	b, err := os.ReadFile(eventFile) //nolint:gosec // G304: the event file the caller names on the command line
	if err != nil {
		return false
	}
	var ev struct {
		Inputs map[string]any `json:"inputs"`
	}
	if json.Unmarshal(b, &ev) != nil {
		return false
	}
	v, ok := ev.Inputs["dry_run"].(string)
	return ok && v == "true"
}

// fileHasContent tells whether a secret's file holds a value: more than white space, because
// run-workflow.sh reads it without its line end.
func fileHasContent(path string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file the secrets list names
	return err == nil && len(bytes.TrimSpace(b)) > 0
}

// runSecrets prints one "<name> <file>" line per secret the workflow receives. Exit 2 refuses
// the run; the message is on stderr.
func runSecrets(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("secrets", flag.ContinueOnError)
	fl.SetOutput(stderr)
	file := fl.String("file", "", "the secrets list (job-secrets.txt or push-secrets.txt)")
	wf := fl.String("workflow", "", "the workflow's file name")
	event := fl.String("event", "", "the event act runs the workflow with (inputs.dry_run)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	// refuse says why the run does not start; a message that cannot be written changes nothing.
	refuse := func(msg string) int {
		_, _ = fmt.Fprintln(stderr, msg)
		return 2
	}
	if *file == "" || *wf == "" {
		return refuse("usage: ownci secrets -file <list> -workflow <file> [-event <event.json>]")
	}
	b, err := os.ReadFile(*file) //nolint:gosec // G304: the list the caller names on the command line
	if err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	lines, err := parseSecrets(bytes.NewReader(b), filepath.Base(*file))
	if err != nil {
		return refuse("run-workflow: " + err.Error())
	}
	plan, left, err := planSecrets(lines, *wf, *event != "" && dispatchedDry(*event), fileHasContent)
	if err != nil {
		return refuse(err.Error())
	}
	if len(left) > 0 {
		_, _ = fmt.Fprintf(stderr, "run-workflow: %s runs dry and is not handed %s\n", *wf, strings.Join(left, " "))
	}
	// A plan that is not written whole is no plan: the run does not start.
	for _, p := range plan {
		if _, err := fmt.Fprintln(stdout, p.name, p.file); err != nil {
			return refuse("run-workflow: " + err.Error())
		}
	}
	return 0
}
