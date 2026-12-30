package suite

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The gate judges one installation in two parts. Part one runs before the
// parent release, with the logins to the clusters. Part two runs after it, on
// a machine that holds no such login (part_two.go). A run without --part is
// the whole run, unchanged.
const (
	runPartOne = "one"
	runPartTwo = "two"
	// runPartBoth is a value of the manifest only: a check judged in each part.
	runPartBoth = "both"
)

// selectForPart returns the checks of the part cfg names. The manifest names
// the part of a check in its field part; a check without it belongs to part
// one. Without --part it is SelectChecks.
func selectForPart(m *Manifest, cfg Config) ([]Check, error) {
	if cfg.Part == "" {
		return SelectChecks(m, RunIn(cfg.RunIn))
	}
	parts, err := manifestParts(cfg.Manifest)
	if err != nil {
		return nil, err
	}
	all, err := SelectChecks(m, RunIn(cfg.RunIn))
	if err != nil {
		return nil, err
	}
	out := []Check{}
	for _, c := range all {
		part := nonEmpty(parts[c.ID()], runPartOne)
		if part == runPartBoth || part == cfg.Part {
			out = append(out, c)
		}
	}
	if cfg.Part == runPartTwo && len(out) == 0 {
		return nil, fmt.Errorf("%w: it names no check of part two", ErrManifest)
	}
	return out, nil
}

// manifestParts reads the field part of every entry of the manifest at path.
func manifestParts(path string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	var doc struct {
		Checks []struct {
			ID   string `json:"id"`
			Part string `json:"part"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	out := map[string]string{}
	for _, c := range doc.Checks {
		if !slices.Contains([]string{"", runPartOne, runPartTwo, runPartBoth}, c.Part) {
			return nil, fmt.Errorf("%w: the part of %s is %q, not one, two or both", ErrManifest, c.ID, c.Part)
		}
		out[c.ID] = c.Part
	}
	return out, nil
}

// checkPart refuses a run whose flags do not fit its part. A part two that is
// given a login to a cluster, a session it did not sign in for, or that runs
// inside a cluster does not start: what it judged would not be what an owner
// can see from outside.
func checkPart(cfg Config, getenv func(string) string) error {
	switch cfg.Part {
	case "":
		if cfg.Partial != "" {
			return errors.New("--partial is only for --part two")
		}
		return nil
	case runPartOne:
		switch {
		case cfg.Partial != "":
			return errors.New("--partial is only for --part two")
		case cfg.ReadOnly || RunIn(cfg.RunIn) != RunInCloud:
			return errors.New("--part one is a run in the cloud, not discover and not another place")
		}
		return nil
	case runPartTwo:
	default:
		return fmt.Errorf("--part must be one or two, not %q", cfg.Part)
	}
	if cfg.ReadOnly || RunIn(cfg.RunIn) != RunInCloud {
		return errors.New("--part two is a run in the cloud, not discover and not another place")
	}
	var held []string
	for name, v := range map[string]string{
		"--kubeconfig-a": cfg.KubeconfigA, "--kubeconfig-b": cfg.KubeconfigB,
		"--workload-kubeconfig": cfg.WorkloadKubeconfig,
	} {
		if v != "" {
			held = append(held, name)
		}
	}
	slices.Sort(held)
	if len(held) > 0 {
		return fmt.Errorf("part two is given a login to a cluster (%s): it judges what is seen without one", strings.Join(held, ", "))
	}
	if usableKubeconfig(getenv("KUBECONFIG")) {
		return errors.New("part two is given a login to a cluster (KUBECONFIG): it judges what is seen without one")
	}
	if getenv("KUBERNETES_SERVICE_HOST") != "" {
		return errors.New("part two runs inside a cluster: it must not run on the parent or in the installation")
	}
	switch {
	case cfg.Session != "":
		return errors.New("part two is given a session (CATALYST_SESSION): it signs in itself, with a mailed code")
	case cfg.Partial == "":
		return errors.New("--partial is required with --part two: the sealed record of part one")
	case cfg.PartialSHA256 == "":
		return errors.New("--partial-sha256 is required with --part two: the seal of that record")
	case cfg.Manifest == "":
		return errors.New("--manifest is required with --part two")
	}
	return nil
}

// usableKubeconfig reports whether a file of the path list holds a server.
func usableKubeconfig(list string) bool {
	for _, p := range filepath.SplitList(list) {
		raw, err := os.ReadFile(p) // #nosec G304 G703 -- the path is the caller's own KUBECONFIG
		if err == nil && strings.Contains(string(raw), "server") {
			return true
		}
	}
	return false
}
