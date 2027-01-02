package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// A workflow as yq prints it in JSON. Only the fields the selection reads.
type workflow struct {
	Name        string                     `json:"name"`
	On          json.RawMessage            `json:"on"`
	Permissions json.RawMessage            `json:"permissions"`
	Jobs        map[string]json.RawMessage `json:"jobs"`
	JobOrder    []string                   `json:"-"`
}

type job struct {
	Name        string          `json:"name"`
	RunsOn      json.RawMessage `json:"runs-on"`
	Uses        string          `json:"uses"`
	Permissions json.RawMessage `json:"permissions"`
	Needs       json.RawMessage `json:"needs"`
	Strategy    struct {
		Matrix json.RawMessage `json:"matrix"`
	} `json:"strategy"`
}

// prFilter is the value of on.pull_request.
type prFilter struct {
	Branches       []string `json:"branches"`
	BranchesIgnore []string `json:"branches-ignore"`
	Paths          []string `json:"paths"`
	PathsIgnore    []string `json:"paths-ignore"`
	Types          []string `json:"types"`
	Tags           []string `json:"tags"`
	TagsIgnore     []string `json:"tags-ignore"`
}

// eventName is the event the selection plays: pull_request (the default), push (a commit on a
// branch; -base-ref names the branch) or workflow_dispatch (no filters).
var eventName = "pull_request"

// selection is one line of the output of `ownci select`.
type selection struct {
	Decision   string // run or skip
	File       string // file name under .github/workflows
	JobID      string // "-" for a workflow that does not run
	Mode       string // light (a job container), host (the machine itself), none, refused (refuse)
	Name       string // the job's name as written (it may hold ${{ matrix.* }}); the id when it has none
	MatrixKeys string // the matrix keys in the order the file declares them, comma separated
	Needs      string // the jobs it needs, comma separated
	Reason     string
}

// pathsNotApplied names the workflows whose on.<event>.paths and paths-ignore are not applied
// (ownci select -any-paths): run-main.sh runs every workflow it names on main.
var pathsNotApplied = map[string]bool{}

