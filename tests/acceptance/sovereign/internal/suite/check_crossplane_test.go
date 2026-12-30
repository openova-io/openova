package suite

import (
	"strings"
	"testing"
)

// fakeCrossplaneWorkspace is a fixture Workspace of the namespaced kind.
// config is the kind/name of its spec.providerConfigRef; "" leaves it out.
func fakeCrossplaneWorkspace(namespace, name, config string, conds ...string) obj {
	spec := obj{}
	if kind, ref, ok := strings.Cut(config, "/"); ok {
		spec["providerConfigRef"] = obj{"kind": kind, "name": ref}
	}
	return obj{"kind": "Workspace", "metadata": obj{"namespace": namespace, "name": name},
		"spec": spec, "status": obj{"conditions": kubeConditions(conds...)}}
}

// fakeCrossplaneConfig is a fixture ClusterProviderConfig.
func fakeCrossplaneConfig(name string) obj {
	return obj{"kind": crossplaneConfigKind, "metadata": obj{"name": name}}
}

// fakeCrossplanePackage is a fixture provider or function with its package reference.
func fakeCrossplanePackage(name, pkg string) obj {
	return obj{"metadata": obj{"name": name}, "spec": obj{"package": pkg},
		"status": obj{"conditions": kubeConditions("Installed", "True", "Healthy", "True")}}
}

