package suite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The partial record. Part one writes <dir>/<env>-<run id>.partial.json: the
// record of its run and what part two needs of it. Part two joins its own
// results to it and writes the one record. A partial record is never a record:
// it carries the field part, which scripts/acceptance-gate.py refuses.
//
// The file is not final when this suite has written it: the workflow adds the
// rows of the checks that run outside the suite (acceptance-gate.py merge-check).
// So the file carries no seal. The one seal is the SHA-256 of the finished
// file's bytes, made as the last step of part one, kept beside the file and
// given to part two (--partial-sha256). It has no key: it finds a file that was
// cut or changed on its way, not a person who can write both. The store that
// carries them from one part to the other keeps such a person out.

// ErrJoin wraps every refusal to join two parts. No record is written then.
var ErrJoin = errors.New("the two parts do not join")

// partTwoJourney is the journey of part two: the Application it installs,
// opens and removes. It is a name of its own, so that no row that asks for J1
// or J5 is passed by it.
const partTwoJourney = "P2"

const partialSuffix = ".partial.json"

// partialRecord is the file. Its own fields are what part two must find again.
type partialRecord struct {
	*Run
	Part string `json:"part"`
	// Regions are the regions, the first one first, and RegionIPs their public
	// addresses by region id.
	Regions   []string            `json:"regions"`
	RegionIPs map[string][]string `json:"region_ips"`
	// Logins is the SHA-256 of the login file that part one read each region
	// with. A login's value is never here.
	Logins     map[string]string `json:"logins"`
	UnmetNeeds []string          `json:"unmet_needs"`
	partialFacts
}

// partialFacts is what part one reads for part two alone.
type partialFacts struct {
	// OrganizationNamespaces are the namespaces of Organizations, by region id.
	OrganizationNamespaces map[string][]string `json:"organization_namespaces"`
	// PartTwoFrom is the time before which part two does not start: from then on
	// the installation has the age that the checks of part two need. It is in UTC,
	// in whole seconds with a Z, and empty when no check needs an age.
	PartTwoFrom string `json:"part_two_from"`
}

// partTwoFrom is PartTwoFrom for the checks of the run. The age counts from the
// creation of the youngest region: the nightly work on its machines begins only
// then. When the run did not read that time it counts
// from the start of this run, which is later: part two then waits longer than it
// must, and never judges too early.
func partTwoFrom(run *Run, checks []Check, out io.Writer) string {
	age := greatestAge(checks)
	if age == 0 {
		return ""
	}
	born := run.StartedAt
	if run.Provision != nil && run.Provision.Installation != nil && !run.Provision.youngest.IsZero() {
		born = run.Provision.youngest
	} else {
		_, _ = fmt.Fprintln(out, "the creation time of every region was not read: the age that part two needs counts from the start of this run")
	}
	from := born.Add(age).Add(time.Second - 1).Truncate(time.Second).UTC().Format(time.RFC3339)
	_, _ = fmt.Fprintf(out, "part two judges checks that need an installation of %s: it starts from %s on\n", age, from)
	return from
}

// oldEnough refuses a part two that begins before the installation has the age
// that its checks need. Nothing is judged then: a check that is too young is
// waited for.
func (p *partialRecord) oldEnough(checks []Check, now time.Time) error {
	age := greatestAge(checks)
	if p.PartTwoFrom == "" {
		if age > 0 {
			return fmt.Errorf("%w: part two judges checks that need an installation of %s, and part one recorded no time from which it has that age", ErrJoin, age)
		}
		return nil
	}
	from, err := time.Parse(time.RFC3339, p.PartTwoFrom)
	if err != nil {
		return fmt.Errorf("%w: part_two_from of the partial record is %q, not a time", ErrJoin, p.PartTwoFrom)
	}
	if now.Before(from) {
		return fmt.Errorf("%w: the installation is too young for the checks of part two until %s; nothing was judged, start part two from then on", ErrJoin, p.PartTwoFrom)
	}
	return nil
}

// partialFacts reads them. What cannot be read is left out and said: part two
// then excuses nothing in that region.
func (r *runner) partialFacts(ctx context.Context, out io.Writer) partialFacts {
	f := partialFacts{OrganizationNamespaces: map[string][]string{}}
	for _, region := range r.regions() {
		list, err := region.GetList(ctx, "namespaces", "", "-l", kube.OrganizationLabel)
		if err != nil {
			_, _ = fmt.Fprintf(out, "region %s: the namespaces of its Organizations could not be read, so part two excuses no missing release there\n", region.ID)
		} else {
			names := []string{}
			for _, ns := range list {
				names = append(names, ns.Name())
			}
			f.OrganizationNamespaces[region.ID] = names
		}
	}
	return f
}

