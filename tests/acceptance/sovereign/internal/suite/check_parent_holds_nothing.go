package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G05, Parent holds nothing: after the parent release the parent
// keeps no hold on the Sovereign and no way back in. Three kinds of step:
//
//  1. The parent's custody report (--parent-custody) is of this deployment,
//     names the state released and the Sovereign's own cloud account, and
//     counts every hold it lists as false or 0. A report that lists no hold
//     fails: a count that was not made is no zero.
//  2. The Sovereign's own record, the cutover status in the first region,
//     marks every sub-step of the parent release done. Its first sub-step,
//     credential-revoke, is done only after the cloud rejected a call made
//     with the parent's bootstrap key, so the parent's report is never the
//     only proof.
//  3. No region holds the service account parent-bootstrap.
//
// The check changes nothing.
const parentHoldsNothingID = "SOV-G05"

const (
	parentBootstrapNS = "kube-system"
	parentBootstrapSA = "parent-bootstrap"
	cutoverStatusName = "self-sovereign-cutover-status"
)

// parentReleaseSteps are the sub-steps of the cutover step parent-release in
// their order; the status records each as release.<name>=done.
var parentReleaseSteps = []string{"credential-revoke", "access-revoke", "release-call", "custody-proof"}

type parentHoldsNothingCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(parentHoldsNothingCheck{kubectl: kube.Region.Run}) }

func (parentHoldsNothingCheck) ID() string { return parentHoldsNothingID }

func (c parentHoldsNothingCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	rec.Step(parentHoldsNothingID+".1", "the parent's custody report holds nothing and names the Sovereign released", func(ev Evidence) error {
		return parentHoldsNothingReport(cc, ev)
	})
	rec.Step(parentHoldsNothingID+".2", "the Sovereign recorded every step of the parent release, the bootstrap key rejected first", func(ev Evidence) error {
		if len(cc.Regions) == 0 {
			return errors.New("the run names no region")
		}
		return c.released(ctx, cc.Regions[0], ev)
	})
	for i, region := range cc.Regions {
		rec.Step(parentHoldsNothingID+"."+strconv.Itoa(i+3), "region "+region.ID+" holds no service account "+parentBootstrapSA, func(ev Evidence) error {
			return c.noBootstrapAccount(ctx, region, ev)
		})
	}
	return nil
}

// parentHoldsNothingReport judges the parent's custody report.
func parentHoldsNothingReport(cc *CheckContext, ev Evidence) error {
	if cc.Deploy == nil || cc.Deploy.ParentCustody == nil {
		return errors.New("the run was not given the parent's custody report (--parent-custody)")
	}
	r := cc.Deploy.ParentCustody
	ev["deployment"], ev["state"], ev["cloud_account"], ev["holds"] = r.DeploymentID, r.State, r.CloudAccount, r.AllHolds
	switch {
	case r.DeploymentID != cc.Deploy.ID:
		return fmt.Errorf("the custody report is of deployment %q, not of %q", r.DeploymentID, cc.Deploy.ID)
	case r.State != "released":
		return fmt.Errorf("the custody report names the state %q, not released", r.State)
	case strings.TrimSpace(r.CloudAccount) == "":
		return errors.New("the custody report names no cloud account of the Sovereign (cloudAccount)")
	case len(r.AllHolds) == 0:
		return errors.New("the custody report lists no hold (holds), and a count that was not made is no zero")
	}
	var held []string
	for name, v := range r.AllHolds {
		if !holdIsEmpty(name, v) {
			held = append(held, fmt.Sprintf("%s=%v", name, v))
		}
	}
	sort.Strings(held)
	if len(held) > 0 {
		return fmt.Errorf("the parent still holds %s", strings.Join(held, ", "))
	}
	return nil
}

// holdIsEmpty is true for false, 0 and the deployment record tombstone only;
// a null or another text is a hold whose count was not made.
func holdIsEmpty(name string, v any) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return name == "deploymentRecord" && x == "tombstone"
	}
	return false
}

// released reads the cutover status in region and fails unless every
// sub-step of the parent release is done.
func (c parentHoldsNothingCheck) released(ctx context.Context, region kube.Region, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "get", "configmap", "-A", "--field-selector", "metadata.name="+cutoverStatusName, "-o", "json")
	if err != nil {
		return fmt.Errorf("the cutover status cannot be read: %w", err)
	}
	var list struct {
		Items []struct {
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("the cutover status cannot be read: %w", err)
	}
	if len(list.Items) != 1 {
		return fmt.Errorf("region %s holds %d ConfigMaps %s, not one", region.ID, len(list.Items), cutoverStatusName)
	}
	var open []string
	for _, s := range parentReleaseSteps {
		got := list.Items[0].Data["release."+s]
		ev["release."+s] = got
		if got != "done" {
			open = append(open, s)
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("the parent release did not pass %s", strings.Join(open, ", "))
	}
	return nil
}

// noBootstrapAccount fails when region still holds the parent's service
// account.
func (c parentHoldsNothingCheck) noBootstrapAccount(ctx context.Context, region kube.Region, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", parentBootstrapNS, "get", "serviceaccount", parentBootstrapSA, "--ignore-not-found", "-o", "name")
	if err != nil {
		return fmt.Errorf("the service accounts cannot be read: %w", err)
	}
	if name := strings.TrimSpace(string(out)); name != "" {
		ev["found"] = name
		return fmt.Errorf("region %s still holds %s in %s", region.ID, name, parentBootstrapNS)
	}
	return nil
}
