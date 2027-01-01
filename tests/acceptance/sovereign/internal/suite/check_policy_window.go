package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G26, after hand-over the audit window is closed by the hand-over
// variable in every region (CMP-076). The chart bp-kyverno-policies holds its
// policies at audit while the window is open: while bootstrapMode is true and
// sovereignConsume is not local. The hand-over sets SOVEREIGN_CONSUME to local
// in every region, and kit slot 27a passes it to the chart; nothing else may
// close the window, and no program patches the release. In every region of
// the run:
//
//   - the HelmRelease flux-system/bp-kyverno-policies requests sovereignConsume
//     local, neither its spec.values nor a values document it merges through
//     spec.valuesFrom (the ConfigMap compliance-policy-values of kit slot 27a,
//     which catalyst-api and Git write) sets bootstrapMode to anything but
//     true (windowValue), and no field manager but a Flux controller
//     (policyWindowFlux) owns a field of its spec. kubectl prints field
//     managers only with --show-managed-fields; a release that comes back
//     without any was not measured, and fails;
//   - the engine's object of each policy of policyWindowEnforced carries
//     enforce (engineMode): the ValidatingPolicy of that name, or the legacy
//     ClusterPolicy when there is none.
//
// Then route R6 (GET /api/v1/sovereigns/{id}/compliance/policies) shows mode
// enforce for each of those policies in as many regions as the run has,
// naming each (regionsNamed).
const policyWindowID = "CMP-G26"

const (
	policyWindowRelease   = "bp-kyverno-policies"
	policyWindowNamespace = "flux-system"
	policyWindowConsume   = "local"
)

// policyWindowEnforced are the policies of the chart that enforce in the
// posture this check measures, the window closed by sovereignConsume local: the
// ones whose values block sets action Enforce, which the window holds at
// audit, and the seven whose template denies outside the window too
// (base-workspace-maintenance-window, ci-job-privilege, dns-name-ownership,
// forbid-local-path-storage, forbid-nodeport-service, release-account,
// route-host-ownership).
// cosign-verified is not listed: its mode is the helper bp-kyverno-policies.imageActions, which holds
// it at [Audit] for any sovereignConsume other than origin whatever its
// action, because the verifier reads a registry the Sovereign may not reach
// after its cutover.
// TestPolicyWindowEnforcedIsTheChartsList ties the list to the chart.
var policyWindowEnforced = []string{
	"base-workspace-maintenance-window", "ci-job-privilege", "cilium-l7-mtls", "dns-name-ownership",
	"flux-managed", "forbid-local-path-storage", "forbid-nodeport-service", "harbor-proxy-pull",
	"image-tag-pinned", "probes-present", "release-account", "resource-requests", "route-host-ownership",
	"substrate-stays-on-host",
}

// policyWindowFlux are the field managers of the Flux controllers: the only
// writers of the release's spec.
var policyWindowFlux = []string{"kustomize-controller", "helm-controller"}

type policyWindowCheck struct{ kubectl kubectlFunc }

func init() { RegisterCheck(policyWindowCheck{kubectl: kube.Region.Run}) }

func (policyWindowCheck) ID() string { return policyWindowID }

func (c policyWindowCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	n := 0
	for _, r := range cc.Regions {
		n++
		checkStep(rec, policyWindowID, n, "region "+r.ID+": the HelmRelease "+policyWindowNamespace+"/"+policyWindowRelease+" requests sovereignConsume "+policyWindowConsume+", no value closes the window, and only Flux controllers own its spec", func(ev Evidence) error {
			return c.release(ctx, r, ev)
		})
		n++
		checkStep(rec, policyWindowID, n, "region "+r.ID+": the engine carries enforce for every policy whose default is enforce", func(ev Evidence) error {
			return c.engine(ctx, r, ev)
		})
	}
	checkStep(rec, policyWindowID, n+1, "R6 (GET /compliance/policies) shows enforce for every policy whose default is enforce, in every region of the run", func(ev Evidence) error {
		return shownEnforced(ctx, cc, base, ev)
	})
	return nil
}

