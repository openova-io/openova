package suite

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// cldG08Door is the status of one door in a test world; err nil leaves the
// error field out, raw set replaces the whole value.
type cldG08Door struct {
	members      []string
	since        map[string]string
	reconciledAt string
	err          *string
	raw          string
}

// cldG08TestNode is one node of a test world: its creation time and its
// InternalIP addresses (every node also has an ExternalIP the doors never hold).
type cldG08TestNode struct {
	name, created string
	ips           []string
}

// cldG08World is what the fake kubectl of the primary region serves.
type cldG08World struct {
	deployment                   bool
	generation, observed, avail  int
	availableStatus              string // "" leaves the condition out
	container                    string
	args                         []string
	nodes                        []cldG08TestNode
	statusCM                     bool
	cmCreated                    string
	managers                     []string
	doors                        map[string]*cldG08Door // a door absent here has no key
	failRead                     string                 // the resource whose read fails
	sidecarSelector, nodeExtraIP string
}

// cldG08Base is a Sovereign that passes: edge-1 was a member when the
// controller started (its status ConfigMap made at 11:00), edge-2 joined at
// 12:00 and both doors held it 40 seconds later.
func cldG08Base() *cldG08World {
	door := func() *cldG08Door {
		none := ""
		return &cldG08Door{
			members:      []string{"10.0.0.1", "10.0.0.2"},
			since:        map[string]string{"10.0.0.1": "2026-12-01T11:00:00Z", "10.0.0.2": "2026-12-01T12:00:40Z"},
			reconciledAt: "2026-12-01T12:00:40Z",
			err:          &none,
		}
	}
	return &cldG08World{
		deployment: true, generation: 3, observed: 3, avail: 1, availableStatus: "True",
		container: "cloud-controller",
		args:      []string{"--provider=huawei", "--member-selector=catalyst.openova.io/node-role=edge", "--cloud-api-insecure-tls=false"},
		nodes: []cldG08TestNode{
			{"edge-1", "2026-12-01T10:00:00Z", []string{"10.0.0.1"}},
			{"edge-2", "2026-12-01T12:00:00Z", []string{" 10.0.0.2 ", "10.0.0.2"}},
		},
		statusCM: true, cmCreated: "2026-12-01T11:00:00Z", managers: []string{"cloud-controller"},
		doors:           map[string]*cldG08Door{"gateway": door(), "console": door()},
		sidecarSelector: "--member-selector=kubernetes.io/os=linux",
		nodeExtraIP:     "203.0.113.9",
	}
}

func (w *cldG08World) objects(t *testing.T) map[string][]kube.Object {
	t.Helper()
	out := map[string][]kube.Object{"deployments": {}, "nodes": {}, "configmaps": {}}
	if w.deployment {
		conds := []any{map[string]any{"type": "Progressing", "status": "True"}}
		if w.availableStatus != "" {
			conds = append(conds, map[string]any{"type": "Available", "status": w.availableStatus, "reason": "Reason" + w.availableStatus, "message": "said so"})
		}
		args := []any{}
		for _, a := range w.args {
			args = append(args, a)
		}
		out["deployments"] = []kube.Object{
			{"metadata": map[string]any{"name": "coredns", "namespace": "kube-system", "generation": float64(1)}},
			{
				"metadata": map[string]any{"name": "cloud-controller", "namespace": "kube-system", "generation": float64(w.generation)},
				"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
					map[string]any{"name": "metrics", "args": []any{w.sidecarSelector}},
					map[string]any{"name": w.container, "args": args},
				}}}},
				"status": map[string]any{"observedGeneration": float64(w.observed), "availableReplicas": float64(w.avail), "conditions": conds},
			},
		}
	}
	for _, n := range w.nodes {
		addrs := []any{map[string]any{"type": "ExternalIP", "address": w.nodeExtraIP}, map[string]any{"type": "Hostname", "address": n.name}}
		for _, ip := range n.ips {
			addrs = append(addrs, map[string]any{"type": "InternalIP", "address": ip})
		}
		out["nodes"] = append(out["nodes"], kube.Object{
			"metadata": map[string]any{"name": n.name, "creationTimestamp": n.created},
			"status":   map[string]any{"addresses": addrs},
		})
	}
	if w.statusCM {
		data := map[string]any{}
		for name, d := range w.doors {
			if d.raw != "" {
				data[name] = d.raw
				continue
			}
			v := map[string]any{"members": d.members, "memberSince": d.since, "reconciledAt": d.reconciledAt, "observedGeneration": 1}
			if d.err != nil {
				v["error"] = *d.err
			}
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			data[name] = string(b)
		}
		fields := []any{}
		for _, m := range w.managers {
			fields = append(fields, map[string]any{"manager": m, "operation": "Update"})
		}
		out["configmaps"] = []kube.Object{{
			"metadata": map[string]any{"name": "cloud-controller-status", "namespace": "kube-system", "creationTimestamp": w.cmCreated, "managedFields": fields},
			"data":     data,
		}}
	}
	return out
}

