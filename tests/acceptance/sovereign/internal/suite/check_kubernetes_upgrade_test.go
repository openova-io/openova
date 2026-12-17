package suite

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const kubernetesUpgradeTestVersion = "v1.35.10+k3s1"

// kubernetesUpgradeMaps is the ConfigMap list of flux-system of one region,
// with the variables document holding data; an empty value leaves a key out.
func kubernetesUpgradeMaps(data map[string]string) string {
	d := obj{"RELEASE_CHANNEL": "stable"}
	for k, v := range map[string]string{"K3S_VERSION": kubernetesUpgradeTestVersion, "SOVEREIGN_TIME_ZONE": "Asia/Muscat"} {
		d[k] = v
	}
	for k, v := range data {
		if v == "" {
			delete(d, k)
		} else {
			d[k] = v
		}
	}
	return kubeList(obj{"metadata": kubeMeta("flux-system", "sovereign-release"), "data": obj{"RELEASE_VERSION": "1.4.0"}},
		obj{"metadata": kubeMeta("flux-system", "sovereign-variables"), "data": d})
}

// kubernetesUpgradeDeployments is the Deployment list of kube-system with the
// controller asking for replicas and readyReplicas of them ready.
func kubernetesUpgradeDeployments(replicas, ready int) string {
	return kubeList(obj{"metadata": kubeMeta("kube-system", "coredns"), "spec": obj{"replicas": 2}, "status": obj{"readyReplicas": 2}},
		obj{"metadata": kubeMeta("kube-system", "system-upgrade-controller"), "spec": obj{"replicas": replicas}, "status": obj{"readyReplicas": ready}})
}

// kubernetesUpgradePlans is the Plan list of kube-system as the controller
// serves it once every node runs the version, changed by edit.
func kubernetesUpgradePlans(edit func(name string, spec, status obj)) string {
	return kubeList(kubernetesUpgradePlanItems(edit)...)
}

