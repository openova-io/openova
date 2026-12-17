package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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

type ownershipCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(ownershipCheck{kubectl: kube.Region.Run}) }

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