func TestCLDG08Registered(t *testing.T) {
	c, ok := registry[cldG08ID].(cldG08Check)
	if !ok || c.get == nil {
		t.Fatalf("registry[%s] = %#v; want a cldG08Check that reads through kubectl", cldG08ID, registry[cldG08ID])
	}
	if err := (cldG08Check{}).Run(context.Background(), &CheckContext{}, nil); err == nil || !strings.Contains(err.Error(), "no region") {
		t.Errorf("a run without regions: %v; want the error that it has no region", err)
	}
}

// TestCLDG08: each case changes one fact of the passing Sovereign; the step
// it breaks fails with a message naming the fact, and the later steps skip.
func TestCLDG08(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name   string
		change func(w *cldG08World)
		status string // the letters of the three steps
		want   string // a part of the failed step's error
	}{
		{"pass", func(*cldG08World) {}, "PPP", ""},
		{"held at the limit", func(w *cldG08World) {
			w.doors["gateway"].since["10.0.0.2"], w.doors["console"].since["10.0.0.2"] = "2026-12-01T12:02:00Z", "2026-12-01T12:02:00Z"
		}, "PPP", ""},
		{"held past the limit", func(w *cldG08World) { w.doors["console"].since["10.0.0.2"] = "2026-12-01T12:02:01Z" }, "PPF",
			"the node edge-2, created at 2026-12-01T12:00:00Z, is held by the door console at 10.0.0.2 only since 2026-12-01T12:02:01Z, 2m1s later; the limit is 2m0s"},
		{"the gateway past the limit", func(w *cldG08World) { w.doors["gateway"].since["10.0.0.2"] = "2026-12-01T12:05:00Z" }, "PPF", "by the door gateway at 10.0.0.2"},
		{"held before the node was made, the address back", func(w *cldG08World) { w.doors["console"].since["10.0.0.2"] = "2026-12-01T11:30:00Z" }, "PPP", ""},
		{"made with the status, held in time", func(w *cldG08World) {
			w.nodes[1].created = w.cmCreated
			w.doors["gateway"].since["10.0.0.2"], w.doors["console"].since["10.0.0.2"] = "2026-12-01T11:01:00Z", "2026-12-01T11:02:00Z"
		}, "PPP", ""},
		{"no node joined while it ran", func(w *cldG08World) { w.nodes[1].created = "2026-12-01T10:30:00Z" }, "PPF",
			"no member node joined while the controller ran: the newest, edge-2, was created at 2026-12-01T10:30:00Z, before the controller wrote its first status at 2026-12-01T11:00:00Z"},
		{"no Deployment", func(w *cldG08World) { w.deployment = false }, "FSS", "the Deployment kube-system/cloud-controller does not exist"},
		{"behind its generation", func(w *cldG08World) { w.observed = 2 }, "FSS", "it has applied generation 2 of 3"},
		{"no generation", func(w *cldG08World) { w.generation, w.observed = 0, 0 }, "FSS", "it has applied generation 0 of 0"},
		{"not Available", func(w *cldG08World) { w.availableStatus = "False" }, "FSS", `it is not Available ("False", ReasonFalse: said so)`},
		{"no Available condition", func(w *cldG08World) { w.availableStatus = "" }, "FSS", `it is not Available ("", : )`},
		{"no available replica", func(w *cldG08World) { w.avail = 0 }, "FSS", "it has 0 available replicas"},
		{"no container", func(w *cldG08World) { w.container = "controller" }, "FSS", "it has no container cloud-controller"},
		{"no selector", func(w *cldG08World) { w.args = w.args[:1] }, "FSS", "passes 0 --member-selector= arguments []"},
		{"two selectors", func(w *cldG08World) { w.args = append(w.args, "--member-selector=a=b") }, "FSS", `passes 2 --member-selector= arguments ["catalyst.openova.io/node-role=edge" "a=b"]`},
		{"the Deployments unread", func(w *cldG08World) { w.failRead = "deployments" }, "FSS", "deployments not served"},
		{"no node", func(w *cldG08World) { w.nodes = nil }, "PFS", "the selector picks no node"},
		{"a node without an internal address", func(w *cldG08World) { w.nodes[1].ips = []string{" "} }, "PFS", "the node edge-2 has no internal address"},
		{"a node without a creation time", func(w *cldG08World) { w.nodes[0].created = "" }, "PFS", "the node edge-1 has no creation time"},
		{"the nodes unread", func(w *cldG08World) { w.failRead = "nodes" }, "PFS", "nodes not served"},
		{"no status", func(w *cldG08World) { w.statusCM = false }, "PFS", "the ConfigMap kube-system/cloud-controller-status does not exist"},
		{"the status unread", func(w *cldG08World) { w.failRead = "configmaps" }, "PFS", "configmaps not served"},
		{"the status without a creation time", func(w *cldG08World) { w.cmCreated = "" }, "PFS", "the ConfigMap has no creation time"},
		{"no field manager", func(w *cldG08World) { w.managers = nil }, "PFS", "the ConfigMap has no field managers"},
		{"a second writer", func(w *cldG08World) { w.managers = append(w.managers, "kubectl-edit") }, "PFS", `the ConfigMap is written by ["kubectl-edit"] besides cloud-controller`},
		{"another writer alone", func(w *cldG08World) { w.managers = []string{"catalyst-api"} }, "PFS", `written by ["catalyst-api"]`},
		{"no console key", func(w *cldG08World) { delete(w.doors, "console") }, "PFS", "the ConfigMap has no key console"},
		{"a status that does not decode", func(w *cldG08World) { w.doors["gateway"].raw = "{" }, "PFS", "the door gateway: the status does not decode"},
		{"an extra member", func(w *cldG08World) { w.doors["gateway"].members = append(w.doors["gateway"].members, "10.0.0.3") }, "PFS",
			`the door gateway holds ["10.0.0.1" "10.0.0.2" "10.0.0.3"]; the member nodes have ["10.0.0.1" "10.0.0.2"]`},
		{"a missing member", func(w *cldG08World) { w.doors["console"].members = []string{"10.0.0.1"} }, "PFS", `the door console holds ["10.0.0.1"]`},
		{"the external address held", func(w *cldG08World) { w.doors["console"].members = []string{"10.0.0.1", "10.0.0.2", "203.0.113.9"} }, "PFS", "the door console holds"},
		{"a door error", func(w *cldG08World) { w.doors["console"].err = str("providers: the cloud has no front door") }, "PFS", "the door console reports: providers: the cloud has no front door"},
		{"no error field", func(w *cldG08World) { w.doors["gateway"].err = nil }, "PFS", "the door gateway: the status has no error field"},
		{"no reconcile time", func(w *cldG08World) { w.doors["console"].reconciledAt = "" }, "PFS", `the door console: reconciledAt "" is no RFC 3339 time`},
		{"a member without a time", func(w *cldG08World) { delete(w.doors["gateway"].since, "10.0.0.2") }, "PFS", "the door gateway gives no time since it holds 10.0.0.2"},
		{"a member time that does not parse", func(w *cldG08World) { w.doors["console"].since["10.0.0.1"] = "yesterday" }, "PFS",
			`the door console: the time "yesterday" since it holds 10.0.0.1 is no RFC 3339 time`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := cldG08Base()
			tc.change(w)
			served := w.objects(t)
			asked := []string{}
			c := cldG08Check{get: func(r kube.Region, _ context.Context, resource, namespace string, extra ...string) ([]kube.Object, error) {
				asked = append(asked, strings.Join(append([]string{r.ID, resource, namespace}, extra...), " "))
				if resource == w.failRead {
					return nil, errors.New(resource + " not served")
				}
				return served[resource], nil
			}}
			r := runCheck(t, "cld-g08", c, &CheckContext{})
			status := ""
			for _, s := range r.run.Steps {
				status += s.Status[:1]
			}
			if status != tc.status {
				t.Fatalf("steps %s (failed %q); want %s", status, failedSteps(r), tc.status)
			}
			failed := failedSteps(r)
			switch {
			case tc.want == "" && len(failed) > 0:
				t.Errorf("failed %q; want none", failed)
			case tc.want != "" && (len(failed) != 1 || strings.Count(failed[0], tc.want) != 1):
				t.Errorf("failed %q; want one containing %q once", failed, tc.want)
			}
			for _, a := range asked {
				if !strings.HasPrefix(a, "region-a ") {
					t.Errorf("read %q; the check reads the primary region alone", a)
				}
			}
			if tc.status == "PPP" {
				want := []string{
					"region-a deployments kube-system",
					"region-a nodes  -l catalyst.openova.io/node-role=edge",
					"region-a configmaps kube-system --field-selector metadata.name=cloud-controller-status --show-managed-fields",
				}
				if !reflect.DeepEqual(asked, want) {
					t.Errorf("reads %q; want %q", asked, want)
				}
				if got := r.run.Steps[2].Evidence["joined_nodes"]; !reflect.DeepEqual(got, []string{"edge-2"}) {
					t.Errorf("joined nodes %v; want [edge-2]", got)
				}
			}
		})
	}
}

