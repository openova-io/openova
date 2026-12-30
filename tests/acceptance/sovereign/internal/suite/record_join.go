package suite

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The partial record. Part one writes <dir>/<env>-<run id>.partial.json: the
// record of its run, what part two needs of it, and a seal. Part two joins its
// own results to it and writes the one record. A partial record is never a
// record: it carries the field part, which scripts/acceptance-gate.py refuses.
//
// The seal is the SHA-256 of the file's content without the seal. It has no
// key: it finds a file that was cut or changed on its way, not a person who
// can write the file and seal it again. The run that carries the file from one
// part to the other is what keeps such a person out.

// ErrJoin wraps every refusal to join two parts. No record is written then.
var ErrJoin = errors.New("the two parts do not join")

// partTwoJourney is the journey of part two: the Application it installs,
// opens and removes. It is a name of its own, so that no row that asks for J1
// or J5 is passed by it.
const partTwoJourney = "P2"

const partialSuffix = ".partial.json"

// partialRecord is the file. Regions, RegionIPs and Logins are what part two
// must find again: the regions, their public addresses, and the SHA-256 of
// each login file that part one read its region with, by region id.
type partialRecord struct {
	*Run
	Part       string              `json:"part"`
	Regions    []string            `json:"regions"`
	RegionIPs  map[string][]string `json:"region_ips"`
	Logins     map[string]string   `json:"logins"`
	UnmetNeeds []string            `json:"unmet_needs"`
	Seal       string              `json:"seal,omitempty"`
}

// writePartial seals the finished run of part one and returns the file's path.
func writePartial(dir string, run *Run, regions []kube.Region, regionIPs map[string][]string) (string, error) {
	if run.Result == NotMeasured {
		return "", fmt.Errorf("run %s is %s: it writes no partial record", run.RunID, NotMeasured)
	}
	p := partialRecord{Run: run, Part: runPartOne, Regions: []string{}, RegionIPs: regionIPs,
		Logins: map[string]string{}, UnmetNeeds: []string{}}
	for _, c := range run.Checks {
		if c.unmet {
			p.UnmetNeeds = append(p.UnmetNeeds, c.ID)
		}
	}
	for _, r := range regions {
		if r.ID == "" {
			continue
		}
		p.Regions = append(p.Regions, r.ID)
		sum, err := fileDigest(r.Kubeconfig)
		if err != nil {
			return "", fmt.Errorf("the login of region %s: %w", r.ID, err)
		}
		p.Logins[r.ID] = sum
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if p.Seal, _, err = sealOf(raw); err != nil {
		return "", err
	}
	if raw, err = json.MarshalIndent(p, "", "  "); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	path := filepath.Join(dir, run.Env+"-"+run.RunID+partialSuffix)
	return path, os.WriteFile(path, append(raw, '\n'), 0o600)
}

func fileDigest(path string) (string, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is a flag of the run
	if err != nil {
		return "", errors.New("its file cannot be read")
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// sealOf returns the seal of a partial record and the seal the text carries.
func sealOf(raw []byte) (seal, carried string, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return "", "", err
	}
	carried, _ = doc["seal"].(string)
	delete(doc, "seal")
	canon, err := json.Marshal(doc)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), carried, nil
}

// loadPartial reads a sealed part one and refuses anything else.
func loadPartial(path string) (*partialRecord, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is a flag of the run
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrJoin, err)
	}
	seal, carried, err := sealOf(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: the partial record is not JSON: %v", ErrJoin, err)
	}
	var p partialRecord
	if err := json.Unmarshal(raw, &p); err != nil || p.Run == nil {
		return nil, fmt.Errorf("%w: the partial record cannot be read: %v", ErrJoin, err)
	}
	var why string
	switch {
	case p.Part != runPartOne:
		why = fmt.Sprintf("its part is %q, not one", p.Part)
	case carried == "":
		why = "it is not sealed"
	case carried != seal:
		why = "its content is not what was sealed"
	case p.Schema != SchemaVersion:
		why = fmt.Sprintf("its schema is %q, not %q", p.Schema, SchemaVersion)
	case p.Mode != "run" || p.RunIn != string(RunInCloud):
		why = "it is not a run in the cloud"
	case p.RunID == "" || filepath.Base(path) != p.Env+"-"+p.RunID+partialSuffix:
		why = "its file name is not that of its run"
	case p.FinishedAt.IsZero() || p.Result != Pass && p.Result != Fail:
		why = "its run did not finish"
	case len(p.Regions) == 0:
		why = "it names no region"
	}
	if why != "" {
		return nil, fmt.Errorf("%w: the partial record is refused: %s", ErrJoin, why)
	}
	for i := range p.Checks {
		p.Checks[i].unmet = slices.Contains(p.UnmetNeeds, p.Checks[i].ID)
	}
	return &p, nil
}

