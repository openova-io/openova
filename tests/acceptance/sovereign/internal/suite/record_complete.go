package suite

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// RecordComplete returns the identifiers of the required checks that the run of
// rec owes and that rec does not name, in manifest order. A record that has
// none is complete. A record whose result is not PASS is always complete: it
// claims nothing that a missing check could make wrong.
//
// A run in the cloud owes every required check that lists cloud in runs_in,
// whichever program implements it: the workflow adds the results of the browser
// specs and of the scripts to the one record. A run in local or self owes only
// what the suite itself selects there (SelectChecks).
func RecordComplete(m *Manifest, rec *Run) ([]string, error) {
	if rec.Result != Pass {
		return nil, nil
	}
	owed := []string{}
	switch in := RunIn(rec.RunIn); in {
	case RunInCloud:
		for _, e := range m.Checks {
			if e.State == StateRequired && slices.Contains(e.RunsIn, string(in)) {
				owed = append(owed, e.ID)
			}
		}
	case RunInLocal, RunInSelf:
		checks, err := SelectChecks(m, in)
		if err != nil {
			return nil, err
		}
		for _, c := range checks {
			if m.entry(c.ID()).State == StateRequired {
				owed = append(owed, c.ID())
			}
		}
	default:
		return nil, fmt.Errorf("the record names run_in %q, not %s, %s or %s", rec.RunIn, RunInLocal, RunInCloud, RunInSelf)
	}
	return slices.DeleteFunc(owed, func(id string) bool {
		return slices.ContainsFunc(rec.Checks, func(c CheckResult) bool { return c.ID == id })
	}), nil
}

// JudgeRecordComplete reads the exported manifest and the record, prints one
// line to out for each required check that the record lacks, and reports
// whether the record is complete. An error means that it could not be judged.
func JudgeRecordComplete(manifest, record string, out io.Writer) (bool, error) {
	m, err := LoadManifest(manifest)
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(filepath.Clean(record))
	if err != nil {
		return false, err
	}
	var rec Run
	if err := json.Unmarshal(b, &rec); err != nil {
		return false, fmt.Errorf("%s is not a record: %w", record, err)
	}
	if rec.Result == "" {
		return false, fmt.Errorf("%s is not a record: it has no result", record)
	}
	missing, err := RecordComplete(m, &rec)
	if err != nil {
		return false, err
	}
	for _, id := range missing {
		if _, err := fmt.Fprintf(out, "%s: the record has the result PASS and does not name this required check\n", id); err != nil {
			return false, err
		}
	}
	return len(missing) == 0, nil
}
