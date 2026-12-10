package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// keptJob is a job that succeeded in an earlier try of a workflow in the same run folder
// (kept-<workflow>.jsonl, one JSON object a line, written by the watcher when the job ends): a
// later try of the workflow (the run again of run-workflow.sh, a full-disk requeue) does not
// start it again. Its outputs (the ::set-output lines act logged for each of its steps) are
// handed to the jobs that need it by its stub (stubJob), and its status stays the success it had.
type keptJob struct {
	Job     string                       `json:"job"`
	Context string                       `json:"context"`
	Seconds int                          `json:"seconds"`
	Log     string                       `json:"log"`
	Try     int                          `json:"try"`
	Outputs map[string]map[string]string `json:"outputs,omitempty"`
}

// readKept reads the kept jobs of a workflow, the last line of a job winning; a missing file is
// none.
func readKept(path string) (map[string]keptJob, error) {
	out := map[string]keptJob{}
	if path == "" {
		return out, nil
	}
	lines, err := readLines(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		var k keptJob
		if json.Unmarshal([]byte(l), &k) == nil && k.Job != "" {
			out[k.Job] = k
		}
	}
	return out, nil
}

// appendKept adds one kept job to the file, under its lock. A write that fails leaves no part of
// the line: on a full disk a short write left half a line, which leak-check.sh reads as a leak
// (a kept file jq cannot parse is a hit) and whose failure status then took the place of the
// workflow's full-disk requeue (third review of pull request 9653, finding 2).
func appendKept(path string, k keptJob) error {
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: the kept file the caller names
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err = keptWrite(f, append(b, '\n')); err != nil {
		if terr := f.Truncate(st.Size()); terr != nil {
			return fmt.Errorf("%w; the part written stays: %v", err, terr)
		}
	}
	return err
}

// keptWrite writes a line of a kept file (a test makes it fail half way).
var keptWrite = func(f *os.File, b []byte) (int, error) { return f.Write(b) }

var stepOutputRe = regexp.MustCompile(`^\$\{\{\s*steps\.([A-Za-z_][A-Za-z0-9_-]*)\.outputs\.[A-Za-z_][A-Za-z0-9_-]*\s*\}\}$`)

// keepable is true for a job whose success can be handed on: it has no matrix, calls no
// reusable workflow, and each of its outputs is exactly ${{ steps.<id>.outputs.<name> }} of a
// run: step of it, whose outputs act logs as the step writes them. Any other job runs again.
func keepable(d *jobDef) bool {
	if d == nil || d.Matrix {
		return false
	}
	if _, ok := d.Raw["uses"]; ok {
		return false
	}
	for _, v := range d.Outputs {
		m := stepOutputRe.FindStringSubmatch(strings.TrimSpace(v))
		if m == nil || !d.RunSteps[m[1]] {
			return false
		}
	}
	return true
}

// keptLabel is the runs-on of a stub: run-workflow.sh maps it to the machine itself
// (-P ownci-kept=-self-hosted), so a stub makes no job container.
const keptLabel = "ownci-kept"

// keptOutScript writes the recorded outputs of one step: OWNCI_OUT holds them in the form of
// GITHUB_OUTPUT, in base64, so that no recorded value is ever read as an expression or as shell.
const keptOutScript = `printf '%s' "$OWNCI_OUT" | base64 -d >> "$GITHUB_OUTPUT"`

// stubJob is a kept job as the next try runs it: its name, needs, if and outputs as they were,
// on the machine itself, with one step per step whose outputs were recorded, of the same id,
// writing the same outputs. act evaluates the job's outputs and the jobs that need it as on the
// first try.
func stubJob(d *jobDef, outs map[string]map[string]string) map[string]any {
	stub := map[string]any{"runs-on": keptLabel}
	for _, k := range []string{"name", "needs", "if", "outputs"} {
		if v, ok := d.Raw[k]; ok {
			stub[k] = v
		}
	}
	ids := make([]string, 0, len(outs))
	for id := range outs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	steps := []map[string]any{{"name": "the success of an earlier try is kept (ownci keep)", "shell": "bash", "run": "true"}}
	for _, id := range ids {
		steps = append(steps, map[string]any{
			"id": id, "name": "outputs of " + id + " (kept)", "shell": "bash",
			"env": map[string]string{"OWNCI_OUT": base64.StdEncoding.EncodeToString([]byte(outputFile(outs[id])))},
			"run": keptOutScript,
		})
	}
	stub["steps"] = steps
	return stub
}

