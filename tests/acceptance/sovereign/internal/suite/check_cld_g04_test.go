package suite

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/retry"
)

// cldG04Repo is the root of the repository, from the folder of this file.
const cldG04Repo = "../../../../.."

const (
	// g04Gitea is what the Kustomization provider-pack substitutes for
	// GITOPS_REPO_URL in the Compositions of the fake region.
	g04Gitea = "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"
	// g04TLS is what kubectl prints when the API server does not answer.
	g04TLS = "Unable to connect to the server: net/http: TLS handshake timeout"
	// g04Curl7 is what kubectl exec prints when the curl in catalyst-api
	// reaches no Git host.
	g04Curl7 = "curl: (7) Failed to connect to gitea-http.gitea.svc.cluster.local port 3000 after 2 ms: Couldn't connect to server\ncommand terminated with exit code 7"
)

// g04World is the primary region of a Sovereign and the Git host of its
// fleet repository, as the check sees them through kubectl. Crossplane and
// the Workspace controller are played by apply: they bring the NodePool, its
// Workspace, the machines and their nodes to the file of the pool on main,
// lag reads after a commit.
type g04World struct {
	t *testing.T

	provider    string
	vars        map[string]string
	folder      string         // spec.path of the Kustomization sovereign-region
	facts       map[string]any // the documents of the two ConfigMaps
	inputs      map[string]any
	base        []cldG04Node // the nodes of the bootstrap pool
	noConfigMap string       // a ConfigMap the region does not have

	// The definition <contract>s.compose.openova.io and its Composition.
	contract    string              // the contract: nodepool, or virtualmachine for gate check INF-G03
	images      map[string]any      // the document of ConfigMap catalyst-infra/machine-images
	defaultComp string              // the default Composition the definition names
	compPack    string              // the pack whose Composition is installed, "" for the provider's
	revision    string              // the GITOPS_REVISION the Kustomization provider-pack substitutes
	raw         bool                // the Composition is installed as committed: no variable substituted
	comp        func(o kube.Object) // a change of the installed Composition
	collide     bool                // a Workspace of every name exists before the walk

	// The Git host. answers holds, by operation (create, update, delete, or
	// read for the contents route), the answers it gives in turn, the last
	// one repeating: an HTTP status, "" for the real answer, "lost" for a
	// commit made whose answer never arrives, "curl7" for no connection.
	files   map[string]g04File // path to the file on main
	blobs   int
	commits []g04Commit
	answers map[string][]string
	strip   string // "file" or "commit": the part of a commit's answer left empty or out

	// The faults of Crossplane and the Workspace controller.
	lingers     bool   // the node of a destroyed machine stays, NotReady (no cloud controller manager)
	npNotReady  bool   // the NodePool is Ready=False
	notSynced   bool   // the Workspace is Synced=False
	wsNotReady  bool   // the Workspace is Ready=False
	composite   string // the composite the Workspace names, "" for the pool
	noOutput    bool   // the NodePool has no status.nodeNames
	wrongOutput bool   // the last name of status.nodeNames is another node's
	extra       bool   // the Workspace makes one machine more than the file asks, never Ready
	npStays     bool   // the NodePool stays after the file is deleted
	wsStays     bool   // the Workspace stays after the file is deleted
	notReady    string // the status of the Ready condition of the pool's nodes, "" for True
	replaces    bool   // a change of replicas replaces every machine
	baseGone    bool   // a node of the bootstrap pool goes when the pool is made
	baseAdded   bool   // a node without the pool's label joins when the pool is made
	failing     int    // the cluster reads after the first commit that get no answer

	// The state of the cluster.
	lag, reads      int
	pending         bool
	pool, workspace bool         // the NodePool and its Workspace exist
	named           string       // the name of the NodePool and its Workspace: the pool of the file applied last
	machines        []cldG04Node // the pool's machines, in index order
	lingering       []cldG04Node
	uids            int
}

type g04File struct{ content, sha string }

type g04Commit struct {
	operation, path, content, changeID string
}

func newG04World(t *testing.T, provider string) *g04World {
	return &g04World{t: t, provider: provider, lag: 2, files: map[string]g04File{}, answers: map[string][]string{},
		vars:     map[string]string{"PROVIDER": provider, "SOVEREIGN_FQDN": "t42.omani.works"},
		contract: "nodepool", defaultComp: "nodepool-native", revision: "v0.1.7",
		folder: "./clusters/t42.omani.works/regions/me-east-215-a",
		facts:  map[string]any{"region_code": "mea", "sovereign_fqdn": "t42.omani.works", "deployment_id": "d1"},
		inputs: map[string]any{"default_worker_flavor": "s7n.large.4", "regions": []any{
			map[string]any{"code": "meb", "worker_size": "c7n.xlarge.2"},
			map[string]any{"code": "mea", "worker_size": "m7n.xlarge.8"},
		}},
		base: []cldG04Node{
			{name: "sov-cp-0", uid: "u-cp-0", ready: true},
			{name: "sov-worker-0", uid: "u-w-0", ready: true},
			{name: "sov-worker-1", uid: "u-w-1", ready: true},
		},
	}
}

// g04Policy is the retry of the removal without real waits; sleeps records
// the waits asked.
func g04Policy(sleeps *[]time.Duration) *retry.Policy {
	return &retry.Policy{Attempts: 5, FirstWait: 2 * time.Second, Budget: 2 * time.Minute,
		Sleep: func(_ context.Context, d time.Duration) error {
			*sleeps = append(*sleeps, d)
			return nil
		}}
}

func g04JSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// g04Next is the next answer of the operation op.
func (w *g04World) g04Next(op string) string {
	seq := w.answers[op]
	if len(seq) == 0 {
		return ""
	}
	if len(seq) > 1 {
		w.answers[op] = seq[1:]
	}
	return seq[0]
}

// kubectl answers the questions of the check as kubectl and the curl in
// catalyst-api do. A question it does not know fails the test.
func (w *g04World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // kubectl with a cancelled context does not start
	}
	if r.ID != "region-a" {
		w.t.Errorf("asked region %s; the check runs in the first region", r.ID)
	}
	joined := strings.Join(args, " ")
	configMap := regexp.MustCompile(`^get configmap ([a-z-]+) -n ([a-z-]+) -o json$`).FindStringSubmatch(joined)
	switch {
	case configMap != nil:
		return w.configMap(configMap[2], configMap[1])
	case joined == "get kustomizations.kustomize.toolkit.fluxcd.io sovereign-region -n flux-system -o json":
		return g04JSON(w.t, map[string]any{"spec": map[string]any{"path": w.folder}}), nil
	case joined == "get compositeresourcedefinitions.apiextensions.crossplane.io "+w.contract+"s.compose.openova.io -o json":
		spec := map[string]any{"group": "compose.openova.io"}
		if w.defaultComp != "" {
			spec["defaultCompositionRef"] = map[string]any{"name": w.defaultComp}
		}
		return g04JSON(w.t, map[string]any{"spec": spec}), nil
	case len(args) == 5 && args[0] == "get" && args[1] == "compositions.apiextensions.crossplane.io" && args[3] == "-o" && args[4] == "json":
		return w.composition(r, args[2])
	case len(args) == 8 && args[0] == "get" && (args[1] == cldG04Pools || args[1] == cldG04Workspaces) && strings.Join(args[3:], " ") == "-n catalyst-infra --ignore-not-found -o json":
		if err := w.read(r, joined); err != nil {
			return nil, err
		}
		if args[1] == cldG04Pools {
			return w.poolJSON(args[2]), nil
		}
		return w.workspaceJSON(args[2]), nil
	case joined == "get nodes -o json":
		if err := w.read(r, joined); err != nil {
			return nil, err
		}
		return w.nodesJSON(), nil
	case len(args) == 9 && strings.Join(args[:8], " ") == "-n catalyst-system exec -i deploy/catalyst-api -- sh -c" && args[8] == cldG04Write:
		return w.change(r, stdin)
	case len(args) == 10 && strings.Join(args[:7], " ") == "-n catalyst-system exec deploy/catalyst-api -- sh -c" && args[7] == cldG04Read && args[8] == "sh":
		return w.contents(r, args[9])
	}
	w.t.Errorf("unexpected kubectl %q", joined)
	return nil, errors.New("unexpected question")
}

