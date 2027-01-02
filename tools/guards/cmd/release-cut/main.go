// Command release-cut is the release writer at the cut of a candidate (FND-143). Between two
// candidates no release writer pushes to main: the image-tag moves of deploy-bump go to the
// branch release/pending, and a pull request that changes a chart's files does not set the chart's
// version. The cut writes it all to main as ONE commit, and conformance-local takes from the tree
// every chart that changed since the newest candidate.
//
//	cd tools/guards && go run ./cmd/release-cut since-candidate -repo <dir> -base <commit> [-remote origin] [-depth N]
//
// prints the paths changed between the newest candidate rc/<id> of the remote and <commit>, one a
// line, for the changed list of the local pack (scripts/local-pack.sh charts --changed). A remote
// without a candidate prints nothing. -depth N fetches the candidate N commits deep (a shallow
// checkout of CI); without it the fetch is whole.
//
//	cd tools/guards && go run ./cmd/release-cut batch -repo <dir> [-remote origin] [-time <yyyymmddThhmmssZ>]
//	    [-base <commit>] [-attempts 3] [-content-check <file>] [-registry oci://ghcr.io/<org> [-sign-key <key>] [-syft <program>]]
//	    [-dry-run] [-guard <cmd>]...
//
// is the steps (a) to (c) and (e) of the cut, on ONE commit H of main of the remote: -base, or
// main's head when the cut starts. Main goes on merging while the cut runs; what it merged after H
// is for the next cut. H holds the newest candidate and every cut that is on main, or it is refused.
// It prints the commit the candidate is cut at, the only line on stdout:
//
//	(a) the held pins of release/pending (its one file pins.jsonl, pins.go) are applied onto H's
//	    current tree: the newest entry of each line, found by its key (the line and its parents
//	    with the values masked). A held pin whose file or line is no longer on main is reported
//	    in the commit's summary and skipped; nothing on release/pending is a file of main.
//	    The direct pins of the kit that the release writer moved on main after H are applied with
//	    them: they name the images built from H, whose build ended behind a later merge.
//	    The node content the result pins is then judged as the API judges it (nodecontent.go): a
//	    provider's profile that needs it and a pair of values that is empty or incomplete refuse
//	    the cut, named with the build that fills them. So does content that is older than the files
//	    it is built from (builtfrom.go), named with the files and the commits that changed them.
//	(b) the release set is what -content-check (scripts/check-chart-content-after-version.py)
//	    lists on the result; leaves first, the umbrella products/catalyst/chart last. Each chart
//	    gets the registry's highest version + 1 unless the registry holds a version whose content
//	    hash (the tree of the chart folder and of its file:// dependencies) is equal: that
//	    version is used again and nothing is published. The registry (registry.go: helm, gh,
//	    cosign and syft, as blueprint-release did) lists, packages from the tree of the cut,
//	    pushes and signs; the lockstep sites (sites.go) are then written in that tree. The set
//	    is formed again until it is empty (a site written into the umbrella puts the umbrella in
//	    it). A pinned chart (a bootstrap-kit slot, a source of the catalogue seed) whose version the
//	    registry does not hold, or is ahead of its pin, is released too, at that version (pinned.go):
//	    a new chart, or one whose version a held pin moved, is in no release set. The row of a
//	    published chart leaves scripts/expected-unpublished-catalog-seed-pins.yaml. A pin that is
//	    still without a chart refuses the cut, named, on a dry run as on a cut that is pushed; one
//	    without a chart folder refuses it before anything is published. A version is published once:
//	    the registry is read for it when it is chosen and again right before its push, and one it
//	    holds with other content refuses the cut, as does a list of versions that lacks one the
//	    registry holds. A pinned version that an earlier cut published and did not sign is signed.
//	    -dry-run makes and judges the commit, prints it, and publishes, signs and pushes nothing.
//	    A cut that is pushed refuses to start, before it writes anything, without what a whole cut
//	    needs: -registry, -sign-key (or keyless signing), a -guard, and the SSH signing key of the
//	    checkout (gpg.format ssh, user.signingkey). On the repository's own runner it also refuses
//	    a job image whose gh does not say it reads every page of a chart's versions.
//	(c) one commit, signed with that key, with the trailers `Candidate-Cut: <time>` and
//	    `Pending-Applied: <commit of release/pending, or none>` and `[skip ci]` in its subject.
//	    Each -guard runs as `bash -c <cmd>` in a checkout of that commit (CUT_COMMIT and CUT_BASE
//	    in its environment, and CUT_PUBLISHES: the charts this cut publishes after the guards,
//	    `<name> <version> <chart dir> <commit>` a line) BEFORE the first chart is published; one
//	    that fails refuses the cut: nothing is published and nothing reaches main. Then the charts
//	    are published and signed
//	    (publish.go) in their order, each packaged from that commit, and the commit is brought to
//	    main (join.go): as a fast forward while main is at H, else as the second parent of a merge
//	    commit on main's head, signed too, with the trailer `Candidate-Joined: <the cut's commit>`.
//	    Nothing is judged or published again; the candidate is the cut's commit, not the join.
//	A cut is refused when an image it would pin was built from a commit that H does not contain
//	    (builtFromBase in join.go): each pin names its source.
//	(e) the entries the cut applied are dropped from pins.jsonl by a compare-and-swap push; the
//	    entries held since stay for the next cut, and one not dropped is applied again and moves
//	    nothing.
//
// Nothing to apply and nothing to release: no commit; the guards judge H itself, before a
// publish that completes an earlier cut, and H is printed. A commit of main that carries
// `Candidate-Cut:` is a cut that may have stopped after its push: each version its `Released:`
// lines name that the registry does not hold is published from that commit's tree first, so a
// second run completes the release and never takes an incomplete one as done.
//
//	cd tools/guards && go run ./cmd/release-cut node-content [-repo <dir>] [-commit <commit>]
//
// judges the node content of one commit as batch does (release-candidate.sh cut --commit).
//
//	cd tools/guards && go run ./cmd/release-cut guards [-repo <dir>] [-commit <commit>] [-main <ref>] -guard <cmd>...
//
// runs the guards in a checkout of one commit as batch does (guards.go), for the same caller, which
// gives both the same list. Without a -guard, and for a commit that main (-main, by default
// origin/main as fetched) does not contain, it refuses. The last line names the commit judged. CUT_BASE is the commit itself and
// CUT_PUBLISHES is empty: the cut publishes nothing for a commit that is given.
//
//	cd tools/guards && go run ./cmd/release-cut images [-repo <dir>] [-commit <commit>] [-pending <ref>] [-held]
//
// says for every image of ours that a workflow builds whether the commit names a build of its newest
// code (images.go): fresh, older with the changes it lacks, not judged with the reason, or not in the
// release. It reads Git alone and writes nothing. It is one of the guards of every cut (CUT_GUARDS
// of scripts/release-candidate.sh), which refuses while one is older or not judged.
// -held counts the pins held on release/pending: what the next cut of a commit of main would name.
//
//	cd tools/guards && go run ./cmd/release-cut product-images [-repo <dir>] [-commit <commit>] [-sign [-sign-key <key>]]
//
// refuses an image of ours that a chart of products/ names and no workflow here builds, unless by the
// digest that product-images.txt lists; -sign, of a cut that is no dry run, signs them (productimages.go).
// So it does with the charts of platform/_catalog/external.yaml, which another repository builds, and
// their images; -sign first copies such a chart to our registry when it is not there (external.go).
//
//	cd tools/guards && go run ./cmd/release-cut image-paths [-repo <dir>] [-commit <commit>]
//
// refuses a file that an image of ours is built from and that the push paths of its build workflow
// (or the pull request paths, where it has them) do not match, with the image, the file and the
// workflow (imagepaths.go): what the check above takes as the code of an image is all of it. It
// reads one commit and no history, and runs with the guards of every pull request.
//
//	cd tools/guards && go run ./cmd/release-cut hold -repo <dir> -message <subject> -source <commit> -workflow <workflow file> [-remote origin] [-time <RFC 3339>] [-attempts 5] <path>...
//
// is the writer of deploy-bump: the image pins it moved in the paths (the work tree against HEAD;
// only a value of a line may move) are appended to pins.jsonl of release/pending by a
// compare-and-swap push (fetch, append, push; a refused push reads and appends again; no merge of
// main, ever). A pin of a direct-pin manifest of the kit is not held: it is written to main at
// once, signed, as P4 allows, with the trailers `Built-From: <source>` and
// `Pinned-By: <workflow file>`. -source is the commit the image was built from, which the
// checkout's HEAD need not be, and -workflow the workflow that writes the pin (GITHUB_WORKFLOW_REF);
// without either nothing is held, and a pin the cut refuses is named with its workflow. When no line moved and the message
// names the digest a line pins already, that line is held again with the new source (builtAgain).
// Prints `<commit> <ref>` per branch written.
//
//	cd tools/guards && go run ./cmd/release-cut push-check -repo <dir> -actor <login> [-since <sha>] -before <sha> -after <sha>
//
// is rule P4 (push.go): a commit pushed to main outside the merge queue passes only when it writes
// gate records, or is a cut (trailer AND the release writer's SSH signature) or its signed join, or
// moves only image pins of direct-pin manifests of the kit and is signed by the release writer.
//
//	cd tools/guards && go run ./cmd/release-cut pending-pins -repo <dir> [-remote origin] [-depth N]
//
// is condition C4 (pending.go): it applies the pins held in pins.jsonl onto the checkout of a pull
// request, so that its pack and install never run images older than main's code. A line that does
// not read as a pin is reported as a warning and left out; it never fails a pull request.
//
//	cd tools/guards && go run ./cmd/release-cut pending drop-line [-repo <dir>] [-remote origin] [-attempts 5] <n> <hash>
//
// is the repair a cut's refusal names (pending.go): it removes exactly line n of pins.jsonl, a
// line that does not read as a pin, by a compare-and-swap push as the release writer (the workflow
// cut-release-candidate with the input drop_line).
//
//	cd tools/guards && go run ./cmd/release-cut direct-pins [-repo <dir>]
//
// prints the direct-pin class of the checkout: every manifest under clusters/_template that names
// an image of ours by tag or digest (pins.go directPin), the one rule the writer and P4 share.
//
//	cd tools/guards && go run ./cmd/release-cut sites
//
// prints the table of the lockstep sites the cut writes (sites.go), `name<TAB>path` a line; the
// guard scripts/check-release-lockstep-writer.py reads its sites from this output.
//
// Exit 0: done. Exit 1: refused (a guard, a line of pending, a release set that does not settle,
// a push that is not a cut). Exit 2: cannot run (an argument, git, a command, or main moved during
// each push of the join).
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		say(stderr, "usage: release-cut since-candidate|batch|node-content|images|product-images|image-paths|guards|hold|push-check|pending-pins|pending drop-line|direct-pins|sites [flags] (see the comment of the command)\n")
		return 2
	}
	switch args[0] {
	case "since-candidate":
		return runSince(args[1:], stdout, stderr)
	case "batch":
		return runBatch(args[1:], stdout, stderr)
	case "node-content":
		return runNodeContent(args[1:], stderr)
	case "images":
		return runImages(args[1:], stdout, stderr)
	case "product-images":
		return runProductImages(args[1:], stdout, stderr)
	case "image-paths":
		return runImagePaths(args[1:], stdout, stderr)
	case "guards":
		return runGuards(args[1:], stderr)
	case "push-check":
		return runPushCheck(args[1:], stdout, stderr)
	case "pending-pins":
		return runPendingPins(args[1:], stdout, stderr)
	case "pending":
		return runPending(args[1:], stdout, stderr)
	case "hold":
		return runHold(args[1:], stdout, stderr)
	case "direct-pins":
		return runDirectPins(args[1:], stdout, stderr)
	case "sites":
		return runSites(stdout)
	}
	say(stderr, "release-cut: unknown subcommand %q (since-candidate, batch, node-content, images, product-images, image-paths, guards, hold, push-check, pending-pins, pending drop-line, direct-pins, sites)\n", args[0])
	return 2
}

