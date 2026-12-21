package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ownci publishes: which workflows publish what a Sovereign pulls, and whether push mode
// (push-run.txt, push-secrets.txt) covers each of them.
//
// A workflow publishes when ANY of its jobs does one of these (every job is read, never only
// the first: access-controller-build.yaml runs a read-only test job first and pushes its image
// in its second job, build):
//
//   - the workflow or a job asks to write packages, or write-all: ghcr.io takes a push only
//     with packages: write (id-token alone is no evidence: a keyless VERIFY needs it too);
//   - a step uses docker/build-push-action with `push` set and not false;
//   - a step's run pushes, copies or signs into a registry or a release (docker, podman or
//     buildah push, buildx with --push, buildx imagetools create, helm push, oras push or cp,
//     cosign sign or attest, crane push or copy, skopeo copy or sync, ko build, publish,
//     resolve or apply, gh release create or upload), or a local action the step uses does
//     (its runs.steps), or a local workflow a job calls does.
//
// A script the run starts is not read: the scripts that push in this tree without one of the
// marks above push to a stand-in registry of a self-test or a local cluster (scripts/local-pack.sh
// helm push --plain-http, scripts/check-registry-drain.sh docker push 127.0.0.1:5139,
// scripts/ci/push-version-tag.sh --self-test), and reading them called six checks publishers.
//
// The check fails, naming the workflow, when a workflow that publishes is neither a run line
// nor a reasoned line ("# <workflow> <reason>") of push-run.txt, and when push-secrets.txt gives
// a workflow a secret name its file does not name as secrets.<NAME>. GITHUB_TOKEN and
// OWNCI_REGISTRY_TOKEN are the runner's own names: the job token every workflow gets, and the
// registry credential run-workflow.sh puts in the registry login in place of GITHUB_TOKEN. They
// alone may be given to every workflow ("*").

// runnerSecretNames are the names the runner gives without a workflow's file naming them.
var runnerSecretNames = map[string]bool{"GITHUB_TOKEN": true, "OWNCI_REGISTRY_TOKEN": true}

var (
	publishRunRE = regexp.MustCompile(`\b(?:docker|podman|buildah)(?: image)? push\b|\bimagetools create\b|\bhelm push\b|\boras (?:push|cp|copy)\b|\bcosign (?:sign|attest)(?:[ \t]|$)|\bcrane (?:push|copy|cp|append)\b|\bskopeo (?:copy|sync)\b|\bko (?:build|publish|resolve|apply)\b|\bgh release (?:create|upload)\b`)
	buildxPushRE = regexp.MustCompile(`\bbuildx\b(?:[^\n]|\\\n)*[ \t]--push\b`)
	secretRefRE  = regexp.MustCompile(`\bsecrets\.([A-Za-z_][A-Za-z0-9_]*)|\bsecrets\[\s*['"]([A-Za-z_][A-Za-z0-9_]*)['"]\s*\]`)
)

type pubStep struct {
	Uses string                     `json:"uses"`
	Run  string                     `json:"run"`
	With map[string]json.RawMessage `json:"with"`
}

type pubJob struct {
	Uses        string          `json:"uses"`
	Permissions json.RawMessage `json:"permissions"`
	Steps       []pubStep       `json:"steps"`
}

// pubReader reads the workflows and local actions of one checkout, each once.
type pubReader struct {
	repo  string
	cache map[string][]byte
}

func newPubReader(repo string) *pubReader {
	return &pubReader{repo: repo, cache: map[string][]byte{}}
}

func (r *pubReader) json(rel string) ([]byte, error) {
	if b, ok := r.cache[rel]; ok {
		return b, nil
	}
	b, err := yqJSON(filepath.Join(r.repo, rel))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	r.cache[rel] = b
	return b, nil
}

// evidence names what makes the workflow .github/workflows/<file> publish; none when it does not.
func (r *pubReader) evidence(file string) ([]string, error) {
	return r.workflowEvidence(filepath.ToSlash(filepath.Join(".github", "workflows", file)), 0)
}

