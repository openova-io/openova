package main

// ownci tested: what a round proved, and of which main. run-pr.sh calls it when a round has ended;
// the record is kept on the home machine (the first of /etc/ownci/machines), and each new record
// starts the queue that merges there (merge.go).

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	testedDir = "/var/lib/ci/tested"
	// testedKept is how long a record nobody wrote stays: longer than poll.sh checks a pull request
	// nobody updates.
	testedKept = 30 * 24 * time.Hour
)

// A base is the main a round ran on: the commit of main, and after it the heads that were merged
// into it first, in that order: "<main>[+<head>...]".
var baseShape = regexp.MustCompile(`^[0-9a-f]{40}(\+[0-9a-f]{40})*$`)

// testedRow is the newest result of one workflow of a head: green or red, on which base. The row of a
// round that has ended has the workflow "-" and the state "ended", one for each base.
type testedRow struct {
	Workflow, State, Base string
	At                    int64
}

func (r testedRow) line() string {
	return strings.Join([]string{r.Workflow, r.State, r.Base, strconv.FormatInt(r.At, 10)}, "\t") + "\n"
}

func (r testedRow) key() string {
	if r.Workflow == "-" {
		return "-" + r.Base
	}
	return r.Workflow
}

func readTested(text string) ([]testedRow, error) {
	var out []testedRow
	for _, l := range strings.Split(text, "\n") {
		if l == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) != 4 || f[0] == "" || !baseShape.MatchString(f[2]) || (f[1] != "green" && f[1] != "red" && f[1] != "ended") {
			return nil, fmt.Errorf("not a line of a tested round: %q", l)
		}
		at, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("not a line of a tested round: %q", l)
		}
		out = append(out, testedRow{Workflow: f[0], State: f[1], Base: f[2], At: at})
	}
	return out, nil
}

// testedRows judges a round from its results: a workflow is green when every job selected of it passed in
// its latest try. Anything else is red, also a job without a result (held, or its run died): only a later
// run of the workflow changes that.
func testedRows(selected []selJob, rows, unexpanded []result, base string, now int64) []testedRow {
	var out []testedRow
	seen := map[string]bool{}
	for _, j := range selected {
		if seen[j.File] {
			continue
		}
		seen[j.File] = true
		state := "green"
		if len(withoutVerdict(rows, unexpanded, selected, j.File)) > 0 ||
			slices.ContainsFunc(rows, func(r result) bool { return r.Workflow == j.File && !passed(r.State) }) {
			state = "red"
		}
		out = append(out, testedRow{Workflow: j.File, State: state, Base: base, At: now})
	}
	return append(out, testedRow{Workflow: "-", State: "ended", Base: base, At: now})
}

// recordTested joins the rows of a round to the record of the head: the newest of each key stays.
func recordTested(dir, sha string, next []testedRow) error {
	unlock, err := lockHead(dir, sha)
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(dir, sha+".tsv")
	b, err := os.ReadFile(path) //nolint:gosec // G304: the record of a commit
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	have, err := readTested(string(b))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	newest := map[string]testedRow{}
	for _, r := range append(have, next...) {
		if old, ok := newest[r.key()]; !ok || r.At >= old.At {
			newest[r.key()] = r
		}
	}
	keys := make([]string, 0, len(newest))
	for k := range newest {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var text strings.Builder
	for _, k := range keys {
		text.WriteString(newest[k].line())
	}
	if err := os.WriteFile(path+".new", []byte(text.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// startQueue starts the queue that merges in a systemd unit of its own. A second one waits for the lock
// of the first and then looks again, so no round that ended meanwhile is missed.
func startQueue(unit string) error {
	args := []string{"--quiet", "--collect", "--unit=" + unit,
		"--property=StandardOutput=append:/var/lib/ci/merge.log", "--property=StandardError=append:/var/lib/ci/merge.log",
		"--setenv=HOME=/root", "--setenv=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin",
		"/usr/local/bin/ownci", "merge"}
	out, err := exec.Command("systemd-run", args...).CombinedOutput() //nolint:gosec // G204: a unit name made here
	if err != nil {
		return fmt.Errorf("the queue that merges could not be started: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runTested(args []string) error {
	fl := flag.NewFlagSet("tested", flag.ContinueOnError)
	sha := fl.String("sha", "", "head commit")
	base := fl.String("base", "", "the main the round ran on: <main>[+<head>...]")
	selPath := fl.String("select", "", "the run's selection")
	results := fl.String("results", "", "the run's results.tsv")
	machines := fl.String("machines", "/etc/ownci/machines", "the machines file (its first machine keeps the records)")
	key := fl.String("key", "/root/.ssh/ownci_workers", "the key that reaches the other machines")
	dir := fl.String("dir", testedDir, "folder of the records")
	record := fl.Bool("record", false, "on the home machine: record the lines on standard input")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if !baseShape.MatchString(*sha) || strings.Contains(*sha, "+") || (!*record && !baseShape.MatchString(*base)) {
		return fmt.Errorf("usage: ownci tested -sha S -base <main>[+<head>...] -select F -results F")
	}
	var rows []testedRow
	if *record {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		if rows, err = readTested(string(b)); err != nil {
			return err
		}
		// The queue compares these times with its own, so they are this machine's.
		for i := range rows {
			rows[i].At = time.Now().UnixNano()
		}
	} else {
		selected, err := readSelection(*selPath)
		if err != nil {
			return err
		}
		got, unexpanded, err := readResults(*results)
		if err != nil {
			return err
		}
		rows = testedRows(selected, got, unexpanded, *base, time.Now().UnixNano())
		list, _ := os.ReadFile(*machines) //nolint:gosec // G304: the machines file; missing: this machine alone
		if name, addr := homeOf(string(list)); name != "" && name != machineName() {
			if addr == "" || addr == "local" {
				return fmt.Errorf("no address of the home machine %s in %s", name, *machines)
			}
			var in bytes.Buffer
			for _, r := range rows {
				in.WriteString(r.line())
			}
			ssh := sshCommand(*key)
			a := append(append([]string{}, ssh[1:]...), "root@"+addr, "/usr/local/bin/ownci", "tested", "-record", "-sha", *sha)
			cmd := exec.Command(ssh[0], a...) //nolint:gosec // G204: ssh to the home machine of the machines file
			cmd.Stdin, cmd.Stdout, cmd.Stderr = &in, os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("the record on the home machine %s: %v", name, err)
			}
			return nil
		}
	}
	if err := recordTested(*dir, *sha, rows); err != nil {
		return err
	}
	sweepLedgers(*dir, time.Now().Add(-testedKept))
	return startQueue(fmt.Sprintf("ownci-merge-%.12s-%d", *sha, time.Now().UnixNano()))
}
