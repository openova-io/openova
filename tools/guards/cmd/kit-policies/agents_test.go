package main

import (
	"fmt"
	"strings"
	"testing"
)

// daemonSet is a release that renders one DaemonSet with this Pod spec.
func daemonSet(t *testing.T, name, spec string) release {
	t.Helper()
	return release{file: "slot-" + name + ".yaml", objects: objs(t, fmt.Sprintf(
		`[{"kind": "DaemonSet", "metadata": {"name": %q, "namespace": "ns"}, "spec": {"template": {"spec": %s}}}]`, name, spec))}
}

func asks(cpu string) string {
	return `{"name": "c", "resources": {"requests": {"cpu": ` + cpu + `}}}`
}

func TestMachineAgentsCPU(t *testing.T) {
	affinity := func(terms string) string {
		return `{"affinity": {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {"nodeSelectorTerms": [` + terms +
			`]}}}, "containers": [` + asks(`"30m"`) + `]}`
	}
	const (
		notVirtual = `{"matchExpressions": [{"key": "type", "operator": "NotIn", "values": ["virtual-kubelet"]}]}`
		noControl  = `{"matchExpressions": [{"key": "node-role.kubernetes.io/control-plane", "operator": "DoesNotExist"}]}`
		linux      = `{"matchExpressions": [{"key": "kubernetes.io/os", "operator": "In", "values": ["linux"]}]}`
		edge       = `{"matchExpressions": [{"key": "role", "operator": "In", "values": ["edge"]}]}`
	)
	for _, c := range []struct {
		name, spec string
		want       int // -1: not an agent of every machine
	}{
		{"containers together", `{"containers": [` + asks(`"30m"`) + `, ` + asks(`"5m"`) + `]}`, 35},
		{"whole CPUs", `{"containers": [` + asks(`1`) + `]}`, 1000},
		{"part of a CPU", `{"containers": [` + asks(`"0.1"`) + `]}`, 100},
		{"no request", `{"containers": [{"name": "c"}]}`, 0},
		{"the limit stands for a request not written", `{"containers": [{"name": "c", "resources": {"limits": {"cpu": "40m"}}}]}`, 40},
		{"a larger init container", `{"initContainers": [` + asks(`"100m"`) + `], "containers": [` + asks(`"30m"`) + `]}`, 100},
		{"a smaller init container", `{"initContainers": [` + asks(`"10m"`) + `], "containers": [` + asks(`"30m"`) + `]}`, 30},
		{"a sidecar", `{"initContainers": [{"name": "s", "restartPolicy": "Always", "resources": {"requests": {"cpu": "20m"}}}], "containers": [` + asks(`"30m"`) + `]}`, 50},
		{"every Linux machine", `{"nodeSelector": {"kubernetes.io/os": "linux"}, "containers": [` + asks(`"30m"`) + `]}`, 30},
		{"chosen machines by selector", `{"nodeSelector": {"role": "edge"}, "containers": [` + asks(`"30m"`) + `]}`, -1},
		{"virtual nodes left out", affinity(notVirtual), 30},
		{"the control plane left out", affinity(noControl), 30},
		{"every Linux machine by affinity", affinity(linux), 30},
		{"chosen machines by affinity", affinity(edge), -1},
		{"chosen machines or every other", affinity(edge + ", " + notVirtual), 30},
	} {
		t.Run(c.name, func(t *testing.T) {
			agents, err := machineAgents([]release{daemonSet(t, "a", c.spec)})
			if err != nil {
				t.Fatal(err)
			}
			got := -1
			if len(agents) == 1 {
				got = agents[0].milli
			}
			if got != c.want {
				t.Errorf("got %d, want %d", got, c.want)
			}
		})
	}
	if _, err := machineAgents([]release{daemonSet(t, "a", `{"containers": [`+asks(`"much"`)+`]}`)}); err == nil {
		t.Error("a quantity that cannot be read passed")
	}
}

func TestAgentCeiling(t *testing.T) {
	agents, err := machineAgents([]release{
		daemonSet(t, "small", `{"containers": [`+asks(`"100m"`)+`]}`),
		daemonSet(t, "large", `{"containers": [`+asks(`"300m"`)+`]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum, findings := checkAgents(agents, 400); sum != 400 || len(findings) != 0 {
		t.Errorf("at the ceiling: sum %d, findings %q", sum, findings)
	}
	sum, findings := checkAgents(agents, 399)
	if sum != 400 || len(findings) != 1 || !strings.Contains(findings[0], "ns/large 300m (slot-large.yaml), ns/small 100m (slot-small.yaml)") {
		t.Errorf("above the ceiling: sum %d, findings %q", sum, findings)
	}
}