func (r *pubReader) workflowEvidence(rel string, depth int) ([]string, error) {
	raw, err := r.json(rel)
	if err != nil {
		return nil, err
	}
	var wf struct {
		Permissions json.RawMessage            `json:"permissions"`
		Jobs        map[string]json.RawMessage `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("%s: %w", rel, err)
	}
	var ev []string
	if w := publishWrites(wf.Permissions); w != "" {
		ev = append(ev, "asks to write "+w)
	}
	for _, id := range orderedKeys(top["jobs"]) {
		var j pubJob
		if err := json.Unmarshal(wf.Jobs[id], &j); err != nil {
			return nil, fmt.Errorf("%s: job %s: %w", rel, id, err)
		}
		if w := publishWrites(j.Permissions); w != "" {
			ev = append(ev, "job "+id+" asks to write "+w)
		}
		if strings.HasPrefix(j.Uses, "./.github/workflows/") && depth < 3 {
			callee := strings.TrimPrefix(j.Uses, "./")
			cev, err := r.workflowEvidence(callee, depth+1)
			if err != nil {
				return nil, err
			}
			if len(cev) > 0 {
				ev = append(ev, "job "+id+" calls "+filepath.Base(callee)+", which publishes ("+cev[0]+")")
			}
		}
		for _, s := range j.Steps {
			m, err := r.stepPublishes(s, depth)
			if err != nil {
				return nil, fmt.Errorf("%s: job %s: %w", rel, id, err)
			}
			if m != "" {
				ev = append(ev, "job "+id+" "+m)
			}
		}
	}
	return ev, nil
}

func (r *pubReader) stepPublishes(s pubStep, depth int) (string, error) {
	if strings.HasPrefix(s.Uses, "docker/build-push-action@") {
		if p, ok := s.With["push"]; ok && !jsonFalse(p) {
			return "pushes with docker/build-push-action", nil
		}
	}
	if m := publishingCommand(s.Run); m != "" {
		return "runs `" + m + "`", nil
	}
	if strings.HasPrefix(s.Uses, "./") && depth < 3 {
		dir := strings.TrimPrefix(s.Uses, "./")
		for _, n := range []string{"action.yaml", "action.yml"} {
			rel := filepath.ToSlash(filepath.Join(dir, n))
			if _, err := os.Stat(filepath.Join(r.repo, rel)); err != nil {
				continue
			}
			raw, err := r.json(rel)
			if err != nil {
				return "", err
			}
			var a struct {
				Runs struct {
					Steps []pubStep `json:"steps"`
				} `json:"runs"`
			}
			if err := json.Unmarshal(raw, &a); err != nil {
				return "", fmt.Errorf("%s: %w", rel, err)
			}
			for _, st := range a.Runs.Steps {
				m, err := r.stepPublishes(st, depth+1)
				if err != nil {
					return "", err
				}
				if m != "" {
					return "uses " + s.Uses + ", which " + m, nil
				}
			}
		}
	}
	return "", nil
}

// publishingCommand returns the command of a run: script that publishes, "" when none does. A
// line that is a shell comment is not read.
func publishingCommand(run string) string {
	var b strings.Builder
	for _, l := range strings.Split(run, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		b.WriteString(l)
		b.WriteString("\n")
	}
	text := b.String()
	if m := publishRunRE.FindString(text); m != "" {
		return strings.TrimSpace(m)
	}
	if buildxPushRE.MatchString(text) {
		return "docker buildx ... --push"
	}
	return ""
}

// publishWrites names the writes among packages, id-token and write-all, comma separated, when
// packages or write-all is among them. An identity token alone publishes nothing: dod.yaml asks
// for it to VERIFY a keyless signature (cosign verify), and a job that signs with it is found by
// its `cosign sign` step.
func publishWrites(raw json.RawMessage) string {
	var out []string
	publishes := false
	for _, w := range writes(raw) {
		switch w {
		case "packages", "write-all":
			publishes = true
			out = append(out, w)
		case "id-token":
			out = append(out, w)
		}
	}
	if !publishes {
		return ""
	}
	return strings.Join(out, ",")
}

func jsonFalse(raw json.RawMessage) bool {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return !b
	}
	var s string
	return json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) == "false"
}

// declaredSecrets are the names a workflow file uses as secrets.<NAME>, outside comment lines,
// in capitals: the secrets context ignores case (act and GitHub alike), so secrets.robot_token
// reads the line ROBOT_TOKEN of push-secrets.txt.
func declaredSecrets(text string) map[string]bool {
	out := map[string]bool{}
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		for _, m := range secretRefRE.FindAllStringSubmatch(l, -1) {
			if m[1] != "" {
				out[strings.ToUpper(m[1])] = true
			} else {
				out[strings.ToUpper(m[2])] = true
			}
		}
	}
	return out
}

// pubRow is one workflow that publishes (or a listed one that does not), as the table prints it.
type pubRow struct {
	File      string
	Evidence  []string
	Publishes bool     // the rule found evidence; false only for a listed workflow
	Listed    string   // "run", "reason: ...", or "" when push-run.txt has no line for it
	Push      string   // what a push to main does with it on GitHub
	Dispatch  bool     // it has a workflow_dispatch trigger
	NotRun    bool     // not-run.txt names it (ownci select never runs it)
	Secrets   []string // the names push-secrets.txt gives it (run lines only)
}

// neededSecrets are the names of declared that the jobs push mode runs use: the jobs of
// job-drop-push.txt (drop) are left out, as run-workflow.sh leaves them out.
func neededSecrets(raw []byte, drop, declared map[string]bool) (map[string]bool, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	if len(drop) > 0 && len(top["jobs"]) > 0 {
		var jobs map[string]json.RawMessage
		if err := json.Unmarshal(top["jobs"], &jobs); err != nil {
			return nil, err
		}
		for id := range drop {
			delete(jobs, id)
		}
		b, err := json.Marshal(jobs)
		if err != nil {
			return nil, err
		}
		top["jobs"] = b
	}
	b, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for n := range declaredSecrets(string(b)) {
		if declared[n] {
			out[n] = true
		}
	}
	return out, nil
}

// checkPublishers walks .github/workflows of repo: every workflow that publishes, and what is
// wrong with push-run.txt (list) and push-secrets.txt (secrets) for them.
func checkPublishers(repo, list, secrets, notRunPath, jobDropPath string) ([]pubRow, []string, error) {
	dir := filepath.Join(repo, ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	known := map[string]bool{}
	var files []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || (!strings.HasSuffix(n, ".yml") && !strings.HasSuffix(n, ".yaml")) {
			continue
		}
		known[n] = true
		files = append(files, n)
	}
	var problems []string
	run, reason, order, err := readRunList(list, known)
	if err != nil {
		return nil, nil, err
	}
	for _, w := range order {
		if !known[w] {
			problems = append(problems, fmt.Sprintf("push-run.txt runs %s, which is not a workflow under .github/workflows", w))
		}
	}
	notRun := map[string]string{}
	if notRunPath != "" {
		if notRun, err = readNotRun(notRunPath); err != nil {
			return nil, nil, err
		}
	}
	slines, err := readSecretLines(secrets)
	if err != nil {
		return nil, nil, err
	}

	drops := map[string]map[string]bool{}
	if jobDropPath != "" {
		lines, err := readLines(jobDropPath)
		if err != nil {
			return nil, nil, err
		}
		for _, l := range lines {
			f := strings.Fields(l)
			if len(f) < 2 || strings.HasPrefix(f[0], "#") {
				continue
			}
			if !known[f[0]] {
				problems = append(problems, fmt.Sprintf("job-drop-push.txt drops the job %s of %s, which is not a workflow under .github/workflows", f[1], f[0]))
			}
			if drops[f[0]] == nil {
				drops[f[0]] = map[string]bool{}
			}
			drops[f[0]][f[1]] = true
		}
	}

	r := newPubReader(repo)
	declared := map[string]map[string]bool{} // the names the whole file uses
	needed := map[string]map[string]bool{}   // the names the jobs push mode runs use
	var rows []pubRow
	for _, f := range files {
		ev, err := r.evidence(f)
		if err != nil {
			return nil, nil, err
		}
		text, err := os.ReadFile(filepath.Join(dir, f)) //nolint:gosec // G304: a file of the checkout's .github/workflows
		if err != nil {
			return nil, nil, err
		}
		declared[f] = declaredSecrets(string(text))
		raw, err := r.json(filepath.ToSlash(filepath.Join(".github", "workflows", f)))
		if err != nil {
			return nil, nil, err
		}
		if needed[f], err = neededSecrets(raw, drops[f], declared[f]); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		publishes := len(ev) > 0
		if !publishes {
			if run[f] {
				// A listed workflow that publishes nothing is not wrong (check-release-owned-lines
				// judges commits); the table shows it with its secrets.
				ev = []string{"publishes nothing by this rule (listed)"}
			} else {
				continue
			}
		}
		row := pubRow{File: f, Evidence: ev, Publishes: publishes}
		switch {
		case run[f]:
			row.Listed = "run"
		case reason[f] != "":
			row.Listed = "reason: " + reason[f]
		default:
			problems = append(problems, fmt.Sprintf("%s publishes (%s) and push-run.txt neither runs it nor says why: add the line %q, or \"# %s <why the runner must not run it>\"", f, ev[0], f, f))
		}
		row.Push, row.Dispatch, err = pushAndDispatch(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		if _, ok := notRun[f]; ok {
			row.NotRun = true
			if run[f] {
				problems = append(problems, fmt.Sprintf("push-run.txt runs %s, but not-run.txt names it, so ownci select never runs it", f))
			}
		}
		rows = append(rows, row)
	}

	// Secrets: a "*" line only for the runner's own names; a workflow's line only for a
	// workflow push-run.txt runs, with a name its file declares; and a name the runner holds
	// for some workflow reaches every listed workflow whose file declares it.
	held := map[string]bool{}
	given := map[string]map[string]bool{}
	for _, s := range slines {
		held[s.name] = true
		switch {
		case s.workflow == "*":
			if !runnerSecretNames[s.name] {
				problems = append(problems, fmt.Sprintf("push-secrets.txt line %d gives %s to every workflow (*): only GITHUB_TOKEN and OWNCI_REGISTRY_TOKEN may be; give it on a line of each workflow whose file names secrets.%s", s.line, s.name, s.name))
			}
		case !known[s.workflow]:
			problems = append(problems, fmt.Sprintf("push-secrets.txt line %d gives %s to %s, which is not a workflow under .github/workflows", s.line, s.name, s.workflow))
		case !run[s.workflow]:
			problems = append(problems, fmt.Sprintf("push-secrets.txt line %d gives %s to %s, which push-run.txt does not run", s.line, s.name, s.workflow))
		case !runnerSecretNames[s.name] && !declared[s.workflow][s.name]:
			problems = append(problems, fmt.Sprintf("push-secrets.txt line %d gives %s to %s, whose file never names secrets.%s", s.line, s.name, s.workflow, s.name))
		}
	}
	for _, w := range order {
		if !known[w] {
			continue
		}
		given[w] = map[string]bool{}
		for _, s := range slines {
			if s.workflow == "*" || s.workflow == w {
				given[w][s.name] = true
			}
		}
		var missing []string
		for n := range needed[w] {
			if held[n] && !given[w][n] && !runnerSecretNames[n] {
				missing = append(missing, n)
			}
		}
		sort.Strings(missing)
		for _, n := range missing {
			problems = append(problems, fmt.Sprintf("%s names secrets.%s, which the runner holds (push-secrets.txt), but no line gives it to %s", w, n, w))
		}
	}
	for i := range rows {
		if rows[i].Listed != "run" {
			continue
		}
		for n := range given[rows[i].File] {
			rows[i].Secrets = append(rows[i].Secrets, n)
		}
		sort.Strings(rows[i].Secrets)
	}
	return rows, problems, nil
}

// readRunList reads push-run.txt with the parser of `ownci timeout` (parseRunList, runlist.go),
// so the check and the runner read every line, its timeout= word included, the same way: the run
// lines in their order, and the reasoned lines "# <workflow> <reason>" of known workflows.
func readRunList(path string, known map[string]bool) (map[string]bool, map[string]string, []string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file the caller names
	if err != nil {
		return nil, nil, nil, err
	}
	l, err := parseRunList(strings.NewReader(string(b)), filepath.Base(path))
	if err != nil {
		return nil, nil, nil, err
	}
	run := map[string]bool{}
	reason := map[string]string{}
	var order []string
	for _, r := range l.runs {
		run[r.workflow] = true
		order = append(order, r.workflow)
	}
	for w, why := range l.reasons {
		if known[w] {
			reason[w] = why
		}
	}
	return run, reason, order, nil
}

// readSecretLines reads push-secrets.txt with the parser of `ownci secrets` (secrets.go), so the
// check and the runner read every line, its unless-dry-run mark included, the same way.
func readSecretLines(path string) ([]secretLine, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file the caller names
	if err != nil {
		return nil, err
	}
	return parseSecrets(strings.NewReader(string(b)), path)
}

// pushAndDispatch says what a push to main does with the workflow on GitHub, and whether a
// dispatch starts it.
func pushAndDispatch(raw []byte) (string, bool, error) {
	var wf struct {
		On json.RawMessage `json:"on"`
	}
	if err := json.Unmarshal(raw, &wf); err != nil {
		return "", false, err
	}
	triggers, err := parseOn(wf.On)
	if err != nil {
		return "", false, err
	}
	_, dispatch := triggers["workflow_dispatch"]
	pushRaw, ok := triggers["push"]
	if !ok {
		return "no push trigger", dispatch, nil
	}
	var pf prFilter
	if len(pushRaw) > 0 && string(pushRaw) != "null" {
		if err := json.Unmarshal(pushRaw, &pf); err != nil {
			return "", false, fmt.Errorf("on.push: %w", err)
		}
	}
	switch {
	case (len(pf.Tags) > 0 || len(pf.TagsIgnore) > 0) && len(pf.Branches) == 0 && len(pf.BranchesIgnore) == 0:
		return "tags only", dispatch, nil
	case len(pf.Branches) > 0 && !matchList(pf.Branches, "main"):
		return "not on main", dispatch, nil
	case len(pf.BranchesIgnore) > 0 && matchList(pf.BranchesIgnore, "main"):
		return "not on main", dispatch, nil
	case len(pf.Paths) > 0:
		return "a push to its paths", dispatch, nil
	case len(pf.PathsIgnore) > 0:
		return "a push outside its paths-ignore", dispatch, nil
	}
	return "every push", dispatch, nil
}

func runPublishes(args []string) error {
	fs := flag.NewFlagSet("publishes", flag.ContinueOnError)
	repo := fs.String("repo", ".", "the checkout whose .github/workflows is read")
	one := fs.String("workflow", "", "print what makes this one workflow publish (nothing when it does not), and check nothing")
	list := fs.String("list", "", "push-run.txt")
	secrets := fs.String("secrets", "", "push-secrets.txt")
	notRun := fs.String("not-run", "", "not-run.txt")
	jobDrop := fs.String("job-drop", "", "job-drop-push.txt: the secrets of these jobs are not needed")
	table := fs.Bool("table", false, "print the workflows that publish as a Markdown table")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *one != "" {
		ev, err := newPubReader(*repo).evidence(*one)
		if err != nil {
			return err
		}
		if len(ev) > 0 {
			fmt.Println(strings.Join(ev, "; "))
		}
		return nil
	}
	if *list == "" || *secrets == "" {
		return errors.New("publishes: -list and -secrets are needed (or -workflow)")
	}
	rows, problems, err := checkPublishers(*repo, *list, *secrets, *notRun, *jobDrop)
	if err != nil {
		return err
	}
	if *table {
		printPubTable(rows)
	}
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, "ownci publishes:", p)
	}
	if len(problems) > 0 {
		return fmt.Errorf("publishes: %d problem(s) with push-run.txt and push-secrets.txt", len(problems))
	}
	n := 0
	for _, r := range rows {
		if r.Publishes {
			n++
		}
	}
	if n == 0 {
		// A walk that read no workflow is no check (a wrong -repo, an empty folder).
		return fmt.Errorf("publishes: no workflow under %s publishes by the rule: the walk read nothing", filepath.Join(*repo, ".github", "workflows"))
	}
	fmt.Fprintf(os.Stderr, "ownci publishes: %d workflows publish; push-run.txt runs or gives a reason for each\n", n)
	return nil
}

func printPubTable(rows []pubRow) {
	fmt.Println("| Workflow | Why it publishes (first evidence) | push-run.txt | A push to main | A dispatch | Secrets push mode gives it |")
	fmt.Println("|---|---|---|---|---|---|")
	for _, r := range rows {
		listed := r.Listed
		switch {
		case listed == "":
			listed = "**missing**"
		case strings.HasPrefix(listed, "reason: "):
			listed = "reason line"
		}
		push := "GitHub only (" + r.Push + ")"
		dispatch := "no trigger"
		if r.Dispatch {
			dispatch = "GitHub only"
		}
		if r.Listed == "run" && !r.NotRun {
			if r.Push == "a push to its paths" || r.Push == "every push" || r.Push == "a push outside its paths-ignore" {
				push = "runs (" + r.Push + ")"
			} else {
				push = r.Push
			}
			if r.Dispatch {
				dispatch = "runs"
			}
		}
		if r.NotRun {
			push += "; not-run.txt"
		}
		sec := "-"
		if len(r.Secrets) > 0 {
			sec = strings.Join(r.Secrets, ", ")
		}
		fmt.Printf("| %s | %s | %s | %s | %s | %s |\n", r.File, strings.ReplaceAll(r.Evidence[0], "|", "\\|"), listed, push, dispatch, sec)
	}
}