// release judges the HelmRelease of one region.
func (c policyWindowCheck) release(ctx context.Context, r kube.Region, ev Evidence) error {
	ev["region"] = r.ID
	out, err := c.kubectl(r, ctx, nil, "get", hrResource, policyWindowRelease, "-n", policyWindowNamespace, "-o", "json", "--show-managed-fields", "--ignore-not-found")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) == "" {
		return fmt.Errorf("region %s has no HelmRelease %s/%s", r.ID, policyWindowNamespace, policyWindowRelease)
	}
	var hr kube.Object
	if err := json.Unmarshal(out, &hr); err != nil {
		return err
	}
	var faults, owners []string
	consume := hr.Str("spec", "values", "compliancePolicies", "sovereignConsume")
	if consume != policyWindowConsume {
		faults = append(faults, fmt.Sprintf("spec.values.compliancePolicies.sovereignConsume is %q, want %q", consume, policyWindowConsume))
	}
	if f := windowValue("spec.values", hr.Get("spec", "values")); f != "" {
		faults = append(faults, f)
	}
	documents, docFaults, err := c.documents(ctx, r, hr)
	if err != nil {
		return err
	}
	faults = append(faults, docFaults...)
	fields := hr.Objects("metadata", "managedFields")
	if len(fields) == 0 {
		faults = append(faults, "nothing was measured: kubectl showed no field manager")
	}
	for _, f := range fields {
		if m := f.Str("manager"); f.Get("fieldsV1", "f:spec") != nil && !slices.Contains(policyWindowFlux, m) {
			owners = append(owners, m+" ("+f.Str("operation")+")")
		}
	}
	if len(owners) > 0 {
		faults = append(faults, "managers other than Flux own fields of the spec: "+strings.Join(owners, ", "))
	}
	ev["sovereign_consume"], ev["values_documents"], ev["field_managers"], ev["spec_owners_not_flux"] = consume, documents, len(fields), owners
	if len(faults) > 0 {
		return fmt.Errorf("region %s: %s", r.ID, strings.Join(faults, "; "))
	}
	return nil
}

// documents judges the values documents that the release merges through
// spec.valuesFrom; it returns those it read. A ConfigMap that does not exist
// sets nothing. A ConfigMap that exists without the key is a fault: Flux fails
// the release on a missing valuesKey even when the reference is optional. A
// source this check does not read (not a ConfigMap, or merged at a targetPath)
// is a fault, never a pass.
func (c policyWindowCheck) documents(ctx context.Context, r kube.Region, hr kube.Object) ([]string, []string, error) {
	var read, faults []string
	for _, from := range hr.Objects("spec", "valuesFrom") {
		name, key := from.Str("name"), cmp.Or(from.Str("valuesKey"), "values.yaml")
		source := from.Str("kind") + " " + policyWindowNamespace + "/" + name + " " + key
		if from.Str("kind") != "ConfigMap" || from.Str("targetPath") != "" {
			faults = append(faults, "the release merges "+source+", which this check does not read")
			continue
		}
		out, err := c.kubectl(r, ctx, nil, "get", "configmap", name, "-n", policyWindowNamespace, "-o", "json", "--ignore-not-found")
		var cm kube.Object
		if err == nil && strings.TrimSpace(string(out)) != "" {
			err = json.Unmarshal(out, &cm)
		}
		if err != nil {
			return nil, nil, err
		}
		doc, found := cm.Get("data", key).(string)
		switch {
		case cm == nil: // an optional ConfigMap that does not exist
		case !found:
			faults = append(faults, source+" is missing: the ConfigMap has no key "+key+", and Flux fails the release on a missing valuesKey even when the reference is optional")
		case strings.TrimSpace(doc) != "":
			read = append(read, source)
			values, err := bornLocalYAML([]byte(doc))
			if err != nil {
				faults = append(faults, source+" cannot be read: "+err.Error())
			} else if f := windowValue(source, values); f != "" {
				faults = append(faults, f)
			}
		}
	}
	return read, faults, nil
}

