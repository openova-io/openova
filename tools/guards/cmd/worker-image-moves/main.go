// Command worker-image-moves refuses a change that moves the digest of the agent
// workers' image and does not keep the former one startable (SEC-671).
//
//	cd tools/guards && go run ./cmd/worker-image-moves --base <commit>
//
// The admission policy agent-worker-namespace-only (platform/kagent/chart/templates/
// namespace-admission.yaml) admits a worker by the digests of the chart's values:
// workerPool.image.digest and namespaceAdmission.previousWorkerDigests. The kit upgrades
// the policy before the releases of the Organizations, which move one by one. Until an
// Organization's release has moved, its workers run the former image: one that restarts is
// started again only when the former digest is in the list.
//
// So a change that moves workerPool.image.digest, from the merge base of <commit> and HEAD
// to the working tree, leaves in namespaceAdmission.previousWorkerDigests the digest it
// replaces and every digest that was there: two moves between two releases would otherwise
// refuse the workers of an installation that took neither. A digest leaves the list in a
// change of its own, which moves nothing.
//
// Another workerPool.image.repository is refused too. The policy pairs every digest with the
// one repository of the values, so the list cannot keep an image of another name: a change
// that needs one first teaches the policy, and this guard, a list of earlier names.
//
// Exit 1 with one line per finding. Exit 2 when it cannot judge: no base, a
// base that is not a commit, values that are not YAML, or no worker image in them. It needs yq.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const valuesFile = "platform/kagent/chart/values.yaml"

// values is what the policy reads of the chart's values about the workers' image.
type values struct {
	WorkerPool struct {
		Image struct {
			Repository string `json:"repository"`
			Digest     string `json:"digest"`
		} `json:"image"`
	} `json:"workerPool"`
	NamespaceAdmission struct {
		PreviousWorkerDigests []string `json:"previousWorkerDigests"`
	} `json:"namespaceAdmission"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func run(args []string, out, errw io.Writer) int {
	flags := flag.NewFlagSet("worker-image-moves", flag.ContinueOnError)
	flags.SetOutput(errw)
	root := flags.String("root", "", "the repository to judge (default: the one of the current folder)")
	base := flags.String("base", "", "the commit the change starts from (CI: HEAD^1)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	code, err := check(*root, *base, out)
	if err != nil {
		say(errw, "worker-image-moves: cannot judge: %v\n", err)
		return 2
	}
	return code
}

// output runs a command in dir and returns what it prints.
func output(dir string, stdin []byte, name string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(name, args...) // #nosec G204 -- git and yq with the guard's own arguments
	cmd.Dir, cmd.Stdin, cmd.Stderr = dir, bytes.NewReader(stdin), &stderr
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

// read takes the workers' image out of a values file.
func read(text []byte) (values, error) {
	var v values
	b, err := output("", text, "yq", "-o=json", ".", "-")
	if err != nil {
		return v, err
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return v, err
	}
	if v.WorkerPool.Image.Digest == "" || v.WorkerPool.Image.Repository == "" {
		return v, errors.New("no workerPool.image with a repository and a digest")
	}
	return v, nil
}

func check(root, base string, out io.Writer) (int, error) {
	if base == "" {
		return 0, errors.New("a base commit is required (--base HEAD^1 in CI)")
	}
	top, err := output(root, nil, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return 0, err
	}
	root = strings.TrimSpace(string(top))
	from, err := output(root, nil, "git", "merge-base", base, "HEAD")
	if err != nil {
		return 0, err
	}
	was, err := output(root, nil, "git", "show", strings.TrimSpace(string(from))+":"+valuesFile)
	if err != nil {
		return 0, err
	}
	is, err := os.ReadFile(filepath.Join(root, valuesFile)) // #nosec G304 -- a fixed file of the repository
	if err != nil {
		return 0, err
	}
	former, err := read(was)
	if err != nil {
		return 0, fmt.Errorf("%s at the base: %w", valuesFile, err)
	}
	now, err := read(is)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", valuesFile, err)
	}
	return judge(former, now, out), nil
}

func judge(former, now values, out io.Writer) int {
	was, is := former.WorkerPool.Image, now.WorkerPool.Image
	if was == is {
		say(out, "worker-image-moves: the workers' image did not move\n")
		return 0
	}
	code := 0
	if was.Repository != is.Repository {
		code = 1
		say(out, "FAIL %s: workerPool.image.repository moves from %s to %s, and agent-worker-namespace-only admits no worker under the former name: a worker of an Organization whose release has not moved yet would not start again. The policy has to admit the former name first\n",
			valuesFile, was.Repository, is.Repository)
	}
	for _, d := range append([]string{was.Digest}, former.NamespaceAdmission.PreviousWorkerDigests...) {
		// The current digest is admitted without the list.
		if d == is.Digest || slices.Contains(now.NamespaceAdmission.PreviousWorkerDigests, d) {
			continue
		}
		code = 1
		say(out, "FAIL %s: workerPool.image.digest moves to %s, and %s is not in namespaceAdmission.previousWorkerDigests: a worker of an Organization whose release has not moved yet would not start again. Add it there\n",
			valuesFile, is.Digest, d)
	}
	if code == 0 {
		say(out, "worker-image-moves: the workers' image moved, and every former one may still start\n")
	}
	return code
}
