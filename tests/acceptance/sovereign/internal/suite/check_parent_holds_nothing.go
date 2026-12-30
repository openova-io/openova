package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G05, Parent holds nothing: after the parent release the parent
// keeps no hold on the Sovereign and no way back in. Four kinds of step:
//
//  1. The parent's custody report (--parent-custody) is of this deployment,
//     names the state released and the Sovereign's own cloud account, and
//     counts every hold it lists as false or 0. A report that lists no hold
//     fails: a count that was not made is no zero. The parent counts every
//     working directory of the deployment, one for each cloud.
//  2. The Sovereign's own record, the cutover status in the first region,
//     marks every sub-step of the parent release done. Its last one,
//     custody-proof, reads each region itself, so the parent's report is not
//     the only proof. Nothing here says that the cloud refuses the key the
//     Sovereign was created with: a Sovereign keeps that key until it has
//     replaced it after the cutover. On a Sovereign on more than one cloud
//     the record names every further cloud the parent let go of.
//  3. No region holds a service account whose login the parent had:
//     parent-bootstrap, and handover-peer of each region but the first.
//  4. In the first region, each bootstrap unit the ownership pivot recorded
//     (pivot.bootstrapUnits in the cutover status) lists no address of the
//     parent: its plain inputs, the ConfigMap catalyst-infra/<unit>-inputs,
//     hold its address list as an empty list.
//
// The check changes nothing.
const parentHoldsNothingID = "SOV-G05"

const (
	parentBootstrapNS = "kube-system"
	parentBootstrapSA = "parent-bootstrap"
	handoverPeerSA    = "handover-peer"
	cutoverStatusName = "self-sovereign-cutover-status"
	// bootstrapUnitsKey is where the ownership pivot records the bootstrap
	// units it moved, and unitInputsNS the namespace of their plain inputs.
	bootstrapUnitsKey = "pivot.bootstrapUnits"
	unitInputsNS      = "catalyst-infra"
	unitInputsKey     = "inputs.auto.tfvars.json"
	// releasedCloudsKey is where the parent release records the clouds it was
	// made for: the first provider, then r<n>=<provider> for each further one.
	releasedCloudsKey = "release.clouds"
)

// unitAccessInputs names, for each bootstrap unit, the input that lists the
// addresses the parent reaches the Sovereign's cloud from.
var unitAccessInputs = map[string]string{"provisioner-access": "provisioner_cidrs"}

// parentReleaseSteps are the sub-steps of the cutover step parent-release in
// their order; the status records each as release.<name>=done.
var parentReleaseSteps = []string{"credential-revoke", "access-revoke", "session-key-renew", "release-call", "custody-proof"}

type parentHoldsNothingCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(parentHoldsNothingCheck{kubectl: kube.Region.Run}) }

func (parentHoldsNothingCheck) ID() string { return parentHoldsNothingID }

func (c parentHoldsNothingCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	rec.Step(parentHoldsNothingID+".1", "the parent's custody report holds nothing and names the Sovereign released", func(ev Evidence) error {
		return parentHoldsNothingReport(cc, ev)
	})
	rec.Step(parentHoldsNothingID+".2", "the Sovereign recorded every step of the parent release", func(ev Evidence) error {
		if len(cc.Regions) == 0 {
			return errors.New("the run names no region")
		}
		return c.released(ctx, cc.Regions[0], ev)
	})
	for i, region := range cc.Regions {
		rec.Step(parentHoldsNothingID+"."+strconv.Itoa(i+3), "region "+region.ID+" holds no service account whose login the parent had", func(ev Evidence) error {
			return c.noBootstrapAccount(ctx, region, ev)
		})
	}
	rec.Step(parentHoldsNothingID+"."+strconv.Itoa(len(cc.Regions)+3), "no bootstrap unit lists an address of the parent", func(ev Evidence) error {
		if len(cc.Regions) == 0 {
			return errors.New("the run names no region")
		}
		return c.noParentAddress(ctx, cc.Regions[0], ev)
	})
	return nil
}

