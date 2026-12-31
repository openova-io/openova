package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The count of a night: which tests were red on the installation from zero, and which of those the
// round of a pull request of its release had left out. The round of a pull request runs the gate's
// tests in one way only, on the local pack (conformance-local.yaml), and only when the pull request
// changes that check's own inputs. So a round left a test out when gates.yaml does not say that the
// test runs locally, or when the ledger of the pull request's last head holds no result of the pack.
//
// Only a test that must be green (state required) counts: one that is not built yet is red everywhere.
type nightCount struct {
	// Ran is how many required tests gave a result, PASS or FAIL. With none, the other numbers say nothing.
	Ran int `json:"ran"`
	// NotRun are the required tests without one: skipped, as the run did not declare what they need or as
	// the gate's discovery failed.
	NotRun []string `json:"not_run,omitempty"`
	Red    []string `json:"red"`
	// LeftOut names, for each red test a round left out, the pull requests whose round did.
	LeftOut map[string][]int `json:"left_out"`
	// Unknown are the red tests no round is known to have left out, while the round of a pull
	// request, or the list of pull requests, could not be read, or the night before did not run the test.
	Unknown []string `json:"unknown,omitempty"`
}

// names are the red tests a round left out, sorted.
func (c *nightCount) names() []string {
	out := []string{}
	for _, id := range c.Red {
		if _, ok := c.LeftOut[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

type gateRecord struct {
	DeploymentID string `json:"deployment_id"`
	Result       string `json:"result"`
	Finished     string `json:"finished_at"`
	Checks       []struct {
		ID     string `json:"id"`
		State  string `json:"state_at_run"`
		Status string `json:"status"`
	} `json:"checks"`
}

func (n *nights) git(args ...string) ([]byte, error) {
	return n.command("git", append([]string{"-C", filepath.Join(n.ci, "repo.git")}, args...)...)
}

// fetch brings repo.git to GitHub's branches as run-push.sh does (fetch_main), under the same lock.
func (n *nights) fetch() error {
	_, err := n.command("flock", filepath.Join(n.ci, "repo.lock"), "git", "-C", filepath.Join(n.ci, "repo.git"), "fetch", "-q", "--prune", "origin", "+refs/heads/*:refs/heads/*")
	return err
}

// gateRecord is the newest record on main of the gate of the night's deployment, nil when there is none.
func (n *nights) gateRecord(r *nightRecord) (*gateRecord, error) {
	const folder = "docs/ledger/acceptance/"
	if err := n.fetch(); err != nil {
		return nil, fmt.Errorf("main cannot be fetched: %w", err)
	}
	label, _, _ := strings.Cut(r.FQDN, ".")
	b, err := n.git("ls-tree", "--name-only", "refs/heads/main", folder)
	if err != nil {
		return nil, fmt.Errorf("the records of the gate cannot be read: %w", err)
	}
	var newest *gateRecord
	for _, f := range strings.Fields(string(b)) {
		if !strings.HasPrefix(f, folder+label+"-") || !strings.HasSuffix(f, ".json") {
			continue
		}
		text, err := n.git("show", "refs/heads/main:"+f)
		if err != nil {
			return nil, err
		}
		var g gateRecord
		if err := json.Unmarshal(text, &g); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if g.DeploymentID == r.DeploymentID && (newest == nil || g.Finished > newest.Finished) {
			newest = &g
		}
	}
	return newest, nil
}

var mergedPR = regexp.MustCompile(`(?m)(?:\(#([0-9]+)\)$|^Merge pull request #([0-9]+) )`)

// pullRequests are the pull requests that came into the release since the one of the last night in which
// tests ran, and the required tests that night did not run.
func (n *nights) pullRequests(r *nightRecord) (prs, notRun []string, err error) {
	past, err := n.history()
	if err != nil {
		return nil, nil, err
	}
	base := ""
	for _, p := range past {
		if p.Count != nil && p.Count.Ran > 0 {
			base, notRun = p.Candidate, p.Count.NotRun
		}
	}
	if base == "" {
		return nil, nil, errors.New("no test ran in any earlier night, so the pull requests of the release are not known")
	}
	commit := func(candidate string) string { return candidate[strings.LastIndex(candidate, "-")+1:] }
	b, err := n.git("log", "--format=%s", commit(base)+".."+commit(r.Candidate))
	if err != nil {
		return nil, nil, fmt.Errorf("the commits from rc/%s to rc/%s cannot be read: %w", base, r.Candidate, err)
	}
	for _, m := range mergedPR.FindAllStringSubmatch(string(b), -1) {
		if pr := m[1] + m[2]; !slices.Contains(prs, pr) {
			prs = append(prs, pr)
		}
	}
	slices.Sort(prs)
	return prs, notRun, nil
}

// ranLocalPack says whether the round of the pull request's last head ran the local pack. known is
// false when this machine holds nothing of the pull request's round.
func (n *nights) ranLocalPack(pr string) (ran, known bool) {
	heads, _ := os.ReadDir(filepath.Join(n.ci, pr))
	var last string
	var at int64
	for _, h := range heads {
		fi, err := h.Info()
		if err == nil && h.IsDir() && fi.ModTime().UnixNano() > at {
			last, at = h.Name(), fi.ModTime().UnixNano()
		}
	}
	b, err := os.ReadFile(filepath.Join(n.ci, "ledger", last+".tsv")) //nolint:gosec // G304: the ledger of a commit, a file of the runner
	if last == "" || err != nil {
		return false, false
	}
	for _, s := range readParts(string(b)) {
		if strings.TrimSuffix(s.Workflow, ".yaml") == "conformance-local" && !waits(s) && !strings.HasPrefix(s.Desc, "skipped") {
			return true, true
		}
	}
	return false, true
}

// local are the tests gates.yaml of main says run on the local pack too.
func (n *nights) local() (map[string]bool, error) {
	b, err := n.git("show", "refs/heads/main:docs/ledger/gates.yaml")
	if err != nil {
		return nil, err
	}
	f := n.path("gates.yaml")
	if err := writeWhole(f, b); err != nil {
		return nil, err
	}
	if b, err = n.command("yq", "-o=json", ".checks", f); err != nil {
		return nil, fmt.Errorf("gates.yaml cannot be read: %w", err)
	}
	var checks []struct {
		ID     string   `json:"id"`
		RunsIn []string `json:"runs_in"`
	}
	if err := json.Unmarshal(b, &checks); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range checks {
		out[c.ID] = slices.Contains(c.RunsIn, "local")
	}
	return out, nil
}

func (n *nights) count(r *nightRecord, g *gateRecord) (*nightCount, error) {
	c := &nightCount{Red: []string{}, LeftOut: map[string][]int{}}
	for _, k := range g.Checks {
		if k.State != "required" {
			continue
		}
		switch k.Status {
		case "FAIL":
			c.Ran++
			if !slices.Contains(c.Red, k.ID) {
				c.Red = append(c.Red, k.ID)
			}
		case "PASS":
			c.Ran++
		default:
			c.NotRun = append(c.NotRun, k.ID)
		}
	}
	slices.Sort(c.Red)
	slices.Sort(c.NotRun)
	if len(c.Red) == 0 {
		return c, nil
	}
	local, err := n.local()
	if err != nil {
		return nil, err
	}
	prs, before, perr := n.pullRequests(r)
	if perr != nil {
		n.say("%s: %v", r.ID, perr)
	}
	for _, id := range c.Red {
		// No round of any pull request runs a test that has no local form.
		if !local[id] {
			c.LeftOut[id] = []int{}
		}
		unread := perr != nil || slices.Contains(before, id)
		for _, pr := range prs {
			ran, known := n.ranLocalPack(pr)
			if local[id] && !known {
				unread = true
			}
			if !local[id] || (known && !ran) {
				var v int
				_, _ = fmt.Sscan(pr, &v)
				c.LeftOut[id] = append(c.LeftOut[id], v)
			}
		}
		if _, out := c.LeftOut[id]; !out && unread {
			c.Unknown = append(c.Unknown, id)
		}
	}
	return c, nil
}
