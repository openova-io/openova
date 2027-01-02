package suite

import (
	"strings"
	"testing"
)

// The questions of check SOV-G04, by argument line.
const (
	ownGetStatus = "-n catalyst get configmap self-sovereign-cutover-status -o json"
	ownGetWS     = "-n catalyst-infra get " + stateWorkspaces + " sovereign-base -o json"
	ownGetFacts  = "-n catalyst-infra get configmap infrastructure-facts -o json"
	ownGetInputs = "-n catalyst-infra get configmap sovereign-base-inputs -o json"
	ownGetES     = "-n catalyst-infra get externalsecrets.external-secrets.io sovereign-base-secret-inputs -o json"
	ownGetKit    = "-n flux-system get configmap sovereign-variables -o json"
)

// ownTwoClouds is healthyOwnership of a Sovereign whose third region is on a
// second cloud; override changes its status.
func ownTwoClouds(override ...string) canaryFake {
	return healthyOwnership().
		with(ownGetWatch, ownWatch("first", ownWatched("first", "cloud-one"), "r2", ownWatched("r2", "cloud-two"))).
		with(ownGetKit, ownConfigMap("SOVEREIGN_REGIONS_JSON", `[{"cloudRegion":"a","provider":"cloud-one"},{"cloudRegion":"b","provider":"cloud-one"},{"cloudRegion":"c","provider":"cloud-two"}]`)).
		with(ownGetStatus, ownStatus(append([]string{"pivot.cloudGroups", `[{"group":"r2","provider":"cloud-two","units":[]}]`,
			"pivot.cloud.r2.stateSerial", "7", "pivot.cloud.r2.planSerial", "7"}, override...)...))
}

func ownStatus(override ...string) string {
	data := obj{"step.ownership-pivot.result": "succeeded"}
	for _, s := range ownershipSubSteps {
		data["pivot."+s] = "done"
	}
	for i := 0; i+1 < len(override); i += 2 {
		data[override[i]] = override[i+1]
	}
	return canaryJSON(obj{"kind": "ConfigMap", "data": data})
}

func ownWorkspace(policies []any, config string, conds ...string) string {
	return ownWorkspaceOf(policies, "ClusterProviderConfig", config, conds...)
}

func ownWorkspaceOf(policies []any, kind, config string, conds ...string) string {
	return canaryJSON(obj{"kind": "Workspace", "metadata": obj{"namespace": "catalyst-infra", "name": "sovereign-base"},
		"spec":   obj{"managementPolicies": policies, "providerConfigRef": obj{"kind": kind, "name": config}},
		"status": obj{"conditions": kubeConditions(conds...)}})
}

func ownConfigMap(key, value string) string {
	return canaryJSON(obj{"kind": "ConfigMap", "data": obj{key: value}})
}

func healthyOwnership() canaryFake {
	ok := []string{"Synced", "True", "Ready", "True"}
	return canaryFake{
		ownGetStatus: ownStatus(),
		ownGetWatch:  ownWatch("first", ownWatched("first", "cloud-one")),
		ownGetWS:     ownWorkspace([]any{"Observe"}, "cloud", ok...),
		ownGetKit:    ownConfigMap("SOVEREIGN_REGIONS_JSON", `["a","b"]`),
		ownGetFacts:  ownConfigMap("facts.auto.tfvars.json", `{"region":"me-east-1"}`),
		ownGetInputs: ownConfigMap("inputs.auto.tfvars.json", `{"sovereign_fqdn":"sov.example.test"}`),
		ownGetES:     canaryJSON(obj{"kind": "ExternalSecret", "status": obj{"conditions": kubeConditions("Ready", "True")}}),
	}
}