func runSelect(args []string) error {
	fs := flag.NewFlagSet("select", flag.ContinueOnError)
	repo := fs.String("repo", ".", "checkout of the repository")
	changedFile := fs.String("changed", "", "file with the changed paths, one per line")
	baseRef := fs.String("base-ref", "main", "base branch of the pull request; with -event push, the branch pushed")
	event := fs.String("event", "pull_request", "pull_request, push or workflow_dispatch")
	action := fs.String("action", "synchronize", "activity type of the pull_request event")
	hostFile := fs.String("host-jobs", "", "file of '<workflow file> <job id>' lines that run on the machine itself")
	skipFile := fs.String("not-run", "", "file of '<workflow file> <reason>' lines of workflows this machine does not run")
	all := fs.Bool("all", false, "also print the workflows that do not run")
	anyPaths := fs.String("any-paths", "", "comma-separated workflow files whose path filters are not applied (run-main.sh: every workflow it names runs)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pathsNotApplied = map[string]bool{}
	for _, f := range strings.Split(*anyPaths, ",") {
		if f = strings.TrimSpace(f); f != "" {
			pathsNotApplied[f] = true
		}
	}
	if *event != "pull_request" && *event != "push" && *event != "workflow_dispatch" {
		return fmt.Errorf("-event must be pull_request, push or workflow_dispatch")
	}
	eventName = *event
	changed, err := readLines(*changedFile)
	if err != nil {
		return err
	}
	host, err := readHostJobs(*hostFile)
	if err != nil {
		return err
	}
	notRun, err := readNotRun(*skipFile)
	if err != nil {
		return err
	}
	sels, err := selectRepo(*repo, changed, *baseRef, *action, host, notRun)
	if err != nil {
		return err
	}
	return writeSelection(os.Stdout, sels, *all)
}

// writeSelection prints the list of checks. A list that was not written whole is an error: the round
// takes its checks from it, and a check that is missing there is one nobody waits for. The whole list
// (all) ends with a line that counts the lines before it, by which a reader knows that none is missing
// (wholeList).
func writeSelection(out io.Writer, sels []selection, all bool) error {
	w, n := bufio.NewWriter(out), 0
	for _, s := range sels {
		if s.Decision != "run" && !all {
			continue
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Decision, s.File, s.JobID, s.Mode, s.Name, s.MatrixKeys, s.Needs, s.Reason); err != nil {
			return fmt.Errorf("the list of checks was cut off: %w", err)
		}
		n++
	}
	if all {
		_, _ = fmt.Fprintf(w, "%s%d\n", listEnd, n) // Flush gives the error of every write before it
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("the list of checks was cut off: %w", err)
	}
	return nil
}

// listEnd begins the last line of a whole list; the number of the lines before it follows.
const listEnd = "end\t"

// wholeList says that the file holds a list as writeSelection ended it: no line is missing. A list that
// an older runner wrote has no such end, so nobody can say it of that one.
func wholeList(path string) (bool, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file the caller names on the command line
	if err != nil {
		return false, err
	}
	lines := strings.Split(string(b), "\n")
	n := len(lines) - 2 // the end and what follows its line break
	return n >= 0 && lines[n+1] == "" && lines[n] == listEnd+strconv.Itoa(n), nil
}

// readHostJobs reads the '<workflow file> <job id>' lines of the jobs that run on the machine.
func readHostJobs(path string) (map[string]bool, error) {
	lines, err := readLines(path)
	host := map[string]bool{}
	for _, l := range lines {
		if f := strings.Fields(l); len(f) >= 2 {
			host[f[0]+" "+f[1]] = true
		}
	}
	return host, err
}

// readNotRun reads the '<workflow file> <reason>' lines of the workflows this machine does not run.
func readNotRun(path string) (map[string]string, error) {
	lines, err := readLines(path)
	notRun := map[string]string{}
	for _, l := range lines {
		if f, reason, ok := strings.Cut(l, " "); ok {
			notRun[f] = strings.TrimSpace(reason)
		}
	}
	return notRun, err
}

// selectRepo decides for every workflow file of the checkout, in the order of the folder.
func selectRepo(repo string, changed []string, baseRef, action string, host map[string]bool, notRun map[string]string) ([]selection, error) {
	dir := filepath.Join(repo, ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []selection
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || (!strings.HasSuffix(n, ".yml") && !strings.HasSuffix(n, ".yaml")) {
			continue
		}
		raw, err := yqJSON(filepath.Join(dir, n))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		sels, err := selectWorkflow(n, raw, changed, baseRef, action, host)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		if reason, ok := notRun[n]; ok && len(sels) > 0 && sels[0].Decision == "run" {
			sels = []selection{{Decision: "skip", File: n, JobID: "-", Mode: "none", Name: "-", MatrixKeys: "-", Needs: "-", Reason: "applies, not run here: " + reason}}
		}
		out = append(out, sels...)
	}
	return out, nil
}

func readLines(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file the caller names on the command line
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out, nil
}

func yqJSON(path string) ([]byte, error) {
	cmd := exec.Command("yq", "-o=json", ".", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("yq: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// selectWorkflow decides for one workflow file, given in JSON.
func selectWorkflow(file string, raw []byte, changed []string, baseRef, action string, host map[string]bool) ([]selection, error) {
	var wf workflow
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	wf.JobOrder = orderedKeys(top["jobs"])
	skip := func(reason string) []selection {
		return []selection{{Decision: "skip", File: file, JobID: "-", Mode: "none", Name: "-", MatrixKeys: "-", Needs: "-", Reason: reason}}
	}
	triggers, err := parseOn(wf.On)
	if err != nil {
		return nil, err
	}
	prRaw, ok := triggers[eventName]
	if !ok {
		return skip("no " + eventName + " trigger"), nil
	}
	var pf prFilter
	if len(prRaw) > 0 && string(prRaw) != "null" {
		if err := json.Unmarshal(prRaw, &pf); err != nil {
			return nil, fmt.Errorf("on.%s: %w", eventName, err)
		}
	}
	if eventName == "pull_request" {
		types := pf.Types
		if len(types) == 0 {
			types = []string{"opened", "synchronize", "reopened"}
		}
		if !contains(types, action) {
			return skip("activity type " + action + " is not in on.pull_request.types"), nil
		}
	} else if (len(pf.Tags) > 0 || len(pf.TagsIgnore) > 0) && len(pf.Branches) == 0 && len(pf.BranchesIgnore) == 0 {
		// A push filter that names only tags does not run for a branch.
		return skip("on.push names tags only"), nil
	}
	if len(pf.Branches) > 0 && !matchList(pf.Branches, baseRef) {
		return skip("branch " + baseRef + " is not in on." + eventName + ".branches"), nil
	}
	if len(pf.BranchesIgnore) > 0 && matchList(pf.BranchesIgnore, baseRef) {
		return skip("branch " + baseRef + " is in on." + eventName + ".branches-ignore"), nil
	}
	pathReason := ""
	switch {
	case pathsNotApplied[file]:
		pathReason = "path filter not applied (named by run-main.sh)"
	case len(pf.Paths) > 0:
		hit := ""
		for _, f := range changed {
			if matchList(pf.Paths, f) {
				hit = f
				break
			}
		}
		if hit == "" {
			return skip("no changed path matches on." + eventName + ".paths"), nil
		}
		pathReason = "paths: " + hit
	case len(pf.PathsIgnore) > 0:
		hit := ""
		for _, f := range changed {
			if !matchList(pf.PathsIgnore, f) {
				hit = f
				break
			}
		}
		if hit == "" && len(changed) > 0 {
			return skip("every changed path matches on." + eventName + ".paths-ignore"), nil
		}
		pathReason = "paths-ignore leaves " + hit
	default:
		pathReason = "no path filter"
	}
	// A workflow that asks to write runs as GitHub ran it on a pull request: its publishing
	// steps are conditioned on another event or on a ref (not-run.txt names those that are not),
	// and the token its jobs get here cannot write (job-secrets.txt). The reason names the writes.
	if w := writes(wf.Permissions); len(w) > 0 {
		pathReason += "; asks to write " + strings.Join(w, ",")
	}
	var out []selection
	refused := ""
	for _, id := range wf.JobOrder {
		var j job
		if err := json.Unmarshal(wf.Jobs[id], &j); err != nil {
			return nil, fmt.Errorf("job %s: %w", id, err)
		}
		s := selection{Decision: "run", File: file, JobID: id, Mode: "light", Name: j.Name, Reason: pathReason}
		if s.Name == "" {
			s.Name = id
		}
		s.Name = strings.Join(strings.Fields(s.Name), " ")
		// Only a pull request's round posts statuses at the head: a push, a dispatch and run-main.sh
		// (-any-paths) post none, and take the name as it is.
		mark := ""
		if eventName == "pull_request" && !pathsNotApplied[file] {
			mark = markLike(s.Name)
		}
		if mark != "" {
			refused = fmt.Sprintf("job %s needs another name: %q can begin like the runner's own mark %q", id, s.Name, mark)
			s.Name = "refused: " + file + " " + id
		}
		s.MatrixKeys = "-"
		if keys := matrixKeys(j.Strategy.Matrix); mark == "" && len(keys) > 0 {
			s.MatrixKeys = strings.Join(keys, ",")
		}
		s.Needs = "-"
		if needs := stringList(j.Needs); len(needs) > 0 {
			s.Needs = strings.Join(needs, ",")
		}
		if j.Uses != "" {
			s.Reason += "; reusable workflow " + j.Uses
		}
		if w := writes(j.Permissions); len(w) > 0 {
			s.Reason += "; job asks to write " + strings.Join(w, ",")
		}
		if host[file+" "+id] {
			s.Mode = "host"
		}
		if ro := runsOn(j.RunsOn); ro != "" && !strings.HasPrefix(ro, "ubuntu-") && j.Uses == "" {
			s.Mode = "none"
			s.Reason += "; runs-on " + ro + " has no image here"
		}
		out = append(out, s)
	}
	if refused != "" {
		refuse(out, refused)
	}
	return out, nil
}

// modeRefused is the mode of a job that is selected and may not run. Its check ends as an error with the
// reason (queueRefused), so its round is never green.
const modeRefused = "refused"

// refuse refuses one workflow file, which runs whole or not at all. Every other workflow of the list
// runs: one value in one file does not take the list from the rest.
func refuse(jobs []selection, why string) {
	for i := range jobs {
		jobs[i].Mode, jobs[i].Reason = modeRefused, why
	}
}

// parseOn reads `on` as a string, a list or a map, into trigger -> its value.
func parseOn(raw json.RawMessage) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if len(raw) == 0 {
		return out, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		out[s] = nil
		return out, nil
	}
	var l []string
	if json.Unmarshal(raw, &l) == nil {
		for _, t := range l {
			out[t] = nil
		}
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("on: %w", err)
	}
	return out, nil
}

// writes names every permission a workflow or job asks to write (contents, packages,
// pull-requests, id-token, ..., or write-all). Such a workflow never runs here: with this
// machine's token it would publish, push or write on GitHub.
func writes(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "write-all" {
			return []string{"write-all"}
		}
		return nil
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var out []string
	for k, v := range m {
		if v == "write" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// stringList reads a value that is one string or a list of strings.
func stringList(raw json.RawMessage) []string {
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return []string{s}
	}
	var l []string
	if json.Unmarshal(raw, &l) == nil {
		return l
	}
	return nil
}

func runsOn(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var l []string
	if json.Unmarshal(raw, &l) == nil && len(l) > 0 {
		return l[0]
	}
	return ""
}

// matrixKeys lists the keys of strategy.matrix in the order of the file, without include and exclude.
func matrixKeys(raw json.RawMessage) []string {
	var out []string
	for _, k := range orderedKeys(raw) {
		if k != "include" && k != "exclude" {
			out = append(out, k)
		}
	}
	return out
}

// orderedKeys returns the keys of a JSON object in the order they appear.
func orderedKeys(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	t, err := dec.Token()
	if err != nil || t != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys
		}
		k, _ := t.(string)
		keys = append(keys, k)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return keys
		}
	}
	return keys
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// matchList applies a filter list of GitHub in order: a pattern that starts with ! excludes
// what an earlier pattern included. The last pattern that matches decides.
func matchList(patterns []string, path string) bool {
	in := false
	for _, p := range patterns {
		if strings.HasPrefix(p, "!") {
			if globMatch(p[1:], path) {
				in = false
			}
		} else if globMatch(p, path) {
			in = true
		}
	}
	return in
}

var globCache = map[string]*regexp.Regexp{}

// globMatch matches a path against one filter pattern of GitHub: * any characters but /,
// ** any characters, **/ any number of folders (none too), ? zero or one of the preceding
// character, + one or more of it, [..] one character of a set.
func globMatch(pattern, path string) bool {
	re, ok := globCache[pattern]
	if !ok {
		re = regexp.MustCompile(globRegexp(pattern))
		globCache[pattern] = re
	}
	return re.MatchString(path)
}

func globRegexp(p string) string {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?', '+':
			b.WriteByte(c)
		case '[':
			end := strings.IndexByte(p[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			b.WriteString("[" + p[i+1:i+1+end] + "]")
			i += end + 1
		case '.', '(', ')', '|', '^', '$', '{', '}', '\\', ']':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteString("$")
	return b.String()
}

func runMatch(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: ownci match <pattern>... <path>")
	}
	pats, path := args[:len(args)-1], args[len(args)-1]
	if matchList(pats, path) {
		fmt.Println("match")
		return nil
	}
	fmt.Println("no match")
	os.Exit(3)
	return nil
}

// sortedKeys is used by the watcher for a stable key of a matrix combination.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
