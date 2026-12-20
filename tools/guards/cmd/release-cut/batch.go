package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	umbrellaDir = "products/catalyst/chart"
	maxRounds   = 5
	timeLayout  = "20060102T150405Z"
)

var (
	topVersion = regexp.MustCompile(`(?m)^version:[ \t]*["']?([^"'\s#]+)`)
	fileDep    = regexp.MustCompile(`(?m)^[ \t-]*repository:[ \t]*["']?file://([^"'\s#]+)`)
	failLine   = regexp.MustCompile(`(?m)^FAIL (\S+):`)
)

// published is one version of a chart in the registry and the content hash it was published with.
type published struct{ Version, Hash string }

// registry is where the cut publishes a chart (step (b)).
type registry interface {
	List(worktree, chartDir string) ([]published, error)
	Publish(worktree, chartDir, version, hash string) error
	Sign(worktree, chartDir, version string) error // a version used again
	Check() (string, error)                        // a write to the scratch repository before the cut writes anything; a note to print
}

// sitesWriter writes the lockstep sites of a chart at a version (step (b)).
type sitesWriter interface {
	Write(worktree, chartDir, version string) error
}

type cutOptions struct {
	repo, remote, time string
	attempts           int
	releaseSet         func(worktree, commit string) ([]string, error)
	reg                registry    // nil: no chart is published, the release set is left to the cut's check
	sites              sitesWriter // nil with reg
	guards             []string
	sign               bool                    // the cut's commit is signed with the checkout's SSH key (git commit-tree -S)
	dry                bool                    // the commit is made and judged, nothing is pushed or published
	fail               func(step string) error // a failure injected before a step; nil outside the tests
	stderr             io.Writer
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, "; ") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// tools starts the programs of the registry and the lockstep sites (helm, gh, cosign, syft,
// python3, bash); the end-to-end test puts a fake registry in its place.
var tools = execRunner

// lookPath finds a program a cut needs before it starts; the end-to-end test, whose programs are
// the fake registry's, finds them all.
var lookPath = exec.LookPath

