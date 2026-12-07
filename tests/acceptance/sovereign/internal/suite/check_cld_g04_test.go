package suite

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// cldG04Repo is the root of the repository, from the folder of this file.
const cldG04Repo = "../../../../.."

// g04World is the primary region of a Sovereign and the Git host of its
// fleet repository, as the check sees them through kubectl. The Workspace
// controller is played by apply: it brings the Workspace, the machines and
// their nodes to the file of the pool on main, lag reads after a commit.
type g04World struct {
	t *testing.T

	vars, release map[string]string
	folder        string         // spec.path of the Kustomization sovereign-region
	facts, inputs map[string]any // the documents of the two ConfigMaps
	base          []cldG04Node   // the nodes of the bootstrap pool
	noConfigMap   string         // a ConfigMap the region does not have

	// The Git host.
	files   map[string]g04File // path to the file on main
	blobs   int
	commits []g04Commit
	refuse  map[string]string // operation to the HTTP status the host answers instead of committing
	readAs  string            // the HTTP status of the contents read instead of the real one
	strip   string            // "file" or "commit": the part of a commit's answer left empty or out

	// The faults of the controller.
	lingers     bool   // the node of a destroyed machine stays, NotReady (no cloud controller manager)
	notSynced   bool   // the Workspace is Synced=False
	wsNotReady  bool   // the Workspace is Ready=False
	noOutput    bool   // the Workspace has no output node_names
	wrongOutput bool   // the last name of node_names is another node's
	extra       bool   // the Workspace makes one machine more than the file asks, never Ready
	wsStays     bool   // the Workspace stays after the file is deleted
	notReady    string // the status of the Ready condition of the pool's nodes, "" for True
	replaces    bool   // a change of replicas replaces every machine
	baseGone    bool   // a node of the bootstrap pool goes when the pool is made
	baseAdded   bool   // a node without the pool's label joins when the pool is made

	// The state of the cluster.
	lag, reads int
	pending    bool
	workspace  bool
	machines   []cldG04Node // the pool's machines, in index order
	lingering  []cldG04Node
	uids       int
}

type g04File struct{ content, sha string }

type g04Commit struct {
	operation, path, content, changeID string
}

func newG04World(t *testing.T, provider string) *g04World {
	return &g04World{t: t, lag: 2, files: map[string]g04File{}, refuse: map[string]string{},
		vars: map[string]string{"PROVIDER": provider, "SOVEREIGN_FQDN": "t42.omani.works",
			"GITOPS_REPO_URL": "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack"},
		release: map[string]string{"GITOPS_REVISION": "v0.1.7"},
		folder:  "./clusters/t42.omani.works/regions/me-east-215-a",
		facts:   map[string]any{"region_code": "mea", "sovereign_fqdn": "t42.omani.works", "deployment_id": "d1"},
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

func g04JSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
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
	case strings.HasPrefix(joined, "get workspaces.opentofu.m.upbound.io ") && strings.HasSuffix(joined, " -n catalyst-infra --ignore-not-found -o json"):
		w.read()
		return w.workspaceJSON(args[2]), nil
	case joined == "get nodes -o json":
		w.read()
		return w.nodesJSON(), nil
	case len(args) == 9 && strings.Join(args[:8], " ") == "-n catalyst-system exec -i deploy/catalyst-api -- sh -c" && args[8] == cldG04Write:
		return w.change(stdin), nil
	case len(args) == 10 && strings.Join(args[:7], " ") == "-n catalyst-system exec deploy/catalyst-api -- sh -c" && args[7] == cldG04Read && args[8] == "sh":
		return w.contents(args[9]), nil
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
	case "flux-system/sovereign-release":
		data = w.release
	case "catalyst-infra/infrastructure-facts":
		data = map[string]string{"facts.auto.tfvars.json": string(g04JSON(w.t, w.facts))}
	case "catalyst-infra/sovereign-base-inputs":
		data = map[string]string{"inputs.auto.tfvars.json": string(g04JSON(w.t, w.inputs))}
	default:
		w.t.Errorf("unexpected ConfigMap %s/%s", ns, name)
	}
	return g04JSON(w.t, map[string]any{"data": data}), nil
}

