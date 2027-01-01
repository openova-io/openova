package bootstrapkit

// A Pod that can run on one node only holds a priority class that preempts.
//
// The first boot of a cloud whose edge node is its control-plane machine left
// the DNS front Pending: ordinary workloads had taken the CPU of that machine
// before the front's DaemonSet was placed, the front had no priority class, so
// the scheduler found "No preemption victims", and the delegation, the
// certificates and the console waited behind a Pod of 50m.
//
// A Pod is bound to a node when it holds a host port, or when it can only run
// on nodes of the edge or control-plane label. No other node takes it, so when
// its node is full it waits for ever, unless it may evict an ordinary Pod. The
// rule reads every release of the kit and of each cloud's overlay as Flux
// installs it: the slot substituted from the overlay's provider-variables and
// the first boot's sovereign-variables, the chart of the tree rendered with the
// release's values, then its postRenderers. Only a chart whose own files or whose
// release name a host port or one of the two labels is rendered: a dependency
// that binds its Pods by its own default, named in neither, is not seen.
//
// The two classes are Kubernetes' own: they exist before the first Pod and in
// every namespace. A class of a chart exists only after its chart is installed,
// which for the first releases of the kit is too late.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/types"
	sigsyaml "sigs.k8s.io/yaml"
)

// nbpPacks are the clouds that carry a Sovereign.
var nbpPacks = []string{"aws", "hetzner", "huawei"}

// nbpFirstBoot is what the first boot of each pack's first region writes.
var nbpFirstBoot = map[string]string{
	"aws":     "core/cmd/sovereign-ops/internal/firstboot/testdata/aws-2-primary/flux-bootstrap.yaml",
	"hetzner": "core/cmd/sovereign-ops/internal/firstboot/testdata/hetzner-2-primary/flux-bootstrap.yaml",
	"huawei":  "core/cmd/sovereign-ops/internal/firstboot/testdata/huawei-2-primary/flux-bootstrap.yaml",
}

var nbpClasses = map[string]bool{"system-node-critical": true, "system-cluster-critical": true}

// nbpExempt names the bound workloads that may wait for room, each with the
// reason. An entry that matches nothing fails, so the list cannot go stale.
var nbpExempt = map[string]string{
	"bp-system-upgrade-controller Deployment/system-upgrade-controller": "no step of the first boot waits for it: it upgrades k3s later, and a Pending one is seen before the upgrade starts",
}

type nbpRelease struct {
	name, chart, release, ns string
	values                   map[string]any
	renders                  []map[string]any
	packs                    []string
}

// nbpVariables is what Flux substitutes on the first region of a pack: the
// overlay's provider-variables, then the first boot's sovereign-variables.
func nbpVariables(t *testing.T, root, pack string) map[string]string {
	t.Helper()
	vars := maps.Clone(porRead(t, pack).data)
	file := nbpFirstBoot[pack]
	found := false
	for _, d := range adeDocs(t, file, adeRead(t, root, file)) {
		if d["kind"] != "ConfigMap" || ppGet(d, "metadata", "name") != "sovereign-variables" {
			continue
		}
		found = true
		data, _ := d["data"].(map[string]any)
		for k, v := range data {
			vars[k], _ = v.(string)
		}
	}
	if !found {
		t.Fatalf("%s has no ConfigMap sovereign-variables", file)
	}
	// The test data has the longest DNS name a Sovereign can have, and on one
	// pack its mesh name is longer than the 32 characters Cilium takes.
	vars["CLUSTER_MESH_NAME"] = "mesh"
	return vars
}

