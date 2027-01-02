package bootstrapkit

// The switch of the model plane's embeddings (PRD-208): kit slot 42 installs
// bp-bge and slot 81 holds the back ends embedding and rerank of the model
// gateway with the aliases embed-default and rerank-default. Both read one kit
// key, MODEL_PLANE_EMBEDDINGS of the region's variables document ("true" or
// "false", default false), and slot 42 serves only in the region of the model
// plane: home is SECONDARY_EDGE_SUSPEND, "true" where slot 81 runs the gateway
// (SECONDARY_HR_SUSPEND "false"), the two written from the region role by the
// control-plane template.
//
// One row per region and value of the key renders both slots together, as Flux
// substitutes them (envsubst, then the YAML 1.1 reading of sigs.k8s.io/yaml,
// as kustomize-controller does) and as helm renders their charts. Each row
// states what renders: bp-bge's server or its Namespace only, the two aliases
// or neither, or both renders refused with their sentences. Every row also
// holds the rule the table exists for: the gateway renders an alias only where
// bp-bge serves it, through the Service bp-bge renders, under the model name
// bp-bge serves; and bp-bge renders no Service but ClusterIP, no node port,
// every image through a Harbor proxy (the policy harbor-proxy-pull admits no
// other source after the hand-over window), no NetworkPolicy of its own (the
// allow file of slot 26 is the namespace's one writer of rules), and a server
// with requests and limits.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	sigsyaml "sigs.k8s.io/yaml"
)

const (
	mpeSlot42  = "clusters/_template/bootstrap-kit/42-bp-bge.yaml"
	mpeSlot81  = "clusters/_template/bootstrap-kit/81-bp-model-gateway.yaml"
	mpeBge     = "platform/bge/chart"
	mpeGateway = "platform/model-gateway/chart"
	mpeKey     = "MODEL_PLANE_EMBEDDINGS"
)

// mpeRelease is a slot's HelmRelease as Flux applies it with vars.
type mpeRelease struct {
	name, namespace string
	values          map[string]any
}