// change is the change-files route of the Git host.
func (w *g04World) change(stdin io.Reader) []byte {
	var body struct {
		Branch, Message string
		Files           []map[string]string
	}
	if err := json.NewDecoder(stdin).Decode(&body); err != nil || body.Branch != "main" || len(body.Files) != 1 {
		w.t.Errorf("change %+v (%v); want one file on main", body, err)
		return []byte(`{"message":"bad request"}` + "\n400")
	}
	m := regexp.MustCompile(`^(.{1,72})\n\nChange-Id: ([0-9A-HJKMNP-TV-Z]{26})\nRequested-By: acceptance-sovereign\nRequested-Via: api\n$`).FindStringSubmatch(body.Message)
	if m == nil {
		w.t.Errorf("commit message %q is not of the form of contract C4", body.Message)
	}
	f := body.Files[0]
	op, path := f["operation"], f["path"]
	if status := w.refuse[op]; status != "" {
		return []byte(`{"message":"boom"}` + "\n" + status)
	}
	old, exists := w.files[path]
	switch {
	case op == "create" && exists:
		return []byte(`{"message":"repository file already exists"}` + "\n422")
	case op != "create" && (!exists || f["sha"] != old.sha):
		return []byte(`{"message":"sha does not match"}` + "\n409")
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
	answer := map[string]string{"": fmt.Sprintf(`{"files":%s,"commit":{"sha":"c%d"}}`, files, len(w.commits)),
		"file": fmt.Sprintf(`{"files":[{}],"commit":{"sha":"c%d"}}`, len(w.commits)), "commit": `{"files":` + files + `}`}
	return []byte(answer[w.strip] + "\n201")
}

// contents is the contents route of the Git host for one file on main.
func (w *g04World) contents(path string) []byte {
	if w.readAs != "" {
		return []byte(`{"message":"boom"}` + "\n" + w.readAs)
	}
	if f, ok := w.files[path]; ok {
		return []byte(fmt.Sprintf(`{"path":%q,"sha":%q}`, path, f.sha) + "\n200")
	}
	return []byte(`{"message":"GetContentsOrList"}` + "\n404")
}

// read is one read of the cluster: lag reads after a commit the controller
// has applied it.
func (w *g04World) read() {
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.apply()
	}
}

var (
	g04NameLine     = regexp.MustCompile(`(?m)^  name: (\S+)$`)
	g04ReplicasLine = regexp.MustCompile(`key: replicas\n\s+value: "(\d+)"`)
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
		w.workspace = w.wsStays
		for _, n := range w.machines {
			destroy(n)
		}
		w.machines = nil
		return
	}
	w.workspace = true
	name, replicas := g04NameLine.FindStringSubmatch(file), g04ReplicasLine.FindStringSubmatch(file)
	if name == nil || replicas == nil {
		w.t.Errorf("the committed file has no name or replicas:\n%s", file)
		return
	}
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

func (w *g04World) workspaceJSON(name string) []byte {
	if !w.workspace {
		return nil // --ignore-not-found prints nothing
	}
	synced := map[string]any{"type": "Synced", "status": "True", "reason": "ReconcileSuccess"}
	if w.notSynced {
		synced = map[string]any{"type": "Synced", "status": "False", "reason": "ReconcileError", "message": "cannot run plan: boom"}
	}
	ready := map[string]any{"type": "Ready", "status": "True", "reason": "Available"}
	if w.wsNotReady {
		ready = map[string]any{"type": "Ready", "status": "False", "reason": "Creating"}
	}
	names := []string{}
	for _, n := range w.machines {
		names = append(names, n.name)
	}
	if w.wrongOutput && len(names) > 0 {
		names[len(names)-1] = "sov-other-0"
	}
	outputs := map[string]any{"node_names": names}
	if w.noOutput {
		outputs = map[string]any{}
	}
	return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra"},
		"status": map[string]any{"conditions": []any{synced, ready}, "atProvider": map[string]any{"outputs": outputs}}})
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
// repository, and packs whose templates the writer must refuse.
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
	write("twolabels", local+"---\nmetadata:\n  labels:\n    a: b\n")
	write("noannotations", strings.Replace(local, "  annotations:\n    crossplane.io/external-name: catalyst-infra-__NAME__\n", "", 1))
	write("leftover", strings.Replace(local, `value: "__ZONE__"`, `value: "__AZ__"`, 1))
	write("unsubstituted", local+"# ${SOVEREIGN_FQDN}\n")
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
}