// nbpVariable is a variable whose default holds no other variable: the inner one
// of ${A:-["${B}"]} is replaced first, then the outer one.
var nbpVariable = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[=-])([^{}]*))?\}`)

// nbpSubstitute substitutes as Flux does. A variable without a value and
// without a default stays, and ftbWithoutBareVariables drops its key.
func nbpSubstitute(s string, vars map[string]string) string {
	for range 4 {
		s = nbpVariable.ReplaceAllStringFunc(s, func(m string) string {
			p := nbpVariable.FindStringSubmatch(m)
			if v := vars[p[1]]; v != "" {
				return v
			}
			if p[2] == "" {
				return m
			}
			return p[3]
		})
	}
	return s
}

// nbpReleases are the HelmReleases of the kit and of each pack's overlay. Packs
// that give a release the same values share one entry.
func nbpReleases(t *testing.T, root string) []*nbpRelease {
	t.Helper()
	files := ppRead(t)
	seen := map[string]*nbpRelease{}
	var out []*nbpRelease
	for _, pack := range nbpPacks {
		// The files are substituted before the build, so that a scalar keeps
		// the quotes the slot gives it.
		vars := nbpVariables(t, root, pack)
		own := fstest.MapFS{}
		for name, f := range files {
			own[name] = &fstest.MapFile{Data: []byte(nbpSubstitute(string(f.Data), vars))}
		}
		tree := ppMem(t, own)
		for _, dir := range []string{ppKit, ppProviders + "/" + pack} {
			docs, err := ppFluxBuild(tree, "./"+dir, nil, types.LoadRestrictionsNone)
			if err != nil {
				t.Fatalf("%s: %v", dir, err)
			}
			for _, hr := range docs {
				if hr["kind"] != "HelmRelease" {
					continue
				}
				r := &nbpRelease{
					name:    k86Str(k86Get(hr, "metadata", "name")),
					chart:   k86Str(k86Get(hr, "spec", "chart", "spec", "chart")),
					release: k86Str(k86Get(hr, "spec", "releaseName")),
					ns:      k86Str(k86Get(hr, "spec", "targetNamespace")),
				}
				if r.release == "" {
					r.release = r.name
				}
				if r.ns == "" {
					r.ns = k86Str(k86Get(hr, "metadata", "namespace"))
				}
				values, _ := k86Get(hr, "spec", "values").(map[string]any)
				var targets []string
				for _, vf := range k86List(k86Get(hr, "spec", "valuesFrom")) {
					// A path into a list gets no stand-in: where a Pod runs
					// never hangs on one. An optional value stays away, as on
					// a cluster without its Secret.
					if p := k86Str(k86Get(vf, "targetPath")); p != "" && k86Get(vf, "optional") != true && !strings.ContainsAny(p, `[\`) {
						targets = append(targets, p)
					}
				}
				if r.values, err = ftbWithStandIns(ftbWithoutBareVariables(values), targets); err != nil {
					t.Fatalf("%s: %v", r.name, err)
				}
				for _, pr := range k86List(k86Get(hr, "spec", "postRenderers")) {
					if kz, ok := k86Get(pr, "kustomize").(map[string]any); ok {
						r.renders = append(r.renders, kz)
					}
				}
				key, err := json.Marshal([]any{r.name, r.chart, r.ns, r.values, r.renders})
				if err != nil {
					t.Fatal(err)
				}
				if same := seen[string(key)]; same != nil {
					same.packs = append(same.packs, pack)
					continue
				}
				r.packs = []string{pack}
				seen[string(key)] = r
				out = append(out, r)
			}
		}
	}
	return out
}

// nbpPodSpec is the Pod spec a workload makes Pods from, or nil.
func nbpPodSpec(o map[string]any) map[string]any {
	at := []string{"spec", "template", "spec"}
	switch o["kind"] {
	case "DaemonSet", "Deployment", "StatefulSet", "ReplicaSet", "Job":
	case "CronJob":
		at = []string{"spec", "jobTemplate", "spec", "template", "spec"}
	case "Pod":
		at = []string{"spec"}
	default:
		return nil
	}
	spec, _ := k86Get(o, at...).(map[string]any)
	return spec
}

// nbpNodeLabel says whether a node label names the edge or the control plane.
func nbpNodeLabel(key string, values []string) bool {
	switch key {
	case "node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master":
		return true
	case "catalyst.openova.io/node-role":
		return slices.Contains(values, "edge") || slices.Contains(values, "control-plane")
	}
	return false
}

// nbpBound says why the Pod can run on particular nodes only, or "".
func nbpBound(spec map[string]any) string {
	for _, field := range []string{"containers", "initContainers"} {
		for _, c := range k86List(spec[field]) {
			for _, p := range k86List(k86Get(c, "ports")) {
				if hp := k86Get(p, "hostPort"); hp != nil && fmt.Sprint(hp) != "0" {
					return fmt.Sprintf("host port %v", hp)
				}
			}
		}
	}
	sel, _ := spec["nodeSelector"].(map[string]any)
	for k, v := range sel {
		if nbpNodeLabel(k, []string{fmt.Sprint(v)}) {
			return fmt.Sprintf("nodeSelector %s=%v", k, v)
		}
	}
	// The terms are alternatives: the Pod is bound when each of them binds it.
	terms := k86List(k86Get(spec, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"))
	bound := ""
	for _, term := range terms {
		why := ""
		for _, e := range k86List(k86Get(term, "matchExpressions")) {
			op, key := k86Str(k86Get(e, "operator")), k86Str(k86Get(e, "key"))
			var values []string
			for _, v := range k86List(k86Get(e, "values")) {
				values = append(values, fmt.Sprint(v))
			}
			if (op == "In" || op == "Exists") && nbpNodeLabel(key, values) {
				why = "required node affinity on " + key
			}
		}
		if why == "" {
			return ""
		}
		bound = why
	}
	return bound
}

// nbpFindings are the bound workloads of objs without one of the two classes,
// keyed <kind>/<name>.
func nbpFindings(objs []map[string]any) (bound int, findings map[string]string) {
	findings = map[string]string{}
	for _, o := range objs {
		spec := nbpPodSpec(o)
		if spec == nil {
			continue
		}
		why := nbpBound(spec)
		if why == "" {
			continue
		}
		bound++
		if class := k86Str(spec["priorityClassName"]); !nbpClasses[class] {
			findings[k86Str(o["kind"])+"/"+k86Str(k86Get(o, "metadata", "name"))] = fmt.Sprintf("%s, priorityClassName %q", why, class)
		}
	}
	return bound, findings
}

// nbpNames finds the fields and labels that can bind a Pod to a node.
var nbpNames = regexp.MustCompile(`hostPort|catalyst\.openova\.io/node-role|node-role\.kubernetes\.io/(control-plane|master)`)

// nbpCanBind says whether the release or a file of its chart, the comments
// aside, names what can bind a Pod. The other charts are not rendered: fetching
// the dependencies of every chart of the kit takes longer than the package has.
func nbpCanBind(t *testing.T, dir string, r *nbpRelease) bool {
	t.Helper()
	own, err := json.Marshal([]any{r.values, r.renders})
	if err != nil {
		t.Fatal(err)
	}
	found := nbpNames.Match(own)
	err = fs.WalkDir(os.DirFS(dir), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return err
		}
		if d.IsDir() {
			if name == "tests" {
				return fs.SkipDir
			}
			return nil
		}
		if !slices.Contains([]string{".yaml", ".yml", ".tpl"}, path.Ext(name)) {
			return nil
		}
		raw, err := fs.ReadFile(os.DirFS(dir), name)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(raw)) {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") && nbpNames.MatchString(line) {
				found = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// nbpTemplate runs helm template of the release's chart for the Kubernetes version kube.
func nbpTemplate(helmBin, kube, dir, valuesFile string, r *nbpRelease) ([]byte, error) {
	cmd := exec.Command(helmBin, "template", r.release, dir, "--namespace", r.ns, "-f", valuesFile, "--skip-schema-validation", //nolint:gosec // G204: the helm of the job, the chart of the tree
		"--kube-version", kube, "--api-versions", "postgresql.cnpg.io/v1", "--api-versions", "cilium.io/v2",
		"--api-versions", "gateway.networking.k8s.io/v1/GatewayClass,gateway.networking.k8s.io/v1/Gateway,gateway.networking.k8s.io/v1/HTTPRoute,gateway.networking.k8s.io/v1/GRPCRoute,"+
			"gateway.networking.k8s.io/v1/TLSRoute,gateway.networking.k8s.io/v1/ReferenceGrant,gateway.networking.k8s.io/v1/BackendTLSPolicy")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w\n%s", err, stderr.String())
	}
	return out, nil
}

// nbpDocs parses a render as Helm does: a key given twice is no error.
func nbpDocs(t *testing.T, where string, out []byte) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, text := range regexp.MustCompile(`(?m)^---`).Split(string(out), -1) {
		var d map[string]any
		if err := sigsyaml.Unmarshal([]byte(text), &d); err != nil {
			t.Fatalf("%s: a document does not parse: %v", where, err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs
}

// TestNodeBoundPodsMayPreempt applies the rule to every release of the kit and
// of each cloud's overlay.
func TestNodeBoundPodsMayPreempt(t *testing.T) {
	helmBin := sov153Helm(t)
	root := repoRoot(t)
	rels := nbpReleases(t, root)
	dirs := ftbChartDirs(t, root)

	type result struct {
		out []byte
		err error
	}
	results := make([]result, len(rels))
	slots := make(chan struct{}, 6)
	rendered := map[int]string{}
	for i, r := range rels {
		dir, ok := dirs[r.chart]
		if !ok {
			t.Errorf("%s: its chart %q is not a chart of platform/ or products/", r.name, r.chart)
			continue
		}
		if nbpCanBind(t, dir, r) {
			rendered[i] = dir
		}
	}
	// Each chart once and side by side: most of the time is their download.
	t.Run("dependencies", func(t *testing.T) {
		for _, dir := range slices.Compact(slices.Sorted(maps.Values(rendered))) {
			t.Run(filepath.Base(filepath.Dir(dir)), func(t *testing.T) {
				t.Parallel()
				ftbChartDeps(t, helmBin, dir)
			})
		}
	})
	if t.Failed() {
		return
	}
	kube := kubeVersion(t)
	var wg sync.WaitGroup
	for i, dir := range rendered {
		r := rels[i]
		raw, err := yaml.Marshal(r.values)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i].out, results[i].err = nbpTemplate(helmBin, kube, dir, file, r)
		}()
	}
	wg.Wait()

	bound := 0
	used := map[string]bool{}
	for _, i := range slices.Sorted(maps.Keys(rendered)) {
		r := rels[i]
		where := r.name + " (" + strings.Join(r.packs, ", ") + ")"
		if results[i].err != nil {
			t.Errorf("%s: helm template: %v", where, results[i].err)
			continue
		}
		objs := nbpDocs(t, where, results[i].out)
		if len(objs) == 0 {
			continue
		}
		objs, err := k86PostRender(t, objs, r.renders)
		if err != nil {
			t.Errorf("%s: the postRenderers fail: %v", where, err)
			continue
		}
		n, findings := nbpFindings(objs)
		bound += n
		for _, w := range slices.Sorted(maps.Keys(findings)) {
			key := r.name + " " + w
			if nbpExempt[key] != "" {
				used[key] = true
				continue
			}
			t.Errorf("%s: %s is bound to a node (%s): when ordinary Pods fill that node first it stays Pending for ever; give it system-node-critical or system-cluster-critical", where, w, findings[w])
		}
	}
	for key := range nbpExempt {
		if !used[key] {
			t.Errorf("the exemption %q matches no bound workload: remove it", key)
		}
	}
	if bound < 5 {
		t.Errorf("%d bound workloads read from %d releases: the reader is broken", bound, len(rels))
	}
	t.Logf("%d releases of the kit and the overlays, %d rendered, %d bound workloads", len(rels), len(rendered), bound)
}

// TestNodeBoundPodRuleCanFail shows what the rule counts as bound, and that a
// class of the platform's own does not satisfy it.
func TestNodeBoundPodRuleCanFail(t *testing.T) {
	workload := func(spec string) []map[string]any {
		return k86Docs(t, []byte("kind: Deployment\nmetadata: {name: a}\nspec: {template: {spec: "+spec+"}}\n"))
	}
	const (
		cp   = `{key: node-role.kubernetes.io/control-plane, operator: Exists}`
		not  = `{key: node-role.kubernetes.io/control-plane, operator: DoesNotExist}`
		disk = `{key: disk, operator: In, values: [ssd]}`
	)
	terms := func(exprs ...string) string {
		var l []string
		for _, e := range exprs {
			l = append(l, "{matchExpressions: ["+e+"]}")
		}
		return "{affinity: {nodeAffinity: {requiredDuringSchedulingIgnoredDuringExecution: {nodeSelectorTerms: [" + strings.Join(l, ", ") + "]}}}}"
	}
	for _, c := range []struct {
		name, spec     string
		bound, finding bool
	}{
		{"free", `{containers: [{ports: [{containerPort: 53}]}]}`, false, false},
		{"host port", `{containers: [{ports: [{hostPort: 53}]}]}`, true, true},
		{"host port with a class", `{priorityClassName: system-node-critical, containers: [{ports: [{hostPort: 53}]}]}`, true, false},
		{"host port with a class of a chart", `{priorityClassName: catalyst-control-plane, containers: [{ports: [{hostPort: 53}]}]}`, true, true},
		{"edge selector", `{nodeSelector: {catalyst.openova.io/node-role: edge}}`, true, true},
		{"another role", `{nodeSelector: {catalyst.openova.io/node-role: worker}}`, false, false},
		{"control-plane affinity", terms(cp), true, true},
		{"away from the control plane", terms(not), false, false},
		{"control plane or elsewhere", terms(cp, disk), false, false},
	} {
		n, findings := nbpFindings(workload(c.spec))
		if (n == 1) != c.bound || (len(findings) == 1) != c.finding {
			t.Errorf("%s: bound %d, findings %v; want bound %t, finding %t", c.name, n, findings, c.bound, c.finding)
		}
	}
}