// The primary region is region a, the first of the run; region b is a
// follower. A follower holds no Workspace: the healthy scenario answers its
// Workspace list empty and leaves its ClusterProviderConfig question
// unanswered, so a check that asked it would fail.
func init() {
	ok := []string{"Synced", "True", "Ready", "True"}
	cloud := crossplaneConfigKind + "/" + crossplaneConfigName
	canary := func(config string, conds ...string) obj {
		return fakeCrossplaneWorkspace(crossplaneCanaryNS, crossplaneCanaryName, config, conds...)
	}
	configs := kubeList(fakeCrossplaneConfig(crossplaneConfigName))
	workspaces := kubeList(
		canary(cloud, ok...),
		fakeCrossplaneWorkspace(crossplaneCanaryNS, "sovereign-base", cloud, ok...),
		fakeCrossplaneWorkspace(crossplaneCanaryNS, "nodes-a", cloud, "Synced", "False", "Ready", "False")) // a unit: not judged
	providers := kubeList(fakeCrossplanePackage("provider-opentofu", "xpkg.upbound.io/upbound/provider-opentofu:v1.1.3"))
	functions := kubeList(fakeCrossplanePackage("function-patch-and-transform", "harbor.example/crossplane/function-patch-and-transform:v0.8.2"))
	// The OpenTofu CLI configuration of a Sovereign before its cutover: the origin.
	cli, status := kubeList(fakeCLIConfig(fakeTofurc(crossplaneTofuOrigin))), kubeList(fakeCutoverStatus("false"))
	good := map[string]string{
		"a " + crossplaneConfigResource: configs, "a " + crossplaneWorkspaceResource: workspaces,
		"b " + crossplaneWorkspaceResource: kubeList(),
		"* " + crossplaneProviderResource:  providers, "* " + crossplaneFunctionResource: functions,
		"a configmaps " + crossplaneCLINamespace: cli, "a configmaps catalyst": status,
	}
	with := func(question, answer string) map[string]string {
		out := map[string]string{question: answer}
		for k, v := range good {
			if _, set := out[k]; !set {
				out[k] = v
			}
		}
		return out
	}
	without := func(question string) map[string]string {
		out := map[string]string{}
		for k, v := range good {
			if k != question {
				out[k] = v
			}
		}
		return out
	}
	workspacesA := func(list ...obj) map[string]string { return with("a "+crossplaneWorkspaceResource, kubeList(list...)) }
	fakeAnswers["crossplane-healthy"] = good
	fakeAnswers["crossplane-canary-not-synced"] = workspacesA(canary(cloud, "Synced", "False", "Ready", "True"))
	fakeAnswers["crossplane-canary-not-ready"] = workspacesA(canary(cloud, "Synced", "True", "Ready", "False"))
	fakeAnswers["crossplane-canary-no-conditions"] = workspacesA(canary(cloud))
	fakeAnswers["crossplane-canary-names-default"] = workspacesA(canary("ProviderConfig/default", ok...))
	fakeAnswers["crossplane-canary-names-nothing"] = workspacesA(canary("", ok...))
	fakeAnswers["crossplane-unit-names-default"] = workspacesA(canary(cloud, ok...),
		fakeCrossplaneWorkspace("org-a", "bucket-1", "ProviderConfig/default", ok...))
	// A Workspace of the canary's name in another namespace is not the canary.
	fakeAnswers["crossplane-canary-elsewhere"] = workspacesA(fakeCrossplaneWorkspace("default", crossplaneCanaryName, cloud, ok...))
	fakeAnswers["crossplane-no-workspace"] = workspacesA()
	fakeAnswers["crossplane-no-config"] = with("a "+crossplaneConfigResource, kubeList())
	fakeAnswers["crossplane-other-config"] = with("a "+crossplaneConfigResource, kubeList(fakeCrossplaneConfig("default")))
	fakeAnswers["crossplane-configs-unread"] = without("a " + crossplaneConfigResource)
	fakeAnswers["crossplane-workspaces-unread"] = without("a " + crossplaneWorkspaceResource)
	fakeAnswers["crossplane-packages-unread"] = map[string]string{
		"a " + crossplaneConfigResource: configs, "a " + crossplaneWorkspaceResource: workspaces,
		"b " + crossplaneWorkspaceResource:       kubeList(),
		"a configmaps " + crossplaneCLINamespace: cli, "a configmaps catalyst": status,
	}
	// The follower region of the run of 15 November 2026: no Workspace kind is
	// served (provider-opentofu is the primary region's).
	fakeAnswers["crossplane-follower-kind-not-served"] = with("b "+crossplaneWorkspaceResource, fakeNotServed)
	// A Workspace in a follower acts on the cloud a second time.
	fakeAnswers["crossplane-follower-holds-workspace"] = with("b "+crossplaneWorkspaceResource, kubeList(canary(cloud, ok...)))
	// A follower whose Workspaces cannot be read is not measured.
	fakeAnswers["crossplane-follower-workspaces-unread"] = without("b " + crossplaneWorkspaceResource)
	// SOV-343: the OpenTofu CLI configuration, after and before the cutover.
	local := "registry." + fakeCLIFQDN + crossplaneTofuLocalPath
	vars := kubeList(obj{"metadata": kubeMeta("flux-system", "sovereign-variables"), "data": obj{"SOVEREIGN_FQDN": fakeCLIFQDN}})
	// A chain that stands before its end: the step upstream-flip reads result, cutoverComplete false.
	flip := func(result, tofurc string) map[string]string {
		m := with("a configmaps "+crossplaneCLINamespace, kubeList(fakeCLIConfig(tofurc)))
		m["a configmaps catalyst"] = kubeList(obj{"metadata": kubeMeta("catalyst", "self-sovereign-cutover-status"),
			"data": obj{"cutoverComplete": "false", "step.upstream-flip.result": result}})
		m["a configmaps flux-system"] = vars
		return m
	}
	fakeAnswers["crossplane-cli-local-flipped"] = flip("success", fakeTofurc(local))
	fakeAnswers["crossplane-cli-origin-flipped"] = flip("success", fakeTofurc(crossplaneTofuOrigin))
	fakeAnswers["crossplane-cli-local-flip-failed"] = flip("failed", fakeTofurc(local))
	fakeAnswers["crossplane-cli-origin-flip-running"] = flip("running", fakeTofurc(crossplaneTofuOrigin))
	cutover := func(complete string, tofurc ...string) map[string]string {
		configs := []obj{}
		for _, t := range tofurc {
			configs = append(configs, fakeCLIConfig(t))
		}
		m := with("a configmaps "+crossplaneCLINamespace, kubeList(configs...))
		m["a configmaps catalyst"] = kubeList(fakeCutoverStatus(complete))
		m["a configmaps flux-system"] = vars
		return m
	}
	fakeAnswers["crossplane-cli-local-after"] = cutover("true", fakeTofurc(local))
	fakeAnswers["crossplane-cli-harbor-alias-after"] = cutover("true", fakeTofurc("harbor."+fakeCLIFQDN+crossplaneTofuLocalPath))
	fakeAnswers["crossplane-cli-origin-after"] = cutover("true", fakeTofurc(crossplaneTofuOrigin))
	fakeAnswers["crossplane-cli-other-sovereign-after"] = cutover("true", fakeTofurc("registry.other.example"+crossplaneTofuLocalPath))
	fakeAnswers["crossplane-cli-origin-before"] = cutover("false", fakeTofurc(crossplaneTofuOrigin))
	fakeAnswers["crossplane-cli-local-before"] = cutover("false", fakeTofurc(local))
	fakeAnswers["crossplane-cli-direct-before"] = cutover("false", fakeTofurc(crossplaneTofuOrigin, "direct {}"))
	fakeAnswers["crossplane-cli-direct-after"] = cutover("true", fakeTofurc(local, "direct {", "  exclude = [\"registry.opentofu.org/example/*\"]", "}"))
	fakeAnswers["crossplane-cli-network-mirror-after"] = cutover("true", fakeTofurc(local, "network_mirror {", "  url = \"https://mirror.example/\"", "}"))
	fakeAnswers["crossplane-cli-missing"] = cutover("false")
	fakeAnswers["crossplane-cli-empty-key"] = cutover("true", "")
	fakeAnswers["crossplane-cli-no-mirror"] = cutover("false", "provider_installation {\n}\n")
	// A configuration that cannot be read is not judged absent.
	fakeAnswers["crossplane-cli-unread"] = map[string]string{
		"a " + crossplaneConfigResource: configs, "a " + crossplaneWorkspaceResource: workspaces, "b " + crossplaneWorkspaceResource: kubeList(),
		"a configmaps catalyst": status,
	}
}