func TestCLDG04Walk(t *testing.T) {
	root := g04Root(t)
	pathRE := regexp.MustCompile(`^clusters/t42\.omani\.works/regions/me-east-215-a/platform/infrastructure/workspaces/(g04-[0-9]{6}-[0-9a-f]{4})\.yaml$`)
	rows := []struct {
		name, provider string
		world          func(w *g04World)
		want           string   // the status of steps 1 to 6
		errs           []string // a part of the error of each failed step, in order
		commits        string   // the operations committed
		flavor         string   // the flavor committed, "" for m7n.xlarge.8
	}{
		{name: "a Huawei pool is added, scaled and removed", provider: "huawei", want: "PPPPPP", commits: "create update update delete"},
		{name: "a local pool is added, scaled and removed", provider: "local", want: "PPPPPP", commits: "create update update delete"},
		{name: "a region without worker_size takes default_worker_flavor", provider: "huawei", want: "PPPPPP", commits: "create update update delete", flavor: "s7n.large.4", world: func(w *g04World) { w.inputs["regions"] = []any{map[string]any{"code": "mea", "worker_size": ""}} }},
		{name: "without GITOPS_REPO_URL the module comes from the default of contract C5", provider: "huawei", want: "PPPPPP", commits: "create update update delete", world: func(w *g04World) { delete(w.vars, "GITOPS_REPO_URL") }},
		{name: "the node of a destroyed machine stays", provider: "local", want: "PPPFFP", commits: "create update update delete", world: func(w *g04World) { w.lingers = true },
			errs: []string{`timed out after 100ms; last observed: the Workspace is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), node_names ["sov-g04-`, `-0"]; the pool has 2 nodes [sov-g04-`, `-1 (NotReady)]`,
				`timed out after 100ms; last observed: the Workspace does not exist; the pool has 2 nodes [sov-g04-`, `-0 (NotReady), sov-g04-`}},
		{name: "the Workspace is not Synced", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.notSynced = true }, errs: []string{`Synced=False (ReconcileError: cannot run plan: boom), Ready=True (Available: ), node_names ["sov-g04-`, `-0"]; the pool has 1 nodes [sov-g04-`, `-0 (Ready)]`}},
		{name: "the Workspace is not Ready", provider: "local", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.wsNotReady = true }, errs: []string{`Synced=True (ReconcileSuccess: ), Ready=False (Creating: ), node_names ["sov-g04-`, `-0 (Ready)]`}},
		{name: "the Workspace has no output node_names", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.noOutput = true }, errs: []string{`node_names []; the pool has 1 nodes [sov-g04-`}},
		{name: "node_names names another node", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.wrongOutput = true }, errs: []string{`node_names ["sov-other-0"]; the pool has 1 nodes [sov-g04-`, `-0 (Ready)]`}},
		{name: "a machine more than the file asks", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.extra = true }, errs: []string{`-1"]; the pool has 2 nodes [sov-g04-`, `-0 (Ready), sov-g04-`, `-1 (NotReady)]`}},
		{name: "the pool's node is not Ready", provider: "local", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.notReady = "False" }, errs: []string{`-0 (NotReady)]`}},
		{name: "the pool's node is of unknown readiness", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.notReady = "Unknown" }, errs: []string{`-0 (NotReady)]`}},
		{name: "the Workspace stays after the delete", provider: "huawei", want: "PPPPFP", commits: "create update update delete", world: func(w *g04World) { w.wsStays = true },
			errs: []string{`timed out after 100ms; last observed: the Workspace is Synced=True (ReconcileSuccess: ), Ready=True (Available: ), node_names []; the pool has 0 nodes []`}},
		{name: "scaling replaces the node of step 2", provider: "huawei", want: "PPFSPP", commits: "create update delete", world: func(w *g04World) { w.replaces = true }, errs: []string{"; the node of step 2 is not one of them"}},
		{name: "a node of the bootstrap pool goes", provider: "huawei", want: "PPPPPF", commits: "create update update delete", world: func(w *g04World) { w.baseGone = true },
			errs: []string{`the nodes without the label catalyst.openova.io/pool=g04-`, `changed during the walk: gone ["sov-worker-1"], added []`}},
		{name: "a node joins the bootstrap pool", provider: "local", want: "PPPPPF", commits: "create update update delete", world: func(w *g04World) { w.baseAdded = true }, errs: []string{`changed during the walk: gone [], added ["sov-worker-2"]`}},
		{name: "the Git host refuses the create", provider: "huawei", want: "PFSSPP", commits: "", world: func(w *g04World) { w.refuse["create"] = "500" },
			errs: []string{`the Git host answers 500 to the create of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/workspaces/g04-`, `.yaml, want 201: "{\"message\":\"boom\"}"`}},
		{name: "the Git host refuses an update", provider: "huawei", want: "PPFSPP", commits: "create delete", world: func(w *g04World) { w.refuse["update"] = "409" }, errs: []string{"the Git host answers 409 to the update of"}},
		{name: "the Git host refuses the delete", provider: "huawei", want: "PPPPFP", commits: "create update update", world: func(w *g04World) { w.refuse["delete"] = "403" }, errs: []string{"the Git host answers 403 to the delete of"}},
		{name: "the file cannot be read before the delete", provider: "huawei", want: "PPPPFP", commits: "create update update", world: func(w *g04World) { w.readAs = "500" }, errs: []string{`.yaml, the Git host answers 500: "{\"message\":\"boom\"}"`}},
		{name: "the contents answer names no blob", provider: "huawei", want: "PPPPFP", commits: "create update update", world: func(w *g04World) { w.readAs = "200" }, errs: []string{`.yaml names no blob: "{\"message\":\"boom\"}"`}},
		{name: "the Git host's answer names no blob", provider: "huawei", want: "PFSSPP", commits: "create delete", world: func(w *g04World) { w.strip = "file" },
			errs: []string{`the Git host's answer names no blob of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/workspaces/g04-`, `.yaml: "{\"files\":[{}],\"commit\":{\"sha\":\"c1\"}}"`}},
		{name: "the Git host's answer names no commit", provider: "huawei", want: "PFSSFP", commits: "create delete", world: func(w *g04World) { w.strip = "commit" },
			errs: []string{`the Git host answers 201 to the create of clusters/t42.omani.works/regions/me-east-215-a/platform/infrastructure/workspaces/g04-`,
				`.yaml but names no commit: "{\"files\":[{\"sha\":\"b1\"}]}"`, `the Git host answers 201 to the delete of`, `but names no commit: "{\"files\":[null]}"`}},
		{name: "no PROVIDER", provider: "", want: "FSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is "", not the name of a provider pack`}},
		{name: "a PROVIDER that is no pack name", provider: "../huawei", want: "FSSSSS", errs: []string{`PROVIDER of ConfigMap flux-system/sovereign-variables is "../huawei"`}},
		{name: "a pack without a node pool template", provider: "hetzner", want: "FSSSSS", errs: []string{"the pack hetzner has no node pool template"}},
		{name: "no SOVEREIGN_FQDN", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.vars["SOVEREIGN_FQDN"] = "t42" }, errs: []string{`SOVEREIGN_FQDN of ConfigMap flux-system/sovereign-variables is "t42", not a domain name`}},
		{name: "a GITOPS_REPO_URL a module source cannot hold", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.vars["GITOPS_REPO_URL"] = "http://x/y z" }, errs: []string{`GITOPS_REPO_URL of ConfigMap flux-system/sovereign-variables is "http://x/y z"`}},
		{name: "no GITOPS_REVISION", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { delete(w.release, "GITOPS_REVISION") }, errs: []string{`GITOPS_REVISION of ConfigMap flux-system/sovereign-release is "", not a tag a module source can hold`}},
		{name: "no ConfigMap sovereign-release", provider: "huawei", want: "FSSSSS", world: func(w *g04World) { w.noConfigMap = "sovereign-release" }, errs: []string{`configmaps "sovereign-release" not found`}},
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
		{name: "a template with two labels blocks", provider: "twolabels", want: "FSSSSS", errs: []string{`the template of the pack twolabels has 2 lines "labels:", want 1`}},
		{name: "a template without annotations", provider: "noannotations", want: "FSSSSS", errs: []string{`the template of the pack noannotations has 0 lines "annotations:", want 1`}},
		{name: "a template with a placeholder the writer does not know", provider: "leftover", want: "FSSSSS", errs: []string{"the template of the pack leftover holds __AZ__, which the writer does not replace"}},
		{name: "a template with a variable the writer does not know", provider: "unsubstituted", want: "FSSSSS", errs: []string{"the template of the pack unsubstituted holds ${SOVEREIGN_FQDN}, which the writer does not replace"}},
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
			c := cldG04Check{kubectl: w.kubectl, wait: 100 * time.Millisecond, interval: time.Millisecond}
			r := runCheck(t, "cld-g04", c, &CheckContext{RepoRoot: root})
			got, skips := g04Statuses(r)
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %q; skipped %q", got, row.want, failedSteps(r), skips)
			}
			failed := failedSteps(r)
			if len(row.errs) > 0 {
				// The parts of a row are of its failed steps in order, each of one step.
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
			if len(w.files) != 0 && row.commits != "create update update" {
				t.Errorf("files left on main: %v", w.files)
			}
			g04Commits(t, w, row.provider, cmp.Or(row.flavor, "m7n.xlarge.8"), pathRE)
		})
	}
}

