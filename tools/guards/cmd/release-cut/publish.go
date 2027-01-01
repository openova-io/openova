package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// A cut first forms its whole commit and has it judged, and publishes after: what a guard refuses
// has then cost nothing and left nothing half done. A chart is packaged from the checkout of the
// commit, which holds the files its content hash was made of (its version line aside).

// job is one write of the cut to the registry.
type job struct {
	at                       string // the earlier cut the chart is packaged from; "" is this cut's commit
	dir, name, version, hash string
	signOnly                 bool // the registry holds the version: only its signature is made
}

func (j job) key() string { return j.name + " " + j.version }

// plan is what the cut writes to the registry once its commit is judged.
type plan struct {
	jobs     []job
	released []string // "<chart dir> <version>", the lines under Released: of the cut's message
}

func (p *plan) has(key string) bool {
	for _, j := range p.jobs {
		if j.key() == key {
			return true
		}
	}
	return false
}

// release adds the release of a chart. A chart planned in an earlier round (its files changed
// again since) is released once, at its last version: the earlier plan goes, and its key is
// returned.
func (p *plan) release(j job) (replaced string) {
	var jobs []job
	for _, old := range p.jobs {
		if old.at == "" && old.dir == j.dir {
			replaced = old.key()
			continue
		}
		jobs = append(jobs, old)
	}
	var released []string
	for _, l := range p.released {
		if !strings.HasPrefix(l, j.dir+" ") {
			released = append(released, l)
		}
	}
	p.jobs, p.released = append(jobs, j), append(released, j.dir+" "+j.version)
	return replaced
}

// publishes are the charts the cut pushes, one a line: `<name> <version> <chart dir> <commit>`, the
// commit being the one the chart is packaged from (commit is this cut's). A version that is only
// signed is in the registry already and is not named.
func (p *plan) publishes(commit string) string {
	var lines []string
	for _, j := range p.jobs {
		if j.signOnly {
			continue
		}
		at := commit
		if j.at != "" {
			at = j.at
		}
		lines = append(lines, j.name+" "+j.version+" "+j.dir+" "+at)
	}
	return strings.Join(lines, "\n")
}

// publish does the jobs in their order. w is left at the commit of the last chart packaged.
func (p *plan) publish(o cutOptions, w gitRepo, commit string) error {
	on := ""
	for _, j := range p.jobs {
		if j.signOnly {
			if err := o.reg.Sign(j.name, j.version); err != nil {
				return err
			}
			continue
		}
		at, step := commit, "publish"
		if j.at != "" {
			at, step = j.at, "complete"
		}
		if at != on {
			// The guards ran in this checkout: what they left (built dependencies) is in no package.
			if _, err := w.run("checkout", "--quiet", "--force", "--detach", at); err != nil {
				return err
			}
			if _, err := w.run("clean", "-ffdxq"); err != nil {
				return err
			}
			on = at
		}
		if err := o.step(step); err != nil {
			return err
		}
		if err := o.reg.Publish(w.dir, j.dir, j.version, j.hash); err != nil {
			return err
		}
	}
	return nil
}

// The runner's push mode answers `gh api .../versions` from the registry's tag list, with the gh
// of its job image (scripts/ci-runner/image/gh-dispatch.sh). An image built before that reader
// followed the pages of the list answers with the first page and exit 0: a chart with more versions
// then looks short of its newest ones. Such an image has no answer for tagReaderPath.
const (
	runnerPushMode = "OWNCI_DISPATCH_DIR"
	tagReaderPath  = "ownci/capabilities"
	tagReaderWord  = "tags-every-page"
)

// checkTagReader refuses the cut on a runner whose reader of the version tags is not known to read
// every page. Outside the runner's push mode gh is the GitHub CLI, which follows the pages itself.
func checkTagReader(run runner) error {
	if os.Getenv(runnerPushMode) == "" {
		return nil
	}
	out, err := run("", "gh", "api", tagReaderPath)
	if err == nil {
		for _, word := range strings.Fields(out) {
			if word == tagReaderWord {
				return nil
			}
		}
	}
	return refuse("the job image of this runner does not say that it reads every page of a chart's versions (gh api %s has no %q): it was built before scripts/ci-runner/image/gh-dispatch.sh did, and a version it leaves out could be published twice. Run scripts/ci-runner/install.sh of main on this machine, which builds the image again; nothing is published", tagReaderPath, tagReaderWord)
}

// exitCode says err and gives the exit of a subcommand: 0 none, 1 a refusal, 2 anything else.
func exitCode(stderr io.Writer, name string, err error) int {
	if err == nil {
		return 0
	}
	say(stderr, "%s: %v\n", name, err)
	var r refusal
	if errors.As(err, &r) {
		return 1
	}
	return 2
}

// signedTags are the tags cosign stores a signature and an attestation of the digest at.
func signedTags(digest string) (string, string) {
	base := strings.Replace(digest, ":", "-", 1)
	return base + ".sig", base + ".att"
}

// heldTwice is the refusal of a version the registry holds with other files.
func heldTwice(name, version, held, want string) error {
	was := "no content hash (no cut published it)"
	if held != "" {
		was = "the content hash " + held[:12]
	}
	return refuse("the registry holds %s %s already, with %s, and this cut's content hash is %s: a version is never published twice, so nothing more is published. The list of its versions did not name it: another run published it since, or the list was not whole", name, version, was, fmt.Sprintf("%.12s", want))
}