func (w *g04World) configMap(ns, name string) ([]byte, error) {
	if name == w.noConfigMap {
		return nil, fmt.Errorf(`kubectl: Error from server (NotFound): configmaps %q not found`, name)
	}
	var data map[string]string
	switch ns + "/" + name {
	case "flux-system/sovereign-variables":
		data = w.vars
	case "catalyst-infra/machine-images": // gate check INF-G03 reads it
		data = map[string]string{"machine-images.auto.tfvars.json": string(g04JSON(w.t, w.images))}
	case "catalyst-infra/infrastructure-facts":
		data = map[string]string{"facts.auto.tfvars.json": string(g04JSON(w.t, w.facts))}
	case "catalyst-infra/sovereign-base-inputs":
		data = map[string]string{"inputs.auto.tfvars.json": string(g04JSON(w.t, w.inputs))}
	default:
		w.t.Errorf("unexpected ConfigMap %s/%s", ns, name)
	}
	return g04JSON(w.t, map[string]any{"data": data}), nil
}

// composition is the Composition of the name as the API server holds it:
// the pack's file of this repository, with the variables the Kustomization
// provider-pack substitutes. A pack of this test without a Composition of its
// own gets the local one with its module path.
func (w *g04World) composition(r kube.Region, name string) ([]byte, error) {
	if name != w.contract+"-native" {
		return nil, fmt.Errorf(`[%s] kubectl get %s %s -o json: exit status 1: Error from server (NotFound): %s %q not found`, r.ID, cldG04Compositions, name, cldG04Compositions, name)
	}
	pack := cmp.Or(w.compPack, w.provider)
	src := pack
	if pack != "huawei" && pack != "local" {
		src = "local"
	}
	b, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "clusters", "_template", "providers", src, "compositions", w.contract+"-native.yaml")))
	if err != nil {
		w.t.Errorf("the Composition of the pack %s: %v", src, err)
		return nil, err
	}
	s := strings.ReplaceAll(string(b), "/infra/providers/"+src+"/", "/infra/providers/"+pack+"/")
	if !w.raw {
		s = strings.NewReplacer("${GITOPS_REPO_URL}", g04Gitea, "${GITOPS_REVISION}", w.revision).Replace(s)
	}
	tree, err := bornLocalYAML([]byte(s))
	if err != nil {
		w.t.Errorf("the Composition of the pack %s: %v", src, err)
		return nil, err
	}
	o, _ := tree.(map[string]any)
	if w.comp != nil {
		w.comp(o)
	}
	return g04JSON(w.t, o), nil
}

// g04Resources is the list of composed resources of a Composition of one
// pipeline step.
func g04Resources(o kube.Object) []any {
	steps, _ := o.Get("spec", "pipeline").([]any)
	step, _ := steps[0].(map[string]any)
	input, _ := step["input"].(map[string]any)
	resources, _ := input["resources"].([]any)
	return resources
}

// g04SetResources replaces the list of composed resources.
func g04SetResources(o kube.Object, resources []any) {
	steps, _ := o.Get("spec", "pipeline").([]any)
	step, _ := steps[0].(map[string]any)
	input, _ := step["input"].(map[string]any)
	input["resources"] = resources
}

// change is the change-files route of the Git host.
func (w *g04World) change(r kube.Region, stdin io.Reader) ([]byte, error) {
	var body struct {
		Branch, Message string
		Files           []map[string]string
	}
	if err := json.NewDecoder(stdin).Decode(&body); err != nil || body.Branch != "main" || len(body.Files) != 1 {
		w.t.Errorf("change %+v (%v); want one file on main", body, err)
		return []byte(`{"message":"bad request"}` + "\n400"), nil
	}
	m := regexp.MustCompile(`^(.{1,72})\n\nChange-Id: ([0-9A-HJKMNP-TV-Z]{26})\nRequested-By: acceptance-sovereign\nRequested-Via: api\n$`).FindStringSubmatch(body.Message)
	if m == nil {
		w.t.Errorf("commit message %q is not of the form of contract C4", body.Message)
	}
	f := body.Files[0]
	op, path := f["operation"], f["path"]
	answer := w.g04Next(op)
	switch answer {
	case "", "lost":
	case "curl7":
		return nil, fmt.Errorf("[%s] kubectl -n catalyst-system exec -i deploy/catalyst-api: exit status 7: %s", r.ID, g04Curl7)
	default:
		return []byte(`{"message":"boom"}` + "\n" + answer), nil
	}
	old, exists := w.files[path]
	switch {
	case op == "create" && exists:
		return []byte(`{"message":"repository file already exists"}` + "\n422"), nil
	case op != "create" && (!exists || f["sha"] != old.sha):
		return []byte(`{"message":"sha does not match"}` + "\n409"), nil
	}
	content, err := base64.StdEncoding.DecodeString(f["content"])
	if err != nil {
		w.t.Errorf("content of %s: %v", path, err)
	}
	c := g04Commit{operation: op, path: path, content: string(content)}
	if m != nil {
		c.changeID = m[2]
	}
	w.commits = append(w.commits, c)
	w.pending, w.reads = true, 0
	files := "[null]"
	if op == "delete" {
		delete(w.files, path)
	} else {
		w.blobs++
		sha := fmt.Sprintf("b%d", w.blobs)
		w.files[path] = g04File{content: string(content), sha: sha}
		files = fmt.Sprintf(`[{"sha":%q}]`, sha)
	}
	if answer == "lost" {
		return nil, fmt.Errorf("[%s] kubectl -n catalyst-system exec -i deploy/catalyst-api: exit status 1: error: unexpected EOF", r.ID)
	}
	out := map[string]string{"": fmt.Sprintf(`{"files":%s,"commit":{"sha":"c%d"}}`, files, len(w.commits)),
		"file": fmt.Sprintf(`{"files":[{}],"commit":{"sha":"c%d"}}`, len(w.commits)), "commit": `{"files":` + files + `}`}
	return []byte(out[w.strip] + "\n201"), nil
}

// contents is the contents route of the Git host for one file on main.
func (w *g04World) contents(r kube.Region, path string) ([]byte, error) {
	switch answer := w.g04Next("read"); answer {
	case "":
	case "curl7":
		return nil, fmt.Errorf("[%s] kubectl -n catalyst-system exec deploy/catalyst-api: exit status 7: %s", r.ID, g04Curl7)
	case "forbidden":
		return nil, fmt.Errorf(`[%s] kubectl -n catalyst-system exec deploy/catalyst-api: exit status 1: Error from server (Forbidden): pods "catalyst-api-0" is forbidden: cannot create resource "pods/exec"`, r.ID)
	default:
		return []byte(`{"message":"boom"}` + "\n" + answer), nil
	}
	if f, ok := w.files[path]; ok {
		return []byte(fmt.Sprintf(`{"path":%q,"sha":%q}`, path, f.sha) + "\n200"), nil
	}
	return []byte(`{"message":"GetContentsOrList"}` + "\n404"), nil
}

// read is one read of the cluster: lag reads after a commit Crossplane and
// the controller have applied it. After the first commit, the first failing
// reads get no answer.
func (w *g04World) read(r kube.Region, joined string) error {
	if len(w.commits) > 0 && w.failing > 0 {
		w.failing--
		return fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, joined, g04TLS)
	}
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.apply()
	}
	return nil
}

var (
	g04NameLine     = regexp.MustCompile(`(?m)^  name: (\S+)$`)
	g04ReplicasLine = regexp.MustCompile(`(?m)^  replicas: (\d+)$`)
	// g04Placeholder is a placeholder a writer fills, such as __NAME__.
	g04Placeholder = regexp.MustCompile(`__[A-Z_]+__`)
)

func (w *g04World) apply() {
	var file string
	for _, f := range w.files {
		file = f.content
	}
	destroy := func(n cldG04Node) {
		if w.lingers {
			n.ready = false
			w.lingering = append(w.lingering, n)
		}
	}
	if file == "" {
		w.pool, w.workspace = w.npStays, w.wsStays
		for _, n := range w.machines {
			destroy(n)
		}
		w.machines = nil
		return
	}
	name, replicas := g04NameLine.FindStringSubmatch(file), g04ReplicasLine.FindStringSubmatch(file)
	if name == nil || replicas == nil {
		w.t.Errorf("the committed file has no name or replicas:\n%s", file)
		return
	}
	w.pool, w.workspace, w.named = true, true, name[1]
	want, _ := strconv.Atoi(replicas[1])
	if w.extra {
		want++
	}
	switch {
	case w.baseGone && len(w.base) == 3:
		w.base = w.base[:2]
	case w.baseAdded && len(w.base) == 3:
		w.base = append(w.base, cldG04Node{name: "sov-worker-2", uid: "u-w-2", ready: true})
	}
	if w.replaces && len(w.machines) > 0 && len(w.machines) != want {
		for _, n := range w.machines {
			destroy(n)
		}
		w.machines = nil
	}
	for len(w.machines) > want {
		destroy(w.machines[len(w.machines)-1])
		w.machines = w.machines[:len(w.machines)-1]
	}
	for len(w.machines) < want {
		w.uids++
		w.machines = append(w.machines, cldG04Node{name: fmt.Sprintf("sov-%s-%d", name[1], len(w.machines)),
			uid: fmt.Sprintf("u-pool-%d", w.uids), pool: name[1], ready: w.notReady == "" && (!w.extra || len(w.machines) != want-1)})
	}
}