// outputFile is the GITHUB_OUTPUT form of one step's outputs: name<<delimiter, the value, the
// delimiter, with a delimiter that occurs in no value.
func outputFile(outs map[string]string) string {
	names := make([]string, 0, len(outs))
	for n := range outs {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		v := outs[n]
		sum := sha256.Sum256([]byte(n + "\x00" + v))
		delim := "ownci_" + hex.EncodeToString(sum[:8])
		for strings.Contains(v, delim) {
			delim += "_"
		}
		fmt.Fprintf(&b, "%s<<%s\n%s\n%s\n", n, delim, v, delim)
	}
	return b.String()
}

// runKeep replaces, in the workflow file act will run, every kept job of the workflow by its
// stub (keepJobs). Its output is the id of each job it replaced, one a line, and nothing else:
// run-workflow.sh maps ownci-kept to the machine itself only when it printed one (keep_jobs,
// tries.sh). It exits 1, the file unchanged, when a job cannot be replaced, and run-workflow.sh
// then runs every job again.
func runKeep(args []string) error {
	fl := flag.NewFlagSet("keep", flag.ContinueOnError)
	keptPath := fl.String("kept", "", "kept-<workflow>.jsonl of the run")
	file := fl.String("file", "", "the workflow file act will run (run-workflow.sh's copy)")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *keptPath == "" || *file == "" {
		return fmt.Errorf("usage: ownci keep -kept K -file F")
	}
	ids, err := keepJobs(*keptPath, *file)
	if err != nil {
		return err
	}
	for _, id := range ids {
		fmt.Println(id)
	}
	return nil
}

// keepJobs replaces every kept job of the workflow by its stub, with yq one job at a time on a
// copy of the file that takes its place only when every one was replaced, and gives the ids it
// replaced. It refuses, the file unchanged, a kept job that cannot be handed on, and a workflow
// with a job of its own on runs-on ownci-kept: the mapping of that label to the machine would
// run that job outside a container (second review of pull request 9653, finding 4).
func keepJobs(keptPath, file string) ([]string, error) {
	kept, err := readKept(keptPath)
	if err != nil {
		return nil, err
	}
	raw, err := yqJSON(file)
	if err != nil {
		return nil, err
	}
	defs, err := parseDefs(raw)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(kept))
	for id := range kept {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !keepable(defs[id]) {
			return nil, fmt.Errorf("the kept job %s cannot be handed on (it is not in %s, or has a matrix or outputs of an action's step)", id, file)
		}
	}
	for id, d := range defs {
		if _, ok := kept[id]; !ok && onKeptLabel(d.Raw["runs-on"]) {
			return nil, fmt.Errorf("the job %s of %s runs on %s itself: no job is kept, so that it never runs on the machine", id, file, keptLabel)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	fi, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(file) //nolint:gosec // G304: the workflow file the caller names
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".ownci-keep-*"+filepath.Ext(file))
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmp.Name(), fi.Mode().Perm()); err != nil {
		return nil, err
	}
	for _, id := range ids {
		stub, err := json.Marshal(stubJob(defs[id], kept[id].Outputs))
		if err != nil {
			return nil, err
		}
		cmd := exec.Command("yq", "-i", ".jobs[strenv(OWNCI_KEEP_JOB)] = env(OWNCI_KEEP_STUB)", tmp.Name()) //nolint:gosec // G204: a fixed expression, the values in the environment
		cmd.Env = append(os.Environ(), "OWNCI_KEEP_JOB="+id, "OWNCI_KEEP_STUB="+string(stub))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("yq: %v: %s", err, strings.TrimSpace(stderr.String()))
		}
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		return nil, err
	}
	for _, id := range ids {
		fmt.Fprintf(os.Stderr, "ownci keep: %s (%s) succeeded in try %d: it is not started again, its outputs are handed on\n", id, kept[id].Context, kept[id].Try)
	}
	return ids, nil
}

// onKeptLabel is true for a runs-on that names keptLabel: a label, a list of them, or a group's
// labels.
func onKeptLabel(raw json.RawMessage) bool {
	labels := stringList(raw)
	var group struct {
		Labels json.RawMessage `json:"labels"`
	}
	if json.Unmarshal(raw, &group) == nil && group.Labels != nil {
		labels = append(labels, stringList(group.Labels)...)
	}
	return contains(labels, keptLabel)
}
