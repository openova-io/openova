package main

// ownci skip: the one way a selected workflow leaves a run without being run. It moves the workflow's
// lines from the run's selection.tsv (what the run takes on) to skippedFile beside it, and prints the
// names of its jobs, which the caller posts as skipped. ci-gate and ownci settle read that file and
// no other list (headRound), so
//   - a workflow that is skipped here is never waited for;
//   - a workflow that leaves selection.tsv in any other way is waited for: ci-gate stays pending;
//   - a job that a run still takes on is judged, whatever skippedFile says.
//
// Which workflows are skipped is the rule of host-jobs.txt (installs.go), read from the deployed
// runner and never from the checkout of the pull request.

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const skippedFile = "skipped.tsv"

func runSkip(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("skip", flag.ContinueOnError)
	run := fl.String("run", "", "the run folder (selection.tsv)")
	wf := fl.String("workflow", "", "file name of the workflow under .github/workflows")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *run == "" || *wf == "" || fl.NArg() != 0 {
		return fmt.Errorf("usage: ownci skip -run D -workflow W")
	}
	names, err := skipWorkflow(*run, *wf)
	if err != nil {
		return err
	}
	for _, n := range names {
		if _, err := fmt.Fprintln(stdout, n); err != nil {
			return err
		}
	}
	return nil
}

// skipWorkflow returns the names of the jobs it moved, each once. The record is written first: when
// the second write fails the run still takes the workflow on, and the gate judges it.
func skipWorkflow(run, wf string) ([]string, error) {
	selection, record := filepath.Join(run, "selection.tsv"), filepath.Join(run, skippedFile)
	b, err := os.ReadFile(selection) //nolint:gosec // G304: a file of the run folder
	if err != nil {
		return nil, err
	}
	var stay, move strings.Builder
	var names []string
	for l := range strings.Lines(string(b)) {
		f := strings.Split(strings.TrimSuffix(l, "\n"), "\t")
		if len(f) < 5 || f[1] != wf {
			stay.WriteString(l)
			continue
		}
		move.WriteString(l)
		if !slices.Contains(names, f[4]) {
			names = append(names, f[4])
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	was, err := os.ReadFile(record) //nolint:gosec // G304: a file of the run folder
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := replaceFile(record, string(was)+move.String()); err != nil {
		return nil, err
	}
	return names, replaceFile(selection, stay.String())
}

// replaceFile writes a file whole or not at all.
func replaceFile(path, text string) error {
	if err := os.WriteFile(path+".new", []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// skippedIn are the workflows a run folder recorded as skipped; none without the file.
func skippedIn(run string) (map[string]bool, error) {
	jobs, err := readSelection(filepath.Join(run, skippedFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := map[string]bool{}
	for _, j := range jobs {
		out[j.File] = true
	}
	return out, nil
}
