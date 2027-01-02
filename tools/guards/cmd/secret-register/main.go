// Command secret-register holds that every Secret a workload of the kit mounts
// has its entry in the exception register (decision record 0018, S17), in both
// copies of it: the platform's own and the one the Sovereign's API embeds.
//
// Input: a render of the kit, written by
//
//	KIT_RENDER_DIR=<dir> bash scripts/check-freshprov-image-registry.sh --list-images
//
// one file <n>.<chart>.<namespace>.jsonl a release, one JSON object a line.
//
// A mount is a volume's secret.secretName or a projected source's secret.name,
// wherever it stands in an object: a Pod template, a CronJob, a test hook or a
// custom resource (the projectedVolumeTemplate of a database cluster). The
// keys it takes, the paths it gives them and optional: true change nothing.
// For the Git server (chart bp-gitea) a Secret read into an environment
// variable counts as well, so that its part of the register is complete;
// elsewhere guard G10 counts those per chart. An entry covers a Secret when
// its namespace is the workload's, or "*", and its name pattern matches the
// whole name.
//
// The open file names the mounts of other charts that had no entry when this
// guard came, each with the reason why it is open. Every run prints them. It
// only gets shorter: a mount that is neither registered nor open is a finding,
// and so is an open line whose mount is gone or registered, a line without a
// reason, and any line of the Git server.
//
// Exit 0: every mount is registered or open; 1: a finding; 2: nothing was
// judged (the render, a copy of the register, the open file or yq cannot be
// read, or the render mounts no Secret for the Git server).
//
// Not covered: the Secrets of an Organization's namespace, which the kit does
// not render; a Pod that a program or a ConfigMap describes at run time; what a
// kit slot's postRenderers add or replace, which the render does not apply.
//
// Usage, from tools/guards: go run ./cmd/secret-register -render <dir> [-root <tree>]
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	gitServer = "bp-gitea"
	openFile  = "scripts/secret-guard-baselines/mounted-secrets-open.txt"
)

// copies are the two files that hold the register.
var copies = []string{
	"scripts/secret-guard-baselines/secret-object-register.yaml",
	"products/catalyst/bootstrap/api/internal/compliance/secret-object-register.yaml",
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type obj = map[string]any

// use is one Secret that a chart's workloads take.
type use struct{ chart, namespace, secret string }

func (u use) String() string { return u.chart + " " + u.namespace + "/" + u.secret }

type entry struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	re        *regexp.Regexp
}

type register []entry

func (r register) covers(u use) bool {
	for _, e := range r {
		if (e.Namespace == "*" || e.Namespace == u.namespace) && e.re.MatchString(u.secret) {
			return true
		}
	}
	return false
}

func readRegister(path string) (register, error) {
	out, err := exec.Command("yq", "-o=json", "-I=0", ".entries", path).Output() // #nosec G204 -- the paths are the constants above
	if err != nil {
		return nil, fmt.Errorf("yq cannot read %s: %w", path, err)
	}
	var r register
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(r) == 0 {
		return nil, fmt.Errorf("%s holds no entry", path)
	}
	for i := range r {
		if r[i].re, err = regexp.Compile("^(?:" + r[i].Name + ")$"); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return r, nil
}

// readOpen reads "<chart> <namespace>/<secret>: <reason>" lines.
func readOpen(path string) (map[string]string, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the path is the constant above
	if err != nil {
		return nil, err
	}
	open := map[string]string{}
	for n, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, reason, _ := strings.Cut(line, ": ")
		if open[key] != "" || strings.TrimSpace(reason) == "" || len(strings.Fields(key)) != 2 {
			return nil, fmt.Errorf("%s:%d: not one \"<chart> <namespace>/<secret>: <reason>\" of its own: %s", path, n+1, line)
		}
		open[key] = reason
	}
	return open, nil
}

// secrets gives the names of the Secrets that v mounts and, with env, reads
// into environment variables.
func secrets(v any, env bool, add func(how, name string)) {
	name := func(v any, key, field, how string) {
		m, _ := v.(obj)
		ref, _ := m[key].(obj)
		if s, _ := ref[field].(string); s != "" {
			add(how, s)
		}
	}
	each := func(v any, f func(any)) {
		l, _ := v.([]any)
		for _, e := range l {
			f(e)
		}
	}
	switch t := v.(type) {
	case []any:
		each(t, func(e any) { secrets(e, env, add) })
	case obj:
		name(t, "secret", "secretName", "mounts")
		each(t["sources"], func(e any) { name(e, "secret", "name", "mounts") })
		if env {
			name(t, "secretKeyRef", "name", "reads into its environment")
			each(t["envFrom"], func(e any) { name(e, "secretRef", "name", "reads into its environment") })
		}
		for _, e := range t {
			secrets(e, env, add)
		}
	}
}