func g04Condition(kind, status, reason, message string) map[string]any {
	return map[string]any{"type": kind, "status": status, "reason": reason, "message": message}
}

// poolJSON is the NodePool: Crossplane copies the Workspace's output
// node_names, the names of the machines, to status.nodeNames. Only the pool
// of the committed file exists.
func (w *g04World) poolJSON(name string) []byte {
	if !w.pool || name != w.named {
		return nil // --ignore-not-found prints nothing
	}
	ready := g04Condition("Ready", "True", "Available", "")
	if w.npNotReady {
		ready = g04Condition("Ready", "False", "Creating", "Unready resources: workspace")
	}
	status := map[string]any{"conditions": []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), ready}}
	if !w.noOutput {
		names := []any{}
		for _, n := range w.machines {
			names = append(names, n.name)
		}
		if w.wrongOutput && len(names) > 0 {
			names[len(names)-1] = "sov-other-0"
		}
		status["nodeNames"] = names
	}
	return g04JSON(w.t, map[string]any{"apiVersion": cldG04API, "kind": "NodePool",
		"metadata": map[string]any{"name": name, "namespace": "catalyst-infra"}, "status": status})
}

// workspaceJSON is the Workspace the Composition names as the pool.
func (w *g04World) workspaceJSON(name string) []byte {
	if !w.workspace || name != w.named {
		if w.collide {
			return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra",
				"labels": map[string]any{"compose.openova.io/workspace-class": "unit"}}})
		}
		return nil
	}
	synced := g04Condition("Synced", "True", "ReconcileSuccess", "")
	if w.notSynced {
		synced = g04Condition("Synced", "False", "ReconcileError", "cannot run plan: boom")
	}
	ready := g04Condition("Ready", "True", "Available", "")
	if w.wsNotReady {
		ready = g04Condition("Ready", "False", "Creating", "")
	}
	return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra",
		"labels": map[string]any{cldG04Composite: cmp.Or(w.composite, name), "compose.openova.io/workspace-class": "unit"}},
		"status": map[string]any{"conditions": []any{synced, ready}}})
}

func (w *g04World) nodesJSON() []byte {
	items := []any{}
	all := append(append(append([]cldG04Node{}, w.base...), w.machines...), w.lingering...)
	for _, n := range all {
		labels := map[string]any{"kubernetes.io/os": "linux"}
		if n.pool != "" {
			labels[cldG04PoolLabel] = n.pool
		}
		status := "True"
		if !n.ready {
			status = cmp.Or(w.notReady, "False")
		}
		items = append(items, map[string]any{"metadata": map[string]any{"name": n.name, "uid": n.uid, "labels": labels},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "MemoryPressure", "status": "False"}, map[string]any{"type": "Ready", "status": status}}}})
	}
	return g04JSON(w.t, map[string]any{"items": items})
}

// g04Root is a checkout with the node pool templates of both packs of this
// repository, and packs whose templates the writer must refuse or takes.
func g04Root(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(pack, template string) {
		dir := filepath.Join(root, "infra", "providers", pack, "workspaces")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "nodepool.yaml"), []byte(template), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	local := ""
	for _, pack := range []string{"local", "huawei"} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "workspaces", "nodepool.yaml")))
		if err != nil {
			t.Fatal(err)
		}
		write(pack, string(b))
		if pack == "local" {
			local = string(b)
		}
	}
	edit := func(pack, old, new string) {
		if !strings.Contains(local, old) {
			t.Fatalf("the local template lacks %q", old)
		}
		write(pack, strings.Replace(local, old, new, 1))
	}
	edit("ownlabels", "\nmetadata:\n", "\nmetadata:\n  labels:\n    a: b\n")
	write("twodocs", local+"---\nkind: Other\n")
	edit("nometadata", "\nmetadata:\n", "\nmeta:\n")
	edit("leftover", `zone: "__ZONE__"`, `zone: "__AZ__"`)
	write("unsubstituted", local+"# ${SOVEREIGN_FQDN}\n")
	edit("otherkind", "\nkind: NodePool\n", "\nkind: Workspace\n")
	edit("othernamespace", "  namespace: catalyst-infra\n", "  namespace: default\n")
	edit("fixedflavor", `flavor: "__FLAVOR__"`, `flavor: "small"`)
	edit("fixedreplicas", "replicas: __REPLICAS__", "replicas: 3")
	edit("duptaints", "  taints: []\n", "  taints:\n    - key: a\n      effect: NoSchedule\n    - key: a\n      value: b\n      effect: NoSchedule\n")
	edit("twotaints", "  taints: []\n", "  taints:\n    - key: a\n      effect: NoSchedule\n    - key: a\n      effect: NoExecute\n")
	edit("taintsmap", "  taints: []\n", "  taints: {}\n")
	return root
}

// g04Statuses is the status letters of the steps of a run: P, F or S.
func g04Statuses(r *runner) (string, []string) {
	letters, skips := "", []string{}
	for _, s := range r.run.Steps {
		letters += s.Status[:1]
		if s.Status == Skip {
			skips = append(skips, s.ID+": "+s.Error)
		}
	}
	return letters, skips
}

func TestCLDG04Registered(t *testing.T) {
	c, ok := registry[cldG04ID].(cldG04Check)
	if !ok || cldG04ID != "CLD-G04" {
		t.Fatalf("the registry must hold the check CLD-G04")
	}
	if c.kubectl == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second {
		t.Errorf("the registered check waits %s every %s (kubectl set: %t); want 30m0s every 15s", c.wait, c.interval, c.kubectl != nil)
	}
	if c.git == nil || c.git.Attempts != 5 || c.git.FirstWait != 2*time.Second || c.git.Budget != 2*time.Minute || c.git.Sleep != nil || c.git.Now != nil {
		t.Errorf("the registered removal retries by %+v; want 5 attempts, a first wait of 2s, a budget of 2m, real waits and clock", c.git)
	}
}