// mpeSlot reads the HelmRelease of a slot file and substitutes vars as the
// postBuild of Flux does, then reads the result as kustomize-controller does.
func mpeSlot(t *testing.T, text string, vars map[string]string) mpeRelease {
	t.Helper()
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(text, -1) {
		if !regexp.MustCompile(`(?m)^kind: HelmRelease$`).MatchString(part) {
			continue
		}
		js, err := sigsyaml.YAMLToJSON([]byte(sdSubstitute(t, part, vars)))
		if err != nil {
			t.Fatalf("the substituted HelmRelease does not parse: %v", err)
		}
		var hr struct {
			Spec struct {
				ReleaseName     string         `json:"releaseName"`
				TargetNamespace string         `json:"targetNamespace"`
				Values          map[string]any `json:"values"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(js, &hr); err != nil {
			t.Fatal(err)
		}
		return mpeRelease{hr.Spec.ReleaseName, hr.Spec.TargetNamespace, hr.Spec.Values}
	}
	t.Fatal("the slot file holds no HelmRelease")
	return mpeRelease{}
}

// mpeChart copies a chart of the repository into the test's folder without
// its packed dependencies and tests, and builds its dependencies there.
func mpeChart(t *testing.T, root, helmBin, chart string) string {
	t.Helper()
	// The copy keeps the chart's path, with platform/secrets-lib beside it: a
	// file:// dependency is resolved from the chart's own folder.
	tmp := t.TempDir()
	dir := filepath.Join(tmp, chart)
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(tmp, "platform", "secrets-lib"), os.DirFS(filepath.Join(root, "platform", "secrets-lib"))); err != nil {
		t.Fatal(err)
	}
	cp := exec.Command("cp", "-r", filepath.Join(root, chart), dir) //nolint:gosec // a chart of the repository into the test's folder
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("copy %s: %v %s", chart, err, out)
	}
	for _, d := range []string{"charts", "tests", "Chart.lock"} {
		if err := os.RemoveAll(filepath.Join(dir, d)); err != nil {
			t.Fatal(err)
		}
	}
	dep := exec.Command("bash", filepath.Join(root, "scripts", "helm-dep.sh"), "build", dir) //nolint:gosec // the repository's dependency script on the test's copy
	dep.Env = append(os.Environ(), "HELM_BIN="+helmBin)
	if out, err := dep.CombinedOutput(); err != nil {
		t.Fatalf("scripts/helm-dep.sh build %s: %v\n%s", chart, err, out)
	}
	return dir
}

// mpeRender renders a chart with a release's values: its objects, or the
// error helm printed.
func mpeRender(t *testing.T, helmBin, dir string, r mpeRelease) ([]map[string]any, string) {
	t.Helper()
	b, err := json.Marshal(r.values)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Only stdout is parsed: helm prints warnings on stderr (a kubeconfig
	// that others can read, for one), and they are not objects.
	out, err := exec.Command(helmBin, "template", r.name, dir, "--namespace", r.namespace, "-f", f).Output() //nolint:gosec // the test's helm on its own copy
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, string(ee.Stderr) + string(out)
		}
		return nil, err.Error()
	}
	var docs []map[string]any
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(string(out), -1) {
		js, err := sigsyaml.YAMLToJSON([]byte(part))
		if err != nil {
			t.Fatalf("a rendered document does not parse: %v", err)
		}
		var d map[string]any
		if err := json.Unmarshal(js, &d); err != nil {
			t.Fatal(err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs, ""
}

func mpeGet(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func mpeName(d map[string]any) string {
	return fmt.Sprintf("%v/%v", d["kind"], mpeGet(d, "metadata", "name"))
}

// mpeServer is what the render of bp-bge serves: its Service addresses
// (http://<name>.<namespace>.svc.cluster.local:<port>), the served model names
// in serving order, and the problems of its exposure, policy and resources.
type mpeServer struct {
	addresses map[string]bool
	served    []string
	problems  []string
}

func mpeServes(docs []map[string]any) mpeServer {
	s := mpeServer{addresses: map[string]bool{}}
	for _, d := range docs {
		switch d["kind"] {
		case "Service":
			if typ := mpeGet(d, "spec", "type"); typ != "ClusterIP" {
				s.problems = append(s.problems, fmt.Sprintf("%s has type %v, want ClusterIP", mpeName(d), typ))
			}
			ports, _ := mpeGet(d, "spec", "ports").([]any)
			for i := range ports {
				if np := mpeGet(ports[i], "nodePort"); np != nil {
					s.problems = append(s.problems, fmt.Sprintf("%s holds the node port %v", mpeName(d), np))
				}
				s.addresses[fmt.Sprintf("http://%v.%v.svc.cluster.local:%v", mpeGet(d, "metadata", "name"), mpeGet(d, "metadata", "namespace"), mpeGet(ports[i], "port"))] = true
			}
		case "Pod":
			s.problems = append(s.problems, mpeImageProblems(d, "spec")...)
		case "NetworkPolicy":
			s.problems = append(s.problems, fmt.Sprintf("bp-bge renders %s beside allow-model-serving of slot 26: two writers of the namespace's rules", mpeName(d)))
		case "Deployment":
			s.problems = append(s.problems, mpeImageProblems(d, "spec", "template", "spec")...)
			args, _ := mpeGet(d, "spec", "template", "spec", "containers", 0, "args").([]any)
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--served-model-name" {
					s.served = append(s.served, fmt.Sprint(args[i+1]))
				}
			}
			for _, k := range []string{"requests", "limits"} {
				for _, r := range []string{"cpu", "memory"} {
					if mpeGet(d, "spec", "template", "spec", "containers", 0, "resources", k, r) == nil {
						s.problems = append(s.problems, fmt.Sprintf("%s: the server has no %s.%s", mpeName(d), k, r))
					}
				}
			}
		}
	}
	return s
}

// mpeHarbor are the image sources the kit's policy harbor-proxy-pull admits
// after the hand-over window: a proxy project of a Harbor, or openova-io.
var mpeHarbor = regexp.MustCompile(`^[^/]+/(proxy-[^/]+|openova-io)/`)

// mpeImageProblems names every image of a pod spec (at path) that the policy
// harbor-proxy-pull would refuse.
func mpeImageProblems(d map[string]any, path ...any) []string {
	var p []string
	for _, kind := range []string{"initContainers", "containers"} {
		list, _ := mpeGet(d, append(append([]any{}, path...), kind)...).([]any)
		for _, c := range list {
			if img := fmt.Sprint(mpeGet(c, "image")); !mpeHarbor.MatchString(img) {
				p = append(p, fmt.Sprintf("%s: the image %s is neither a Harbor proxy path nor openova-io", mpeName(d), img))
			}
		}
	}
	return p
}

// mpeAliases are the models of the gateway's render, by alias: the back end it
// is owned by. backends is the meter's BACKENDS: back-end key to url.
func mpeAliases(t *testing.T, docs []map[string]any) (map[string]string, map[string]string) {
	t.Helper()
	aliases, backends := map[string]string{}, map[string]string{}
	for _, d := range docs {
		switch d["kind"] {
		case "AgentgatewayModel":
			owner := mpeGet(d, "spec", "custom", "providerOverride")
			aliases[fmt.Sprint(mpeGet(d, "metadata", "name"))] = fmt.Sprint(owner)
		case "StatefulSet":
			env, _ := mpeGet(d, "spec", "template", "spec", "containers", 0, "env").([]any)
			for _, e := range env {
				if mpeGet(e, "name") != "BACKENDS" {
					continue
				}
				var m map[string]struct {
					Backend string `json:"backend"`
					URL     string `json:"url"`
				}
				if err := json.Unmarshal([]byte(fmt.Sprint(mpeGet(e, "value"))), &m); err != nil {
					t.Fatalf("BACKENDS of the meter: %v", err)
				}
				for _, b := range m {
					backends[b.Backend] = b.URL
				}
			}
		}
	}
	return aliases, backends
}

// mpeRuleProblems is the rule of every row: an alias of a task back end is
// rendered only where bp-bge serves, its back end's url is a Service bp-bge
// renders, and its model is the one bp-bge serves for the task.
func mpeRuleProblems(gw map[string]any, aliases, backends map[string]string, s mpeServer) []string {
	var p []string
	upstream := map[string]string{}
	list, _ := gw["aliases"].([]any)
	for _, a := range list {
		upstream[fmt.Sprint(mpeGet(a, "name"))] = fmt.Sprint(mpeGet(a, "upstreamModel"))
	}
	for i, want := range []struct{ alias, backend string }{{"embed-default", "embedding"}, {"rerank-default", "rerank"}} {
		owner, ok := aliases[want.alias]
		if !ok {
			continue
		}
		if owner != want.backend {
			p = append(p, fmt.Sprintf("%s is owned by %s, want %s", want.alias, owner, want.backend))
		}
		if !s.addresses[backends[want.backend]] {
			p = append(p, fmt.Sprintf("%s: the back end %s is %q, which is no Service bp-bge renders here (%v)", want.alias, want.backend, backends[want.backend], s.addresses))
		}
		if i >= len(s.served) || s.served[i] != upstream[want.alias] {
			p = append(p, fmt.Sprintf("%s asks for the model %q; bp-bge serves %v", want.alias, upstream[want.alias], s.served))
		}
	}
	return append(p, s.problems...)
}

// The first start of slot 42 on a node that holds none of its images: 779 MB of
// the server and 586 MB of the two models, at the 2.3 MB/s one creation
// measured. The kubelet pulls the images of one Pod one after another.
const mpeFirstPull = (779 + 586) * 10 * time.Second / 23

// mpeStart are the times one start of the server is bound by.
type mpeStart struct {
	install, upgrade time.Duration // the slot's timeouts
	probe            time.Duration // what the start-up probe allows the server
	deadline         time.Duration // the Deployment's progress deadline
}

// mpeStartOf reads the times from the slot's text and the rendered Deployment.
func mpeStartOf(t *testing.T, slot string, docs []map[string]any) mpeStart {
	t.Helper()
	var s mpeStart
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(slot, -1) {
		var hr map[string]any
		if err := sigsyaml.Unmarshal([]byte(part), &hr); err != nil {
			t.Fatalf("the slot does not parse: %v", err)
		}
		if hr["kind"] != "HelmRelease" {
			continue
		}
		for action, to := range map[string]*time.Duration{"install": &s.install, "upgrade": &s.upgrade} {
			d, _, err := ftbDuration(hr, ftbFluxDefault, []string{"spec", action, "timeout"}, []string{"spec", "timeout"})
			if err != nil {
				t.Fatal(err)
			}
			*to = d
		}
	}
	seconds := func(v any, absent int) time.Duration {
		if f, ok := v.(float64); ok {
			return time.Duration(f) * time.Second
		}
		return time.Duration(absent) * time.Second
	}
	for _, d := range docs {
		if d["kind"] != "Deployment" {
			continue
		}
		// The numbers are Kubernetes' own defaults.
		s.deadline = seconds(mpeGet(d, "spec", "progressDeadlineSeconds"), 600)
		probe := mpeGet(d, "spec", "template", "spec", "containers", 0, "startupProbe")
		failures := seconds(mpeGet(probe, "failureThreshold"), 3) / time.Second
		s.probe = seconds(mpeGet(probe, "initialDelaySeconds"), 0) + failures*seconds(mpeGet(probe, "periodSeconds"), 10)
	}
	if s.install == 0 || s.probe == 0 {
		t.Fatalf("no HelmRelease in the slot or no Deployment in the render: %+v", s)
	}
	return s
}

// mpeStartProblems: the pull and the server's own limit fit into the install
// and the upgrade, and the Deployment's progress deadline ends neither early.
// Flux waits with kstatus and fails fast (helm-controller 1.5.5,
// internal/action/wait.go), and kstatus reads a Deployment whose condition
// Progressing says ProgressDeadlineExceeded as failed.
func mpeStartProblems(s mpeStart) []string {
	var p []string
	need := mpeFirstPull + s.probe
	for _, a := range []struct {
		name    string
		timeout time.Duration
	}{{"install", s.install}, {"upgrade", s.upgrade}} {
		if a.timeout <= need {
			p = append(p, fmt.Sprintf("the %s timeout is %s; the pull (%s) and the start-up probe (%s) may take %s", a.name, a.timeout, mpeFirstPull.Round(time.Second), s.probe, need.Round(time.Second)))
		}
		if s.deadline < a.timeout {
			p = append(p, fmt.Sprintf("the Deployment's progress deadline is %s: it ends the %s before its timeout of %s", s.deadline, a.name, a.timeout))
		}
	}
	return p
}

// TestModelPlaneEmbeddings_FirstStartFitsTheInstall: slot 42 becomes ready at
// the first try (PRD-609). It compares the slot's limits with the limits of
// the Deployment its chart renders with the slot's values.
func TestModelPlaneEmbeddings_FirstStartFitsTheInstall(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	b, err := os.ReadFile(filepath.Join(root, mpeSlot42)) //nolint:gosec // a file of the repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	rel := mpeSlot(t, string(b), map[string]string{mpeKey: "true", "SECONDARY_EDGE_SUSPEND": "true"})
	docs, refused := mpeRender(t, helmBin, mpeChart(t, root, helmBin, mpeBge), rel)
	if refused != "" {
		t.Fatalf("the render is refused: %s", refused)
	}
	kit := mpeStartOf(t, string(b), docs)
	for _, p := range mpeStartProblems(kit) {
		t.Error(p)
	}

	// The comparison itself: each limit alone, set back to what it was, is found.
	for _, c := range []struct {
		name   string
		change func(*mpeStart)
		want   string
	}{
		{"install as long as the start-up probe", func(s *mpeStart) { s.install = s.probe }, "the install timeout is"},
		{"upgrade as long as the start-up probe", func(s *mpeStart) { s.upgrade = s.probe }, "the upgrade timeout is"},
		{"Kubernetes' default progress deadline", func(s *mpeStart) { s.deadline = 10 * time.Minute }, "progress deadline is 10m0s"},
	} {
		s := kit
		c.change(&s)
		if got := strings.Join(mpeStartProblems(s), "\n"); !strings.Contains(got, c.want) {
			t.Errorf("%s: want a problem naming %q, got %q", c.name, c.want, got)
		}
	}
}

func TestModelPlaneEmbeddings_Slots42And81(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the charts cannot be rendered", err)
	}
	read := func(f string) string {
		b, err := os.ReadFile(filepath.Join(root, f)) //nolint:gosec // a file of the repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	slot42, slot81 := read(mpeSlot42), read(mpeSlot81)
	bge, gateway := mpeChart(t, root, helmBin, mpeBge), mpeChart(t, root, helmBin, mpeGateway)

	const (
		refusedBge = "bp-bge: enabled must be true or false"
		refusedGw  = "backends.embedding.enabled must be true or false"
	)
	regions := []struct {
		name string
		vars map[string]string
	}{
		{"primary", map[string]string{"SECONDARY_HR_SUSPEND": "false", "SECONDARY_EDGE_SUSPEND": "true"}},
		{"secondary", map[string]string{"SECONDARY_HR_SUSPEND": "true", "SECONDARY_EDGE_SUSPEND": "false"}},
		{"region keys absent", map[string]string{}},
	}
	// The cells: serves (bp-bge renders its server), aliases (the gateway
	// renders embed-default and rerank-default), or refused (both renders fail,
	// each naming its sentence). "yes" is a boolean to Flux (YAML 1.1), "1" is
	// not.
	type cell struct {
		serves, aliases, refused bool
	}
	absent := "<absent>"
	table := map[string]map[string]cell{
		"primary": {
			"true": {serves: true, aliases: true}, "false": {}, absent: {}, "": {},
			"yes": {serves: true, aliases: true}, "1": {refused: true},
		},
		"secondary": {
			"true": {}, "false": {}, absent: {}, "": {},
			"yes": {}, "1": {refused: true},
		},
		"region keys absent": {
			"true": {serves: true, aliases: true}, "false": {}, absent: {}, "": {},
			"yes": {serves: true, aliases: true}, "1": {refused: true},
		},
	}
	values := []string{"true", "false", absent, "", "yes", "1"}
	for _, r := range regions {
		for _, v := range values {
			want := table[r.name][v]
			t.Run(fmt.Sprintf("%s/%s=%q", r.name, mpeKey, v), func(t *testing.T) {
				vars := map[string]string{"SOVEREIGN_FQDN": "t1.example.org", "SOVEREIGN_REGION_KEY": "region-a"}
				for k, x := range r.vars {
					vars[k] = x
				}
				if v != absent {
					vars[mpeKey] = v
				}
				rb, rg := mpeSlot(t, slot42, vars), mpeSlot(t, slot81, vars)
				bdocs, berr := mpeRender(t, helmBin, bge, rb)
				gdocs, gerr := mpeRender(t, helmBin, gateway, rg)
				if want.refused {
					if !strings.Contains(berr, refusedBge) || !strings.Contains(gerr, refusedGw) {
						t.Fatalf("want both renders refused: bp-bge %q, bp-model-gateway %q", berr, gerr)
					}
					return
				}
				if berr != "" || gerr != "" {
					t.Fatalf("a render is refused: bp-bge %q, bp-model-gateway %q", berr, gerr)
				}
				s := mpeServes(bdocs)
				aliases, backends := mpeAliases(t, gdocs)
				var names []string
				for _, d := range bdocs {
					names = append(names, mpeName(d))
				}
				sort.Strings(names)
				serves := len(s.served) > 0
				if serves != want.serves || (!serves && strings.Join(names, " ") != "Namespace/model-serving") {
					t.Errorf("bp-bge renders %v; want its server %v, else the Namespace model-serving only", names, want.serves)
				}
				_, embed := aliases["embed-default"]
				_, rerank := aliases["rerank-default"]
				if embed != want.aliases || rerank != want.aliases {
					t.Errorf("the gateway renders embed-default %v and rerank-default %v; want %v", embed, rerank, want.aliases)
				}
				for _, p := range mpeRuleProblems(rg.values, aliases, backends, s) {
					t.Error(p)
				}
				// Check PRD-G04 reads the vector length from the HelmRelease of slot 42.
				if d, ok := mpeGet(rb.values, "embedding", "dimensions").(float64); !ok || d != float64(int(d)) || d < 64 {
					t.Errorf("slot 42 declares embedding.dimensions %v, want a whole number of at least 64", mpeGet(rb.values, "embedding", "dimensions"))
				}
			})
		}
	}
}