func TestOwnershipCheck(t *testing.T) {
	h := healthyOwnership()
	ok := []string{"Synced", "True", "Ready", "True"}
	for _, tc := range []struct {
		name string
		fake canaryFake
		want map[string]string // step => a part of its error; a step not named must PASS
	}{
		{"an owned base passes every step", h, nil},
		{"a base commit not done fails step 1", h.with(ownGetStatus, ownStatus("pivot.base-commit", "")),
			map[string]string{"SOV-G04.1": `pivot.base-commit=""`}},
		{"base inputs not done fails step 1", h.with(ownGetStatus, ownStatus("pivot.base-inputs", "running")),
			map[string]string{"SOV-G04.1": `pivot.base-inputs="running"`}},
		{"a status ConfigMap that cannot be read fails step 1", h.with(ownGetStatus, `ERROR configmaps "self-sovereign-cutover-status" not found`),
			map[string]string{"SOV-G04.1": "not found", "SOV-G04.4": "not found"}},
		{"a base Workspace that may change the cloud fails step 2", h.with(ownGetWS, ownWorkspace([]any{"*"}, "cloud", ok...)),
			map[string]string{"SOV-G04.2": "not [Observe]"}},
		{"a base Workspace with no policies fails step 2", h.with(ownGetWS, ownWorkspace(nil, "cloud", ok...)),
			map[string]string{"SOV-G04.2": "not [Observe]"}},
		{"a base Workspace of another provider config fails step 2", h.with(ownGetWS, ownWorkspace([]any{"Observe"}, "default", ok...)),
			map[string]string{"SOV-G04.2": `provider config ClusterProviderConfig "default"`}},
		{"a base Workspace of a namespaced provider config fails step 2", h.with(ownGetWS, ownWorkspaceOf([]any{"Observe"}, "ProviderConfig", "cloud", ok...)),
			map[string]string{"SOV-G04.2": `provider config ProviderConfig "cloud", not ClusterProviderConfig "cloud"`}},
		{"a base Workspace that is not Ready fails step 2", h.with(ownGetWS, ownWorkspace([]any{"Observe"}, "cloud", "Synced", "True", "Ready", "False")),
			map[string]string{"SOV-G04.2": "Ready=False"}},
		{"no base Workspace fails step 2", h.with(ownGetWS, `ERROR workspaces "sovereign-base" not found`),
			map[string]string{"SOV-G04.2": "not found"}},
		{"no facts ConfigMap fails step 3", h.with(ownGetFacts, `ERROR configmaps "infrastructure-facts" not found`),
			map[string]string{"SOV-G04.3": "ConfigMap infrastructure-facts: configmaps \"infrastructure-facts\" not found"}},
		{"inputs that are not a JSON object fail step 3", h.with(ownGetInputs, ownConfigMap("inputs.auto.tfvars.json", "")),
			map[string]string{"SOV-G04.3": "sovereign-base-inputs holds no JSON object"}},
		{"inputs that are a JSON array fail step 3", h.with(ownGetInputs, ownConfigMap("inputs.auto.tfvars.json", `[{"sovereign_fqdn":"sov.example.test"}]`)),
			map[string]string{"SOV-G04.3": "sovereign-base-inputs holds no JSON object"}},
		{"facts that are not JSON fail step 3", h.with(ownGetFacts, ownConfigMap("facts.auto.tfvars.json", `{"region":`)),
			map[string]string{"SOV-G04.3": "infrastructure-facts holds no JSON object"}},
		{"an ExternalSecret that is not Ready fails step 3", h.with(ownGetES, canaryJSON(obj{"kind": "ExternalSecret", "status": obj{"conditions": kubeConditions("Ready", "False")}})),
			map[string]string{"SOV-G04.3": `sovereign-base-secret-inputs is Ready="False"`}},
		{"no ExternalSecret fails step 3", h.with(ownGetES, `ERROR externalsecrets "sovereign-base-secret-inputs" not found`),
			map[string]string{"SOV-G04.3": "ExternalSecret sovereign-base-secret-inputs: "}},
		{"a second cloud taken over passes every step", ownTwoClouds(), nil},
		{"two regions of one named cloud pass every step", h.with(ownGetKit, ownConfigMap("SOVEREIGN_REGIONS_JSON", `[{"provider":"cloud-one"},{"provider":"cloud-one"}]`)), nil},
		{"a second cloud nobody recorded fails step 4", ownTwoClouds("pivot.cloudGroups", ""),
			map[string]string{"SOV-G04.4": "cloud group r2 (cloud-two) is not taken over"}},
		{"another group than the kit's fails step 4", ownTwoClouds("pivot.cloudGroups", `[{"group":"r1","provider":"cloud-two"}]`),
			map[string]string{"SOV-G04.4": "cloud group r2 (cloud-two) is not taken over"}},
		{"a second cloud that is not pushed fails step 4", ownTwoClouds("pivot.cloud.r2.stateSerial", "", "pivot.cloud.r2.planSerial", ""),
			map[string]string{"SOV-G04.4": `cloud group r2 (cloud-two): its state was pushed at serial ""`}},
		{"a second cloud planned on an older state fails step 4", ownTwoClouds("pivot.cloud.r2.planSerial", "6"),
			map[string]string{"SOV-G04.4": `pushed at serial "7" and planned on "6"`}},
		{"a recorded cloud the kit does not name fails step 4", ownTwoClouds().with(ownGetKit, ownConfigMap("SOVEREIGN_REGIONS_JSON", `["a","b"]`)),
			map[string]string{"SOV-G04.4": "records 1 further clouds and the kit names 0"}},
		{"a region without a provider fails step 4", ownTwoClouds().with(ownGetKit, ownConfigMap("SOVEREIGN_REGIONS_JSON", `[{"provider":"cloud-one"},{"cloudRegion":"c"}]`)),
			map[string]string{"SOV-G04.4": "names the provider of 1 of 2 regions", "SOV-G04.5": "names the provider of 1 of 2 regions"}},
		{"a second cloud that differs fails step 5", ownTwoClouds().with(ownGetWatch, ownWatch("first", ownWatched("first", "cloud-one"),
			"r2", ownWatched("r2", "cloud-two", "result", watchDifference, "changes", []any{obj{"address": "aws_vpc.this", "action": "update"}}))),
			map[string]string{"SOV-G04.5": "cloud group r2 (cloud-two): it differs from what the Sovereign declares: aws_vpc.this (update)"}},
		{"a record that is no list fails step 4", ownTwoClouds("pivot.cloudGroups", "{}"),
			map[string]string{"SOV-G04.4": "no list of cloud groups"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCheck(t, "ownership", ownershipCheck{kubectl: tc.fake.kubectl}, &CheckContext{})
			got := map[string]Step{}
			for _, s := range r.run.Steps {
				got[s.ID] = *s
			}
			if len(got) != 5 {
				t.Fatalf("%d steps, want 5: %+v", len(got), r.run.Steps)
			}
			for _, id := range []string{"SOV-G04.1", "SOV-G04.2", "SOV-G04.3", "SOV-G04.4", "SOV-G04.5"} {
				s := got[id]
				want, judged := tc.want[id]
				if !judged {
					if s.Status != Pass {
						t.Errorf("%s: %s (%s), want PASS", id, s.Status, s.Error)
					}
					continue
				}
				if s.Status != Fail || !strings.Contains(s.Error, want) {
					t.Errorf("%s: %s %q, want FAIL with %q", id, s.Status, s.Error, want)
				}
			}
			if pass := tc.want == nil; (r.run.Checks[0].Status == Pass) != pass {
				t.Errorf("check %s, want PASS %t", r.run.Checks[0].Status, pass)
			}
		})
	}
}