// writePartial writes the finished run of part one and returns the file's path.
func writePartial(dir string, run *Run, regions []kube.Region, regionIPs map[string][]string, facts partialFacts) (string, error) {
	if run.Result == NotMeasured {
		return "", fmt.Errorf("run %s is %s: it writes no partial record", run.RunID, NotMeasured)
	}
	p := partialRecord{Run: run, Part: PartOne, Regions: []string{}, RegionIPs: regionIPs,
		Logins: map[string]string{}, UnmetNeeds: []string{}, partialFacts: facts}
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
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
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

// loadPartial reads part one's record and refuses it unless its bytes are the
// ones of the seal, the SHA-256 in 64 hexadecimal digits.
func loadPartial(path, seal string) (*partialRecord, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is a flag of the run
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrJoin, err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != seal {
		return nil, fmt.Errorf("%w: the partial record is refused: its content is not what was sealed", ErrJoin)
	}
	var p partialRecord
	if err := json.Unmarshal(raw, &p); err != nil || p.Run == nil {
		return nil, fmt.Errorf("%w: the partial record cannot be read: %v", ErrJoin, err)
	}
	var why string
	switch {
	case p.Part != PartOne:
		why = fmt.Sprintf("its part is %q, not one", p.Part)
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
		// A check that needs what the run does not declare is excused: both parts
		// must have excused the same.
		diff("capabilities", sortedList(one.Capabilities), sortedList(two.Capabilities)),
	)
	if two.DeploymentID != "" {
		err = errors.Join(err, diff("deployment", one.DeploymentID, two.DeploymentID))
	}
	if two.StartedAt.Before(one.FinishedAt) {
		err = errors.Join(err, fmt.Errorf("%w: part two began at %s, before part one ended", ErrJoin, two.StartedAt.Format(time.RFC3339)))
	}
	return err
}

func sortedList(l []string) string {
	l = slices.Clone(l)
	slices.Sort(l)
	return strings.Join(slices.Compact(l), ",")
}

// judgedInPartOne refuses a check of both parts, by the manifest, that part one
// never judged: part two's word alone would then stand for both. It refuses also a
// check of part two alone that part one's record already holds a result of: that
// result is older than what only part two can judge.
func judgedInPartOne(one *partialRecord, ids []string, parts map[string]string) error {
	var missing, early []string
	for _, id := range ids {
		there := slices.ContainsFunc(one.Checks, func(c CheckResult) bool { return c.ID == id })
		switch both := parts[id] == partBoth; {
		case both && !there:
			missing = append(missing, id)
		case !both && there:
			early = append(early, id)
		}
	}
	if len(early) > 0 {
		return fmt.Errorf("%w: part two alone judges %s, and the record of part one already holds a result", ErrJoin, strings.Join(early, ", "))
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: the manifest judges %s in both parts, and part one holds no result", ErrJoin, strings.Join(missing, ", "))
	}
	return nil
}

// joinParts returns the one record: part one's run with the steps and checks
// of part two added. A check of both parts passes only when it passed in both.
// parts is the manifest's part of each check.
func joinParts(one *partialRecord, two *Run, parts map[string]string) (*Run, error) {
	if two.DeploymentID == "" {
		return nil, fmt.Errorf("%w: part two did not learn its deployment", ErrJoin)
	}
	if err := joinable(one, two); err != nil {
		return nil, err
	}
	ids := []string{}
	for _, c := range two.Checks {
		ids = append(ids, c.ID)
	}
	for _, id := range slices.Sorted(maps.Keys(parts)) {
		if !slices.Contains(ids, id) {
			return nil, fmt.Errorf("%w: part two was to judge %s and holds no result of it", ErrJoin, id)
		}
	}
	if err := judgedInPartOne(one, ids, parts); err != nil {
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

// worseCheck is the result of a check that ran in both parts: a status nobody
// knows wins over a failure, that over a skip, a skip over a pass. It counts as not applying only when it did
// not apply in both parts.
func worseCheck(a, b CheckResult) CheckResult {
	rank := func(status string) int {
		if i := slices.Index([]string{Pass, Skip, Fail}, status); i >= 0 {
			return i
		}
		return 3
	}
	out := a
	if rank(b.Status) > rank(a.Status) || b.Status == a.Status && a.unmet && !b.unmet {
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
