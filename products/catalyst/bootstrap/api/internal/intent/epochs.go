package intent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// EpochsPath is the file of an Organization's repository that holds, for each capability, the highest
// binding epoch handed out: one line "<capability> <epoch>", and one line "# commits <n>" that counts the
// commits that wrote a Context. The next epoch of a capability is 1 + the higher of the mark and the highest
// epoch that a Context of the tree names for it: the tree is always read, so a mark that is missing, emptied or
// lowered never hands out a path that a Context holds; the commit rewrites the mark to the epoch handed out,
// which repairs a mark that was lower. EVERY commit of this package that writes or changes a Context
// (CreateApplications, UpdateApplication, and the adoption of AdoptApplications and Ready) carries the
// rewritten mark, with the blob read as its precondition, and the mark is read BEFORE the tree: the count
// changes the file in every such commit, so two of them always conflict, and the loser reads the mark and the
// tree again and checks its paths on the tree its commit is based on. A delete frees its paths and makes no
// second holder: it carries no mark. Flux applies only the .yaml and .yml files of intent/, so the file is
// never applied.
const EpochsPath = "intent/binding-epochs.txt"

// PendingEpoch is the last element of a binding path whose epoch the create's commit assigns: e{<capability>}.
// The install route writes it; createFiles replaces it before any file is checked or committed.
func PendingEpoch(capability string) string { return "e{" + capability + "}" }

// PendingEpochOf is PendingEpoch of one Application: two Applications of one commit that name the same stem get an
// epoch each, where two equal pending paths are one path.
func PendingEpochOf(capability, application string) string {
	return PendingEpoch(capability + "@" + application)
}

// pendingStem is a pending binding path without its last element.
func pendingStem(s string) string { return s[:strings.LastIndex(s, "/")+1] }

// pendingCapability is the capability of a binding path that ends in PendingEpoch or PendingEpochOf.
func pendingCapability(s string) (string, bool) {
	i := strings.LastIndex(s, "/e{")
	if !strings.HasPrefix(s, "mounted/data/") || i < 0 || !strings.HasSuffix(s, "}") || i+3 >= len(s)-1 {
		return "", false
	}
	capability, _, _ := strings.Cut(s[i+3:len(s)-1], "@")
	return capability, capability != ""
}

// pathEpoch is the epoch of a binding path that ends in /e<epoch>.
func pathEpoch(s string) (int, bool) {
	i := strings.LastIndex(s, "/e")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[i+2:])
	return n, err == nil && n > 0 && s[i+2] != '+'
}

// epochs is one read of the binding paths of an Organization: the mark, read first, and every Context of the
// tree, read after it; and the epochs one try of a commit gives out.
type epochs struct {
	org    string
	mark   map[string]int       // per capability: the higher of the mark file and the tree
	sha    string               // the blob of the mark as read
	count  int                  // the commits that wrote a Context, as read
	held   map[string][]pathUse // per Application file of the tree: the paths its Contexts name
	given  map[string]string    // pending path -> path with its epoch
	repair []string             // the capabilities whose mark was lower than the tree
	anyCap int                  // the highest epoch of a Context that names no capability
}

// readEpochs reads the mark of org and then the Contexts of its tree. A line of the mark that is not
// "<capability> <positive epoch>" or "# commits <positive count>" is ErrInvalid. A capability whose mark is
// lower than the highest epoch a Context names for it (the line deleted, emptied or lowered) takes that epoch;
// the commit's mark repairs it, and a log line says so.
func readEpochs(ctx context.Context, d Deps, org string) (*epochs, error) {
	e := &epochs{org: org, mark: map[string]int{}, sha: gitwrite.AbsentSHA, held: map[string][]pathUse{}, given: map[string]string{}}
	scope, repo := gitwrite.OrgIntent(org), TenantRepo(org)
	b, sha, err := d.Git.Read(ctx, scope, repo, EpochsPath)
	if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		e.sha = sha
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			f := strings.Fields(line)
			n, cerr := 0, error(nil)
			if len(f) > 0 {
				n, cerr = strconv.Atoi(f[len(f)-1])
			}
			switch {
			case len(f) == 3 && f[0] == "#" && f[1] == "commits" && cerr == nil && n > 0:
				e.count = n
			case len(f) == 2 && !strings.HasPrefix(f[0], "#") && cerr == nil && n > 0:
				e.mark[f[0]] = n
			default:
				return nil, fmt.Errorf("%w: %s of Organization %s holds the line %q, not \"<capability> <epoch>\" or \"# commits <n>\"", ErrInvalid, EpochsPath, org, line)
			}
		}
	}
	entries, err := d.Git.List(ctx, scope, repo, ApplicationsDir)
	if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
		return nil, err
	}
	top := map[string]int{}
	for _, en := range entries {
		if en.IsDir || (!strings.HasSuffix(en.Path, ".yaml") && !strings.HasSuffix(en.Path, ".yml")) {
			continue
		}
		b, _, err := d.Git.Read(ctx, scope, repo, en.Path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue // removed between the listing and the read: the repository no longer holds it
		}
		if err != nil {
			return nil, err
		}
		o, ok := parseFile(b)
		if !ok {
			continue
		}
		e.held[en.Path] = contextPaths(o)
		for _, u := range e.held[en.Path] {
			n, ok := pathEpoch(u.path)
			switch {
			case !ok:
			case u.capability == "":
				e.anyCap = max(e.anyCap, n)
			default:
				top[u.capability] = max(top[u.capability], n)
			}
		}
	}
	for c, n := range top {
		if e.mark[c] < n {
			e.repair = append(e.repair, fmt.Sprintf("%s %d -> %d", c, e.mark[c], n))
			e.mark[c] = n
		}
	}
	sort.Strings(e.repair)
	return e, nil
}