func TestCLDG04Walk(t *testing.T) {
	root := g04Root(t)
	pathRE := regexp.MustCompile(`^clusters/t42\.omani\.works/regions/me-east-215-a/platform/infrastructure/nodepools/(g04-[0-9]{6}-[0-9a-f]{4})\.yaml$`)
	all := "create update update delete"
	rows := []struct {
		name, provider string
		world          func(w *g04World)
		want           string   // the status of steps 1 to 6
		errs           []string // a part of the error of each failed step, in order
		commits        string   // the operations committed
		flavor         string   // the flavor committed, "" for m7n.xlarge.8
		failedReads    int      // the reads of step 2 that failed
	}{
		{name: "a Huawei pool is added, scaled and removed", provider: "huawei", want: "PPPPPP", commits: all},
		{name: "a local pool is added, scaled and removed", provider: "local", want: "PPPPPP", commits: all},
		{name: "a region without worker_size takes default_worker_flavor", provider: "huawei", want: "PPPPPP", commits: all, flavor: "s7n.large.4", world: func(w *g04World) { w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": ""}} }},
		{name: "two taints of one key and different effects", provider: "twotaints", want: "PPPPPP", commits: all},
		{name: "reads that fail do not end the wait", provider: "huawei", want: "PPPPPP", commits: all, failedReads: 3, world: func(w *g04World) { w.failing = 3 }},
		{name: "the answer of the delete is lost", provider: "huawei", want: "PPPPPP", commits: all, world: func(w *g04World) { w.answers["delete"] = []string{"lost"} }},
		{name: "a 500 of the delete is retried", provider: "local", want: "PPPPPP", commits: all, world: func(w *g04World) { w.answers["delete"] = []string{"500", ""} }},
		{name: "the cluster gives no answer after the first commit", provider: "huawei", want: "PFSSFF", commits: "create delete", world: func(w *g04World) { w.failing = 1 << 30 },
			errs: []string{`timed out after 100ms; last observed: a read failed: [region-a] kubectl get nodepools.compose.openova.io g04-`, g04TLS,
				`timed out after 100ms; last observed: a read failed: [region-a] kubectl get nodepools.compose.openova.io g04-`, g04TLS,
				`[region-a] kubectl get nodes -o json: exit status 1: ` + g04TLS}},
		{name: "the node of a destroyed machine stays", provider: "local", want: "PPPFFP", commits: all, world: func(w *g04World) { w.lingers = true },
			errs: []string{`timed out after 100ms; last observed: the NodePool is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), status.nodeNames ["sov-g04-`,
				`-0"]; the Workspace is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), composed by "g04-`, `"; the pool has 2 nodes [sov-g04-`, `-0 (Ready), sov-g04-`, `-1 (NotReady)]`,
				`timed out after 100ms; last observed: the NodePool does not exist; the Workspace does not exist; the pool has 2 nodes [sov-g04-`, `-0 (NotReady), sov-g04-`, `-1 (NotReady)]`}},
		{name: "the NodePool is not Ready", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.npNotReady = true },
			errs: []string{`the NodePool is Synced=True (ReconcileSuccess: ), Ready=False (Creating: Unready resources: workspace), status.nodeNames ["sov-g04-`, `-0 (Ready)]`}},
		{name: "the Workspace is not Synced", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.notSynced = true },
			errs: []string{`the Workspace is Synced=False (ReconcileError: cannot run plan: boom), Ready=True (Available: ), composed by "g04-`, `"; the pool has 1 nodes [sov-g04-`, `-0 (Ready)]`}},
		{name: "the Workspace is not Ready", provider: "local", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.wsNotReady = true },
			errs: []string{`the Workspace is Synced=True (ReconcileSuccess: ), Ready=False (Creating: ), composed by "g04-`}},
		{name: "the Workspace is not the pool's", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.composite = "g04-other" },
			errs: []string{`composed by "g04-other"; the pool has 1 nodes [sov-g04-`}},
		{name: "the NodePool has no status.nodeNames", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.noOutput = true },
			errs: []string{`status.nodeNames []; the Workspace is Synced=True`}},
		{name: "status.nodeNames names another node", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.wrongOutput = true },
			errs: []string{`status.nodeNames ["sov-other-0"]; the Workspace is`, `the pool has 1 nodes [sov-g04-`, `-0 (Ready)]`}},
		{name: "a machine more than the file asks", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.extra = true },
			errs: []string{`-1"]; the Workspace is`, `the pool has 2 nodes [sov-g04-`, `-0 (Ready), sov-g04-`, `-1 (NotReady)]`}},
		{name: "the pool's node is not Ready", provider: "local", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.notReady = "False" }, errs: []string{`-0 (NotReady)]`}},
		{name: "the pool's node is of unknown readiness", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.notReady = "Unknown" }, errs: []string{`-0 (NotReady)]`}},
		{name: "the NodePool stays after the delete", provider: "huawei", want: "PPPPFP", commits: all, world: func(w *g04World) { w.npStays = true },
			errs: []string{`timed out after 100ms; last observed: the NodePool is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), status.nodeNames []; the Workspace does not exist; the pool has 0 nodes []`}},
		{name: "the Workspace stays after the delete", provider: "huawei", want: "PPPPFP", commits: all, world: func(w *g04World) { w.wsStays = true },
			errs: []string{`timed out after 100ms; last observed: the NodePool does not exist; the Workspace is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), composed by "g04-`, `"; the pool has 0 nodes []`}},
		{name: "scaling replaces the node of step 2", provider: "huawei", want: "PPFSPP", commits: "create update delete", world: func(w *g04World) { w.replaces = true }, errs: []string{"; the node of step 2 is not one of them"}},
		{name: "a node of the bootstrap pool goes", provider: "huawei", want: "PPPPPF", commits: all, world: func(w *g04World) { w.baseGone = true },
			errs: []string{`the nodes without the label catalyst.openova.io/pool=g04-`, `changed during the walk: gone ["sov-worker-1"], added []`}},
		{name: "a node joins the bootstrap pool", provider: "local", want: "PPPPPF", commits: all, world: func(w *g04World) { w.baseAdded = true }, errs: []string{`changed during the walk: gone [], added ["sov-worker-2"]`}},
		{name: "the Git host refuses the create", provider: "huawei", want: "PFSSPP", commits: "", world: func(w *g04World) { w.answers["create"] = []string{"500"} },
			errs: []string{`the Git host answers 500 to the create of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/nodepools/g04-`, `.yaml, want 201: "{\"message\":\"boom\"}"`}},
		{name: "the answer of the create is lost", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.answers["create"] = []string{"lost", ""} },
			errs: []string{`[region-a] kubectl -n catalyst-system exec -i deploy/catalyst-api: exit status 1: error: unexpected EOF`}},
		{name: "the Git host refuses an update", provider: "huawei", want: "PPFSPP", commits: "create delete", world: func(w *g04World) { w.answers["update"] = []string{"409"} }, errs: []string{"the Git host answers 409 to the update of"}},
		{name: "the Git host refuses the delete", provider: "huawei", want: "PPPPFP", commits: "create update update", world: func(w *g04World) { w.answers["delete"] = []string{"403"} },
			errs: []string{`the Git host answers 403 to the delete of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/nodepools/g04-`, `.yaml, want 201: "{\"message\":\"boom\"}"`}},
		{name: "the file cannot be read before the delete", provider: "huawei", want: "PPPPFP", commits: "create update update", world: func(w *g04World) { w.answers["read"] = []string{"500"} },
			errs: []string{`.yaml, the Git host answers 500: "{\"message\":\"boom\"}" (still failing after 5 attempts in 0s)`}},
		{name: "the contents answer names no blob", provider: "huawei", want: "PPPPFP", commits: "create update update", world: func(w *g04World) { w.answers["read"] = []string{"200"} }, errs: []string{`.yaml names no blob: "{\"message\":\"boom\"}"`}},
		{name: "the Git host's answer names no blob", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.strip = "file" },
			errs: []string{`the Git host's answer names no blob of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/nodepools/g04-`, `.yaml: "{\"files\":[{}],\"commit\":{\"sha\":\"c1\"}}"`}},
		{name: "the Git host's answer names no commit", provider: "huawei", want: "PFSSFP", commits: "create delete", world: func(w *g04World) { w.strip = "commit" },
			errs: []string{`the Git host answers 201 to the create of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/nodepools/g04-`,
				`.yaml but names no commit: "{\"files\":[{\"sha\":\"b1\"}]}"`, `the Git host answers 201 to the delete of`, `but names no commit: "{\"files\":[null]}"`}},
		{name: "no PROVIDER", provider: "", want: "FSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is "", not the name of a provider pack`}},
		{name: "a PROVIDER that is no pack name", provider: "../huawei", want: "FSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is "../huawei"`}},
		{name: "a pack without a node pool template", provider: "hetzner", want: "FSSSSS", errs: []string{"the pack hetzner has no node pool template"}},
		{name: "no SOVEREIGN_FQDN", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.vars["SOVEREIGN_FQDN"] = "t42" }, errs: []string{`SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is "t42", not a domain name`}},
		{name: "the region folder of another Sovereign", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.folder = "./clusters/t41.omani.works/regions/me-east-215-a" },
			errs: []string{`the Kustomization flux-system/sovereign-region applies "./clusters/t41.omani.works/regions/me-east-215-a", want ./clusters/t42.omani.works/regions/<region-id>`}},
		{name: "a region folder below a region", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.folder = "./clusters/t42.omani.works/regions/me-east-215-a/platform" }, errs: []string{`applies "./clusters/t42.omani.works/regions/me-east-215-a/platform"`}},
		{name: "facts without region_code", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { delete(w.facts, "region_code") }, errs: []string{"the facts of ConfigMap catalyst-infra/infrastructure-facts have no region_code"}},
		{name: "inputs without the region", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.facts["region_code"] = "mec" }, errs: []string{"the regions of the bootstrap inputs have no entry with the code mec of the facts"}},
		{name: "a region of the local pack without worker_size", provider: "local", want: "FSSSSS", world: func(w *g04World) {
			delete(w.inputs, "default_worker_flavor")
			w.inputs["regions"] = []any{map[string]any{"code": "mea"}}
		}, errs: []string{`the bootstrap inputs give the workers of region mea the flavor "", not a flavor name`}},
		{name: "a worker_size that is no flavor name", provider: "huawei", want: "FSSSSS", world: func(w *g04World) {
			w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": "m7n xlarge"}}
		}, errs: []string{`the flavor "m7n xlarge", not a flavor name`}},
		{name: "no ConfigMap sovereign-base-inputs", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.noConfigMap = "sovereign-base-inputs" }, errs: []string{`configmaps "sovereign-base-inputs" not found`}},
		{name: "the definition names no default Composition", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.defaultComp = "" }, errs: []string{"the definition nodepools.compose.openova.io names no default Composition"}},
		{name: "the default Composition is not installed", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.defaultComp = "nodepool-other" },
			errs: []string{`Error from server (NotFound): compositions.apiextensions.crossplane.io "nodepool-other" not found`}},
		{name: "the default Composition composes another kind", provider: "local", want: "FSSSSS", world: func(w *g04World) {
			w.comp = func(o kube.Object) { o.Get("spec", "compositeTypeRef").(map[string]any)["kind"] = "XNetwork" }
		}, errs: []string{`the Composition nodepool-native, the default of nodepools.compose.openova.io, composes "XNetwork" of "compose.openova.io/v1alpha1", not NodePool of compose.openova.io/v1alpha1`}},
		{name: "without sovereign-release the module has no revision", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.revision = "" },
			errs: []string{`the Composition nodepool-native gives the pool's Workspace the module "git::` + g04Gitea + `//infra/providers/huawei/day2/nodepool?ref=", want git::<Git address>//infra/providers/huawei/day2/nodepool?ref=<revision>`}},
		{name: "the Composition installed with its variables", provider: "local", want: "FSSSSS", world: func(w *g04World) { w.raw = true },
			errs: []string{`the module "git::${GITOPS_REPO_URL}//infra/providers/local/day2/nodepool?ref=${GITOPS_REVISION}"`}},
		{name: "the Composition of another pack", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.compPack = "local" },
			errs: []string{`the module "git::` + g04Gitea + `//infra/providers/local/day2/nodepool?ref=v0.1.7", want git::<Git address>//infra/providers/huawei/day2/nodepool?ref=<revision>`}},
		{name: "a Composition of two Workspaces", provider: "huawei", want: "FSSSSS", world: func(w *g04World) {
			w.comp = func(o kube.Object) { g04SetResources(o, append(g04Resources(o), g04Resources(o)[0])) }
		}, errs: []string{`the Composition nodepool-native makes 2 Workspaces, modules ["git::`, `want one`}},
		{name: "a Composition of no Workspace", provider: "huawei", want: "FSSSSS", world: func(w *g04World) {
			w.comp = func(o kube.Object) { g04Resources(o)[0].(map[string]any)["base"].(map[string]any)["kind"] = "Object" }
		}, errs: []string{`the Composition nodepool-native makes 0 Workspaces, modules []; want one`}},
		{name: "a Workspace of the pool's name exists", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.collide = true },
			errs: []string{`a Workspace catalyst-infra/g04-`, ` exists: a pool's Workspace takes the pool's name, so no pool is named as a Workspace of the namespace`}},
		{name: "a template with labels of its own", provider: "ownlabels", want: "FSSSSS", errs: []string{`the template of the pack ownlabels makes a file the writer refuses: it is not one YAML document the writer reads (line `, ` is no new key of the mapping it is in)`}},
		{name: "a template with a second document", provider: "twodocs", want: "FSSSSS", errs: []string{`the template of the pack twodocs makes a file the writer refuses: it is not one YAML document the writer reads (line `}},
		{name: "a template without metadata", provider: "nometadata", want: "FSSSSS", errs: []string{`the template of the pack nometadata has 0 lines "metadata:", want 1`}},
		{name: "a template with a placeholder the writer does not know", provider: "leftover", want: "FSSSSS", errs: []string{"the template of the pack leftover holds __AZ__, which the writer does not replace"}},
		{name: "a template with a variable the writer does not know", provider: "unsubstituted", want: "FSSSSS", errs: []string{"the template of the pack unsubstituted holds ${SOVEREIGN_FQDN}, which the writer does not replace"}},
		{name: "a template of another kind", provider: "otherkind", want: "FSSSSS", errs: []string{`the template of the pack otherkind makes a file the writer refuses: it is a "Workspace" of "compose.openova.io/v1alpha1", not a NodePool of compose.openova.io/v1alpha1`}},
		{name: "a template of another namespace", provider: "othernamespace", want: "FSSSSS", errs: []string{`it names the pool "g04-`, `" in "default", not g04-`, ` in catalyst-infra`}},
		{name: "a template with a flavor of its own", provider: "fixedflavor", want: "FSSSSS", errs: []string{`it gives flavor "small" and replicas "1", not "m7n.xlarge.8" and 1`}},
		{name: "a template with replicas of its own", provider: "fixedreplicas", want: "FSSSSS", errs: []string{`it gives flavor "m7n.xlarge.8" and replicas "3", not "m7n.xlarge.8" and 1`}},
		{name: "a template with one taint twice", provider: "duptaints", want: "FSSSSS", errs: []string{`the template of the pack duptaints makes a file the writer refuses: it gives the taint of key "a" and effect "NoSchedule" twice: a pool has one taint of a key and an effect`}},
		{name: "a template whose taints are no list", provider: "taintsmap", want: "FSSSSS", errs: []string{`the template of the pack taintsmap makes a file the writer refuses: its spec.taints is not a list`}},
		{name: "a region without nodes", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.base = nil }, errs: []string{"the region lists no node"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			w := newG04World(t, row.provider)
			if row.provider == "" {
				delete(w.vars, "PROVIDER")
			}
			if row.world != nil {
				row.world(w)
			}
			var sleeps []time.Duration
			c := cldG04Check{kubectl: w.kubectl, wait: 100 * time.Millisecond, interval: time.Millisecond, git: g04Policy(&sleeps)}
			r := runCheck(t, "cld-g04", c, &CheckContext{RepoRoot: root})
			got, skips := g04Statuses(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failedSteps(r), skips)
			}
			failed := failedSteps(r)
			if len(row.errs) > 0 {
				// The parts of a row are of its failed steps in order.
				joined := strings.Join(failed, "\n")
				at := 0
				for _, part := range row.errs {
					i := strings.Index(joined[at:], part)
					if i < 0 {
						t.Errorf("failed steps %q; want %q after offset %d", failed, part, at)
						break
					}
					at += i + len(part)
				}
			} else if len(failed) > 0 {
				t.Errorf("failed steps %q; the row names none", failed)
			}
			// A skipped step names the last step before it that ran.
			wantSkips, ran := []string{}, 0
			for i, letter := range row.want {
				if letter != 'S' {
					ran = i + 1
					continue
				}
				wantSkips = append(wantSkips, fmt.Sprintf("CLD-G04.%d: step %d must pass first", i+1, ran))
			}
			if strings.Join(skips, "|") != strings.Join(wantSkips, "|") {
				t.Errorf("skipped %q; want %q", skips, wantSkips)
			}
			ops := []string{}
			for _, cm := range w.commits {
				ops = append(ops, cm.operation)
			}
			if strings.Join(ops, " ") != row.commits {
				t.Errorf("commits %q; want %q", ops, row.commits)
			}
			if row.want[0] == 'F' {
				if len(w.commits)+len(w.files) != 0 {
					t.Errorf("step 1 failed, yet %d commits", len(w.commits))
				}
				return
			}
			module := "git::" + g04Gitea + "//infra/providers/" + row.provider + "/day2/nodepool?ref=v0.1.7"
			if ev := r.run.Steps[0].Evidence; ev["composition"] != "nodepool-native" || ev["module"] != module {
				t.Errorf("step 1 read the Composition %v of module %v; want nodepool-native of %s", ev["composition"], ev["module"], module)
			}
			if got := r.run.Steps[1].Evidence["failed_reads"]; row.want[1] == 'P' && got != row.failedReads {
				t.Errorf("step 2 counted %v failed reads; want %d", got, row.failedReads)
			}
			if len(w.files) != 0 && row.commits != "create update update" {
				t.Errorf("files left on main: %v", w.files)
			}
			g04Commits(t, w, cmp.Or(row.flavor, "m7n.xlarge.8"), pathRE)
		})
	}
}