// windowValue names a values source that sets compliancePolicies.bootstrapMode
// to anything but true ("" when it leaves it unset or sets true). The chart's
// helper holds the window open only while `and bootstrapMode (ne
// sovereignConsume "local")` is true. A template takes false, 0 and "" as
// false, and Helm deletes a key that a user value sets to null, so the chart's
// default true is gone. Each of the four closes the window by a value, not by
// the hand-over variable. The scalars of a document are YAML text.
func windowValue(source string, values any) string {
	m, _ := values.(map[string]any)
	cp, _ := m["compliancePolicies"].(map[string]any)
	mode, set := cp["bootstrapMode"]
	if text, _ := mode.(string); !set || mode == true || strings.EqualFold(text, "true") {
		return ""
	}
	return fmt.Sprintf("%s sets compliancePolicies.bootstrapMode to %v: a value closes the window, not the hand-over variable", source, mode)
}

// engine judges the engine's policy objects of one region.
func (c policyWindowCheck) engine(ctx context.Context, r kube.Region, ev Evidence) error {
	ev["region"] = r.ID
	read := complianceModeCheck(c)
	validating, servedValidating, err := read.policyObjects(ctx, r, validatingPolicies, false)
	if err != nil {
		return err
	}
	legacy, servedLegacy, err := read.policyObjects(ctx, r, legacyPolicies, false)
	if err != nil {
		return err
	}
	if !servedValidating && !servedLegacy {
		return errors.New("region " + r.ID + " serves neither " + validatingPolicies + " nor " + legacyPolicies)
	}
	var faults []string
	for _, name := range policyWindowEnforced {
		o, found := validating[name]
		if !found {
			o, found = legacy[name]
		}
		switch {
		case !found:
			faults = append(faults, "holds no policy object "+name)
		case engineMode(o) != modeEnforce:
			faults = append(faults, name+" carries "+engineMode(o))
		}
	}
	ev["policies"], ev["faults"] = len(policyWindowEnforced), faults
	if len(faults) > 0 {
		return fmt.Errorf("region %s: %s", r.ID, strings.Join(faults, "; "))
	}
	return nil
}

// windowPolicy is a policy of R6 with its rows by region.
type windowPolicy struct {
	Name    string `json:"name"`
	Regions []struct {
		Region, State, ModeReason string
		Mode                      *string
	} `json:"regions"`
}

// shownEnforced judges the rows of R6 for the policies of policyWindowEnforced.
func shownEnforced(ctx context.Context, cc *CheckContext, base string, ev Evidence) error {
	var body struct {
		Items []windowPolicy `json:"items"`
	}
	if _, err := cc.API.Get(ctx, base+"/policies", &body); err != nil {
		return err
	}
	var faults []string
	for _, name := range policyWindowEnforced {
		i := slices.IndexFunc(body.Items, func(p windowPolicy) bool { return p.Name == name })
		if i < 0 {
			faults = append(faults, "R6 does not list "+name)
			continue
		}
		var clusters []string
		for _, row := range body.Items[i].Regions {
			clusters = append(clusters, row.Region)
			switch {
			case row.Mode == nil:
				faults = append(faults, fmt.Sprintf("R6 shows no mode of %s in region %s: %s", name, row.Region, row.ModeReason))
			case *row.Mode != modeEnforce:
				faults = append(faults, fmt.Sprintf("R6 shows %s in region %s as %s (%s)", name, row.Region, *row.Mode, row.State))
			}
		}
		if left := regionsNamed(cc.Regions, clusters); len(left) > 0 || len(clusters) != len(cc.Regions) {
			faults = append(faults, fmt.Sprintf("R6 lists %s in the regions %v for the run's %d, leaving out %v", name, clusters, len(cc.Regions), left))
		}
	}
	ev["policies"], ev["faults"] = len(policyWindowEnforced), faults
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}
