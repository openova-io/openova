package imagehosts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/util/jsonpath"
)

const secondary = "region-b"

// region is what the API server of one region holds: per resource its items,
// the status of its nodes, and the resources whose read is refused.
type region struct {
	items   map[string][]any
	acks    map[string]string
	status  string
	refused []string
}

type object = map[string]any

// spec is a Pod spec with one container and one init container ("" is none).
func spec(image, initImage string, hostNetwork bool) object {
	s := object{"containers": []any{object{"name": "app", "image": image}}}
	if initImage != "" {
		s["initContainers"] = []any{object{"name": "init", "image": initImage}}
	}
	if hostNetwork {
		s["hostNetwork"] = true
	}
	return s
}

func workloadOf(ns, name string, s object) any {
	return object{"metadata": object{"namespace": ns, "name": name}, "spec": object{"template": object{"spec": s}}}
}

func podOf(ns, name, ownerKind, owner string, s object) any {
	meta := object{"namespace": ns, "name": name}
	if ownerKind != "" {
		meta["ownerReferences"] = []any{object{"kind": ownerKind, "name": owner}}
	}
	return object{"metadata": meta, "spec": s}
}

// clean is a region whose images are all the Sovereign's own.
func clean(status string) region {
	return region{
		status: status,
		acks:   map[string]string{"node.node-1.registriesYaml": localOnly, "node.node-2.registriesYaml": localOnly},
		items: map[string][]any{
			"nodes": {object{"metadata": object{"name": "node-1"}}, object{"metadata": object{"name": "node-2"}}},
			"deployments.apps": {
				workloadOf("backup", "backup", spec("mirror.example.net/proxy-dockerhub/backup:v1", "", false)),
				workloadOf("db", "operator", spec("ghcr.io/db/operator:1", "registry.sovereign.example/tools:1", false)),
				workloadOf("orgns", "app", spec("nginx:1.27", "library/busybox:1", false)),
				workloadOf("platform", "excluded", spec("origin.example.net/x:1", "", false)),
				workloadOf("platform", "virtual", spec("origin.example.net/rancher/k3s:v1", "", false)),
				workloadOf("platform", "declared", spec("excepted.example.net/x:1", "", false)),
			},
			"daemonsets.apps":   {workloadOf("kube-system", "agent", spec("registry.sovereign.example/agent:1", "", true))},
			"statefulsets.apps": {},
			"pods": {
				podOf("kube-system", "agent-abcde", "DaemonSet", "agent", spec("registry.sovereign.example/agent:1", "", true)),
				podOf("kube-system", "agent-fghij", "DaemonSet", "agent", spec("registry.sovereign.example/agent:1", "", true)),
				podOf("db", "db-1", "Cluster", "db", spec("ghcr.io/db/postgres:1", "", false)),
				podOf("platform", "excluded-1", "ReplicaSet", "excluded-1", spec("origin.example.net/x:1", "", false)),
			},
		},
	}
}

// sovereign answers kubectl from two regions; the JSONPath of a read is
// evaluated by kubectl's own library.
func sovereign(t *testing.T, primary, second region) (config, func(context.Context, string, []byte, ...string) ([]byte, error)) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, secondary+".yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := config{
		local: "registry.sovereign.example", statusNamespace: "cutover", statusName: "status", secondaries: dir,
		covered: []string{"excepted.example.net", "ghcr.io", "docker.io", "mirror.example.net"}, substrings: []string{"rancher/k3s"}, workloads: []string{"platform/excluded"},
	}
	return c, func(_ context.Context, kubeconfig string, _ []byte, args ...string) ([]byte, error) {
		r := primary
		if kubeconfig != "" {
			r = second
		}
		if args[0] == "-n" {
			if args[1] != "cutover" || args[4] != r.status {
				return nil, errors.New("NotFound")
			}
			return json.Marshal(object{"data": r.acks})
		}
		if slices.Contains(r.refused, args[1]) {
			return nil, errors.New("Forbidden")
		}
		items, ok := r.items[args[1]]
		if !ok || args[0] != "get" {
			return nil, errors.New("unexpected call " + strings.Join(args, " "))
		}
		if args[1] == "nodes" {
			var out strings.Builder
			for _, n := range items {
				out.WriteString("node/" + n.(object)["metadata"].(object)["name"].(string) + "\n")
			}
			return []byte(out.String()), nil
		}
		path, ok := strings.CutPrefix(args[len(args)-1], "jsonpath=")
		if !ok || args[2] != "-A" {
			return nil, errors.New("unexpected call " + strings.Join(args, " "))
		}
		// As kubectl get does: an absent field is empty.
		j := jsonpath.New("get").AllowMissingKeys(true)
		if err := j.Parse(path); err != nil {
			return nil, err
		}
		var out bytes.Buffer
		err := j.Execute(&out, object{"items": items})
		return out.Bytes(), err
	}
}

