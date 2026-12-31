package bootstrapkit

// The switch of the firewall in front of the shared Gateway in both
// directions (NET-626, ADR-0050 point 8): on, changed by the console, off, on
// again, in the writer region and in a follower region.
//
// The chart bp-sovereign-tls-vars is rendered as the helm-controller renders
// it, its lookup answered by a small API server, and the Kustomizations it
// gives are carried out by a model of the kustomize-controller's rules the
// switch leans on: dependsOn, healthChecks with healthCheckExprs, patches,
// the owner of an object, pruning of the own objects only and
// kustomize.toolkit.fluxcd.io/ssa: IfNotPresent.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	fsFQDN     = "sovereign.example"
	fsAPI      = "kustomize.toolkit.fluxcd.io/v1"
	fsFront    = "WebApplicationFirewall kube-system/cilium-gateway"
	fsConsole  = "changed by the console"
	fsIntent   = "clusters/_template/sovereign-region/base/intent-kustomization.yaml"
	fsPlainMap = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: intent-root, namespace: flux-system}\n"
)

// fsFile is the firewall's file in Git after one change by the console.
const fsFile = `apiVersion: compose.openova.io/v1alpha1
kind: WebApplicationFirewall
metadata:
  name: cilium-gateway
  namespace: kube-system
  labels: {catalyst.openova.io/gateway-front: "true"}
  annotations: {note: ` + fsConsole + `}
`

// fsObject is one object of the modelled region with the Kustomization that
// applied it last.
type fsObject struct {
	doc   map[string]any
	owner string
}

type fsRegion struct {
	t         *testing.T
	chart     string
	api       *httptest.Server
	writer    bool
	ks        map[string]map[string]any // Kustomizations of the cluster
	fromChart []string                  // those of the release's manifest
	objects   map[string]fsObject
	inventory map[string][]string
	ready     map[string]bool
	intent    map[string]string // files of the fleet intent folder
	vars      map[string]any    // data of the ConfigMap sovereign-tls-vars
	noFile    bool              // no edge node holds the filter file yet
}

func fsNew(t *testing.T, chart string, writer bool) *fsRegion {
	r := &fsRegion{t: t, chart: chart, writer: writer, ks: map[string]map[string]any{}, objects: map[string]fsObject{},
		inventory: map[string][]string{}, ready: map[string]bool{}, intent: map[string]string{"intent-root.yaml": fsPlainMap}}
	r.api = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.api.Close)
	r.gateway(443, 80)
	if writer {
		var k map[string]any
		if err := sigsyaml.Unmarshal([]byte(sfRead(t, fsIntent)), &k); err != nil {
			t.Fatal(err)
		}
		r.ks["sovereign-intent"] = k
	}
	return r
}

// fsDaemonSetStatus is what the DaemonSet controller reports on two edge
// nodes, ready of them with a ready Pod.
func fsDaemonSetStatus(d map[string]any, ready int64) {
	d["metadata"].(map[string]any)["generation"] = int64(1)
	d["status"] = map[string]any{"observedGeneration": int64(1), "desiredNumberScheduled": int64(2),
		"updatedNumberScheduled": int64(2), "numberReady": ready, "numberAvailable": ready}
}

// serve answers Helm's lookup: discovery of the one group version and one
// Kustomization by its name.
func (r *fsRegion) serve(w http.ResponseWriter, q *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	base := "/apis/" + fsAPI
	var answer any
	switch name, one := strings.CutPrefix(q.URL.Path, base+"/namespaces/flux-system/kustomizations/"); {
	case q.URL.Path == base:
		answer = map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": fsAPI, "resources": []any{
			map[string]any{"name": "kustomizations", "singularName": "kustomization", "namespaced": true, "kind": "Kustomization", "verbs": []string{"get", "list"}}}}
	case one && r.ks[name] != nil:
		answer = r.ks[name]
	default:
		w.WriteHeader(http.StatusNotFound)
		answer = map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404}
	}
	if err := json.NewEncoder(w).Encode(answer); err != nil {
		r.t.Error(err)
	}
}