// say writes one message; a write to stdout or stderr that fails is not a failure of the cut.
func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// command is the one place the command starts a program: git, python3 for the content check and
// the catalogue seed, helm, gh, cosign and syft for the registry, and bash for the guards (-guard).
func command(dir, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	return cmd
}

// releaseWriter is the author and committer of every commit the release writer makes here: the
// rounds and the commit of a cut, its start check, and its writes of release/pending. It is
// stated once, here, never taken from the git config or the environment of whoever runs the cut,
// so a dry run on a runner without a git identity commits as a pushed cut does. It is the name
// and e-mail scripts/ci/use-release-writer.sh configures (wiring_test.go holds the two equal);
// the push check (P4) judges the SSH signature, not this name.
var releaseWriter = struct{ name, email string }{"github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com"}

// gitRepo runs git in one directory.
type gitRepo struct{ dir string }

// git is `git args...` in the repository, without git's background maintenance. A fetch or a
// commit otherwise leaves a detached `git maintenance run --auto` behind, and one of its tasks is
// `git worktree prune`. That prune deletes the entry of the next `git worktree add` when it meets
// it in the moment between its folder .git/worktrees/<name> and its file locked: the add then
// ends with "could not open '.git/worktrees/tree/locked' for writing". Every git command of the
// tool starts here.
func (g gitRepo) git(args ...string) *exec.Cmd {
	return command(g.dir, "git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
}

func (g gitRepo) run(args ...string) (string, error) {
	return g.runEnv(nil, args...)
}

// commitTree is `git commit-tree args...` as releaseWriter, author and committer: its variables
// come last in the environment, so they win over any the caller has and over the git config.
func (g gitRepo) commitTree(args ...string) (string, error) {
	out, err := g.runEnv([]string{
		"GIT_AUTHOR_NAME=" + releaseWriter.name, "GIT_AUTHOR_EMAIL=" + releaseWriter.email,
		"GIT_COMMITTER_NAME=" + releaseWriter.name, "GIT_COMMITTER_EMAIL=" + releaseWriter.email,
	}, append([]string{"commit-tree"}, args...)...)
	return strings.TrimSpace(out), err
}

// runEnv is run with env added after the process's environment (the last of a name wins).
func (g gitRepo) runEnv(env []string, args ...string) (string, error) {
	cmd := g.git(args...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func (g gitRepo) line(args ...string) (string, error) {
	out, err := g.run(args...)
	return strings.TrimSpace(out), err
}

// remoteRefs lists the refs of the remote that match the patterns: ref name to commit.
func remoteRefs(g gitRepo, remote string, patterns ...string) (map[string]string, error) {
	out, err := g.run(append([]string{"ls-remote", "--refs", remote}, patterns...)...)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			refs[f[1]] = f[0]
		}
	}
	return refs, nil
}

// short is the first 7 characters of a commit id; any other name (a ref) is printed whole.
func short(sha string) string {
	if len(sha) > 7 && strings.Trim(sha, "0123456789abcdef") == "" {
		return sha[:7]
	}
	return sha
}
