package bootstrapkit

// NET-626 (ADR-0050, point 4): the filter file comes before the listener, on
// every edge node by itself. Envoy refuses a listener whose filter file is
// missing and does not try again when the file arrives, so an edge node that
// joins later and got the listener first would answer nobody. The listeners
// therefore select a label that a node gets only once it holds the file.

import (
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const (
	fnLabel  = "catalyst.openova.io/coraza-filter"
	fnGate   = "gate/node-label.yaml"
	fnCilium = "platform/cilium/chart/values.yaml"
)

// fnGateDaemonSet is the DaemonSet of the gate.
func fnGateDaemonSet(t *testing.T) map[string]any {
	t.Helper()
	var ds []map[string]any
	for _, d := range sfBuild(t, map[string]string{
		"kustomization.yaml": sfRead(t, sfFolder+"/gate/kustomization.yaml"),
		"node-label.yaml":    sfRead(t, sfFolder+"/"+fnGate),
	}) {
		if d["kind"] == "DaemonSet" {
			ds = append(ds, d)
		}
	}
	if len(ds) != 1 {
		t.Fatalf("the gate holds %d DaemonSets, want one", len(ds))
	}
	return ds[0]
}

// fnCompositions is the text of waf-coraza in every provider pack.
func fnCompositions(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "clusters/_template/providers/*/compositions/waf-coraza.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Composition waf-coraza found (%v)", err)
	}
	out := map[string]string{}
	for _, f := range files {
		rel, err := filepath.Rel(repoRoot(t), f)
		if err != nil {
			t.Fatal(err)
		}
		out[rel] = sfRead(t, rel)
	}
	return out
}

// The label says "this node holds the file" only when the Pod that sets it
// cannot start without exactly the file the listeners load.
func TestFirewallListenerSelectsNodesThatHoldTheFilterFile(t *testing.T) {
	spec := ftbDig(fnGateDaemonSet(t), "spec", "template", "spec").(map[string]any)

	values := sfRead(t, fnCilium)
	block := regexp.MustCompile(`(?m)^  corazaFilter:\n(?:    .*\n|\s*\n)+`).FindString(values)
	version := regexp.MustCompile(`(?m)^    version: "([^"]+)"`).FindStringSubmatch(block)
	dir := regexp.MustCompile(`(?m)^    hostPath: (\S+)`).FindStringSubmatch(block)
	if version == nil || dir == nil {
		t.Fatalf("%s: no version or hostPath of the filter", fnCilium)
	}
	file := dir[1] + "/coraza-proxy-wasm-" + version[1] + ".wasm"

	var volume string
	vols, _ := spec["volumes"].([]any)
	for _, v := range vols {
		if h, ok := ftbDig(v, "hostPath").(map[string]any); ok && h["path"] == file && h["type"] == "File" {
			volume, _ = v.(map[string]any)["name"].(string)
		}
	}
	if volume == "" {
		t.Fatalf("the gate's Pod does not mount %s with type File: it would start on a node without the file", file)
	}
	first := spec["initContainers"].([]any)[0].(map[string]any)
	mounted := false
	for _, m := range first["volumeMounts"].([]any) {
		mounted = mounted || m.(map[string]any)["name"] == volume
	}
	command := fmt.Sprint(first["command"])
	if !mounted || !strings.Contains(command, "label node $(NODE_NAME) "+fnLabel+"=placed") {
		t.Fatalf("the first container does not mount the file and set the label %s of its own node: %s", fnLabel, command)
	}

	placer := sfRead(t, "platform/cilium/chart/templates/coraza-filter.yaml")
	for _, want := range []string{
		"nodeSelector:\n        catalyst.openova.io/node-role: edge\n",
		"- key: catalyst.openova.io/edge\n          operator: Exists\n          effect: NoSchedule\n",
	} {
		if !strings.Contains(placer, want) {
			t.Fatalf("the DaemonSet that places the file no longer holds %q; compare the gate's with it", want)
		}
	}
	if got := spec["nodeSelector"]; !reflect.DeepEqual(got, map[string]any{"catalyst.openova.io/node-role": "edge"}) {
		t.Errorf("the gate runs on %v, the file is placed on the edge nodes", got)
	}
	if got, _ := spec["tolerations"].([]any); len(got) != 1 ||
		!reflect.DeepEqual(got[0], map[string]any{"key": "catalyst.openova.io/edge", "operator": "Exists", "effect": "NoSchedule"}) {
		t.Errorf("the gate tolerates %v, not the taint of the edge nodes alone", got)
	}

	selector := regexp.MustCompile(`nodeSelector:[^\n]*(?:\n\s+matchLabels:[^\n]*(?:\n\s+catalyst\.openova\.io/[^\n]+)*)?`)
	for name, text := range fnCompositions(t) {
		found := selector.FindAllString(text, -1)
		if len(found) != 2 {
			t.Fatalf("%s: %d node selectors, want one per listener", name, len(found))
		}
		for _, s := range found {
			if !strings.Contains(s, fnLabel+": placed") || !strings.Contains(s, "catalyst.openova.io/node-role: edge") {
				t.Errorf("%s: a listener goes to nodes that may lack the filter file:\n%s", name, s)
			}
		}
		names := regexp.MustCompile(`filename: (/\S+\.wasm)`).FindAllStringSubmatch(text, -1)
		if len(names) == 0 {
			t.Fatalf("%s loads no filter file", name)
		}
		for _, n := range names {
			if n[1] != file {
				t.Errorf("%s loads %s, the nodes hold %s", name, n[1], file)
			}
		}
	}
}

// The first installation: the front waits until an edge node holds the file. A
// node that joins later and is not ready does not take the front away again.
func TestFirewallWaitsForTheFilterFile(t *testing.T) {
	r := fsNew(t, fsChart(t), true)
	r.noFile = true
	r.release(r.side.inner)
	r.gateway(r.side.inner)
	r.reconcile()
	r.want("no node holds the file", "absent")

	r.noFile = false
	r.reconcile()
	r.want("the nodes hold the file", "the first form")

	checks, err := pgwChecks(r.ks["sovereign-firewall-gate"])
	if err != nil {
		t.Fatal(err)
	}
	ds := r.objects["DaemonSet kube-system/coraza-filter-node"].doc
	pod := ds["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	for _, list := range []string{"initContainers", "containers"} {
		for _, c := range pod[list].([]any) {
			if image, _ := c.(map[string]any)["image"].(string); !strings.Contains(image, "/alpine/k8s:") {
				t.Errorf("%s: the image is %q, want the kubectl image the chart names", list, image)
			}
		}
	}
	for _, c := range []struct {
		name            string
		observed, ready int64
		want            bool
	}{
		{"both nodes", 1, 2, true},
		{"one node of two, the second joined a moment ago", 1, 1, true},
		{"no node", 1, 0, false},
		{"a change the controller has not seen", 0, 2, false},
	} {
		fsDaemonSetStatus(ds, c.ready)
		ds["status"].(map[string]any)["observedGeneration"] = c.observed
		if got := pgwVerdict(checks, ds) == "Current"; got != c.want {
			t.Errorf("%s: the gate is open: %v, want %v", c.name, got, c.want)
		}
	}
}