// TestCLDG08Delay: the evidence of step 3 gives the delay of each door, and
// an empty selector reads every node.
func TestCLDG08Delay(t *testing.T) {
	w := cldG08Base()
	w.args[1] = "--member-selector="
	w.doors["console"].since["10.0.0.2"] = "2026-12-01T12:01:05Z"
	served := w.objects(t)
	asked := []string{}
	c := cldG08Check{get: func(r kube.Region, _ context.Context, resource, namespace string, extra ...string) ([]kube.Object, error) {
		asked = append(asked, strings.Join(append([]string{r.ID, resource, namespace}, extra...), " "))
		return served[resource], nil
	}}
	r := runCheck(t, "cld-g08", c, &CheckContext{})
	if failed := failedSteps(r); len(r.run.Steps) != 3 || len(failed) != 0 {
		t.Fatalf("%d steps, failed %q; want 3 passed", len(r.run.Steps), failed)
	}
	if asked[1] != "region-a nodes " {
		t.Errorf("the nodes read %q; an empty selector reads every node", asked[1])
	}
	if got := r.run.Steps[0].Evidence["member_selector"]; got != "" {
		t.Errorf("selector evidence %q; want empty", got)
	}
	ev := r.run.Steps[2].Evidence
	for key, want := range map[string]string{"edge-2 10.0.0.2 gateway": "40s", "edge-2 10.0.0.2 console": "1m5s"} {
		if ev[key] != want {
			t.Errorf("evidence %q = %v; want %s", key, ev[key], want)
		}
	}
	if _, ok := ev["edge-1 10.0.0.1 gateway"]; ok {
		t.Errorf("evidence %v times edge-1, a member before the controller started", ev)
	}
}

func TestCLDG08InternalIPsSortsBeforeDroppingRepeats(t *testing.T) {
	addr := func(a string) any { return map[string]any{"type": "InternalIP", "address": a} }
	n := kube.Object{"status": map[string]any{"addresses": []any{addr("10.0.0.2"), addr("10.0.0.1"), addr(" 10.0.0.2")}}}
	if got := cldG08InternalIPs(n); !reflect.DeepEqual(got, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Errorf("internal addresses %q; want [10.0.0.1 10.0.0.2]", got)
	}
}