// joinable refuses a part one of another run, candidate or installation than
// two. The deployment is compared once part two knows it (two.DeploymentID).
// The two parts are two runs of one workflow, so the number of the producing
// run differs and is not compared.
func joinable(one *partialRecord, two *Run) error {
	diff := func(what, a, b string) error {
		if a == b {
			return nil
		}
		return fmt.Errorf("%w: part one has the %s %q, part two %q", ErrJoin, what, a, b)
	}
	err := errors.Join(
		diff("environment", one.Env, two.Env),
		diff("console", strings.TrimRight(one.Console, "/"), strings.TrimRight(two.Console, "/")),
		diff("candidate", one.Candidate.ID, two.Candidate.ID),
		diff("candidate commit", one.Candidate.Commit, two.Candidate.Commit),
		diff("suite commit", one.SuiteGitSHA, two.SuiteGitSHA),
		diff("producer", one.Producer.Kind+" "+one.Producer.Workflow, two.Producer.Kind+" "+two.Producer.Workflow),
	)
	if two.DeploymentID != "" {
		err = errors.Join(err, diff("deployment", one.DeploymentID, two.DeploymentID))
	}
	if two.StartedAt.Before(one.FinishedAt) {
		err = errors.Join(err, fmt.Errorf("%w: part two began at %s, before part one ended", ErrJoin, two.StartedAt.Format(time.RFC3339)))
	}
	return err
}

// joinParts returns the one record: part one's run with the steps and checks
// of part two added. A check of both parts passes only when it passed in both.
func joinParts(one *partialRecord, two *Run) (*Run, error) {
	if two.DeploymentID == "" {
		return nil, fmt.Errorf("%w: part two did not learn its deployment", ErrJoin)
	}
	if err := joinable(one, two); err != nil {
		return nil, err
	}
	run := *one.Run
	run.Steps = append(slices.Clone(one.Steps), two.Steps...)
	run.Checks = slices.Clone(one.Checks)
	for _, c := range two.Checks {
		i := slices.IndexFunc(run.Checks, func(x CheckResult) bool { return x.ID == c.ID })
		if i < 0 {
			run.Checks = append(run.Checks, c)
			continue
		}
		if run.Checks[i].StateAtRun != c.StateAtRun {
			return nil, fmt.Errorf("%w: %s was %s in part one and is %s in part two", ErrJoin, c.ID, run.Checks[i].StateAtRun, c.StateAtRun)
		}
		run.Checks[i] = worseCheck(run.Checks[i], c)
	}
	run.FinishedAt = two.FinishedAt
	requested := journeyNames(one.Journeys)
	run.Finalize(append(requested, partTwoJourney))
	return &run, nil
}

// worseCheck is the result of a check that ran in both parts: a failure wins
// over a skip, a skip over a pass. It counts as not applying only when it did
// not apply in both parts.
func worseCheck(a, b CheckResult) CheckResult {
	rank := map[string]int{Pass: 0, Skip: 1, Fail: 2}
	out := a
	if rank[b.Status] > rank[a.Status] || b.Status == a.Status && a.unmet && !b.unmet {
		out = b
	}
	out.unmet = a.unmet && b.unmet
	return out
}

func journeyNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