// readRender gives each Secret in use and the workloads that take it.
func readRender(dir string) (map[use]map[string]bool, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(files) == 0 {
		return nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	uses := map[use]map[string]bool{}
	for _, f := range files {
		parts := strings.Split(strings.TrimSuffix(filepath.Base(f), ".jsonl"), ".")
		if len(parts) < 3 {
			return nil, fmt.Errorf("%s: the name is not <n>.<chart>.<namespace>.jsonl", f)
		}
		if err := readFile(f, strings.Join(parts[1:len(parts)-1], "."), parts[len(parts)-1], uses); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
	}
	return uses, nil
}

func readFile(path, chart, releaseNS string, uses map[use]map[string]bool) error {
	fh, err := os.Open(path) // #nosec G304 -- the path is the guard's own input
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	dec := json.NewDecoder(bufio.NewReader(fh))
	for {
		var o obj
		if err := dec.Decode(&o); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		meta, _ := o["metadata"].(obj)
		ns, _ := meta["namespace"].(string)
		if ns == "" {
			ns = releaseNS
		}
		secrets(o, chart == gitServer, func(how, name string) {
			u := use{chart, ns, name}
			if uses[u] == nil {
				uses[u] = map[string]bool{}
			}
			uses[u][fmt.Sprintf("%v %v %s", o["kind"], meta["name"], how)] = true
		})
	}
}

func run(args []string, out, errw io.Writer) int {
	fs := flag.NewFlagSet("secret-register", flag.ContinueOnError)
	fs.SetOutput(errw)
	dir := fs.String("render", "", "the folder of the kit's render")
	root := fs.String("root", "", "the tree (default: the git work tree)")
	if fs.Parse(args) != nil {
		return 2
	}
	stop := func(err error) int {
		_, _ = fmt.Fprintln(errw, "secret-register: nothing was judged:", err)
		return 2
	}
	if *root == "" {
		top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if err != nil {
			return stop(err)
		}
		*root = strings.TrimSpace(string(top))
	}
	regs := make([]register, len(copies))
	for i, c := range copies {
		var err error
		if regs[i], err = readRegister(filepath.Join(*root, c)); err != nil {
			return stop(err)
		}
	}
	open, err := readOpen(filepath.Join(*root, openFile))
	if err != nil {
		return stop(err)
	}
	uses, err := readRender(*dir)
	if err != nil {
		return stop(err)
	}
	return judge(uses, regs, open, out, errw)
}

func judge(uses map[use]map[string]bool, regs []register, open map[string]string, out, errw io.Writer) int {
	var findings, held []string
	ofGitServer := 0
	still := map[string]bool{}
	for u, by := range uses {
		if u.chart == gitServer {
			ofGitServer++
		}
		var missing []string
		for i, r := range regs {
			if !r.covers(u) {
				missing = append(missing, copies[i])
			}
		}
		if len(missing) == 0 {
			continue
		}
		if reason := open[u.String()]; reason != "" && u.chart != gitServer && len(missing) == len(regs) {
			still[u.String()] = true
			held = append(held, fmt.Sprintf("OPEN %s: %s", u, reason))
			continue
		}
		for w := range by {
			findings = append(findings, fmt.Sprintf("FAIL chart %s: %s Secret %s/%s, which has no entry in %s", u.chart, w, u.namespace, u.secret, strings.Join(missing, " nor in ")))
		}
	}
	if ofGitServer == 0 {
		_, _ = fmt.Fprintf(errw, "secret-register: nothing was judged: the render holds no Secret in use by %s\n", gitServer)
		return 2
	}
	for key := range open {
		if !still[key] {
			findings = append(findings, fmt.Sprintf("FAIL %s: the line %q holds nothing open (its mount is gone or registered, or it is the Git server's, which has no open line): take it out", openFile, key))
		}
	}
	sort.Strings(findings)
	sort.Strings(held)
	for _, l := range append(held, findings...) {
		_, _ = fmt.Fprintln(out, l)
	}
	_, _ = fmt.Fprintf(out, "secret-register: %d Secrets in use, %d of them by %s; %d open, %d findings\n", len(uses), ofGitServer, gitServer, len(held), len(findings))
	if len(findings) > 0 {
		_, _ = fmt.Fprintln(out, "A credential reaches a workload as a file mounted from the store. Where only a Secret can serve, its entry with the reason goes into both copies of the register.")
		return 1
	}
	return 0
}