// fakeCLIFQDN is the Sovereign of the CLI configuration scenarios.
const fakeCLIFQDN = "sov.example.test"

// fakeCLIConfig is the ConfigMap crossplane-system/opentofu-cli-config with the
// CLI configuration text.
func fakeCLIConfig(text string) obj {
	return obj{"metadata": kubeMeta(crossplaneCLINamespace, crossplaneCLIConfigMap), "data": obj{crossplaneCLIKey: text}}
}

// fakeCutoverStatus is the ConfigMap catalyst/self-sovereign-cutover-status.
func fakeCutoverStatus(complete string) obj {
	return obj{"metadata": kubeMeta("catalyst", "self-sovereign-cutover-status"), "data": obj{"cutoverComplete": complete}}
}

// fakeTofurc is the CLI configuration the kit renders (SOV-342), with its OCI
// mirror at prefix and more lines inside provider_installation.
func fakeTofurc(prefix string, more ...string) string {
	lines := []string{"# the provider pod's CLI configuration", "provider_installation {", "  oci_mirror {",
		"    repository_template = \"" + prefix + "${namespace}/${type}\"", "    include             = [\"registry.opentofu.org/*/*\"]", "  }"}
	lines = append(append(lines, more...), "}", "", "oci_default_credentials {",
		"  docker_style_config_files = [\"/etc/opentofu/oci/config.json\"]", "}")
	return strings.Join(lines, "\n") + "\n"
}

// crossplaneCLIVerdicts runs CLD-G06 on each scenario: "" wants PASS, any
// other text a FAIL of the primary region's step whose reason holds it.
func crossplaneCLIVerdicts(t *testing.T, cases map[string]string) {
	t.Helper()
	for scenario, want := range cases {
		r := runCheck(t, scenario, crossplaneCheck{}, &CheckContext{})
		got := r.run.Checks[0]
		switch {
		case want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS, got %+v", scenario, got)
		case want != "" && (got.Status != Fail || !strings.Contains(got.Reason, want) || r.run.Steps[0].Status != Fail):
			t.Errorf("%s: want the primary step to FAIL with %q, got %+v", scenario, want, got)
		}
	}
}

// After the cutover the configuration names the Sovereign's registry and no
// other; the origin, or another Sovereign's registry, is a finding.
func TestCrossplaneCLIConfigLocalAfterCutover(t *testing.T) {
	crossplaneCLIVerdicts(t, map[string]string{
		"crossplane-cli-local-after":           "",
		"crossplane-cli-harbor-alias-after":    "",
		"crossplane-cli-origin-after":          "names the mirror " + crossplaneTofuOrigin + "${namespace}/${type}; with cutoverComplete=true it may name only registry." + fakeCLIFQDN,
		"crossplane-cli-other-sovereign-after": "names the mirror registry.other.example" + crossplaneTofuLocalPath,
	})
	r := runCheck(t, "crossplane-cli-local-after", crossplaneCheck{}, &CheckContext{})
	if ev := r.run.Steps[0].Evidence; ev["cutover_complete"] != true || len(ev["tofu_mirrors"].([]string)) != 1 {
		t.Errorf("the step does not record the cutover state and the mirror: %+v", ev)
	}
}