// kubernetesUpgradePlanItems are the Plans of kubernetesUpgradePlans: the
// control-plane nodes one at a time and cordoned, the other nodes after them
// (prepare) and drained.
func kubernetesUpgradePlanItems(edit func(name string, spec, status obj)) []obj {
	var items []obj
	for _, name := range []string{"k3s-server", "k3s-agent"} {
		spec := obj{"concurrency": 1, "version": kubernetesUpgradeTestVersion, "window": obj{
			"days":      []any{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"},
			"startTime": "23:00", "endTime": "00:30", "timeZone": "Asia/Muscat"}}
		if name == "k3s-server" {
			spec["cordon"] = true
			spec["nodeSelector"] = obj{"matchExpressions": []any{obj{"key": "node-role.kubernetes.io/control-plane", "operator": "In", "values": []any{"true"}}}}
		} else {
			spec["nodeSelector"] = obj{"matchExpressions": []any{obj{"key": "node-role.kubernetes.io/control-plane", "operator": "DoesNotExist"}}}
			spec["prepare"] = obj{"image": "rancher/k3s-upgrade", "args": []any{"prepare", "k3s-server"}}
			spec["drain"] = obj{"force": true, "skipWaitForDeleteTimeout": 60}
		}
		// A finished Plan by day: the window is closed, so the controller writes
		// Complete=False, reason Waiting (spike INF-030, Q5 and F2).
		status := obj{"latestVersion": "v1.35.10-k3s1", "conditions": []obj{{"type": "LatestResolved", "status": "True"}, {"type": "Validated", "status": "True"},
			{"type": "Complete", "status": "False", "reason": "Waiting", "message": "current time is not within configured window"}}}
		if edit != nil {
			edit(name, spec, status)
		}
		items = append(items, obj{"metadata": kubeMeta("kube-system", name), "spec": spec, "status": status})
	}
	return items
}

// kubernetesUpgradeNodes is the node list of one region, changed by edit:
// node-1 is the control plane, node-2 an agent.
func kubernetesUpgradeNodes(edit func(name string, node obj)) string {
	var items []obj
	for _, name := range []string{"node-1", "node-2"} {
		meta := kubeMeta("", name)
		meta["labels"] = obj{"kubernetes.io/hostname": name}
		if name == "node-1" {
			meta["labels"].(obj)["node-role.kubernetes.io/control-plane"] = "true"
		}
		node := obj{"metadata": meta, "status": obj{"nodeInfo": obj{"kubeletVersion": kubernetesUpgradeTestVersion},
			"conditions": kubeConditions("Ready", "True")}}
		if edit != nil {
			edit(name, node)
		}
		items = append(items, node)
	}
	return kubeList(items...)
}

func init() {
	scenario := func(change map[string]string) map[string]string {
		s := map[string]string{
			"* configmaps flux-system":              kubernetesUpgradeMaps(nil),
			"* deployments kube-system":             kubernetesUpgradeDeployments(1, 1),
			"* plans.upgrade.cattle.io kube-system": kubernetesUpgradePlans(nil),
			"* nodes":                               kubernetesUpgradeNodes(nil),
		}
		for k, v := range change {
			if v == "" {
				delete(s, k)
			} else {
				s[k] = v
			}
		}
		return s
	}
	vars := func(data map[string]string) map[string]string {
		return scenario(map[string]string{"b configmaps flux-system": kubernetesUpgradeMaps(data)})
	}
	plan := func(only string, edit func(spec, status obj)) map[string]string {
		return scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": kubernetesUpgradePlans(func(name string, spec, status obj) {
			if name == only {
				edit(spec, status)
			}
		})})
	}
	window := func(only, key string, value any) map[string]string {
		return plan(only, func(spec, _ obj) { spec["window"].(obj)[key] = value })
	}
	node := func(edit func(node obj)) map[string]string {
		return scenario(map[string]string{"b nodes": kubernetesUpgradeNodes(func(name string, n obj) {
			if name == "node-2" {
				edit(n)
			}
		})})
	}
	agents := func(n int) string {
		return kubernetesUpgradePlans(func(name string, spec, _ obj) {
			if name == "k3s-agent" {
				spec["concurrency"] = n
			}
		})
	}
	fakeAnswers["kubernetes-upgrade"] = scenario(nil)
	fakeAnswers["kubernetes-upgrade-no-document"] = scenario(map[string]string{"b configmaps flux-system": kubeList(obj{"metadata": kubeMeta("flux-system", "sovereign-release")})})
	fakeAnswers["kubernetes-upgrade-maps-unreachable"] = scenario(map[string]string{"* configmaps flux-system": "", "a configmaps flux-system": kubernetesUpgradeMaps(nil)})
	fakeAnswers["kubernetes-upgrade-no-version"] = vars(map[string]string{"K3S_VERSION": ""})
	fakeAnswers["kubernetes-upgrade-bad-version"] = vars(map[string]string{"K3S_VERSION": "v1.35.10"})
	fakeAnswers["kubernetes-upgrade-zero-agents"] = vars(map[string]string{"K3S_UPGRADE_CONCURRENCY": "0"})
	fakeAnswers["kubernetes-upgrade-word-agents"] = vars(map[string]string{"K3S_UPGRADE_CONCURRENCY": "two"})
	fakeAnswers["kubernetes-upgrade-huge-agents"] = vars(map[string]string{"K3S_UPGRADE_CONCURRENCY": "99999999999999999999"})
	fakeAnswers["kubernetes-upgrade-three-agents"] = scenario(map[string]string{
		"b configmaps flux-system":              kubernetesUpgradeMaps(map[string]string{"K3S_UPGRADE_CONCURRENCY": "3"}),
		"b plans.upgrade.cattle.io kube-system": agents(3)})
	fakeAnswers["kubernetes-upgrade-agents-differ"] = vars(map[string]string{"K3S_UPGRADE_CONCURRENCY": "3"})
	fakeAnswers["kubernetes-upgrade-zone-default"] = vars(map[string]string{"SOVEREIGN_TIME_ZONE": ""})
	fakeAnswers["kubernetes-upgrade-zone-default-utc"] = scenario(map[string]string{
		"b configmaps flux-system": kubernetesUpgradeMaps(map[string]string{"SOVEREIGN_TIME_ZONE": ""}),
		"b plans.upgrade.cattle.io kube-system": kubernetesUpgradePlans(func(_ string, spec, _ obj) {
			spec["window"].(obj)["timeZone"] = "UTC"
		})})
	fakeAnswers["kubernetes-upgrade-no-controller"] = scenario(map[string]string{"b deployments kube-system": kubeList(obj{"metadata": kubeMeta("kube-system", "coredns")})})
	fakeAnswers["kubernetes-upgrade-controller-not-ready"] = scenario(map[string]string{"b deployments kube-system": kubernetesUpgradeDeployments(1, 0)})
	fakeAnswers["kubernetes-upgrade-controller-scaled-down"] = scenario(map[string]string{"b deployments kube-system": kubernetesUpgradeDeployments(0, 0)})
	fakeAnswers["kubernetes-upgrade-deployments-unreachable"] = scenario(map[string]string{"* deployments kube-system": "", "a deployments kube-system": kubernetesUpgradeDeployments(1, 1)})
	fakeAnswers["kubernetes-upgrade-not-served"] = scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": fakeNotServed})
	fakeAnswers["kubernetes-upgrade-plans-unreachable"] = scenario(map[string]string{"* plans.upgrade.cattle.io kube-system": "", "a plans.upgrade.cattle.io kube-system": kubernetesUpgradePlans(nil)})
	fakeAnswers["kubernetes-upgrade-no-server-plan"] = scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": kubeList(kubernetesUpgradePlanItems(nil)[1])})
	fakeAnswers["kubernetes-upgrade-no-plans"] = scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": kubeList()})
	fakeAnswers["kubernetes-upgrade-no-plans-node-old"] = scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": kubeList(),
		"b nodes": kubernetesUpgradeNodes(func(name string, n obj) {
			if name == "node-2" {
				n["status"].(obj)["nodeInfo"] = obj{"kubeletVersion": "v1.34.2+k3s1"}
			}
		})})
	fakeAnswers["kubernetes-upgrade-no-plans-no-nodes"] = scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": kubeList(), "b nodes": kubeList()})
	fakeAnswers["kubernetes-upgrade-server-selects-all"] = plan("k3s-server", func(spec, _ obj) { delete(spec, "nodeSelector") })
	fakeAnswers["kubernetes-upgrade-agent-selects-servers"] = plan("k3s-agent", func(spec, _ obj) {
		spec["nodeSelector"] = obj{"matchExpressions": []any{obj{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists"}}}
	})
	fakeAnswers["kubernetes-upgrade-no-cordon"] = plan("k3s-server", func(spec, _ obj) { spec["cordon"] = false })
	fakeAnswers["kubernetes-upgrade-no-prepare"] = plan("k3s-agent", func(spec, _ obj) { delete(spec, "prepare") })
	fakeAnswers["kubernetes-upgrade-no-drain"] = plan("k3s-agent", func(spec, _ obj) { delete(spec, "drain") })
	fakeAnswers["kubernetes-upgrade-plan-version"] = plan("k3s-server", func(spec, _ obj) { spec["version"] = "v1.34.2+k3s1" })
	fakeAnswers["kubernetes-upgrade-plan-zone"] = window("k3s-agent", "timeZone", "UTC")
	fakeAnswers["kubernetes-upgrade-no-days"] = window("k3s-agent", "days", []any{})
	fakeAnswers["kubernetes-upgrade-bad-end"] = window("k3s-server", "endTime", "half past midnight")
	fakeAnswers["kubernetes-upgrade-no-start"] = window("k3s-server", "startTime", "")
	fakeAnswers["kubernetes-upgrade-server-concurrency"] = plan("k3s-server", func(spec, _ obj) { spec["concurrency"] = 2 })
	fakeAnswers["kubernetes-upgrade-not-validated"] = plan("k3s-agent", func(_, status obj) {
		status["conditions"] = []obj{{"type": "Validated", "status": "False", "reason": "Error", "message": "spec.window is invalid"}, {"type": "LatestResolved", "status": "True"}}
	})
	fakeAnswers["kubernetes-upgrade-not-resolved"] = plan("k3s-agent", func(_, status obj) { status["conditions"] = kubeConditions("Validated", "True") })
	fakeAnswers["kubernetes-upgrade-latest-other"] = plan("k3s-server", func(_, status obj) { status["latestVersion"] = "v1.34.2-k3s1" })
	fakeAnswers["kubernetes-upgrade-latest-plus"] = scenario(map[string]string{"b plans.upgrade.cattle.io kube-system": kubernetesUpgradePlans(func(_ string, _, status obj) {
		status["latestVersion"] = kubernetesUpgradeTestVersion
	})})
	fakeAnswers["kubernetes-upgrade-applying"] = plan("k3s-agent", func(_, status obj) { status["applying"] = []any{"node-2"} })
	fakeAnswers["kubernetes-upgrade-no-nodes"] = scenario(map[string]string{"b nodes": kubeList()})
	fakeAnswers["kubernetes-upgrade-nodes-unreachable"] = scenario(map[string]string{"* nodes": "", "a nodes": kubernetesUpgradeNodes(nil)})
	fakeAnswers["kubernetes-upgrade-node-not-ready"] = node(func(n obj) { n["status"].(obj)["conditions"] = kubeConditions("Ready", "Unknown") })
	fakeAnswers["kubernetes-upgrade-node-old"] = node(func(n obj) { n["status"].(obj)["nodeInfo"] = obj{"kubeletVersion": "v1.34.2+k3s1"} })
	fakeAnswers["kubernetes-upgrade-server-node-old"] = scenario(map[string]string{"b nodes": kubernetesUpgradeNodes(func(name string, n obj) {
		if name == "node-1" {
			n["status"].(obj)["nodeInfo"] = obj{"kubeletVersion": "v1.34.2+k3s1"}
		}
	})})
	fakeAnswers["kubernetes-upgrade-two-faults"] = scenario(map[string]string{
		"b deployments kube-system": kubernetesUpgradeDeployments(1, 0),
		"b nodes": kubernetesUpgradeNodes(func(name string, n obj) {
			if name == "node-2" {
				n["status"].(obj)["nodeInfo"] = obj{"kubeletVersion": "v1.34.2+k3s1"}
			}
		})})
	newer := "v1.35.11+k3s1"
	fakeAnswers["kubernetes-upgrade-differ"] = scenario(map[string]string{
		"b configmaps flux-system": kubernetesUpgradeMaps(map[string]string{"K3S_VERSION": newer}),
		"b plans.upgrade.cattle.io kube-system": kubernetesUpgradePlans(func(_ string, spec, status obj) {
			spec["version"], status["latestVersion"] = newer, "v1.35.11-k3s1"
		}),
		"b nodes": kubernetesUpgradeNodes(func(_ string, n obj) { n["status"].(obj)["nodeInfo"] = obj{"kubeletVersion": newer} })})
}

func TestKubernetesUpgradeCheck(t *testing.T) {
	if _, ok := registry[kubernetesUpgradeID]; !ok || kubernetesUpgradeID != "SOV-G11" {
		t.Fatalf("check %s is not registered", kubernetesUpgradeID)
	}
	const unread = "the Kubernetes version of the regions [region-b] was not read, so it is not compared"
	for name, c := range map[string]struct {
		scenario string
		want     []string // the errors of the failed steps, in order; none = PASS
	}{
		"finished by day: window closed, Complete False": {"kubernetes-upgrade", nil},
		"the document is absent":                         {"kubernetes-upgrade-no-document", []string{"region region-b has no ConfigMap flux-system/sovereign-variables", unread}},
		"the document cannot be read":                    {"kubernetes-upgrade-maps-unreachable", []string{`scenario kubernetes-upgrade-maps-unreachable cannot reach "b" for "configmaps"`, unread}},
		"no version is chosen":                           {"kubernetes-upgrade-no-version", []string{`region region-b: K3S_VERSION "" is no k3s release`, unread}},
		"the version is no k3s release":                  {"kubernetes-upgrade-bad-version", []string{`region region-b: K3S_VERSION "v1.35.10" is no k3s release`, unread}},
		"no agent at once":                               {"kubernetes-upgrade-zero-agents", []string{`region region-b: K3S_UPGRADE_CONCURRENCY "0" is no number of nodes`, unread}},
		"the agent count is no number":                   {"kubernetes-upgrade-word-agents", []string{`region region-b: K3S_UPGRADE_CONCURRENCY "two" is no number of nodes`, unread}},
		"the agent count is out of range":                {"kubernetes-upgrade-huge-agents", []string{`region region-b: K3S_UPGRADE_CONCURRENCY "99999999999999999999" is no number of nodes`, unread}},
		"three agents at once":                           {"kubernetes-upgrade-three-agents", nil},
		"the agent Plan ignores the setting":             {"kubernetes-upgrade-agents-differ", []string{"region region-b: Plan k3s-agent upgrades 1 nodes at once, want 3", unread}},
		"no zone set, the Plans use another": {"kubernetes-upgrade-zone-default", []string{
			`region region-b: Plan k3s-server opens its window in the time zone "Asia/Muscat", not in "UTC" (SOVEREIGN_TIME_ZONE); Plan k3s-agent opens its window in the time zone "Asia/Muscat", not in "UTC"`, unread}},
		"no zone set, the Plans use UTC":   {"kubernetes-upgrade-zone-default-utc", nil},
		"the controller is absent":         {"kubernetes-upgrade-no-controller", []string{"region region-b: no Deployment kube-system/system-upgrade-controller", unread}},
		"the controller is not ready":      {"kubernetes-upgrade-controller-not-ready", []string{"region region-b: 0 of 1 replicas of the controller are ready", unread}},
		"the controller is scaled to zero": {"kubernetes-upgrade-controller-scaled-down", []string{"region region-b: 0 of 1 replicas of the controller are ready", unread}},
		"the Deployments cannot be read":   {"kubernetes-upgrade-deployments-unreachable", []string{`scenario kubernetes-upgrade-deployments-unreachable cannot reach "b" for "deployments"`, unread}},
		"the cluster serves no Plan":       {"kubernetes-upgrade-not-served", []string{"region region-b: the cluster does not serve upgrade Plans (plans.upgrade.cattle.io)", unread}},
		"the Plans cannot be read":         {"kubernetes-upgrade-plans-unreachable", []string{`scenario kubernetes-upgrade-plans-unreachable cannot reach "b" for "plans.upgrade.cattle.io"`, unread}},
		"the server Plan is absent":        {"kubernetes-upgrade-no-server-plan", []string{"region region-b: no Plan kube-system/k3s-server", unread}},
		"no Plan while every node runs it": {"kubernetes-upgrade-no-plans", nil},
		"no Plan while a node runs another": {"kubernetes-upgrade-no-plans-node-old", []string{
			"region region-b: no Plan kube-system/k3s-server; no Plan kube-system/k3s-agent; the nodes [node-2 (v1.34.2+k3s1)] run another version", unread}},
		"no Plan and no node": {"kubernetes-upgrade-no-plans-no-nodes", []string{
			"region region-b: no Plan kube-system/k3s-server; no Plan kube-system/k3s-agent; the cluster lists no node", unread}},
		"the server Plan selects every node": {"kubernetes-upgrade-server-selects-all", []string{
			"region region-b: Plan k3s-server selects the nodes [], not [node-role.kubernetes.io/control-plane In [true]]", unread}},
		"the agent Plan selects the control plane": {"kubernetes-upgrade-agent-selects-servers", []string{
			"region region-b: Plan k3s-agent selects the nodes [node-role.kubernetes.io/control-plane Exists []], not [node-role.kubernetes.io/control-plane DoesNotExist []]", unread}},
		"the server Plan does not cordon":    {"kubernetes-upgrade-no-cordon", []string{"region region-b: Plan k3s-server does not cordon a node before it upgrades it", unread}},
		"the agent Plan does not wait":       {"kubernetes-upgrade-no-prepare", []string{"region region-b: Plan k3s-agent prepares with the arguments [], not [prepare k3s-server]", unread}},
		"the agent Plan does not drain":      {"kubernetes-upgrade-no-drain", []string{"region region-b: Plan k3s-agent does not drain a node before it upgrades it", unread}},
		"a Plan upgrades to another version": {"kubernetes-upgrade-plan-version", []string{`region region-b: Plan k3s-server upgrades to "v1.34.2+k3s1", not to K3S_VERSION "v1.35.10+k3s1"`, unread}},
		"a window is in another zone":        {"kubernetes-upgrade-plan-zone", []string{`region region-b: Plan k3s-agent opens its window in the time zone "UTC", not in "Asia/Muscat"`, unread}},
		"a window names no day":              {"kubernetes-upgrade-no-days", []string{"region region-b: Plan k3s-agent's window names no day, so it never opens", unread}},
		"a window ends at no time":           {"kubernetes-upgrade-bad-end", []string{`region region-b: Plan k3s-server's window "23:00" to "half past midnight" is no span of clock times`, unread}},
		"a window starts at no time":         {"kubernetes-upgrade-no-start", []string{`region region-b: Plan k3s-server's window "" to "00:30" is no span of clock times`, unread}},
		"two control-plane nodes at once":    {"kubernetes-upgrade-server-concurrency", []string{"region region-b: Plan k3s-server upgrades 2 nodes at once, want 1", unread}},
		"a Plan is not valid":                {"kubernetes-upgrade-not-validated", []string{`region region-b: Plan k3s-agent is not Validated (status "False", Error: spec.window is invalid)`, unread}},
		"a Plan never resolved the version":  {"kubernetes-upgrade-not-resolved", []string{`region region-b: Plan k3s-agent is not LatestResolved (status ""`, unread}},
		"a Plan resolved another version": {"kubernetes-upgrade-latest-other", []string{`region region-b: Plan k3s-server resolved the version "v1.34.2-k3s1", not "v1.35.10+k3s1"; ` +
			`Plan k3s-server has not finished: the nodes [node-1 (v1.35.10+k3s1)] it selects do not run its version "v1.34.2-k3s1"`, unread}},
		"the resolved version keeps its +": {"kubernetes-upgrade-latest-plus", nil},
		"a Plan still upgrades a node":     {"kubernetes-upgrade-applying", []string{"region region-b: Plan k3s-agent still upgrades the nodes [node-2]", unread}},
		"the cluster lists no node":        {"kubernetes-upgrade-no-nodes", []string{"region region-b: the cluster lists no node, so no version that runs is known", unread}},
		"the nodes cannot be read":         {"kubernetes-upgrade-nodes-unreachable", []string{`scenario kubernetes-upgrade-nodes-unreachable cannot reach "b" for "nodes"`, unread}},
		"a node is not ready":              {"kubernetes-upgrade-node-not-ready", []string{"region region-b: the nodes [node-2] are not Ready", unread}},
		"an agent node is behind by day": {"kubernetes-upgrade-node-old", []string{
			`region region-b: Plan k3s-agent has not finished: the nodes [node-2 (v1.34.2+k3s1)] it selects do not run its version "v1.35.10-k3s1"; ` +
				"the nodes [node-2 (v1.34.2+k3s1)] run another version than K3S_VERSION v1.35.10+k3s1", unread}},
		"a control-plane node is behind by day": {"kubernetes-upgrade-server-node-old", []string{
			`region region-b: Plan k3s-server has not finished: the nodes [node-1 (v1.34.2+k3s1)] it selects do not run its version "v1.35.10-k3s1"; ` +
				"the nodes [node-1 (v1.34.2+k3s1)] run another version", unread}},
		"every fault of a region is named": {"kubernetes-upgrade-two-faults", []string{
			"region region-b: 0 of 1 replicas of the controller are ready; Plan k3s-agent has not finished: the nodes [node-2 (v1.34.2+k3s1)]" +
				" it selects do not run its version \"v1.35.10-k3s1\"; the nodes [node-2 (v1.34.2+k3s1)] run another version", unread}},
		"the regions run different versions": {"kubernetes-upgrade-differ", []string{"the regions run different Kubernetes versions [v1.35.10+k3s1 v1.35.11+k3s1]"}},
	} {
		r := runCheck(t, c.scenario, kubernetesUpgradeCheck{}, &CheckContext{})
		got := failedSteps(r)
		if len(got) != len(c.want) {
			t.Errorf("%s: want the failed steps %q, got %q", name, c.want, got)
			continue
		}
		for i, want := range c.want {
			if !strings.Contains(got[i], want) {
				t.Errorf("%s: failed step %d is %q, want it to contain %q", name, i+1, got[i], want)
			}
		}
		status := r.run.Checks[0].Status
		if (len(c.want) == 0) != (status == Pass) {
			t.Errorf("%s: the check is %s with the failed steps %q", name, status, got)
		}
	}

	r := runCheck(t, "kubernetes-upgrade", kubernetesUpgradeCheck{}, &CheckContext{})
	if len(r.run.Steps) != 3 || r.run.Steps[0].ID != "SOV-G11.1" || r.run.Steps[1].ID != "SOV-G11.2" || r.run.Steps[2].ID != "SOV-G11.3" {
		t.Fatalf("want the steps SOV-G11.1 to SOV-G11.3, got %+v", r.run.Steps)
	}
	for i, wants := range [][]string{
		{`"version":"v1.35.10+k3s1"`, `"time_zone":"Asia/Muscat"`, `"agent_concurrency":1`, `"controller_ready":"1/1"`,
			`"latestVersion":"v1.35.10-k3s1"`, `"startTime":"23:00"`, `"nodes":{"node-1":"v1.35.10+k3s1","node-2":"v1.35.10+k3s1"}`,
			`"selects":["node-role.kubernetes.io/control-plane In [true]"]`, `"selected":["node-1"]`, `"selected":["node-2"]`,
			`"complete":{"message":"current time is not within configured window","reason":"Waiting","status":"False"}`},
		{`"running":{"region-a":"v1.35.10+k3s1","region-b":"v1.35.10+k3s1"}`},
	} {
		b, err := json.Marshal(r.run.Steps[i*2].Evidence)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(b), want) {
				t.Errorf("the evidence of %s lacks %s: %s", r.run.Steps[i*2].ID, want, b)
			}
		}
	}

	none := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	none.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(kubernetesUpgradeID, StateExpectedFail)}}, []Check{kubernetesUpgradeCheck{}}, &CheckContext{}, true)
	if got := failedSteps(none); len(got) != 1 || got[0] != "the run names no region" {
		t.Errorf("a run without a region: want the one failure %q, got %q", "the run names no region", got)
	}
}