// assign returns a copy of v in which every pending binding path carries an epoch: the same pending path the
// same epoch, every other one the next epoch of its capability. v itself is never changed, so a retry starts
// again from the pending paths.
func (e *epochs) assign(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		m := make(map[string]interface{}, len(t))
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			m[k] = e.assign(t[k])
		}
		return m
	case []interface{}:
		s := make([]interface{}, len(t))
		for i, x := range t {
			s[i] = e.assign(x)
		}
		return s
	case string:
		capability, ok := pendingCapability(t)
		if !ok {
			return t
		}
		if p, ok := e.given[t]; ok {
			return p
		}
		e.mark[capability] = max(e.mark[capability], e.anyCap) + 1
		p := pendingStem(t) + "e" + strconv.Itoa(e.mark[capability])
		e.given[t] = p
		return p
	}
	return v
}

// checkPaths refuses, with ErrPathTaken, files in which a Context names a binding path that another Context
// names: another Context of files, or a Context of another Application file of the tree read with the mark.
func (e *epochs) checkPaths(files []*unstructured.Unstructured) error {
	var own []pathUse
	skip := map[string]bool{}
	for _, o := range files {
		own = append(own, contextPaths(o)...)
		skip[ApplicationPath(o.GetName())] = true
	}
	if len(own) == 0 {
		return nil
	}
	paths := make([]string, 0, len(e.held))
	for p := range e.held {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	named := map[string]pathUse{}
	for _, p := range paths {
		if skip[p] {
			continue
		}
		for _, u := range e.held[p] {
			if _, ok := named[u.path]; !ok {
				named[u.path] = u
			}
		}
	}
	for _, u := range own {
		if v, ok := named[u.path]; ok {
			return fmt.Errorf("%w: the Context at %s of Application %s names the binding path %s, which the Context at %s of Application %s names already; two Contexts never share a binding path",
				ErrPathTaken, u.field, u.app, u.path, v.field, v.app)
		}
		named[u.path] = u
	}
	return nil
}

// guard checks the Contexts of files on the tree read with the mark and returns the mark the commit of files
// carries: nil when no file writes, changes or drops a Context and no epoch was given out.
func (e *epochs) guard(files []*unstructured.Unstructured) (*gitwrite.FileChange, error) {
	if err := e.checkPaths(files); err != nil {
		return nil, err
	}
	touched := len(e.given) > 0
	for _, o := range files {
		if !samePaths(e.held[ApplicationPath(o.GetName())], contextPaths(o)) {
			touched = true
		}
	}
	if !touched {
		return nil, nil
	}
	if len(e.repair) > 0 {
		slog.Default().Warn("intent: the binding mark was lower than the epochs the Contexts of the tree name; this commit repairs it",
			"organization", e.org, "path", EpochsPath, "repaired", strings.Join(e.repair, ", "))
	}
	return e.file(), nil
}

// samePaths reports whether two lists of Contexts name the same binding paths at the same fields.
func samePaths(a, b []pathUse) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].field != b[i].field || a[i].path != b[i].path {
			return false
		}
	}
	return true
}

// file is the mark the commit writes: every capability at its epoch and the count raised by one, with the blob
// read as its precondition.
func (e *epochs) file() *gitwrite.FileChange {
	caps := make([]string, 0, len(e.mark))
	for c := range e.mark {
		caps = append(caps, c)
	}
	sort.Strings(caps)
	var b strings.Builder
	fmt.Fprintf(&b, "# commits %d\n", e.count+1)
	for _, c := range caps {
		fmt.Fprintf(&b, "%s %d\n", c, e.mark[c])
	}
	return &gitwrite.FileChange{Path: EpochsPath, Op: gitwrite.OpUpsert, Content: []byte(b.String()), IfMatch: e.sha}
}
