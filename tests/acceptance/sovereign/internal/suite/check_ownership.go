package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G04 — Ownership: after the cutover's ownership pivot the Sovereign
// owns its base. It reads, in the primary region and without writing anything:
//
//  1. the cutover status ConfigMap records every sub-step of the ownership
//     pivot done, the hand-over of the base inputs and the base commit included;
//  2. the base Workspace catalyst-infra/sovereign-base, committed by the pivot to
//     the Sovereign's own Git, only observes (managementPolicies [Observe]),
//     through ClusterProviderConfig cloud, and is Synced and Ready;
//  3. the base's inputs are in place: the facts and the plain inputs as
//     ConfigMaps, the secret inputs through ExternalSecret
//     sovereign-base-secret-inputs, Ready. The value of the Secret it makes is
//     never read.
//  4. on a Sovereign on more than one cloud, the cutover status names every
//     further cloud the kit names, with its state pushed to the Sovereign's
//     bucket and planned on that same serial. The clouds come from
//     SOVEREIGN_REGIONS_JSON of the kit, not from the record under test.
//  5. every cloud the kit names is watched: its last plan has no change
//     (check_ownership_watch.go).
const ownershipID = "SOV-G04"

const (
	ownershipStatusNS   = "catalyst"
	ownershipStatusName = "self-sovereign-cutover-status"
	ownershipBaseNS     = "catalyst-infra"
	ownershipWorkspace  = "sovereign-base"
	ownershipConfig     = "cloud"
	ownershipConfigKind = "ClusterProviderConfig"
	ownershipSecretIn   = "sovereign-base-secret-inputs"
	ownershipExternal   = "externalsecrets.external-secrets.io"
)

// ownershipSubSteps are the sub-steps of sovereign-ops ownership-pivot, in order.
var ownershipSubSteps = []string{"credential-install", "state-push", "plan-gate", "base-inputs", "base-commit"}

// ownershipConfigMaps are the ConfigMaps of the base's inputs and the key each holds.
var ownershipConfigMaps = [][2]string{{"infrastructure-facts", "facts.auto.tfvars.json"}, {"sovereign-base-inputs", "inputs.auto.tfvars.json"}}

type ownershipCheck struct {
	kubectl kubectlFunc
	// watchWithin is how long step 5 waits for the first plan of a cloud.
	watchWithin time.Duration
}

func init() { RegisterCheck(ownershipCheck{kubectl: kube.Region.Run, watchWithin: watchWithin}) }

func (ownershipCheck) ID() string { return ownershipID }

func (c ownershipCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	checkStep(rec, ownershipID, 1, "ConfigMap "+ownershipStatusNS+"/"+ownershipStatusName+" records every sub-step of the ownership pivot done in the primary region "+region.ID,
		func(ev Evidence) error { return c.status(ctx, region, ev) })
	checkStep(rec, ownershipID, 2, "the base Workspace "+ownershipBaseNS+"/"+ownershipWorkspace+" only observes, through ClusterProviderConfig "+ownershipConfig+", and is Synced and Ready",
		func(ev Evidence) error { return c.workspace(ctx, region, ev) })
	checkStep(rec, ownershipID, 3, "the base's inputs are in place: its two ConfigMaps hold their files and ExternalSecret "+ownershipSecretIn+" is Ready",
		func(ev Evidence) error { return c.inputs(ctx, region, ev) })
	checkStep(rec, ownershipID, 4, "the state of every further cloud of the Sovereign is in its own bucket and planned there",
		func(ev Evidence) error { return c.clouds(ctx, region, ev) })
	checkStep(rec, ownershipID, 5, "the last plan of every cloud of the Sovereign has no change, and its watch has begun",
		func(ev Evidence) error { return c.watch(ctx, region, ev) })
	return nil
}