// g04Commits checks the committed files: the path of the region folder, the
// values of the pool, the managed-by label and the change identifier of the
// commit message, and one pool name in every commit.
func g04Commits(t *testing.T, w *g04World, provider, flavor string, pathRE *regexp.Regexp) {
	t.Helper()
	pool := ""
	replicas := []string{"1", "2", "1"}
	for i, cm := range w.commits {
		m := pathRE.FindStringSubmatch(cm.path)
		if m == nil {
			t.Fatalf("commit %d writes %q, not a workspace file of the region folder", i, cm.path)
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
		repoURL := cmp.Or(w.vars["GITOPS_REPO_URL"], "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack")
		for _, line := range []string{
			"  name: " + pool + "\n  namespace: catalyst-infra\n",
			"  labels:\n    app.kubernetes.io/managed-by: flux\n    compose.openova.io/workspace-class: unit\n",
			"  annotations:\n    catalyst.openova.io/change-id: \"" + cm.changeID + "\"\n    crossplane.io/external-name: catalyst-infra-" + pool + "\n",
			"    module: git::" + repoURL + "//infra/providers/" + provider + "/day2/nodepool?ref=v0.1.7\n",
			"      - key: pool_name\n        value: \"" + pool + "\"\n",
			"      - key: flavor\n        value: \"" + flavor + "\"\n",
			"      - key: replicas\n        value: \"" + replicas[i] + "\"\n",
			"      - key: zone\n        value: \"\"\n",
		} {
			if !strings.Contains(cm.content, line) {
				t.Errorf("commit %d (%s) lacks %q:\n%s", i, cm.operation, line, cm.content)
			}
		}
		if strings.Contains(cm.content, "__") || strings.Contains(cm.content, "${") {
			t.Errorf("commit %d holds a placeholder:\n%s", i, cm.content)
		}
	}
}

// TestCLDG04Templates holds what the walk does not read: each pack's variable
// files in order, the Huawei credential the second, and the join token, from
// Secret k3s-join, the only environment variable.
func TestCLDG04Templates(t *testing.T) {
	facts := "    varFiles:\n      - source: ConfigMapKey\n        format: JSON\n        configMapKeyRef:\n          name: infrastructure-facts\n          key: facts.auto.tfvars.json\n"
	secret := "      - source: SecretKey\n        format: JSON\n        secretKeyRef:\n          name: sovereign-base-secret-inputs\n          key: secret.auto.tfvars.json\n"
	inputs := "      - source: ConfigMapKey\n        format: JSON\n        configMapKeyRef:\n          name: sovereign-base-inputs\n          key: inputs.auto.tfvars.json\n"
	env := "    env:\n      - name: TF_VAR_k3s_token\n        secretKeyRef:\n          name: k3s-join\n          key: token\n"
	head := "spec:\n  providerConfigRef:\n    kind: ClusterProviderConfig\n    name: cloud\n  forProvider:\n    source: Remote\n"
	for pack, files := range map[string]string{"local": facts + inputs, "huawei": facts + secret + inputs} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cldG04Repo, "infra", "providers", pack, "workspaces", "nodepool.yaml")))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if !strings.Contains(s, files+env) || !strings.HasSuffix(s, env) {
			t.Errorf("the %s template does not end with the variable files and the environment\n%s%s", pack, files, env)
		}
		if !strings.Contains(s, head) || strings.Count(s, "secretKeyRef:") != strings.Count(files+env, "secretKeyRef:") || strings.Contains(s, "type: NodePort") {
			t.Errorf("the %s template: a provider config other than cloud, or another Secret", pack)
		}
	}
}

