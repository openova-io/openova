package suite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CLD-G09, per-Organization database volumes use the Sovereign's
// storage class: every volume of the database that the run creates in an
// Organization is Bound, with the storage class that the Sovereign was
// installed with.
//
// An Organization gets its database with an Application, as a CNPG Cluster in
// the Organization's namespace. Journey J1 orders such an Application, and
// journey J5 deletes it before the checks run. So step J1.4 records the
// volumes of that database while it exists (dbVolumesKey,
// journey_db_volumes.go), and this check judges what J1.4 recorded.
//
// What it proves: the database that this run ordered got the class of its
// region, in every region the run orders Applications in (the workload region
// of a run that has one, else every region of the run). It does not judge the
// databases that other Organizations already have on the Sovereign.
//
// The storage class of a region is the value of the kit key
// SOVEREIGN_CNPG_STORAGE_CLASS in the bootstrap variables of that region (the
// ConfigMap flux-system/sovereign-variables, or spec.postBuild.substitute of
// the Kustomization flux-system/bootstrap-kit on a region installed before
// it).
//
// Steps:
//
//   - CLD-G09.1: the volumes that a passed step J1.4 recorded are read. No
//     recorded volume fails, and so does a volume list J1.4 could not read:
//     something would stay unmeasured.
//   - CLD-G09.2 and on, one per region: the storage class of the region is
//     read, and each volume recorded there must be in phase Bound with
//     spec.storageClassName equal to the class. A missing or empty class
//     fails, and so does a region without a recorded volume.
//
// The check only reads: `kubectl get`.
const orgDBStorageID = "CLD-G09"

const (
	orgDBClusterLabel = "cnpg.io/cluster"
	orgDBClassKey     = "SOVEREIGN_CNPG_STORAGE_CLASS"
	orgDBVolumes      = "persistentvolumeclaims"
)

type orgDBStorageCheck struct{}

func init() { RegisterCheck(orgDBStorageCheck{}) }

func (orgDBStorageCheck) ID() string { return orgDBStorageID }

func (orgDBStorageCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	regions := cc.Regions
	if cc.Workload != nil {
		regions = []kube.Region{cc.Workload.Region}
	}
	if len(regions) == 0 {
		return errors.New("the run has no region")
	}
	volumes, unread := runDBVolumes(cc.Prior)
	found := false
	rec.Step(orgDBStorageID+".1", "journey J1 recorded the volumes of the per-Organization database it created", func(ev Evidence) error {
		ev["run_volumes"], ev["unread"] = volumes, unread
		if len(unread) > 0 {
			return fmt.Errorf("step J1.4 could not read %d volume lists, so they were not measured: %s", len(unread), strings.Join(unread, "; "))
		}
		if len(volumes) == 0 {
			return errors.New("no passed step J1.4 recorded a database volume, so nothing was measured")
		}
		found = true
		return nil
	})
	if !found {
		return nil
	}

	for i, region := range regions {
		rec.Step(orgDBStorageID+"."+strconv.Itoa(i+2), "per-Organization database volumes are Bound with the storage class of region "+region.ID, func(ev Evidence) error {
			vars, source, err := sovereignVariables(ctx, region)
			if err != nil {
				return err
			}
			class := strings.TrimSpace(vars[orgDBClassKey])
			ev["class"], ev["class_source"] = class, source
			if class == "" {
				return fmt.Errorf("the bootstrap variables of region %s (%s) have no value for %s", region.ID, source, orgDBClassKey)
			}
			lines, wrong := slices.Sorted(slices.Values(volumes[region.ID])), []string{}
			for _, line := range lines {
				// "<namespace>/<name> <phase> <storage class>"
				if _, state, _ := strings.Cut(line, " "); state != "Bound "+class {
					wrong = append(wrong, line)
				}
			}
			ev["volumes"], ev["wrong"] = lines, wrong
			if len(lines) == 0 {
				return fmt.Errorf("step J1.4 recorded no database volume in region %s, so nothing was measured there", region.ID)
			}
			if len(wrong) > 0 {
				return fmt.Errorf("%d per-Organization database volumes in region %s are not Bound with the storage class %s: %s",
					len(wrong), region.ID, class, strings.Join(wrong, "; "))
			}
			return nil
		})
	}
	return nil
}