func (c ownershipCheck) get(ctx context.Context, region kube.Region, args ...string) (kube.Object, error) {
	out, err := c.kubectl(region, ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var o kube.Object
	if err := json.Unmarshal(out, &o); err != nil {
		return nil, fmt.Errorf("kubectl %s did not print JSON: %v", strings.Join(args, " "), err)
	}
	return o, nil
}

func (c ownershipCheck) status(ctx context.Context, region kube.Region, ev Evidence) error {
	cm, err := c.get(ctx, region, "-n", ownershipStatusNS, "get", "configmap", ownershipStatusName, "-o", "json")
	if err != nil {
		return err
	}
	var open []string
	for _, s := range ownershipSubSteps {
		v := cm.Str("data", "pivot."+s)
		ev["pivot."+s] = v
		if v != "done" {
			open = append(open, fmt.Sprintf("pivot.%s=%q", s, v))
		}
	}
	if len(open) > 0 {
		return errors.New("the ownership pivot is not done: " + strings.Join(open, ", "))
	}
	return nil
}

func (c ownershipCheck) workspace(ctx context.Context, region kube.Region, ev Evidence) error {
	w, err := c.get(ctx, region, "-n", ownershipBaseNS, "get", stateWorkspaces, ownershipWorkspace, "-o", "json")
	if err != nil {
		return err
	}
	var policies []string
	if list, ok := w.Get("spec", "managementPolicies").([]any); ok {
		for _, p := range list {
			policies = append(policies, fmt.Sprint(p))
		}
	}
	kind, ref := w.Str("spec", "providerConfigRef", "kind"), w.Str("spec", "providerConfigRef", "name")
	ev["management_policies"], ev["provider_config"] = strings.Join(policies, ","), kind+"/"+ref
	var faults []string
	if len(policies) != 1 || policies[0] != "Observe" {
		faults = append(faults, fmt.Sprintf("its managementPolicies are %v, not [Observe]", policies))
	}
	if kind != ownershipConfigKind || ref != ownershipConfig {
		faults = append(faults, fmt.Sprintf("it names provider config %s %q, not %s %q", kind, ref, ownershipConfigKind, ownershipConfig))
	}
	if why := crossplaneSyncedReady(w); why != "" {
		faults = append(faults, "it "+why)
	}
	if len(faults) > 0 {
		return errors.New("Workspace " + ownershipBaseNS + "/" + ownershipWorkspace + ": " + strings.Join(faults, "; "))
	}
	return nil
}

func (c ownershipCheck) inputs(ctx context.Context, region kube.Region, ev Evidence) error {
	var faults []string
	for _, cm := range ownershipConfigMaps {
		o, err := c.get(ctx, region, "-n", ownershipBaseNS, "get", "configmap", cm[0], "-o", "json")
		if err != nil {
			faults = append(faults, "ConfigMap "+cm[0]+": "+err.Error())
			continue
		}
		v := o.Str("data", cm[1])
		ev[cm[0]] = fmt.Sprintf("%s: %d bytes", cm[1], len(v))
		if !json.Valid([]byte(v)) || !strings.HasPrefix(strings.TrimSpace(v), "{") {
			faults = append(faults, "ConfigMap "+cm[0]+" holds no JSON object under "+cm[1])
		}
	}
	es, err := c.get(ctx, region, "-n", ownershipBaseNS, "get", ownershipExternal, ownershipSecretIn, "-o", "json")
	if err != nil {
		faults = append(faults, "ExternalSecret "+ownershipSecretIn+": "+err.Error())
	} else {
		status, reason, _, ok := es.Condition("Ready")
		ev["external_secret_ready"] = status
		if !ok || status != "True" {
			faults = append(faults, fmt.Sprintf("ExternalSecret %s is Ready=%q (%s)", ownershipSecretIn, status, reason))
		}
	}
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}

// cloudGroup is one further cloud of a Sovereign: r<n>, n the position of its
// first region among the regions of the Sovereign, and its provider.
type cloudGroup struct {
	Group    string `json:"group"`
	Provider string `json:"provider"`
}

func (g cloudGroup) String() string { return "cloud group " + g.Group + " (" + g.Provider + ")" }

// cloudGroupsKey is where the ownership pivot records the further clouds.
const cloudGroupsKey = "pivot.cloudGroups"

// recordedClouds reads the further clouds a cutover status records.
func recordedClouds(raw string) ([]cloudGroup, error) {
	var out []cloudGroup
	if raw != "" && json.Unmarshal([]byte(raw), &out) != nil {
		return nil, fmt.Errorf("the cutover status holds no list of cloud groups at %s: %q", cloudGroupsKey, raw)
	}
	return out, nil
}

// kitClouds are the further clouds the kit's variables name. A list without
// any provider is a Sovereign on one cloud; one that names some leaves none out.
func kitClouds(regions string) ([]cloudGroup, error) {
	var list []any
	if regions == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(regions), &list); err != nil {
		return nil, fmt.Errorf("SOVEREIGN_REGIONS_JSON is no list: %v", err)
	}
	var names []string
	named := 0
	for _, e := range list {
		m, _ := e.(map[string]any)
		p, _ := m["provider"].(string)
		names = append(names, p)
		if p != "" {
			named++
		}
	}
	if named == 0 {
		return nil, nil
	}
	if named != len(names) {
		return nil, fmt.Errorf("SOVEREIGN_REGIONS_JSON names the provider of %d of %d regions", named, len(names))
	}
	seen := map[string]bool{names[0]: true}
	var out []cloudGroup
	for i, p := range names {
		if !seen[p] {
			seen[p] = true
			out = append(out, cloudGroup{Group: fmt.Sprintf("r%d", i), Provider: p})
		}
	}
	return out, nil
}

func (c ownershipCheck) clouds(ctx context.Context, region kube.Region, ev Evidence) error {
	kit, err := c.get(ctx, region, "-n", "flux-system", "get", "configmap", "sovereign-variables", "-o", "json")
	if err != nil {
		return err
	}
	want, err := kitClouds(kit.Str("data", "SOVEREIGN_REGIONS_JSON"))
	if err != nil {
		return err
	}
	cm, err := c.get(ctx, region, "-n", ownershipStatusNS, "get", "configmap", ownershipStatusName, "-o", "json")
	if err != nil {
		return err
	}
	got, err := recordedClouds(cm.Str("data", cloudGroupsKey))
	if err != nil {
		return err
	}
	ev["further_clouds"] = len(want)
	var faults []string
	if len(got) != len(want) {
		faults = append(faults, fmt.Sprintf("%s records %d further clouds and the kit names %d", cloudGroupsKey, len(got), len(want)))
	}
	for _, g := range want {
		if !slices.Contains(got, g) {
			faults = append(faults, g.String()+" is not taken over")
			continue
		}
		at := "pivot.cloud." + g.Group + "."
		pushed, planned := cm.Str("data", at+"stateSerial"), cm.Str("data", at+"planSerial")
		ev[g.Group] = fmt.Sprintf("%s: pushed at serial %q, planned on %q", g.Provider, pushed, planned)
		if pushed == "" || planned != pushed {
			faults = append(faults, fmt.Sprintf("%s: its state was pushed at serial %q and planned on %q", g, pushed, planned))
		}
	}
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}
