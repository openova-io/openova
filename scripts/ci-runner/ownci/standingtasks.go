package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// standingTasks says what the installation has of the tasks main holds. A task is deployed when
// every commit that names it is in the commit the installation stands on. It is validated when it
// is deployed and each gate check the plan names for it passed there: in both of the two newest
// records of that candidate, or, for a check that does not run in the cloud, by its state
// `required`. A task the plan names no check for is never counted as validated, but apart.
type standingTasks struct {
	Merged       int    `json:"merged"`
	NotDeployed  int    `json:"not_yet_deployed"`
	NotValidated int    `json:"not_yet_validated"`
	NoCheck      int    `json:"deployed_without_a_check"`
	Before       string `json:"before,omitempty"`
	Fault        string `json:"fault,omitempty"`
}

func (t *standingTasks) text() string {
	if t.Fault != "" {
		return "The tasks could not be counted: " + t.Fault + "\n"
	}
	s := fmt.Sprintf("Of %d merged tasks %d are not yet deployed here and %d not yet validated (of these, %d are deployed and the plan names no gate check for them).\n",
		t.Merged, t.NotDeployed, t.NotValidated, t.NoCheck)
	if t.Before != "" {
		s += "Before: " + t.Before + ".\n"
	}
	return s
}

// count renews the numbers of the record. A fault is written down and stops nothing: the numbers
// steer no step.
func (s *standing) count(r *standingRecord) {
	before := r.Tasks
	t, err := s.tasks(r)
	if err != nil {
		t = &standingTasks{Fault: err.Error()}
	}
	if before != nil && before.Fault == "" {
		t.Before = fmt.Sprintf("%d not yet deployed, %d not yet validated", before.NotDeployed, before.NotValidated)
	}
	r.Tasks = t
}

// taskLineRE is TASK_LINE of scripts/plan.py.
var taskLineRE = regexp.MustCompile(`(?m)^(?:Work-Package|Repair-Task):[ \t]*(\S+)[ \t\r]*$`)

func (s *standing) tasks(r *standingRecord) (*standingTasks, error) {
	const main = "refs/heads/main"
	out, err := s.git("log", "-z", "--format=%H%n%B", main)
	if err != nil {
		return nil, err
	}
	in, err := s.git("rev-list", r.Commit)
	if err != nil {
		return nil, err
	}
	here := map[string]bool{}
	for _, c := range strings.Fields(in) {
		here[c] = true
	}
	deployed := map[string]bool{}
	for _, entry := range strings.Split(out, "\x00") {
		sha, message, _ := strings.Cut(strings.TrimSpace(entry), "\n")
		for _, m := range taskLineRE.FindAllStringSubmatch(message, -1) {
			if id := m[1]; id != "PLAN" {
				old, seen := deployed[id]
				deployed[id] = here[sha] && (old || !seen)
			}
		}
	}
	checks, err := s.planChecks(main)
	if err != nil {
		return nil, err
	}
	green, err := s.greenChecks(main, r)
	if err != nil {
		return nil, err
	}
	t := &standingTasks{Merged: len(deployed)}
	for id, d := range deployed {
		if !d {
			t.NotDeployed++
			t.NotValidated++
			continue
		}
		ok := len(checks.of[id]) > 0
		if !ok {
			t.NoCheck++
		}
		for c := range checks.of[id] {
			ok = ok && (green[c] || checks.elsewhere[c])
		}
		if !ok {
			t.NotValidated++
		}
	}
	return t, nil
}

// planChecks are the checks each task names (named() of scripts/plan.py), and those that are
// required and do not run in the cloud.
type planChecks struct {
	of        map[string]map[string]bool
	elsewhere map[string]bool
}

func (s *standing) planChecks(ref string) (*planChecks, error) {
	var plan struct {
		Packages []struct {
			ID         string   `json:"id"`
			Flips      []string `json:"flips"`
			Implements []string `json:"implements"`
		} `json:"packages"`
	}
	var gates struct {
		Checks []struct {
			ID            string   `json:"id"`
			State         string   `json:"state"`
			RunsIn        []string `json:"runs_in"`
			DeliveredBy   string   `json:"delivered_by"`
			ImplementedBy string   `json:"implemented_by"`
		} `json:"checks"`
	}
	for path, into := range map[string]any{"docs/ledger/plan.yaml": &plan, "docs/ledger/gates.yaml": &gates} {
		if err := s.yamlAt(ref, path, into); err != nil {
			return nil, err
		}
	}
	p := &planChecks{of: map[string]map[string]bool{}, elsewhere: map[string]bool{}}
	add := func(task, check string) {
		if task == "" {
			return
		}
		if p.of[task] == nil {
			p.of[task] = map[string]bool{}
		}
		p.of[task][check] = true
	}
	for _, k := range plan.Packages {
		for _, c := range append(k.Flips, k.Implements...) {
			add(k.ID, c)
		}
	}
	for _, c := range gates.Checks {
		add(c.DeliveredBy, c.ID)
		add(c.ImplementedBy, c.ID)
		cloud := false
		for _, w := range c.RunsIn {
			cloud = cloud || w == "cloud"
		}
		p.elsewhere[c.ID] = !cloud && c.State == "required"
	}
	return p, nil
}

func (s *standing) yamlAt(ref, path string, into any) error {
	text, err := s.git("show", ref+":"+path)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.path(), "yaml-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.WriteString(text)
	if cerr := f.Close(); err != nil || cerr != nil {
		return fmt.Errorf("%s: %v %v", path, err, cerr)
	}
	b, err := yqJSON(f.Name())
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// greenChecks are the checks that passed in both of the two newest records of the candidate the
// installation stands on, taken on this installation. With fewer than two records there are none.
func (s *standing) greenChecks(ref string, r *standingRecord) (map[string]bool, error) {
	const dir = "docs/ledger/acceptance/"
	out, err := s.git("ls-tree", "--name-only", ref, dir)
	if err != nil {
		return nil, err
	}
	type record struct {
		Env       string `json:"env"`
		StartedAt string `json:"started_at"`
		Candidate struct {
			ID     string `json:"id"`
			Commit string `json:"commit"`
		} `json:"candidate"`
		Checks []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	var records []record
	for _, path := range strings.Fields(out) {
		if !strings.HasPrefix(path, dir+r.Env+"-") || !strings.HasSuffix(path, ".json") {
			continue
		}
		text, err := s.git("show", ref+":"+path)
		if err != nil {
			return nil, err
		}
		var one record
		if err := json.Unmarshal([]byte(text), &one); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if one.Env == r.Env && one.Candidate.ID == r.StandsOn && one.Candidate.Commit == r.Commit {
			records = append(records, one)
		}
	}
	green := map[string]bool{}
	if len(records) < 2 {
		return green, nil
	}
	sort.Slice(records, func(i, j int) bool { return records[i].StartedAt > records[j].StartedAt })
	passes := map[string]int{}
	for _, one := range records[:2] {
		for _, c := range one.Checks {
			if c.Status == "PASS" {
				passes[c.ID]++
			}
		}
	}
	for c, n := range passes {
		green[c] = n == 2
	}
	return green, nil
}