// noParentAddress fails unless every bootstrap unit the cutover status of
// region records holds its address list empty in its plain inputs.
func (c parentHoldsNothingCheck) noParentAddress(ctx context.Context, region kube.Region, ev Evidence) error {
	data, err := c.status(ctx, region)
	if err != nil {
		return err
	}
	lists, err := c.unitAddresses(ctx, region, data, ev)
	if err != nil {
		return err
	}
	var left []string
	for _, l := range lists {
		if l.count != 0 {
			left = append(left, fmt.Sprintf("%s of %s/%s-inputs is %s, not []", l.input, unitInputsNS, l.unit, l.shown))
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("the parent's address is still listed: %s", strings.Join(left, "; "))
	}
	return nil
}

// unitAddressList is the address list of one bootstrap unit in its plain
// inputs: count is -1 for a value that is no list.
type unitAddressList struct {
	unit, input, shown string
	count              int
}

// unitAddresses reads the address list of every bootstrap unit that data, the
// cutover status of region, records.
func (c parentHoldsNothingCheck) unitAddresses(ctx context.Context, region kube.Region, data map[string]string, ev Evidence) ([]unitAddressList, error) {
	raw, ok := data[bootstrapUnitsKey]
	var units []string
	if !ok || json.Unmarshal([]byte(raw), &units) != nil || units == nil {
		return nil, fmt.Errorf("the cutover status records no list of bootstrap units (%s): %q", bootstrapUnitsKey, raw)
	}
	ev["bootstrap_units"] = units
	lists := make([]unitAddressList, 0, len(units))
	for _, u := range units {
		input, ok := unitAccessInputs[u]
		if !ok {
			return nil, fmt.Errorf("the check knows no address list of the bootstrap unit %s", u)
		}
		out, err := c.kubectl(region, ctx, nil, "-n", unitInputsNS, "get", "configmap", u+"-inputs", "-o", "json")
		if err != nil {
			return nil, fmt.Errorf("the inputs of the bootstrap unit %s cannot be read: %w", u, err)
		}
		var cm struct {
			Data map[string]string `json:"data"`
		}
		var vars map[string]json.RawMessage
		if json.Unmarshal(out, &cm) != nil || json.Unmarshal([]byte(cm.Data[unitInputsKey]), &vars) != nil {
			return nil, fmt.Errorf("%s/%s-inputs holds no JSON object %s", unitInputsNS, u, unitInputsKey)
		}
		got, set := vars[input]
		shown := string(got)
		if !set {
			shown = "unset"
		}
		ev[u+"."+input] = shown
		var list []any
		count := -1
		if json.Unmarshal(got, &list) == nil && list != nil {
			count = len(list)
		}
		lists = append(lists, unitAddressList{unit: u, input: input, shown: shown, count: count})
	}
	return lists, nil
}

// status is the data of the cutover status in region.
func (c parentHoldsNothingCheck) status(ctx context.Context, region kube.Region) (map[string]string, error) {
	out, err := c.kubectl(region, ctx, nil, "get", "configmap", "-A", "--field-selector", "metadata.name="+cutoverStatusName, "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("the cutover status cannot be read: %w", err)
	}
	var list struct {
		Items []struct {
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("the cutover status cannot be read: %w", err)
	}
	if len(list.Items) != 1 {
		return nil, fmt.Errorf("region %s holds %d ConfigMaps %s, not one", region.ID, len(list.Items), cutoverStatusName)
	}
	return list.Items[0].Data, nil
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
// sub-step of the parent release is done and it names every further cloud the
// ownership pivot took over.
func (c parentHoldsNothingCheck) released(ctx context.Context, region kube.Region, ev Evidence) error {
	data, err := c.status(ctx, region)
	if err != nil {
		return err
	}
	var open []string
	for _, s := range parentReleaseSteps {
		got := data["release."+s]
		ev["release."+s] = got
		if got != "done" {
			open = append(open, s)
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("the parent release did not pass %s", strings.Join(open, ", "))
	}
	clouds, err := recordedClouds(data[cloudGroupsKey])
	if err != nil {
		return err
	}
	let := data[releasedCloudsKey]
	if len(clouds) > 0 {
		ev[releasedCloudsKey] = let
	}
	for _, g := range clouds {
		if !slices.Contains(strings.Split(let, ","), g.Group+"="+g.Provider) {
			return fmt.Errorf("the parent release does not name %s (%s is %q)", g, releasedCloudsKey, let)
		}
	}
	return nil
}

// bootstrapAccount is the name of the parent's service account in region, ""
// when the region holds none.
func (c parentHoldsNothingCheck) bootstrapAccount(ctx context.Context, region kube.Region) (string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", parentBootstrapNS, "get", "serviceaccount", parentBootstrapSA, "--ignore-not-found", "-o", "name")
	if err != nil {
		return "", fmt.Errorf("the service accounts cannot be read: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// noBootstrapAccount fails when region still holds a service account whose
// login the parent had.
func (c parentHoldsNothingCheck) noBootstrapAccount(ctx context.Context, region kube.Region, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", parentBootstrapNS, "get", "serviceaccount", parentBootstrapSA, handoverPeerSA, "--ignore-not-found", "-o", "name")
	if err != nil {
		return fmt.Errorf("the service accounts cannot be read: %w", err)
	}
	if name := strings.Join(strings.Fields(string(out)), ", "); name != "" {
		ev["found"] = name
		return fmt.Errorf("region %s still holds %s in %s", region.ID, name, parentBootstrapNS)
	}
	return nil
}