func runBatch(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("batch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "the checkout (its git config holds the signing key; the commits are the release writer's, releaseWriter)")
	remote := fs.String("remote", "origin", "the remote that holds main and release/pending")
	at := fs.String("time", time.Now().UTC().Format(timeLayout), "the time of the cut, "+timeLayout)
	attempts := fs.Int("attempts", 3, "how often the cut starts again when main moved")
	check := fs.String("content-check", "", "the release-set check (default <repo>/scripts/check-chart-content-after-version.py)")
	repository := fs.String("registry", "", "the chart registry, oci://ghcr.io/<org>; a cut that is pushed refuses to start without it (a dry run without it publishes nothing)")
	signKey := fs.String("sign-key", "", "the cosign key the charts are signed with (env://RELEASE_KEY); keyless signing needs no key")
	syft := fs.String("syft", "syft", "the syft program (1.43.0) the SBOM of each chart is made with")
	dry := fs.Bool("dry-run", false, "make and judge the cut's commit, print it, push and publish nothing")
	var guards multiFlag
	fs.Var(&guards, "guard", "a guard run as bash -c on the commit before the push (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if _, err := time.Parse(timeLayout, *at); err != nil || fs.NArg() != 0 || *attempts < 1 {
		say(stderr, "batch: -time is %s, -attempts at least 1; no argument after the flags\n", timeLayout)
		return 2
	}
	abs, err := filepath.Abs(*repo)
	if err != nil {
		say(stderr, "batch: %v\n", err)
		return 2
	}
	if *check == "" {
		*check = filepath.Join(abs, "scripts", "check-chart-content-after-version.py")
	}
	keyless := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL") != ""
	if !*dry {
		// Q2: a cut that is pushed is a whole cut. Everything it needs is there before it writes
		// anything, or it does not start.
		var missing []string
		if *repository == "" {
			missing = append(missing, "-registry (the charts are published at the cut)")
		}
		if *signKey == "" && !keyless {
			missing = append(missing, "-sign-key or keyless signing (the charts are signed)")
		}
		if len(guards) == 0 {
			missing = append(missing, "-guard (the guards judge the commit before the push)")
		}
		if err := signing(gitRepo{dir: abs}); err != nil {
			missing = append(missing, "the release writer's SSH signing key (git config gpg.format ssh, user.signingkey)")
		}
		for _, prog := range []string{"helm", "cosign", *syft} {
			if _, err := lookPath(prog); err != nil {
				missing = append(missing, "the program "+prog+" (the charts are packaged, signed and given an SBOM)")
			}
		}
		if len(missing) > 0 {
			say(stderr, "batch: refused: a cut needs all it publishes with before it writes anything; missing: %s\n", strings.Join(missing, "; "))
			return 1
		}
	}
	o := cutOptions{repo: abs, remote: *remote, time: *at, attempts: *attempts, guards: guards, stderr: stderr,
		releaseSet: contentCheck(*check), dry: *dry, sign: !*dry}
	if *repository != "" {
		tmp, err := os.MkdirTemp("", "release-cut-charts-")
		if err != nil {
			say(stderr, "batch: %v\n", err)
			return 2
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		run := logRunner(tools(), stderr)
		reg, err := newOCIRegistry(*repository, *signKey, keyless, *dry, *syft, tmp, run)
		if err != nil {
			say(stderr, "batch: %v\n", err)
			return 2
		}
		o.reg, o.sites = reg, treeSites{run: run}
		if *dry {
			o.reg = dryRegistry{registry: reg, w: stderr}
		}
	}
	sha, err := cut(o)
	if err != nil {
		say(stderr, "batch: %v\n", err)
		var r refusal
		if errors.As(err, &r) {
			return 1
		}
		return 2
	}
	say(stdout, "%s\n", sha)
	return 0
}

// dryRegistry reads the registry's versions and publishes nothing (batch -dry-run).
type dryRegistry struct {
	registry
	w io.Writer
}

func (d dryRegistry) Publish(_, chartDir, version, _ string) error {
	say(d.w, "batch: dry run: %s %s would be published and signed\n", chartDir, version)
	return nil
}

func (d dryRegistry) Sign(_, chartDir, version string) error {
	say(d.w, "batch: dry run: %s %s would be signed again\n", chartDir, version)
	return nil
}

// contentCheck forms the release set with scripts/check-chart-content-after-version.py.
func contentCheck(script string) func(worktree, commit string) ([]string, error) {
	return func(worktree, commit string) ([]string, error) {
		cmd := command("", "python3", script, "--repo", worktree, commit)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return nil, nil
		case errors.As(err, &exit) && exit.ExitCode() == 1:
			var set []string
			for _, m := range failLine.FindAllStringSubmatch(out.String(), -1) {
				set = append(set, m[1])
			}
			if len(set) == 0 {
				return nil, fmt.Errorf("%s exited 1 and named no chart: %s", script, strings.TrimSpace(out.String()))
			}
			return set, nil
		}
		return nil, fmt.Errorf("%s: %v: %s", script, err, strings.TrimSpace(out.String()))
	}
}

// shell runs `<cmd> <args>` through bash in dir; its output goes to w.
func shell(dir string, w io.Writer, env []string, cmdline string, args ...string) (string, error) {
	cmd := command(dir, "bash", append([]string{"-c", cmdline + ` "$@"`, "release-cut"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, w
	err := cmd.Run()
	return out.String(), err
}

func (o cutOptions) step(name string) error {
	if o.fail == nil {
		return nil
	}
	if err := o.fail(name); err != nil {
		return fmt.Errorf("step %s: %w", name, err)
	}
	return nil
}

// cut is the steps (a) to (c) and (e); it returns the commit the candidate is cut at.
func cut(o cutOptions) (string, error) {
	if !o.dry && (o.reg == nil || o.sites == nil) {
		return "", refuse("a cut that is pushed needs the registry and the lockstep sites: without them it would push a commit whose charts are not published")
	}
	if !o.dry {
		if err := startCheck(o); err != nil {
			return "", err
		}
	} else {
		say(o.stderr, "batch: dry run: the start check does not run (a pushed cut first signs a scratch commit with the release writer's key and pushes a probe version to the registry)\n")
	}
	for attempt := 1; attempt <= o.attempts; attempt++ {
		sha, moved, err := cutOnce(o)
		if err != nil || !moved {
			return sha, err
		}
		say(o.stderr, "batch: main moved during attempt %d; the cut starts again on its new head\n", attempt)
	}
	return "", fmt.Errorf("main moved during each of %d attempt(s)", o.attempts)
}

// startCheck proves, before the first write, what a cut that is pushed writes with: the checkout's
// key signs a commit that the allowed signers of main judge good (or P4 would refuse the cut's
// commit at the push), and the registry takes a write (or the publish would fail after main
// moved). The flags alone prove neither.
func startCheck(o cutOptions) error {
	g := gitRepo{dir: o.repo}
	if o.sign {
		if err := writerCheck(g, o.remote, "a cut"); err != nil {
			return err
		}
	}
	note, err := o.reg.Check()
	if err != nil {
		return refuse("the registry refuses a write to its scratch repository (%v); nothing is written", err)
	}
	if note != "" {
		say(o.stderr, "batch: %s\n", note)
	}
	return nil
}

// writerCheck proves that the checkout's key is the release writer's: it signs a scratch commit
// (never pushed) that the allowed signers of main on remote judge good. what names the write that
// is refused when it is not.
func writerCheck(g gitRepo, remote, what string) error {
	refs, err := remoteRefs(g, remote, "refs/heads/main")
	if err != nil {
		return err
	}
	head := refs["refs/heads/main"]
	if head == "" {
		return fmt.Errorf("%s has no main", remote)
	}
	if _, err := g.run("fetch", "--quiet", "--no-tags", remote, "+refs/heads/main:refs/remotes/"+remote+"/main"); err != nil {
		return err
	}
	signers, err := readSigners(g, head)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(signers) }()
	tree, err := g.input("", "mktree")
	if err != nil {
		return err
	}
	scratch, err := g.commitTree(strings.TrimSpace(tree), "-m", "release-cut: the start check of "+what+", never pushed", "-S")
	if err != nil {
		return refuse("the checkout's key does not sign a commit (%v); %s is only run by the release writer, nothing is written", err, what)
	}
	good, err := signedByWriter(g, scratch, signers)
	if err != nil {
		return err
	}
	if !good {
		return refuse("a commit signed with the checkout's key is not good against %s of main %s: %s is only run by the release writer (P4 refuses the commit at the push); nothing is written (the key's public half belongs in that file)", signersFile, short(head), what)
	}
	return nil
}

// trailer is the value of `<key>: <value>` in a commit message; "" when absent.
func trailer(msg, key string) string {
	for _, l := range strings.Split(msg, "\n") {
		if v, ok := strings.CutPrefix(l, key+": "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func cutOnce(o cutOptions) (sha string, moved bool, err error) {
	g := gitRepo{dir: o.repo}
	refs, err := remoteRefs(g, o.remote, "refs/heads/main", "refs/heads/release/pending", "refs/heads/rc/*")
	if err != nil {
		return "", false, err
	}
	head, pending := refs["refs/heads/main"], refs["refs/heads/release/pending"]
	if head == "" {
		return "", false, fmt.Errorf("%s has no main", o.remote)
	}
	fetch := []string{"fetch", "--quiet", "--no-tags", o.remote, "+refs/heads/main:refs/remotes/" + o.remote + "/main"}
	if pending != "" {
		fetch = append(fetch, "+refs/heads/release/pending:refs/remotes/"+o.remote+"/release/pending")
	}
	id, base := newestCandidate(refs)
	if id != "" {
		fetch = append(fetch, "+refs/heads/rc/"+id+":refs/remotes/"+o.remote+"/rc/"+id)
	}
	if _, err := g.run(fetch...); err != nil {
		return "", false, err
	}
	var read, later []pin
	if pending != "" {
		f, err := readPending(g, pending)
		if err != nil {
			return "", false, err
		}
		if len(f.bad) > 0 {
			// A cut that left a line out would drop the pin it was meant to hold when it resets the
			// branch: it refuses and names the one command that heals the file.
			return "", false, refuse("%d line(s) of release/pending %s do not read as a pin; a cut never drops a pin silently, so it refuses\n%s", len(f.bad), short(pending), strings.TrimSuffix(f.report(), "\n"))
		}
		if read, later = due(f.pins, o.time); len(later) > 0 {
			say(o.stderr, "batch: %d pin(s) held after %s wait for the next cut\n", len(later), o.time)
		}
	}

	tmp, err := os.MkdirTemp("", "release-cut-")
	if err != nil {
		return "", false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	wt := filepath.Join(tmp, "tree")
	if _, err := g.run("worktree", "add", "--detach", "--quiet", wt, head); err != nil {
		return "", false, err
	}
	defer func() { _, _ = g.run("worktree", "remove", "--force", wt) }()
	w := gitRepo{dir: wt}

	// A cut on main whose release is not whole is completed first, from its own tree: a cut is
	// never done while a version it names is missing from the registry.
	completed, err := complete(o, g, w, head, base)
	if err != nil {
		return "", false, err
	}
	applied, skipped, err := applyPins(wt, read)
	if err != nil {
		return "", false, err
	}
	for _, s := range skipped {
		say(o.stderr, "batch: a held pin is skipped: %s\n", s)
	}
	if err := o.step("apply"); err != nil {
		return "", false, err
	}
	released, err := release(o, w, head)
	if err != nil {
		return "", false, err
	}
	tree, changed, err := snapshot(w, head)
	if err != nil {
		return "", false, err
	}
	if !changed {
		say(o.stderr, "batch: nothing to apply and nothing to release; the cut is at main %s\n", short(head))
		dropPins(o, g, read)
		return head, false, nil
	}

	if err := o.step("commit"); err != nil {
		return "", false, err
	}
	applies := "none"
	if pending != "" {
		applies = pending
	}
	var body strings.Builder
	fmt.Fprintf(&body, "chore(release): cut %s [skip ci]\n\n", o.time)
	fmt.Fprintf(&body, "The release writer's one commit of the candidate cut at %s.\n", o.time)
	section := func(title string, lines []string) {
		if len(lines) > 0 {
			fmt.Fprintf(&body, "\n%s\n", title)
			for _, l := range lines {
				fmt.Fprintf(&body, "  %s\n", l)
			}
		}
	}
	section(fmt.Sprintf("Version lines applied from release/pending %s (%d held pin(s)):", short(pending), len(read)), applied)
	section("Held pins skipped (reported, the cut applies the rest):", skipped)
	section("Completed (published now for the earlier cut that named each):", completed)
	section("Released:", released)
	fmt.Fprintf(&body, "\nCandidate-Cut: %s\nPending-Applied: %s\n", o.time, applies)
	ct := []string{tree, "-p", head, "-m", body.String()}
	if o.sign {
		ct = append(ct, "-S") // P4 knows a cut by the release writer's signature, not by its text
	} else if o.dry {
		say(o.stderr, "batch: dry run: the cut's commit is not signed (a pushed cut signs it with the release writer's key)\n")
	}
	commit, err := w.commitTree(ct...)
	if err != nil {
		return "", false, err
	}

	// C2: the guards judge the one commit before anything reaches main.
	if err := o.step("guards"); err != nil {
		return "", false, err
	}
	if _, err := w.run("checkout", "--quiet", "--detach", commit); err != nil {
		return "", false, err
	}
	for _, guard := range o.guards {
		say(o.stderr, "batch: guard on %s: %s\n", short(commit), guard)
		if _, err := shell(wt, o.stderr, []string{"CUT_COMMIT=" + commit, "CUT_BASE=" + head}, guard); err != nil {
			return "", false, refuse("the guard %q fails on the cut's commit %s (%v); nothing is pushed", guard, short(commit), err)
		}
	}

	if o.dry {
		say(o.stderr, "batch: dry run: %s would be pushed to main over %s; release/pending is not reset\n", short(commit), short(head))
		return commit, false, nil
	}
	if err := o.step("push"); err != nil {
		return "", false, err
	}
	if _, perr := g.run("push", "--quiet", o.remote, commit+":refs/heads/main"); perr != nil {
		// Only a main that moved is a race (the cut starts again); any other refusal is reported as
		// it is, with the whole ref.
		if err := pushError(g, o.remote, "refs/heads/main", head, perr); err != nil {
			return "", false, err
		}
		return "", true, nil
	}
	dropPins(o, g, read)
	return commit, false, nil
}

// releasedLines are the `<chart dir> <version>` lines under "Released:" of a cut's message.
func releasedLines(msg string) [][2]string {
	var out [][2]string
	in := false
	for _, l := range strings.Split(msg, "\n") {
		switch {
		case l == "Released:":
			in = true
		case in && strings.HasPrefix(l, "  "):
			if f := strings.Fields(l); len(f) == 2 {
				out = append(out, [2]string{f[0], f[1]})
			}
		default:
			in = false
		}
	}
	return out
}

// cuts are the cuts on main since the newest candidate (base, which is itself judged; all of main
// when there is no candidate), oldest first: each commit that carries the Candidate-Cut trailer and
// is signed by a key of the allowed signers of main, wherever it sits in that history. A commit
// with the trailer and without that signature is no cut and is passed over.
func cuts(g gitRepo, head, base string) ([]string, error) {
	signers, err := readSigners(g, head)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(signers) }()
	span := []string{"log", "--reverse", "--format=%H", "--grep=^Candidate-Cut: ", head}
	if base != "" {
		span = append(span, "--not", base+"^@")
	}
	out, err := g.run(span...)
	if err != nil {
		return nil, err
	}
	var list []string
	for _, c := range strings.Fields(out) {
		msg, err := g.run("log", "-1", "--format=%B", c)
		if err != nil {
			return nil, err
		}
		if trailer(msg, "Candidate-Cut") == "" {
			continue
		}
		good, err := signedByWriter(g, c, signers)
		if err != nil {
			return nil, err
		}
		if good {
			list = append(list, c)
		}
	}
	return list, nil
}

// complete publishes, from the tree of each cut on main since the newest candidate (cuts, oldest
// first), each version its Released lines name that the registry does not hold (a cut that stopped
// between its push and a publish, also when ordinary commits or later cuts landed on main after
// it). It returns the versions it published, each with the cut that named it; the checkout w is
// left at head.
func complete(o cutOptions, g, w gitRepo, head, base string) (done []string, err error) {
	if o.reg == nil {
		return nil, nil
	}
	list, err := cuts(g, head, base)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	defer func() {
		if _, back := w.run("checkout", "--quiet", "--detach", head); back != nil && err == nil {
			done, err = nil, back
		}
	}()
	for _, c := range list {
		got, err := completeCut(o, g, w, c)
		if err != nil {
			return nil, err
		}
		done = append(done, got...)
	}
	return done, nil
}

// completeCut publishes, from the tree of the cut c (w is checked out there), each version its
// Released lines name that the registry does not hold.
func completeCut(o cutOptions, g, w gitRepo, c string) ([]string, error) {
	msg, err := g.run("log", "-1", "--format=%B", c)
	if err != nil {
		return nil, err
	}
	if _, err := w.run("checkout", "--quiet", "--detach", c); err != nil {
		return nil, err
	}
	var done []string
	for _, r := range releasedLines(msg) {
		dir, version := r[0], r[1]
		list, err := o.reg.List(w.dir, dir)
		if err != nil {
			return nil, err
		}
		held := false
		for _, p := range list {
			held = held || p.Version == version
		}
		if held {
			continue
		}
		hash, err := releasedHash(w, c, dir)
		if err != nil {
			return nil, err
		}
		if err := o.step("complete"); err != nil {
			return nil, err
		}
		say(o.stderr, "batch: the cut %s names %s %s, which the registry does not hold; it is published now\n", short(c), dir, version)
		if err := o.reg.Publish(w.dir, dir, version, hash); err != nil {
			return nil, err
		}
		done = append(done, dir+" "+version+" (the cut "+short(c)+")")
	}
	return done, nil
}

// releasedHash is the content hash the cut at head published the chart with: releaseChart hashes the
// checkout before it sets the chart's version, so the hash is of head's tree with the chart's own
// version line as head's parent holds it. The checkout (at head) is left as it was.
func releasedHash(w gitRepo, head, dir string) (string, error) {
	before, err := chartFile(w, head+"^1", dir)
	if err != nil {
		return contentHash(w, head, dir) // a chart the parent does not hold: nothing was set before
	}
	m := topVersion.FindStringSubmatchIndex(before)
	file := filepath.Join(w.dir, dir, "Chart.yaml")
	disk, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return "", err
	}
	d := topVersion.FindSubmatchIndex(disk)
	if m == nil || d == nil {
		return "", refuse("%s/Chart.yaml has no top-level version: line", dir)
	}
	old := append(append(append([]byte(nil), disk[:d[2]]...), before[m[2]:m[3]]...), disk[d[3]:]...)
	if err := os.WriteFile(file, old, 0o600); err != nil {
		return "", err
	}
	tree, _, serr := snapshot(w, head)
	if err := os.WriteFile(file, disk, 0o600); err != nil {
		return "", err
	}
	if _, err := w.run("add", "-u"); err != nil {
		return "", err
	}
	if serr != nil {
		return "", serr
	}
	return contentHash(w, tree, dir)
}

// snapshot stages the tracked files of the checkout: the tree, and whether it differs from head.
func snapshot(w gitRepo, head string) (string, bool, error) {
	if _, err := w.run("add", "-u"); err != nil {
		return "", false, err
	}
	tree, err := w.line("write-tree")
	if err != nil {
		return "", false, err
	}
	was, err := w.line("rev-parse", head+"^{tree}")
	return tree, tree != was, err
}

// release is (b): the release set of the checkout, formed again until it is empty. It returns
// `<chart dir> <version>` of each chart released.
func release(o cutOptions, w gitRepo, head string) ([]string, error) {
	var released []string
	for round := 1; round <= maxRounds; round++ {
		tree, changed, err := snapshot(w, head)
		if err != nil {
			return nil, err
		}
		at := head
		if changed {
			if at, err = w.commitTree(tree, "-p", head, "-m", fmt.Sprintf("release-cut: round %d", round)); err != nil {
				return nil, err
			}
		}
		set, err := o.releaseSet(w.dir, at)
		if err != nil {
			return nil, err
		}
		if len(set) == 0 {
			return released, nil
		}
		if o.reg == nil {
			say(o.stderr, "batch: no registry: the release set %s is left to the cut's check\n", strings.Join(set, " "))
			return released, nil
		}
		order, err := leavesFirst(w, at, set)
		if err != nil {
			return nil, err
		}
		for _, dir := range order {
			v, err := releaseChart(o, w, at, dir)
			if err != nil {
				return nil, err
			}
			released = append(released, dir+" "+v)
		}
	}
	return nil, refuse("the release set does not settle in %d rounds", maxRounds)
}

// chartFile reads <commit>:<dir>/Chart.yaml.
func chartFile(w gitRepo, commit, dir string) (string, error) {
	return w.run("cat-file", "blob", commit+":"+dir+"/Chart.yaml")
}

// watched is the chart folder and each file:// dependency folder outside it, as
// scripts/check-chart-content-after-version.py watches them.
func watched(w gitRepo, commit, dir string) ([]string, error) {
	text, err := chartFile(w, commit, dir)
	if err != nil {
		return nil, err
	}
	paths := []string{dir}
	for _, m := range fileDep.FindAllStringSubmatch(text, -1) {
		dep := path.Clean(path.Join(dir, m[1]))
		if dep == ".." || strings.HasPrefix(dep, "../") {
			return nil, fmt.Errorf("%s/Chart.yaml: the dependency file://%s lies outside the repository", dir, m[1])
		}
		if dep != dir && !strings.HasPrefix(dep, dir+"/") && !contains(paths, dep) {
			paths = append(paths, dep)
		}
	}
	return paths, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// contentHash is the hash a version is published with: the git trees of the watched folders in
// the tree (or commit) before the cut sets the version. Equal content gives an equal hash on
// every run.
func contentHash(w gitRepo, commit, dir string) (string, error) {
	paths, err := watched(w, commit, dir)
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		tree, err := w.line("rev-parse", commit+":"+p)
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(h, p+" "+tree+"\n") // a hash never fails a write
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// leavesFirst orders the release set: a chart after the charts of the set it depends on by
// file://, the umbrella last.
func leavesFirst(w gitRepo, commit string, set []string) ([]string, error) {
	deps := map[string][]string{}
	for _, dir := range set {
		paths, err := watched(w, commit, dir)
		if err != nil {
			return nil, err
		}
		for _, p := range paths[1:] {
			if contains(set, p) {
				deps[dir] = append(deps[dir], p)
			}
		}
	}
	rest := append([]string(nil), set...)
	sort.Slice(rest, func(i, j int) bool {
		if (rest[i] == umbrellaDir) != (rest[j] == umbrellaDir) {
			return rest[j] == umbrellaDir
		}
		return rest[i] < rest[j]
	})
	var order []string
	for len(rest) > 0 {
		next := -1
		for i, dir := range rest {
			ready := true
			for _, d := range deps[dir] {
				ready = ready && contains(order, d)
			}
			if ready {
				next = i
				break
			}
		}
		if next < 0 {
			return nil, refuse("the charts %s depend on each other by file://", strings.Join(rest, " "))
		}
		order = append(order, rest[next])
		rest = append(rest[:next], rest[next+1:]...)
	}
	return order, nil
}

// chooseVersion is the version a chart is released at: a registry version above the current one
// that was published with an equal content hash (a cut run again: nothing is published), else the
// highest of the registry and the current version, + 1 in its patch number.
func chooseVersion(list []published, current, hash string) (string, bool) {
	top := current
	for _, p := range list {
		if p.Hash == hash && compareSemver(p.Version, current) > 0 {
			return p.Version, true
		}
	}
	for _, p := range list {
		if compareSemver(p.Version, top) > 0 {
			top = p.Version
		}
	}
	core, _ := splitSemver(top)
	prefix := ""
	if strings.HasPrefix(top, "v") {
		prefix = "v"
	}
	return fmt.Sprintf("%s%s.%s.%s", prefix, core[0], core[1], incrementDigits(core[2])), false
}

// incrementDigits adds one to a string of digits of any length.
func incrementDigits(s string) string {
	s = strings.TrimLeft(s, "0")
	b := []byte("0" + s)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < '9' {
			b[i]++
			break
		}
		b[i] = '0'
	}
	return strings.TrimLeft(string(b[:len(b)-1]), "0") + string(b[len(b)-1])
}

// releaseChart sets the chart's version, publishes it unless the registry holds its content, and
// writes its lockstep sites.
func releaseChart(o cutOptions, w gitRepo, at, dir string) (string, error) {
	text, err := chartFile(w, at, dir)
	if err != nil {
		return "", err
	}
	m := topVersion.FindStringSubmatchIndex(text)
	if m == nil {
		return "", refuse("%s/Chart.yaml has no top-level version: line", dir)
	}
	// The hash is of the checkout as it is packaged: with the lockstep sites the charts released
	// before this one wrote, before this chart's version is set.
	now, _, err := snapshot(w, at)
	if err != nil {
		return "", err
	}
	hash, err := contentHash(w, now, dir)
	if err != nil {
		return "", err
	}
	list, err := o.reg.List(w.dir, dir)
	if err != nil {
		return "", err
	}
	version, reused := chooseVersion(list, text[m[2]:m[3]], hash)
	file := filepath.Join(w.dir, dir, "Chart.yaml")
	disk, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return "", err
	}
	d := topVersion.FindSubmatchIndex(disk)
	if d == nil {
		return "", refuse("%s/Chart.yaml has no top-level version: line", dir)
	}
	out := append(append(append([]byte(nil), disk[:d[2]]...), version...), disk[d[3]:]...)
	if err := os.WriteFile(file, out, 0o600); err != nil {
		return "", err
	}
	if reused {
		say(o.stderr, "batch: %s %s holds this content (%s); it is used again, nothing is published\n", dir, version, hash[:12])
		if err := o.reg.Sign(w.dir, dir, version); err != nil {
			return "", err
		}
	} else {
		if err := o.step("publish"); err != nil {
			return "", err
		}
		if err := o.reg.Publish(w.dir, dir, version, hash); err != nil {
			return "", err
		}
	}
	if err := o.step("sites"); err != nil {
		return "", err
	}
	if err := o.sites.Write(w.dir, dir, version); err != nil {
		return "", err
	}
	return version, nil
}