// g04Commits checks the committed files: the path of the region folder, the
// NodePool of the pool with its values, the managed-by label and the change
// identifier of the commit message under metadata, and one pool name in
// every commit.
func g04Commits(t *testing.T, w *g04World, flavor string, pathRE *regexp.Regexp) {
	t.Helper()
	pool := ""
	replicas := []string{"1", "2", "1"}
	for i, cm := range w.commits {
		m := pathRE.FindStringSubmatch(cm.path)
		if m == nil {
			t.Fatalf("commit %d writes %q, not a node pool file of the region folder", i, cm.path)
		}
		if pool == "" {
			pool = m[1]
		}
		if m[1] != pool || len(cm.changeID) != 26 {
			t.Errorf("commit %d: pool %s, change identifier %q; want pool %s and 26 characters", i, m[1], cm.changeID, pool)
		}
		if cm.operation == "delete" {
			continue
		}
		want := "\napiVersion: compose.openova.io/v1alpha1\nkind: NodePool\nmetadata:\n" +
			"  labels:\n    app.kubernetes.io/managed-by: flux\n" +
			"  annotations:\n    catalyst.openova.io/change-id: \"" + cm.changeID + "\"\n" +
			"  name: " + pool + "\n  namespace: catalyst-infra\n" +
			"spec:\n  zone: \"\"\n  flavor: \"" + flavor + "\"\n  replicas: " + replicas[i] + "\n"
		if !strings.Contains(cm.content, want) {
			t.Errorf("commit %d (%s) lacks %q:\n%s", i, cm.operation, want, cm.content)
		}
		if strings.Contains(cm.content, "__") || strings.Contains(cm.content, "${") {
			t.Errorf("commit %d holds a placeholder:\n%s", i, cm.content)
		}
	}
}