func TestCLDG04Remove(t *testing.T) {
	// The delete is made also when the run is cancelled.
	w := newG04World(t, "huawei")
	w.files["clusters/x/a.yaml"] = g04File{content: "x", sha: "b9"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	region := kube.Region{ID: "region-a"}
	c := cldG04Check{kubectl: w.kubectl, wait: time.Millisecond, interval: time.Millisecond}
	ev := Evidence{}
	if err := c.remove(ctx, region, cldG04Pool{name: "g04-1", path: "clusters/x/a.yaml"}, ev); err != nil {
		t.Fatalf("remove with a cancelled run: %v", err)
	}
	if len(w.files) != 0 || len(w.commits) != 1 || w.commits[0].operation != "delete" || ev["read_status"] != "200" || ev["commit"] != "c1" {
		t.Errorf("after remove: files %v, commits %+v, evidence %v; want the file deleted in commit c1", w.files, w.commits, ev)
	}
	// A file that is not on main is nothing to delete.
	if err := c.remove(context.Background(), region, cldG04Pool{name: "g04-1", path: "clusters/x/a.yaml"}, ev); err != nil || len(w.commits) != 1 || ev["read_status"] != "404" {
		t.Errorf("remove of a file not on main: %v, %d commits, read %v", err, len(w.commits), ev["read_status"])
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
}

func TestCLDG04Names(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 4, 5, 6e6, time.UTC)
	if got := cldG04Name("20261207T150405Z-ab12"); got != "g04-150405-ab12" {
		t.Errorf("cldG04Name = %q; want g04-150405-ab12", got)
	}
	// The pool_name rule of both unit modules.
	poolName := regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`)
	if name := cldG04Name(NewRunID(now)); !poolName.MatchString(name) {
		t.Errorf("pool name %q breaks the pool_name rule", name)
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