// Before the cutover the configuration names the origin; the Sovereign's own
// registry then is a finding (it holds the packages only after step 03).
func TestCrossplaneCLIConfigOriginBeforeCutover(t *testing.T) {
	crossplaneCLIVerdicts(t, map[string]string{
		"crossplane-cli-origin-before": "",
		"crossplane-healthy":           "",
		"crossplane-cli-local-before":  "names the mirror registry." + fakeCLIFQDN + crossplaneTofuLocalPath + "${namespace}/${type}; with cutoverComplete=false it may name only " + crossplaneTofuOrigin,
	})
}

// Once the step upstream-flip has succeeded the Sovereign's own registry is
// asked for, also while the chain stands before its end; the origin is then a
// finding. A flip that failed, or runs, asks for the origin as before.
func TestCrossplaneCLIConfigLocalOnceTheFlipSucceeded(t *testing.T) {
	crossplaneCLIVerdicts(t, map[string]string{
		"crossplane-cli-local-flipped": "",
		"crossplane-cli-origin-flipped": "names the mirror " + crossplaneTofuOrigin +
			"${namespace}/${type}; with step.upstream-flip.result=success it may name only registry." + fakeCLIFQDN,
		"crossplane-cli-local-flip-failed":   "with cutoverComplete=false it may name only " + crossplaneTofuOrigin,
		"crossplane-cli-origin-flip-running": "",
	})
	r := runCheck(t, "crossplane-cli-local-flipped", crossplaneCheck{}, &CheckContext{})
	if ev := r.run.Steps[0].Evidence; ev["cutover_complete"] != false || ev["upstream_flipped"] != true {
		t.Errorf("the step does not record what it judged by: %+v", ev)
	}
}

// A direct method, or any method that is not an OCI mirror, is a finding
// before and after the cutover.
func TestCrossplaneCLIConfigDirectIsAFinding(t *testing.T) {
	crossplaneCLIVerdicts(t, map[string]string{
		"crossplane-cli-direct-before":        "names the installation method direct",
		"crossplane-cli-direct-after":         "names the installation method direct",
		"crossplane-cli-network-mirror-after": "names the installation method network_mirror",
	})
}

// An absent configuration, an empty one or one without an OCI mirror is a
// finding; one that cannot be read is reported as unread, not as absent.
func TestCrossplaneCLIConfigMissingIsAFinding(t *testing.T) {
	crossplaneCLIVerdicts(t, map[string]string{
		"crossplane-cli-missing":   "the OpenTofu CLI configuration crossplane-system/opentofu-cli-config (key .tofurc) is absent",
		"crossplane-cli-empty-key": "(key .tofurc) is absent",
		"crossplane-cli-no-mirror": "names no OCI mirror",
		"crossplane-cli-unread":    "the OpenTofu CLI configuration crossplane-system/opentofu-cli-config cannot be read",
	})
}