// TestCLDG04Templates holds what the walk does not read of the
// Compositions nodepool-native: the Workspace each makes of a NodePool, its
// variable files and environment, and that every field of the pool reaches
// the module variable of its name. It holds the packs' NodePool templates too:
// a NodePool of catalyst-infra with the four placeholders and no other field.
func TestCLDG04Templates(t *testing.T) {
	facts := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "infrastructure-facts", "key": "facts.auto.tfvars.json"}}
	secret := map[string]any{"source": "SecretKey", "format": "JSON", "secretKeyRef": map[string]any{"name": "sovereign-base-secret-inputs", "key": "secret.auto.tfvars.json"}}
	inputs := map[string]any{"source": "ConfigMapKey", "format": "JSON", "configMapKeyRef": map[string]any{"name": "sovereign-base-inputs", "key": "inputs.auto.tfvars.json"}}
	env := []any{map[string]any{"name": "TF_VAR_k3s_token", "secretKeyRef": map[string]any{"name": "k3s-join", "key": "token"}}}
	// The field of the pool each module variable takes, its value before
	// the patch, and the transform of the patch.
	toJSON := []any{map[string]any{"type": "string", "string": map[string]any{"type": "Convert", "convert": "ToJson"}}}
	type field struct {
		from, initial string
		transforms    []any
	}
	toString := []any{map[string]any{"type": "convert", "convert": map[string]any{"toType": "string"}}}
	every := map[string]field{
		"pool_name":   {from: "metadata.name"},
		"flavor":      {from: "spec.flavor"},
		"replicas":    {from: "spec.replicas", transforms: toString},
		"zone":        {from: "spec.zone"},
		"node_labels": {from: "spec.labels", initial: "{}", transforms: toJSON},
		"node_taints": {from: "spec.taints", initial: "[]", transforms: toJSON},
	}
	outputs := map[string]string{"node_names": "status.nodeNames", "cloud_ids": "status.cloudIds"}
	same := func(a, b any) bool { return string(g04JSON(t, a)) == string(g04JSON(t, b)) }
	declared := regexp.MustCompile(`(?m)^(variable|output) "([a-z0-9_]+)"`)
	for pack, files := range map[string][]any{"local": {facts, secret, inputs}, "huawei": {facts, secret, inputs}, "aws": {facts, secret, inputs}} {
		t.Run(pack, func(t *testing.T) {
			// Both clouds have bounds (ADR-0066, ADR-0068); -1 is a pool
			// without them. The token its machines join with ends, and
			// reaches the environment of a pool with bounds alone (ADR-0079).
			fields := maps.Clone(every)
			join := map[string]string{}
			if pack != "local" {
				join["spec.forProvider.env[1]"] = "TF_VAR_join_token token"
				join["spec.forProvider.env[2]"] = "TF_VAR_join_token_expires expires"
				fields["min_replicas"] = field{from: "spec.minReplicas", initial: "-1", transforms: toString}
				fields["max_replicas"] = field{from: "spec.maxReplicas", initial: "-1", transforms: toString}
			}
			file := filepath.Join(cldG04Repo, "clusters", "_template", "providers", pack, "compositions", "nodepool-native.yaml")
			b, err := os.ReadFile(filepath.Clean(file))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "NodePort") {
				t.Errorf("%s names a NodePort", file)
			}
			tree, err := bornLocalYAML(b)
			if err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			o := kube.Object(tree.(map[string]any))
			module := map[string]bool{}
			for _, part := range []string{"variables.tf", "outputs.tf"} {
				tf, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "day2", "nodepool", part)))
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range declared.FindAllStringSubmatch(string(tf), -1) {
					module[m[1]+" "+m[2]] = true
				}
			}
			for _, c := range []struct {
				path []string
				want string
			}{
				{[]string{"apiVersion"}, "apiextensions.crossplane.io/v1"},
				{[]string{"kind"}, "Composition"},
				{[]string{"metadata", "name"}, "nodepool-native"},
				{[]string{"metadata", "labels", "compose.openova.io/contract"}, "nodepool"},
				{[]string{"metadata", "labels", "compose.openova.io/implementation"}, "native"},
				{[]string{"spec", "compositeTypeRef", "apiVersion"}, "compose.openova.io/v1alpha1"},
				{[]string{"spec", "compositeTypeRef", "kind"}, "NodePool"},
				{[]string{"spec", "mode"}, "Pipeline"},
			} {
				if got := o.Str(c.path...); got != c.want {
					t.Errorf("%s is %q; want %q", strings.Join(c.path, "."), got, c.want)
				}
			}
			steps := o.Objects("spec", "pipeline")
			if len(steps) != 1 || steps[0].Str("functionRef", "name") != "function-patch-and-transform" || steps[0].Str("input", "kind") != "Resources" || steps[0].Str("input", "apiVersion") != "pt.fn.crossplane.io/v1beta1" {
				t.Fatalf("the pipeline is not one step of function-patch-and-transform: %s", g04JSON(t, o.Get("spec", "pipeline")))
			}
			resources := steps[0].Objects("input", "resources")
			if len(resources) != 1 {
				t.Fatalf("the Composition makes %d resources; want the Workspace", len(resources))
			}
			base := kube.Object(resources[0].Get("base").(map[string]any))
			fp, _ := base.Get("spec", "forProvider").(map[string]any)
			keys := []string{}
			for k := range fp {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if base.Str("apiVersion") != "opentofu.m.upbound.io/v1beta1" || base.Str("kind") != "Workspace" ||
				!same(base.Get("metadata"), map[string]any{"labels": map[string]any{"compose.openova.io/workspace-class": "unit"}}) ||
				!same(base.Get("spec", "providerConfigRef"), map[string]any{"kind": "ClusterProviderConfig", "name": "cloud"}) ||
				!same(keys, []string{"env", "module", "source", "varFiles", "vars"}) || base.Str("spec", "forProvider", "source") != "Remote" {
				t.Errorf("the base is not a unit Workspace of the provider config cloud with source, module, vars, varFiles and env alone: %s", g04JSON(t, base))
			}
			if got, want := base.Str("spec", "forProvider", "module"), "git::${GITOPS_REPO_URL}//infra/providers/"+pack+"/day2/nodepool?ref=${GITOPS_REVISION}"; got != want {
				t.Errorf("module %q; want %q", got, want)
			}
			if !same(base.Get("spec", "forProvider", "varFiles"), files) {
				t.Errorf("varFiles %s; want %s", g04JSON(t, base.Get("spec", "forProvider", "varFiles")), g04JSON(t, files))
			}
			if !same(base.Get("spec", "forProvider", "env"), env) || !module["variable k3s_token"] {
				t.Errorf("env %s; want %s, a variable of the module", g04JSON(t, base.Get("spec", "forProvider", "env")), g04JSON(t, env))
			}
			vars := base.Objects("spec", "forProvider", "vars")
			// The last variable is no field of the pool: where the region pulls
			// from now, so that a node born after the switch never asks the
			// origin. No patch writes it.
			if n := len(vars) - 1; n < 0 || !same(vars[n], map[string]any{"key": "sovereign_consume", "value": "${SOVEREIGN_CONSUME:=origin}"}) || !module["variable sovereign_consume"] {
				t.Errorf("the last var is not the region's SOVEREIGN_CONSUME, a variable of the module: %s", g04JSON(t, vars))
			} else {
				vars = vars[:n]
			}
			if len(vars) != len(fields) {
				t.Errorf("%d vars of the pool's fields; want %d", len(vars), len(fields))
			}
			for i, v := range vars {
				f, ok := fields[v.Str("key")]
				if !ok || !module["variable "+v.Str("key")] || v.Str("value") != f.initial || slices.IndexFunc(vars, func(x kube.Object) bool { return x.Str("key") == v.Str("key") }) != i {
					t.Errorf("vars[%d] is %s: no pool field's variable of the module, a second, or not of value %q", i, g04JSON(t, v), f.initial)
				}
			}
			seen := map[string]int{}
			index := regexp.MustCompile(`^spec\.forProvider\.vars\[(\d+)\]\.value$`)
			for i, p := range resources[0].Objects("patches") {
				from, to := p.Str("fromFieldPath"), p.Str("toFieldPath")
				switch m := index.FindStringSubmatch(to); {
				case p.Str("type") == "FromCompositeFieldPath" && m != nil:
					n, _ := strconv.Atoi(m[1])
					key := ""
					if n < len(vars) {
						key = vars[n].Str("key")
					}
					f, ok := fields[key]
					if !ok || f.from != from || !same(p.Get("transforms"), f.transforms) {
						t.Errorf("patch %d writes %s, the variable %q, from %s with transforms %s; want from %q with %s", i, to, key, from, g04JSON(t, p.Get("transforms")), f.from, g04JSON(t, f.transforms))
					}
					seen[key]++
				case p.Str("type") == "FromCompositeFieldPath" && from == "spec.maxReplicas" && join[to] != "":
					name, key, _ := strings.Cut(join[to], " ")
					entry := map[string]any{"name": name, "secretKeyRef": map[string]any{"name": "k3s-join-pools", "key": key}}
					want := append(slices.Clone(toString), map[string]any{"type": "match", "match": map[string]any{"patterns": []any{map[string]any{"type": "regexp", "regexp": "^[0-9]", "result": entry}}}})
					if !same(p.Get("transforms"), want) || !module["variable "+strings.TrimPrefix(name, "TF_VAR_")] {
						t.Errorf("patch %d writes %s with transforms %s; want %s, a variable of the module", i, to, g04JSON(t, p.Get("transforms")), g04JSON(t, want))
					}
					seen[to]++
				case p.Str("type") == "FromCompositeFieldPath" && from == "metadata.name" && to == "metadata.name" && p.Get("transforms") == nil:
					seen["name"]++
				case p.Str("type") == "CombineFromComposite" && to == "metadata.annotations[crossplane.io/external-name]" &&
					same(p.Get("combine"), map[string]any{"variables": []any{map[string]any{"fromFieldPath": "metadata.namespace"}, map[string]any{"fromFieldPath": "metadata.name"}}, "strategy": "string", "string": map[string]any{"fmt": "%s-%s"}}):
					seen["external-name"]++
				case p.Str("type") == "ToCompositeFieldPath" && strings.HasPrefix(from, "status.atProvider.outputs.") && outputs[strings.TrimPrefix(from, "status.atProvider.outputs.")] == to &&
					module["output "+strings.TrimPrefix(from, "status.atProvider.outputs.")]:
					seen[from]++
				default:
					t.Errorf("patch %d is none the Composition wants: %s", i, g04JSON(t, p))
				}
			}
			for _, k := range append(append(slices.Sorted(maps.Keys(fields)), slices.Sorted(maps.Keys(join))...), "name", "external-name", "status.atProvider.outputs.node_names", "status.atProvider.outputs.cloud_ids") {
				if seen[k] != 1 {
					t.Errorf("%d patches of %s; want 1", seen[k], k)
				}
			}
			// The template of the pack: a NodePool with no field but these.
			tb, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "workspaces", "nodepool.yaml")))
			if err != nil {
				t.Fatal(err)
			}
			filled := strings.NewReplacer("__NAME__", "p", "__FLAVOR__", "f", "__REPLICAS__", "1", "__ZONE__", "").Replace(string(tb))
			pool, err := bornLocalYAML([]byte(filled))
			if err != nil {
				t.Fatalf("the %s template: %v", pack, err)
			}
			want := map[string]any{"apiVersion": "compose.openova.io/v1alpha1", "kind": "NodePool", "metadata": map[string]any{"name": "p", "namespace": "catalyst-infra"},
				"spec": map[string]any{"zone": "", "flavor": "f", "replicas": "1", "labels": map[string]any{}, "taints": []any{}}}
			if !same(pool, want) {
				t.Errorf("the %s template fills to %s; want %s", pack, g04JSON(t, pool), g04JSON(t, want))
			}
		})
	}
}