func TestARegionWithItsOwnImagesPassesAndNamesTheHostNetwork(t *testing.T) {
	c, kubectl := sovereign(t, clean("status"), clean(followerStatus))
	ev, err := run(context.Background(), c, kubectl)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"region primary: 9 image references read, 2 nodes pull from the Sovereign's registry alone",
		"region primary: on the host network, not selected by the hold: kube-system/agent",
		"region region-b: 9 image references read, 2 nodes pull from the Sovereign's registry alone",
		"region region-b: on the host network, not selected by the hold: kube-system/agent",
	}
	if !slices.Equal(ev, want) {
		t.Errorf("evidence:\n%s\nwant:\n%s", strings.Join(ev, "\n"), strings.Join(want, "\n"))
	}
}

// TestEveryRegionIsRead: a fault of the second region fails the check as one
// of the first does, and no read that failed passes for a clean one.
func TestEveryRegionIsRead(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*region)
		want   string
	}{
		"an image of an origin": {func(r *region) {
			r.items["deployments.apps"] = append(r.items["deployments.apps"], workloadOf("bad", "badapp", spec("github.com/acme/tool:v1", "", false)))
		}, "UNCOVERED bad/badapp [app] github.com/acme/tool:v1 (host:github.com)"},
		"an init container": {func(r *region) {
			r.items["statefulsets.apps"] = []any{workloadOf("bad", "store", spec("nginx", "quay.example.org:5000/x:v1", false))}
		}, "UNCOVERED bad/store [init] quay.example.org:5000/x:v1 (host:quay.example.org:5000)"},
		"a Pod on the host network without a workload": {func(r *region) {
			r.items["pods"] = append(r.items["pods"], podOf("bad", "agent", "Node", "node-1", spec("origin.example.org/agent:1", "", true)))
		}, "UNCOVERED bad/agent [app] origin.example.org/agent:1 (host:origin.example.org)"},
		"workloads that cannot be read": {func(r *region) { r.refused = []string{"daemonsets.apps"} }, "its daemonsets.apps cannot be read: Forbidden"},
		"Pods that cannot be read":      {func(r *region) { r.refused = []string{"pods"} }, "its pods cannot be read: Forbidden"},
		"nodes that cannot be read":     {func(r *region) { r.refused = []string{"nodes"} }, "its nodes cannot be read: Forbidden"},
		"no state of the nodes":         {func(r *region) { r.status = "" }, "the state of its nodes cannot be read: NotFound"},
		"a node with an origin in its registry file": {func(r *region) {
			r.acks = map[string]string{"node.node-1.registriesYaml": localOnly, "node.node-2.registriesYaml": "v2"}
		}, `not every node has acknowledged a registry file with the Sovereign's registry alone (local-only): node-2 ("v2")`},
		"no node": {func(r *region) { r.items["nodes"] = nil }, "not every node has acknowledged"},
		"no workload": {func(r *region) {
			for k := range r.items {
				if k != "nodes" {
					r.items[k] = nil
				}
			}
		}, "no workload was read"},
	} {
		for _, at := range []string{"primary", secondary} {
			t.Run(name+" in "+at, func(t *testing.T) {
				first, second := clean("status"), clean(followerStatus)
				if at == "primary" {
					tc.change(&first)
				} else {
					tc.change(&second)
				}
				c, kubectl := sovereign(t, first, second)
				_, err := run(context.Background(), c, kubectl)
				if err == nil || !strings.Contains(err.Error(), "region "+at+": ") || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("run: %v, want region %s: %s", err, at, tc.want)
				}
				if err != nil && strings.Count(err.Error(), "region ") != 1 {
					t.Errorf("the clean region is named too: %v", err)
				}
			})
		}
	}
}

func TestMainWantsItsEnvironment(t *testing.T) {
	t.Setenv("LOCAL_REGISTRY_HOST", "")
	if _, err := Main(context.Background(), nil, &strings.Builder{}); err == nil || err.Error() != usage {
		t.Errorf("Main without an environment: %v", err)
	}
}