// TestKubernetesUpgradeSelects holds the reading of a Plan's nodeSelector on a
// node labelled role=server, zone=a.
func TestKubernetesUpgradeSelects(t *testing.T) {
	node := kube.Object{"metadata": obj{"name": "node-1", "labels": obj{"role": "server", "zone": "a"}}}
	expr := func(key, op string, values ...any) obj {
		e := obj{"key": key, "operator": op}
		if values != nil {
			e["values"] = values
		}
		return obj{"matchExpressions": []any{e}}
	}
	for name, c := range map[string]struct {
		selector any
		want     bool
	}{
		"no selector":                     {nil, true},
		"matchLabels hold":                {obj{"matchLabels": obj{"role": "server"}}, true},
		"a matchLabels value differs":     {obj{"matchLabels": obj{"role": "agent"}}, false},
		"a matchLabels key is absent":     {obj{"matchLabels": obj{"rack": "1"}}, false},
		"In holds":                        {expr("role", "In", "agent", "server"), true},
		"In names another value":          {expr("role", "In", "agent"), false},
		"In on an absent key":             {expr("rack", "In", "1"), false},
		"NotIn holds":                     {expr("role", "NotIn", "agent"), true},
		"NotIn names the value":           {expr("role", "NotIn", "server"), false},
		"NotIn on an absent key":          {expr("rack", "NotIn", "1"), true},
		"Exists holds":                    {expr("role", "Exists"), true},
		"Exists on an absent key":         {expr("rack", "Exists"), false},
		"DoesNotExist holds":              {expr("rack", "DoesNotExist"), true},
		"DoesNotExist on a present key":   {expr("role", "DoesNotExist"), false},
		"a Gt expression selects no node": {expr("zone", "Gt", "0"), false},
		"every expression must hold": {obj{"matchExpressions": []any{obj{"key": "zone", "operator": "Exists"},
			obj{"key": "role", "operator": "In", "values": []any{"agent"}}}}, false},
		"labels and expressions hold": {obj{"matchLabels": obj{"zone": "a"},
			"matchExpressions": []any{obj{"key": "role", "operator": "In", "values": []any{"server"}}}}, true},
	} {
		spec := obj{}
		if c.selector != nil {
			spec["nodeSelector"] = c.selector
		}
		if got := kubernetesUpgradeSelects(kube.Object{"spec": spec}, node); got != c.want {
			t.Errorf("%s: selects %v, want %v", name, got, c.want)
		}
	}
}