// TestCLDG04Free holds the pool names the writer refuses: the names of the
// Workspaces of catalyst-infra the tree's bootstrap writes, read from the
// tree, and a Workspace that exists. A file whose Workspace name holds a
// writer's placeholder (__NAME__) is a template a writer fills, such as the
// firewall's unit Workspace, not a Workspace the bootstrap writes: the test
// leaves that name out.
func TestCLDG04Free(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(cldG04Repo, "infra", "providers", "*", "workspaces", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.Glob(filepath.Join(cldG04Repo, "clusters", "_template", "infrastructure", "base", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, f := range append(files, base...) {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if m := g04NameLine.FindStringSubmatch(s); m != nil && strings.Contains(s, "\nkind: Workspace\n") && strings.Contains(s, "\n  namespace: catalyst-infra\n") && !g04Placeholder.MatchString(m[1]) && !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, cldG04Reserved) {
		t.Errorf("the tree writes the Workspaces %q in catalyst-infra; the reserved names are %q", names, cldG04Reserved)
	}
	for _, row := range []struct {
		name string
		ws   kube.Object
		want string
	}{
		{"sovereign-base", nil, "the pool name sovereign-base is reserved: the bootstrap writes the Workspace catalyst-infra/sovereign-base, and a pool's Workspace takes the pool's name"},
		{"state-canary", nil, "the pool name state-canary is reserved: the bootstrap writes the Workspace catalyst-infra/state-canary, and a pool's Workspace takes the pool's name"},
		{"g04-1", kube.Object{"metadata": map[string]any{"name": "g04-1"}}, "a Workspace catalyst-infra/g04-1 exists: a pool's Workspace takes the pool's name, so no pool is named as a Workspace of the namespace"},
		{"g04-1", nil, ""},
		{"sovereign-base-1", nil, ""},
	} {
		err := cldG04Free(row.name, row.ws)
		if got := fmt.Sprint(err); (err == nil) != (row.want == "") || (err != nil && got != row.want) {
			t.Errorf("cldG04Free(%s, %v) = %v; want %q", row.name, row.ws, err, row.want)
		}
	}
}

func TestCLDG04Remove(t *testing.T) {
	const path = "clusters/x/a.yaml"
	rows := []struct {
		name      string
		file      bool // the file is on main
		answers   map[string][]string
		cancelled bool
		errs      []string // parts of the error; none for success
		attempts  int
		deletes   int // the delete commits made
	}{
		{name: "the file is deleted", file: true, attempts: 1, deletes: 1},
		{name: "the delete is made when the run is cancelled", file: true, cancelled: true, attempts: 1, deletes: 1},
		{name: "a file not on main is nothing to delete", attempts: 1},
		{name: "a 500 of the delete is retried", file: true, answers: map[string][]string{"delete": {"500", ""}}, attempts: 2, deletes: 1},
		{name: "a 429 of the read is retried", file: true, answers: map[string][]string{"read": {"429", ""}}, attempts: 2, deletes: 1},
		{name: "a 409 of the delete reads the file again", file: true, answers: map[string][]string{"delete": {"409", ""}}, attempts: 2, deletes: 1},
		{name: "a delete whose answer is lost ends at the read's 404", file: true, answers: map[string][]string{"delete": {"lost"}}, attempts: 2, deletes: 1},
		{name: "a curl that reaches no Git host is retried", file: true, answers: map[string][]string{"read": {"curl7", ""}}, attempts: 2, deletes: 1},
		{name: "a curl of the delete that reaches no Git host is retried", file: true, answers: map[string][]string{"delete": {"curl7", ""}}, attempts: 2, deletes: 1},
		{name: "a 403 is final", file: true, answers: map[string][]string{"delete": {"403"}}, attempts: 1,
			errs: []string{`the Git host answers 403 to the delete of clusters/x/a.yaml, want 201: "{\"message\":\"boom\"}"`}},
		{name: "a 500 that stays fails after five attempts", file: true, answers: map[string][]string{"delete": {"500"}}, attempts: 5,
			errs: []string{`the Git host answers 500 to the delete of clusters/x/a.yaml, want 201: "{\"message\":\"boom\"}" (still failing after 5 attempts in 0s)`}},
		{name: "a Git host never reached fails unreachable", file: true, answers: map[string][]string{"read": {"curl7"}}, attempts: 5,
			errs: []string{"curl: (7) Failed to connect", "(no answer after 5 attempt(s) in 0s)"}},
		{name: "a read that names no blob is final", file: true, answers: map[string][]string{"read": {"200"}}, attempts: 1,
			errs: []string{`the Git host's answer for clusters/x/a.yaml names no blob: "{\"message\":\"boom\"}"`}},
		{name: "a refusal of the API server is final", file: true, answers: map[string][]string{"read": {"forbidden"}}, attempts: 1,
			errs: []string{`Error from server (Forbidden): pods "catalyst-api-0" is forbidden`}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			w := newG04World(t, "huawei")
			if row.file {
				w.files[path] = g04File{content: "x", sha: "b9"}
			}
			for op, seq := range row.answers {
				w.answers[op] = seq
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if row.cancelled {
				cancel()
			}
			var sleeps []time.Duration
			c := cldG04Check{kubectl: w.kubectl, wait: time.Millisecond, interval: time.Millisecond, git: g04Policy(&sleeps)}
			ev := Evidence{}
			err := c.remove(ctx, kube.Region{ID: "region-a"}, cldG04Pool{name: "g04-1", path: path}, ev)
			if len(row.errs) == 0 && err != nil {
				t.Errorf("remove: %v", err)
			}
			if len(row.errs) > 0 && err == nil {
				t.Errorf("remove succeeded; want an error with %q", row.errs)
			}
			for _, part := range row.errs {
				if err != nil && !strings.Contains(err.Error(), part) {
					t.Errorf("remove: %v; want %q", err, part)
				}
			}
			deletes := 0
			for _, cm := range w.commits {
				if cm.operation != "delete" || cm.path != path {
					t.Errorf("commit %+v; want only deletes of %s", cm, path)
				}
				deletes++
			}
			_, left := w.files[path]
			wantSleeps := []time.Duration{}
			for d, n := 2*time.Second, 1; n < row.attempts; d, n = d*2, n+1 {
				wantSleeps = append(wantSleeps, d)
			}
			if ev["attempts"] != row.attempts || deletes != row.deletes || left != (row.file && row.deletes == 0) || !slices.Equal(sleeps, wantSleeps) {
				t.Errorf("attempts %v, deletes %d, file left %t, waits %v; want %d, %d, %t, %v", ev["attempts"], deletes, left, sleeps, row.attempts, row.deletes, row.file && row.deletes == 0, wantSleeps)
			}
		})
	}
}

func TestCLDG04Scripts(t *testing.T) {
	if write := `curl -sS -w '\n%{http_code}' -X POST -H "Authorization: token $CATALYST_GITEA_TOKEN" -H 'Content-Type: application/json' --data-binary @- "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents"`; cldG04Write != write {
		t.Errorf("cldG04Write is %q; want %q", cldG04Write, write)
	}
	if read := `curl -sS -w '\n%{http_code}' -H "Authorization: token $CATALYST_GITEA_TOKEN" "$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/contents/$1?ref=main"`; cldG04Read != read {
		t.Errorf("cldG04Read is %q; want %q", cldG04Read, read)
	}
	for _, row := range []struct{ out, body, status string }{
		{"{\"a\":1}\n201", `{"a":1}`, "201"},
		{"{\"a\":1}\n\n404\n", "{\"a\":1}\n", "404"},
		{"201", "", "201"},
	} {
		body, status := cldG04Status([]byte(row.out))
		if string(body) != row.body || status != row.status {
			t.Errorf("cldG04Status(%q) = %q, %q; want %q, %q", row.out, body, status, row.body, row.status)
		}
	}
	long := strings.Repeat("x", 400)
	if got := cldG04Short([]byte(" " + long + "\n")); got != strconv.Quote(long[:300]+"...") {
		t.Errorf("cldG04Short cut to %d characters", len(got))
	}
	// The answers of the Git host that another attempt may change.
	for status, want := range map[string]retry.Kind{"409": retry.Answered, "429": retry.Answered, "500": retry.Answered, "502": retry.Answered, "503": retry.Answered,
		"400": retry.Final, "401": retry.Final, "403": retry.Final, "404": retry.Final, "422": retry.Final, "200": retry.Final, "201": retry.Final, "": retry.Final, "5": retry.Final, "5xx0": retry.Final} {
		if got := cldG04Again(status); got != want {
			t.Errorf("cldG04Again(%q) = %d; want %d", status, got, want)
		}
	}
	// The curl failures that got no answer of the Git host, whatever
	// kubectl exec adds; the others as kubectl's words say.
	exec := "[region-a] kubectl -n catalyst-system exec deploy/catalyst-api: exit status %s: %s\ncommand terminated with exit code %[1]s"
	for text, want := range map[string]retry.Kind{
		fmt.Sprintf(exec, "6", "curl: (6) Could not resolve host: gitea-http.gitea.svc.cluster.local"):                                         retry.Unanswered,
		fmt.Sprintf(exec, "7", "curl: (7) Failed to connect to gitea-http port 3000: Connection refused"):                                      retry.Unanswered,
		fmt.Sprintf(exec, "28", "curl: (28) Operation timed out after 300000 milliseconds"):                                                    retry.Unanswered,
		fmt.Sprintf(exec, "52", "curl: (52) Empty reply from server"):                                                                          retry.Unanswered,
		fmt.Sprintf(exec, "55", "curl: (55) Send failure: Broken pipe"):                                                                        retry.Unanswered,
		fmt.Sprintf(exec, "56", "curl: (56) Recv failure: Connection reset by peer"):                                                           retry.Unanswered,
		fmt.Sprintf(exec, "3", "curl: (3) URL using bad/illegal format or missing URL"):                                                        retry.Final,
		fmt.Sprintf(exec, "35", "curl: (35) OpenSSL SSL_connect: SSL_ERROR_SYSCALL"):                                                           retry.Final,
		fmt.Sprintf(exec, "70", "curl: (70) is no curl code this list holds"):                                                                  retry.Final,
		"[region-a] kubectl exec: exit status 1: " + g04TLS:                                                                                    retry.Unanswered,
		"[region-a] kubectl exec: exit status 1: Error from server (ServiceUnavailable): the server is currently unable to handle the request": retry.Answered,
		"[region-a] kubectl exec: exit status 1: Error from server (Forbidden): pods is forbidden":                                             retry.Final,
	} {
		if got := cldG04Failed(errors.New(text)); got != want {
			t.Errorf("cldG04Failed(%q) = %d; want %d", text, got, want)
		}
	}
}

func TestCLDG04Names(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 4, 5, 6e6, time.UTC)
	if got := cldG04Name("20261207T150405Z-ab12"); got != "g04-150405-ab12" {
		t.Errorf("cldG04Name = %q; want g04-150405-ab12", got)
	}
	// The pool_name rule of both unit modules.
	poolName := regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`)
	if name := cldG04Name(NewRunID(now)); !poolName.MatchString(name) || slices.Contains(cldG04Reserved, name) {
		t.Errorf("pool name %q breaks the pool_name rule or is reserved", name)
	}
	// A ULID: 26 characters of Crockford's base 32, the first ten the
	// milliseconds, 1796655845006 for now, computed apart from the code.
	a, b := cldG04ChangeID(now), cldG04ChangeID(now)
	if a == b || len(a) != 26 || a[:10] != "01M98GH3ME" || b[:10] != a[:10] || strings.Trim(a, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") != "" {
		t.Fatalf("change identifiers %q and %q; want two of 26 base 32 digits starting 01M98GH3ME", a, b)
	}
	if got := cldG04ChangeID(time.UnixMilli(0)); got[:10] != "0000000000" {
		t.Errorf("the change identifier of time 0 starts %q", got[:10])
	}
	if got := cldG04ChangeID(time.UnixMilli(1<<48 - 1)); got[:10] != "7ZZZZZZZZZ" {
		t.Errorf("the change identifier of the last time starts %q", got[:10])
	}
}

func TestCLDG04NoCheckout(t *testing.T) {
	w := newG04World(t, "huawei")
	r := runCheck(t, "cld-g04", cldG04Check{kubectl: w.kubectl, wait: time.Millisecond, interval: time.Millisecond}, &CheckContext{})
	if got := failedSteps(r); len(got) != 1 || got[0] != "the run has no checkout of the tree to read the node pool template from" || len(w.commits) != 0 {
		t.Errorf("without a checkout: failed steps %q, %d commits", got, len(w.commits))
	}
}
