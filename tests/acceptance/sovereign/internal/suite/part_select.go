package suite

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The gate judges one installation in two parts. Part one runs before the
// parent release, with the logins to the clusters. Part two runs after it, on
// a machine that holds no such login (part_two.go).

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
	case PartOne:
		switch {
		case cfg.Partial != "":
			return errors.New("--partial is only for --part two")
		case cfg.ReadOnly || RunIn(cfg.RunIn) != RunInCloud:
			return errors.New("--part one is a run in the cloud, not discover and not another place")
		}
		return nil
	case PartTwo:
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
