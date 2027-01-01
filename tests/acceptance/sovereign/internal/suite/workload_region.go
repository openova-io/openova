package suite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// WorkloadRegion is a region that runs Applications and holds no control plane:
// a cluster whose class says mayHostControlPlane: false. The journeys place the
// Application in it, and check NET-G17 judges it against its own class file.
// Whatever reads the control plane never reads this region.
type WorkloadRegion struct {
	Region    kube.Region
	ClassFile string // path of the class file in the checkout under test
	Class     *Class
}

// workloadRegionKey is the subject of the record that names the workload region.
const workloadRegionKey = "workload_region"

// DefaultJourneysFor is the list of journeys of a run that names none. A run
// with a workload region places the Application in that one region, so it leaves
// out the journeys that move the Primary, like a one-region run.
func DefaultJourneysFor(cfg Config) string {
	if cfg.WorkloadKubeconfig != "" || cfg.WorkloadRegion != "" || cfg.WorkloadClass != "" {
		return DefaultJourneys(singleRegionCapability)
	}
	return DefaultJourneys(cfg.Capabilities)
}

// readWorkload reads the workload region of the run: the three values together
// or none of them. It gives nil for a run without a workload region.
func readWorkload(cfg Config) (*WorkloadRegion, error) {
	var given, missing []string
	for _, v := range []struct{ flag, value string }{
		{"--workload-kubeconfig", cfg.WorkloadKubeconfig},
		{"--workload-region", cfg.WorkloadRegion},
		{"--workload-class", cfg.WorkloadClass},
	} {
		if v.value == "" {
			missing = append(missing, v.flag)
		} else {
			given = append(given, v.flag)
		}
	}
	if len(given) == 0 {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s given without %s: a workload region is named by its kubeconfig, its region and its class file together",
			strings.Join(given, " and "), strings.Join(missing, " and "))
	}
	switch {
	case RunIn(cfg.RunIn) == RunInSelf:
		return nil, errors.New("--workload-region is given with --run-in self: a run inside a Sovereign reads its own cluster only")
	case cfg.WorkloadRegion == cfg.RegionA || cfg.WorkloadRegion == cfg.RegionB:
		return nil, fmt.Errorf("--workload-region %s is also given as a region of the control plane", cfg.WorkloadRegion)
	case cfg.WorkloadKubeconfig == cfg.KubeconfigA || cfg.WorkloadKubeconfig == cfg.KubeconfigB:
		return nil, errors.New("--workload-kubeconfig is also given as the kubeconfig of a region of the control plane")
	}
	class, file, err := readWorkloadClass(cfg.RepoRoot, cfg.WorkloadClass)
	if err != nil {
		return nil, err
	}
	for _, j := range splitList(strings.ToUpper(cfg.Journeys)) {
		if j != "J3" && j != "J4" {
			continue
		}
		if !class.Capabilities["mesh.cilium"] {
			return nil, fmt.Errorf("journey %s is requested with the workload region %s: its class %s declares mesh.cilium false, so there is no second region to move the Primary to", j, cfg.WorkloadRegion, class.Name)
		}
		return nil, fmt.Errorf("journey %s is requested with the workload region %s: the run places the Application in that region alone, so there is no Standby to move the Primary to", j, cfg.WorkloadRegion)
	}
	return &WorkloadRegion{
		Region:    kube.Region{ID: cfg.WorkloadRegion, Kubeconfig: cfg.WorkloadKubeconfig},
		ClassFile: file,
		Class:     class,
	}, nil
}

// readWorkloadClass reads the class file that --workload-class names. The path
// has to be one of the class files of the checkout under test: the run judges a
// region against what that commit declares, not against a file beside it.
func readWorkloadClass(root, path string) (*Class, string, error) {
	rel := path
	if filepath.IsAbs(path) {
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, "", fmt.Errorf("--workload-class %s: %w", path, err)
		}
		if rel, err = filepath.Rel(abs, path); err != nil {
			return nil, "", fmt.Errorf("--workload-class %s: %w", path, err)
		}
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	files, err := ClassFiles(root)
	if err != nil {
		return nil, "", fmt.Errorf("--workload-class %s: %w", path, err)
	}
	for name, file := range files {
		if file != rel {
			continue
		}
		schema, err := ReadClassSchema(root)
		if err != nil {
			return nil, "", fmt.Errorf("--workload-class %s: %w", path, err)
		}
		class, err := ReadClass(root, schema, name)
		if err != nil {
			return nil, "", fmt.Errorf("--workload-class %s: %w", path, err)
		}
		return class, file, nil
	}
	return nil, "", fmt.Errorf("--workload-class %s is no class file of the checkout under test", path)
}

// evidence is what the record says about the workload region.
func (w *WorkloadRegion) evidence() map[string]string {
	return map[string]string{"region": w.Region.ID, "class": w.Class.Name, "class_file": w.ClassFile}
}

// workloadOf is the id of the workload region that the subject of a record names,
// "" when it names none.
func workloadOf(subject Evidence) string {
	named, _ := subject[workloadRegionKey].(map[string]any)
	id, _ := named["region"].(string)
	return id
}

// oneRegionApp: the Application of the run lives in one region.
func (r *runner) oneRegionApp() bool { return r.single || r.workload != nil }

// appRegions gives the regions that the Application is placed in: the workload
// region alone when the run has one, else the regions of the run.
func (r *runner) appRegions() []kube.Region {
	if r.workload != nil {
		return []kube.Region{r.workload.Region}
	}
	return r.regions()
}

// appRegionIDs gives the ids of appRegions, in the same order.
func (r *runner) appRegionIDs() []string {
	var ids []string
	for _, reg := range r.appRegions() {
		ids = append(ids, reg.ID)
	}
	return ids
}

// home is the region that J1 creates the Primary in.
func (r *runner) home() kube.Region { return r.appRegions()[0] }

// touchedRegions gives every cluster that may hold an object of the
// Application: the regions of the run and the workload region.
func (r *runner) touchedRegions() []kube.Region {
	if r.workload != nil {
		return append(r.regions(), r.workload.Region)
	}
	return r.regions()
}

// applicationsIn lists the Application objects of a region. They live on the
// control plane, so the workload region has none and is not asked.
func (r *runner) applicationsIn(ctx context.Context, reg kube.Region) ([]kube.Object, error) {
	if r.workload != nil && reg.ID == r.workload.Region.ID {
		return nil, nil
	}
	return listApplications(ctx, reg)
}