func TestCrossplaneCheck(t *testing.T) {
	if _, ok := registry[crossplaneID]; !ok || crossplaneID != "CLD-G06" {
		t.Fatalf("check %s is not registered", crossplaneID)
	}
	// The fixtures answer by these constants, so their values are held here by the literal names.
	if crossplaneWorkspaceResource != "workspaces.opentofu.m.upbound.io" || crossplaneConfigResource != "clusterproviderconfigs.opentofu.m.upbound.io" {
		t.Fatalf("the check reads %s and %s, not the namespaced Workspace kind and ClusterProviderConfig", crossplaneWorkspaceResource, crossplaneConfigResource)
	}
	canary := crossplaneCanaryNS + "/" + crossplaneCanaryName
	for scenario, tc := range map[string]struct {
		want     string // "" is PASS
		failStep int    // the index of the one step that fails
	}{
		"crossplane-healthy":                    {"", 0},
		"crossplane-packages-unread":            {"", 0},
		"crossplane-follower-kind-not-served":   {"", 0},
		"crossplane-canary-not-synced":          {"the canary Workspace " + canary + " is Synced=False (Fixture)", 0},
		"crossplane-canary-not-ready":           {"the canary Workspace " + canary + " is Ready=False (Fixture)", 0},
		"crossplane-canary-no-conditions":       {"the canary Workspace " + canary + " has no Synced condition and has no Ready condition", 0},
		"crossplane-canary-names-default":       {"Workspace " + canary + " names ProviderConfig/default, not ClusterProviderConfig/cloud", 0},
		"crossplane-canary-names-nothing":       {"Workspace " + canary + " names /, not ClusterProviderConfig/cloud", 0},
		"crossplane-unit-names-default":         {"Workspace org-a/bucket-1 names ProviderConfig/default, not ClusterProviderConfig/cloud", 0},
		"crossplane-canary-elsewhere":           {"the canary Workspace " + canary + " does not exist: nothing was measured", 0},
		"crossplane-no-workspace":               {"the canary Workspace " + canary + " does not exist: nothing was measured", 0},
		"crossplane-no-config":                  {"ClusterProviderConfig cloud does not exist: no Workspace has its state back end", 0},
		"crossplane-other-config":               {"ClusterProviderConfig cloud does not exist", 0},
		"crossplane-configs-unread":             {"[region-a] kubectl get " + crossplaneConfigResource, 0},
		"crossplane-workspaces-unread":          {"[region-a] kubectl get " + crossplaneWorkspaceResource, 0},
		"crossplane-follower-holds-workspace":   {"follower region region-b holds 1 Workspaces (" + canary + "): the Workspaces are the primary region's alone", 1},
		"crossplane-follower-workspaces-unread": {"[region-b] kubectl get " + crossplaneWorkspaceResource, 1},
	} {
		r := runCheck(t, scenario, crossplaneCheck{}, &CheckContext{})
		got := r.run.Checks[0]
		switch {
		case tc.want == "" && got.Status != Pass:
			t.Errorf("%s: want PASS, got %+v", scenario, got)
		case tc.want != "" && (got.Status != Fail || !strings.Contains(got.Reason, tc.want)):
			t.Errorf("%s: want FAIL with %q, got %+v", scenario, tc.want, got)
		}
		if len(r.run.Steps) != 2 {
			t.Errorf("%s: want one step per region, got %d steps", scenario, len(r.run.Steps))
			continue
		}
		if tc.want != "" {
			if failed := failedSteps(r); len(failed) != 1 || r.run.Steps[tc.failStep].Status != Fail {
				t.Errorf("%s: want only step %d to fail, got %v", scenario, tc.failStep, failed)
			}
		}
	}
	// The evidence: the ClusterProviderConfig and the canary were found, every
	// Workspace is named (the unit that is not Ready is not judged), and the
	// package references are recorded, not judged.
	r := runCheck(t, "crossplane-healthy", crossplaneCheck{}, &CheckContext{})
	ev := r.run.Steps[0].Evidence
	names, _ := ev["workspace_names"].([]string)
	packages, _ := ev["packages"].(map[string]string)
	if ev["provider_config"] != true || ev["canary"] != true || ev["workspaces"] != 3 || len(names) != 3 || names[0] != "catalyst-infra/nodes-a" {
		t.Errorf("the step does not hold the Workspace evidence: %+v", ev)
	}
	if len(packages) != 2 || packages["provider/provider-opentofu"] != "xpkg.upbound.io/upbound/provider-opentofu:v1.1.3" ||
		packages["function/function-patch-and-transform"] != "harbor.example/crossplane/function-patch-and-transform:v0.8.2" {
		t.Errorf("the step does not hold the package references: %+v", ev["packages"])
	}
	if _, unread := ev["packages_unread"]; unread {
		t.Errorf("a healthy run records unread packages: %+v", ev)
	}
	// The follower's step records its Workspace count and its packages.
	if fev := r.run.Steps[1].Evidence; fev["workspaces"] != 0 || len(fev["packages"].(map[string]string)) != 2 {
		t.Errorf("the follower step does not hold its evidence: %+v", fev)
	}
	// Packages that cannot be read are recorded, and the step still passes.
	r = runCheck(t, "crossplane-packages-unread", crossplaneCheck{}, &CheckContext{})
	if unread, _ := r.run.Steps[1].Evidence["packages_unread"].([]string); len(unread) != 2 {
		t.Errorf("want the two unread package lists in the evidence, got %+v", r.run.Steps[1].Evidence)
	}
	// A follower that does not serve the Workspace kind says so.
	r = runCheck(t, "crossplane-follower-kind-not-served", crossplaneCheck{}, &CheckContext{})
	if served, set := r.run.Steps[1].Evidence["workspaces_served"]; !set || served != false {
		t.Errorf("want workspaces_served=false for a follower that does not serve the kind, got %+v", r.run.Steps[1].Evidence)
	}
	// The steps are numbered per region.
	if r.run.Steps[0].ID != "CLD-G06.1" || r.run.Steps[1].ID != "CLD-G06.2" {
		t.Errorf("want the steps CLD-G06.1 and CLD-G06.2, got %s and %s", r.run.Steps[0].ID, r.run.Steps[1].ID)
	}
}
