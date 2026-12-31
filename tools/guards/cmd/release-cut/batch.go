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
	Holds(name, version string) (held, error)               // the version of the chart name, as an installation pulls it
	Publish(worktree, chartDir, version, hash string) error // pushes and signs; never a version that is held
	Sign(name, version string) error                        // a version the registry holds
	Check() (string, error)                                 // a write to the scratch repository before the cut writes anything; a note to print
}

// held is what the registry holds of one version of a chart.
type held struct {
	there    bool
	hash     string // the content hash of the cut that published it; "" when no cut did
	unsigned bool   // a cut published it and stopped before its signature or attestation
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
	attempts := fs.Int("attempts", 3, "how many attempts the cut makes when main moves in a file it reads or writes")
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
		if err := checkTagReader(run); err != nil {
			return exitCode(stderr, "batch", err)
		}
		reg, err := newOCIRegistry(*repository, *signKey, keyless, *dry, *syft, tmp, run)
		if err != nil {
			say(stderr, "batch: %v\n", err)
			return 2
		}
		reg.log = stderr
		o.reg, o.sites = reg, treeSites{run: run}
		if *dry {
			o.reg = dryRegistry{registry: reg, w: stderr}
		}
	}
	sha, err := cut(o)
	if err != nil {
		return exitCode(stderr, "batch", err)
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

func (d dryRegistry) Sign(name, version string) error {
	say(d.w, "batch: dry run: %s %s would be signed again\n", name, version)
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
	p := &plan{}
	pins := newPinState()
	completed, err := complete(o, g, w, head, base, p, pins)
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
	// Judged on the tree with the held pins in it, before anything else is asked: no later step
	// changes the pair, and a release without it is of no use.
	judged, _, err := snapshot(w, head)
	if err != nil {
		return "", false, err
	}
	if err := checkNodeContent(w, judged); err != nil {
		return "", false, err
	}
	if err := pins.readPins(o, w); err != nil {
		return "", false, err
	}
	if err := release(o, w, head, pins, p); err != nil {
		return "", false, err
	}
	signed, err := pins.checkPins(o, w, p)
	if err != nil {
		return "", false, err
	}
	if o.reg != nil {
		if err := dropRegistered(w.dir); err != nil {
			return "", false, err
		}
	}
	tree, changed, err := snapshot(w, head)
	if err != nil {
		return "", false, err
	}
	if !changed {
		say(o.stderr, "batch: nothing to apply and nothing to release; the cut is at main %s\n", short(head))
		// The guards judged a cut on main before its push. Any other head is judged now.
		if !judgedCut(g, head) {
			if err := runGuards(o, w, head, head, p); err != nil {
				return "", false, err
			}
		}
		if err := p.publish(o, w, head); err != nil {
			return "", false, err
		}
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
	section("Signed (published by a cut that stopped before the signature):", signed)
	section("Released:", p.released)
	fmt.Fprintf(&body, "\nCandidate-Cut: %s\nPending-Applied: %s\n", o.time, applies)
	if !o.sign && o.dry {
		say(o.stderr, "batch: dry run: the cut's commit is not signed (a pushed cut signs it with the release writer's key)\n")
	}
	commitOn := func(tree, parent string) (string, error) {
		ct := []string{tree, "-p", parent, "-m", body.String()}
		if o.sign {
			ct = append(ct, "-S") // P4 knows a cut by the release writer's signature, not by its text
		}
		return w.commitTree(ct...)
	}
	commit, err := commitOn(tree, head)
	if err != nil {
		return "", false, err
	}

	// C2: the guards judge the one commit before anything reaches main.
	if err := o.step("guards"); err != nil {
		return "", false, err
	}
	if err := runGuards(o, w, commit, head, p); err != nil {
		return "", false, err
	}
	if !o.dry && len(p.jobs) > 0 {
		// A main that moved while the guards ran refuses the push below: the cut looks now, before
		// it publishes anything for a commit that cannot land.
		var ok bool
		if head, commit, ok, err = carry(o, g, head, commit, commitOn); err != nil || !ok {
			return "", err == nil, err
		}
	}
	if err := p.publish(o, w, commit); err != nil {
		return "", false, err
	}

	if o.dry {
		say(o.stderr, "batch: dry run: %s would be pushed to main over %s; release/pending is not reset\n", short(commit), short(head))
		return commit, false, nil
	}
	for try := 1; ; try++ {
		if err := o.step("push"); err != nil {
			return "", false, err
		}
		_, perr := g.run("push", "--quiet", o.remote, commit+":refs/heads/main")
		if perr == nil {
			break
		}
		// Only a main that moved is a race (the commit is carried over, or the cut starts again);
		// any other refusal is reported as it is, with the whole ref.
		if err := pushError(g, o.remote, "refs/heads/main", head, perr); err != nil {
			return "", false, err
		}
		if try == pushTries {
			return "", true, nil
		}
		var ok bool
		if head, commit, ok, err = carry(o, g, head, commit, commitOn); err != nil || !ok {
			return "", err == nil, err
		}
	}
	dropPins(o, g, read)
	return commit, false, nil
}

// runGuards runs each guard in the checkout w at commit. CUT_PUBLISHES tells it the charts that no
// registry holds yet because this cut publishes them after the guards.
func runGuards(o cutOptions, w gitRepo, commit, base string, p *plan) error {
	if _, err := w.run("checkout", "--quiet", "--detach", commit); err != nil {
		return err
	}
	env := []string{"CUT_COMMIT=" + commit, "CUT_BASE=" + base, "CUT_PUBLISHES=" + p.publishes(commit)}
	for _, guard := range o.guards {
		say(o.stderr, "batch: guard on %s: %s\n", short(commit), guard)
		if _, err := shell(w.dir, o.stderr, env, guard); err != nil {
			return refuse("the guard %q fails on the cut's commit %s (%v); nothing is published and nothing is pushed", guard, short(commit), err)
		}
	}
	return nil
}

// judgedCut is whether the head of main is itself a cut of the release writer. What cannot be read
// is no such cut: the guards then run.
func judgedCut(g gitRepo, head string) bool {
	msg, err := g.run("log", "-1", "--format=%B", head)
	if err != nil || trailer(msg, "Candidate-Cut") == "" {
		return false
	}
	signers, err := readSigners(g, head)
	if err != nil {
		return false
	}
	defer func() { _ = os.Remove(signers) }()
	good, err := signedByWriter(g, head, signers)
	return err == nil && good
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

// complete plans the publish, from the tree of each cut on main since the newest candidate (cuts,
// oldest first), of each version its Released lines name that the registry does not hold (a cut
// that stopped between its push and a publish, also when ordinary commits or later cuts landed on
// main after it), and the signature of each that has none. It returns the versions to publish, each
// with the cut that named it; the checkout w is left at head.
func complete(o cutOptions, g, w gitRepo, head, base string, p *plan, pins pinState) (done []string, err error) {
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
		got, err := completeCut(o, g, w, c, p, pins)
		if err != nil {
			return nil, err
		}
		done = append(done, got...)
	}
	return done, nil
}

// completeCut is complete for the one cut c, whose tree w is checked out at.
func completeCut(o cutOptions, g, w gitRepo, c string, p *plan, pins pinState) ([]string, error) {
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
		name, err := chartName(w.dir, dir)
		if err != nil {
			return nil, err
		}
		key := pins.key(name, version)
		h, err := o.reg.Holds(name, version)
		if err != nil {
			return nil, err
		}
		if h.there {
			if h.unsigned && !p.has(key) {
				say(o.stderr, "batch: the cut %s names %s %s, which has no signature; it is signed now\n", short(c), dir, version)
				p.jobs = append(p.jobs, job{at: c, dir: dir, name: name, version: version, signOnly: true})
			}
			continue
		}
		if p.has(key) {
			continue
		}
		hash, err := releasedHash(w, c, dir)
		if err != nil {
			return nil, err
		}
		say(o.stderr, "batch: the cut %s names %s %s, which the registry does not hold; it is published now\n", short(c), dir, version)
		p.jobs = append(p.jobs, job{at: c, dir: dir, name: name, version: version, hash: hash})
		pins.have[key] = true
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

// release is (b): the release set of the checkout, formed again until it is empty; the first round
// also takes the charts pins keeps. Each chart gets its version and its lockstep sites here; its
// publish is planned in p.
func release(o cutOptions, w gitRepo, head string, pins pinState, p *plan) error {
	for round := 1; round <= maxRounds; round++ {
		tree, changed, err := snapshot(w, head)
		if err != nil {
			return err
		}
		at := head
		if changed {
			if at, err = w.commitTree(tree, "-p", head, "-m", fmt.Sprintf("release-cut: round %d", round)); err != nil {
				return err
			}
		}
		set, err := o.releaseSet(w.dir, at)
		if err != nil {
			return err
		}
		kept := map[string]bool{}
		if round == 1 {
			for dir := range pins.kept {
				if !contains(set, dir) {
					kept[dir] = true
					set = append(set, dir)
				}
			}
		}
		if len(set) == 0 {
			return nil
		}
		if o.reg == nil {
			say(o.stderr, "batch: no registry: the release set %s is left to the cut's check\n", strings.Join(set, " "))
			return nil
		}
		order, err := leavesFirst(w, at, set)
		if err != nil {
			return err
		}
		for _, dir := range order {
			j, err := releaseChart(o, w, at, dir, kept[dir])
			if err != nil {
				return err
			}
			if replaced := p.release(j); replaced != "" {
				delete(pins.have, replaced) // never published now: asked again if a pin still names it
			}
			pins.have[j.key()] = true
		}
	}
	return refuse("the release set does not settle in %d rounds", maxRounds)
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

// chooseKept is chooseVersion for a chart whose version line is already the version to release (a
// new chart, or one a held pin moved): that version, unless the registry holds it with other files.
func chooseKept(list []published, current, hash string) (string, bool) {
	for _, p := range list {
		if p.Version == current && p.Hash != hash {
			return chooseVersion(list, current, hash)
		}
		if p.Version == current {
			return current, true
		}
	}
	return current, false
}

// releaseChart sets the chart's version (keep: leaves it) and writes its lockstep sites. The job it
// returns publishes that version, or signs it when the registry holds it with this content.
//
// The version is new by the list of the chart's versions AND by a read of that very version. A list
// that lacks a version the registry holds is not whole (a reader that stopped early): the version
// chosen from it could be one that is published, so the cut is refused.
func releaseChart(o cutOptions, w gitRepo, at, dir string, keep bool) (job, error) {
	name, err := chartName(w.dir, dir)
	if err != nil {
		return job{}, err
	}
	text, err := chartFile(w, at, dir)
	if err != nil {
		return job{}, err
	}
	m := topVersion.FindStringSubmatchIndex(text)
	if m == nil {
		return job{}, refuse("%s/Chart.yaml has no top-level version: line", dir)
	}
	// The hash is of the checkout as it is packaged: with the lockstep sites the charts released
	// before this one wrote, before this chart's version is set.
	now, _, err := snapshot(w, at)
	if err != nil {
		return job{}, err
	}
	hash, err := contentHash(w, now, dir)
	if err != nil {
		return job{}, err
	}
	list, err := o.reg.List(w.dir, dir)
	if err != nil {
		return job{}, err
	}
	choose := chooseVersion
	if keep {
		choose = chooseKept
	}
	present := text[m[2]:m[3]]
	if !lists(list, present) {
		h, err := o.reg.Holds(name, present)
		if err != nil {
			return job{}, fmt.Errorf("whether the registry holds %s %s could not be read: %w", name, present, err)
		}
		if h.there {
			return job{}, refuse("the list of the versions of %s is not whole: it lacks %s, which the registry holds, so a version chosen from it could be published twice; nothing is published", name, present)
		}
	}
	version, reused := choose(list, present, hash)
	if !reused {
		h, err := o.reg.Holds(name, version)
		if err != nil {
			return job{}, fmt.Errorf("whether the registry holds %s %s could not be read: %w", name, version, err)
		}
		if h.there && h.hash != hash {
			return job{}, heldTwice(name, version, h.hash, hash)
		}
		reused = h.there
	}
	file := filepath.Join(w.dir, dir, "Chart.yaml")
	disk, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return job{}, err
	}
	d := topVersion.FindSubmatchIndex(disk)
	if d == nil {
		return job{}, refuse("%s/Chart.yaml has no top-level version: line", dir)
	}
	out := append(append(append([]byte(nil), disk[:d[2]]...), version...), disk[d[3]:]...)
	if err := os.WriteFile(file, out, 0o600); err != nil {
		return job{}, err
	}
	if reused {
		say(o.stderr, "batch: %s %s holds this content (%s); it is used again, nothing is published\n", dir, version, hash[:12])
	} else {
		say(o.stderr, "batch: %s %s is released (%s), published once the guards pass\n", dir, version, hash[:12])
	}
	if err := o.step("sites"); err != nil {
		return job{}, err
	}
	if err := o.sites.Write(w.dir, dir, version); err != nil {
		return job{}, err
	}
	return job{dir: dir, name: name, version: version, hash: hash, signOnly: reused}, nil
}

// lists is whether the list of a chart's versions has the version.
func lists(list []published, version string) bool {
	for _, p := range list {
		if p.Version == version {
			return true
		}
	}
	return false
}