// gateway sets the ports the live Gateway listens on, accepted by its
// controller. Programmed stays False, as on nodes that serve it directly.
func (r *fsRegion) gateway(ports ...int64) {
	var spec, status []any
	for i, p := range ports {
		spec = append(spec, map[string]any{"name": fmt.Sprint("l", i), "port": p})
		status = append(status, map[string]any{"name": fmt.Sprint("l", i)})
	}
	r.objects["Gateway kube-system/cilium-gateway"] = fsObject{doc: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "Gateway",
		"metadata": map[string]any{"name": "cilium-gateway", "namespace": "kube-system", "generation": int64(3)},
		"spec":     map[string]any{"listeners": spec},
		"status": map[string]any{"listeners": status, "conditions": []any{
			map[string]any{"type": "Accepted", "status": "True", "observedGeneration": int64(3)},
			map[string]any{"type": "Programmed", "status": "False", "reason": "AddressNotAssigned", "observedGeneration": int64(3)}}}}}
}

// release upgrades the release bp-sovereign-tls-vars with the two ports.
func (r *fsRegion) release(https, http int) {
	r.t.Helper()
	dir := r.t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	text := "apiVersion: v1\nkind: Config\nclusters: [{name: x, cluster: {server: \"" + r.api.URL + "\"}}]\n" +
		"contexts: [{name: x, context: {cluster: x, user: x}}]\nusers: [{name: x, user: {}}]\ncurrent-context: x\n"
	if err := os.WriteFile(kubeconfig, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command(sdHelm(r.t), "template", "sovereign-tls-vars", r.chart, "--namespace", "flux-system", "--dry-run=server", //nolint:gosec // G204: the helm of the job, the chart of the tree
		"--kube-version", "v1.35.10", "--api-versions", fsAPI, "--set", "global.sovereignFQDN="+fsFQDN,
		"--set", fmt.Sprintf("sharedGateway.httpsPort=%d,sharedGateway.httpPort=%d", https, http))
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig, "HELM_CACHE_HOME="+dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	var now []string
	for _, d := range nbpDocs(r.t, "bp-sovereign-tls-vars", out) {
		name, _ := ftbDig(d, "metadata", "name").(string)
		switch d["kind"] {
		case "Kustomization":
			r.ks[name] = d
			now = append(now, name)
		case "ConfigMap":
			if name == "sovereign-tls-vars" {
				r.vars, _ = d["data"].(map[string]any)
			}
		}
	}
	for _, old := range r.fromChart {
		if !slices.Contains(now, old) { // Helm deletes it, its finalizer prunes
			for key, o := range r.objects {
				if o.owner == old {
					delete(r.objects, key)
				}
			}
			delete(r.ks, old)
			delete(r.inventory, old)
			delete(r.ready, old)
		}
	}
	r.fromChart = now
}

// reconcile runs every Kustomization often enough to come to rest.
func (r *fsRegion) reconcile() {
	r.t.Helper()
	names := make([]string, 0, len(r.ks))
	for n := range r.ks {
		names = append(names, n)
	}
	slices.Sort(names)
	for range len(names) + 1 {
		for _, n := range names {
			r.apply(n)
		}
	}
}

func (r *fsRegion) apply(name string) {
	r.t.Helper()
	k := r.ks[name]
	deps, _ := ftbDig(k, "spec", "dependsOn").([]any)
	for _, d := range deps {
		dep, _ := d.(map[string]any)["name"].(string)
		if !r.ready[dep] || r.ks[dep] == nil {
			r.ready[name] = false
			return
		}
	}
	var keys []string
	for _, d := range r.build(k) {
		key := fmt.Sprintf("%v %v/%v", d["kind"], ftbDig(d, "metadata", "namespace"), ftbDig(d, "metadata", "name"))
		keys = append(keys, key)
		_, there := r.objects[key]
		if there && ftbDig(d, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/ssa") == "IfNotPresent" {
			continue
		}
		if d["kind"] == "DaemonSet" {
			ready := int64(2)
			if r.noFile {
				ready = 0
			}
			fsDaemonSetStatus(d, ready)
		}
		r.objects[key] = fsObject{doc: d, owner: name}
	}
	for _, old := range r.inventory[name] {
		if !slices.Contains(keys, old) && r.objects[old].owner == name {
			delete(r.objects, old)
		}
	}
	r.inventory[name] = keys
	r.ready[name] = r.healthy(k)
}

func (r *fsRegion) healthy(k map[string]any) bool {
	r.t.Helper()
	checks, err := pgwChecks(k)
	if err != nil {
		r.t.Fatal(err)
	}
	refs, _ := ftbDig(k, "spec", "healthChecks").([]any)
	for _, ref := range refs {
		m := ref.(map[string]any)
		o, ok := r.objects[fmt.Sprintf("%v %v/%v", m["kind"], m["namespace"], m["name"])]
		if !ok {
			return false
		}
		if pgwVerdict(checks, o.doc) != "Current" {
			return false
		}
	}
	return true
}

// build builds the folder of a Kustomization with its patches, its suffix and
// its substitutions.
func (r *fsRegion) build(k map[string]any) []map[string]any {
	r.t.Helper()
	dir, _ := ftbDig(k, "spec", "path").(string)
	dir = path.Clean(strings.ReplaceAll(dir, "${SOVEREIGN_FQDN}", fsFQDN))
	files := map[string]string{}
	if dir == "clusters/"+fsFQDN+"/intent" {
		names := make([]string, 0, len(r.intent))
		for n, text := range r.intent {
			files[n] = text
			names = append(names, n)
		}
		slices.Sort(names)
		files["kustomization.yaml"] = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: [" + strings.Join(names, ", ") + "]\n"
	} else {
		list, err := filepath.Glob(filepath.Join(repoRoot(r.t), dir, "*.yaml"))
		if err != nil || len(list) == 0 {
			r.t.Fatalf("%s: the path holds no file (%v)", dir, err)
		}
		for _, f := range list {
			files[filepath.Base(f)] = sfRead(r.t, dir+"/"+filepath.Base(f))
		}
	}
	vars, _ := ftbDig(k, "spec", "postBuild", "substitute").(map[string]any)
	for name, value := range vars {
		for f, text := range files {
			files[f] = strings.ReplaceAll(text, "${"+name+"}", fmt.Sprint(value))
		}
	}
	extra := map[string]any{}
	if p := ftbDig(k, "spec", "patches"); p != nil {
		extra["patches"] = p
	}
	if s := ftbDig(k, "spec", "nameSuffix"); s != nil {
		extra["nameSuffix"] = s
	}
	if len(extra) > 0 {
		b, err := sigsyaml.Marshal(extra)
		if err != nil {
			r.t.Fatal(err)
		}
		files["kustomization.yaml"] += "\n" + string(b)
	}
	mem := filesys.MakeFsInMemory()
	for n, text := range files {
		if err := mem.WriteFile(path.Join("/repo/x", n), []byte(text)); err != nil {
			r.t.Fatal(err)
		}
	}
	docs, err := ppFluxBuild(mem, "./x", nil, types.LoadRestrictionsRootOnly)
	if err != nil {
		r.t.Fatal(err)
	}
	return docs
}

// front says which form of the firewall object the region holds.
func (r *fsRegion) front() string {
	o, ok := r.objects[fsFront]
	switch {
	case !ok:
		return "absent"
	case ftbDig(o.doc, "metadata", "annotations", "note") == fsConsole:
		return fsConsole
	default:
		return "the first form"
	}
}

func (r *fsRegion) want(moment, front string) {
	r.t.Helper()
	if got := r.front(); got != front {
		r.t.Errorf("%s: the firewall object is %s, want %s", moment, got, front)
	}
}

// fsChart copies the chart with its one dependency, so that no
// `helm dependency build` has to run first.
func fsChart(t *testing.T) string {
	t.Helper()
	root, dir := repoRoot(t), t.TempDir()
	for from, to := range map[string]string{
		"platform/sovereign-tls-vars/chart": "chart",
		"platform/kube-access-lib/chart":    "chart/charts/kube-access-lib",
	} {
		src := filepath.Join(root, from)
		for _, sub := range []string{"", "templates", "templates/tests"} {
			list, err := filepath.Glob(filepath.Join(src, sub, "*.*"))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range list {
				if info, err := os.Stat(f); err != nil || info.IsDir() || filepath.Base(f) == "Chart.lock" {
					continue
				}
				b, err := os.ReadFile(f) //nolint:gosec // a file of this repository
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(dir, to, sub, filepath.Base(f))
				if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return filepath.Join(dir, "chart")
}

func TestFirewallSwitchesOnOffAndOnAgain(t *testing.T) {
	chart := fsChart(t)
	for _, region := range []struct {
		name   string
		writer bool
	}{{"writer", true}, {"follower", false}} {
		for _, changed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/changed-by-the-console=%t", region.name, changed), func(t *testing.T) {
				r := fsNew(t, chart, region.writer)

				r.release(443, 80)
				r.reconcile()
				r.want("never switched on", "absent")
				if len(r.fromChart) != 0 {
					t.Errorf("never switched on: the chart renders %v", r.fromChart)
				}

				r.release(8444, 8081)
				r.gateway(8444, 8081)
				r.reconcile()
				form := "the first form"
				r.want("on", form)
				if changed {
					form = fsConsole
					r.intent["firewall.yaml"] = fsFile
					r.reconcile()
					r.want("on, after a change by the console", form)
				}

				// Off. The front stays until the Gateway holds both public
				// ports again, whatever part of it moved first.
				r.release(443, 80)
				for _, ports := range [][]int64{{8444, 8081}, {443, 8081}, {8444, 80}} {
					r.gateway(ports...)
					r.reconcile()
					r.want(fmt.Sprintf("switched off, the Gateway on %v", ports), form)
				}
				if r.vars["SHARED_FRONT_SERVER_NAMES"] == nil {
					t.Error("switched off, the front still stands: the chart dropped the names of its certificates")
				}
				r.gateway(443, 80)
				r.reconcile()
				r.want("switched off, the Gateway has its ports back", "absent")
				r.release(443, 80)
				r.reconcile()
				r.want("off, the release upgraded once more", "absent")

				r.release(8444, 8081)
				r.gateway(8444, 8081)
				r.reconcile()
				r.want("on again", form)

				r.release(443, 80)
				r.gateway(443, 80)
				r.reconcile()
				r.want("off again", "absent")
				for key, o := range r.objects {
					if o.owner == "" && regexp.MustCompile("Firewall").MatchString(key) {
						t.Errorf("%s has no owner", key)
					}
				}
			})
		}
	}
}

// A Gateway its controller has not taken over yet does not end the front.
func TestFirewallStaysUntilTheGatewayIsAccepted(t *testing.T) {
	r := fsNew(t, fsChart(t), true)
	r.release(8444, 8081)
	r.gateway(8444, 8081)
	r.reconcile()
	r.release(443, 80)
	r.gateway(443, 80)
	gw := r.objects["Gateway kube-system/cilium-gateway"].doc
	accepted := ftbDig(gw, "status", "conditions").([]any)[0].(map[string]any)
	for _, c := range []struct{ field, was, is any }{
		{"status", "True", "False"}, {"observedGeneration", int64(3), int64(2)},
	} {
		accepted[c.field.(string)] = c.is
		r.reconcile()
		r.want(fmt.Sprintf("Accepted with %v %v", c.field, c.is), "the first form")
		accepted[c.field.(string)] = c.was
	}
	r.reconcile()
	r.want("accepted", "absent")
}
