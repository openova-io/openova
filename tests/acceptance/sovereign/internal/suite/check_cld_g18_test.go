package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g18World is the cluster of gate check CLD-G18: the world of CLD-G04 (its
// variables, Kustomization, Git host and commits) with an ObjectBucket, its
// Workspace, the binding in OpenBao, the probe Pod and the anonymous look.
type g18World struct {
	*g04World
	ob, ws, binding bool
	obName          string

	obNotReady, wsNotSynced          bool
	g18Composite, class, external    string
	noBucket, badEndpoint, wrongPath bool
	noBinding                        bool // the module made the bucket and wrote no binding
	noPull                           bool
	noSA                             bool // the API server refuses the service account
	phase, line                      string
	anonBefore, anonAfter            string // "" the answer of the cloud, "200" a success, "none" no HTTP answer, "redirect" a 301 then a 403, or a code
	obStays, wsStays, bindingStays   bool
	exists                           string // "ob", "ws" or "ns": the object is there before the check
	lookMade                         bool
	gComp                            func(o kube.Object)
	gXRD                             func(o map[string]any)
	probeSeen                        bool
	baoPaths                         []string
	nsAsked, nsMade                  string // the namespace step 1 looked for, and the one step 2 made
}

// g18RunNS is the name of a run's ObjectBucket and namespace (cldG18Name).
var g18RunNS = regexp.MustCompile(`^g18-[0-9]{6}-[0-9a-f]{4}$`)

func newG18World(t *testing.T, provider string) *g18World {
	w := &g18World{g04World: newG04World(t, provider)}
	w.defaultComp = "objectbucket-native"
	return w
}

const (
	g18Bucket   = "openova-mea-%s-abcdef12"
	g18Endpoint = "https://obs.me-east-215.example.cloud"
)

// g18read is the read of the CLD-G04 world with the apply of this world.
func (w *g18World) g18read(r kube.Region, joined string) error {
	if len(w.commits) > 0 && w.failing > 0 {
		w.failing--
		return fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, joined, g04TLS)
	}
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.g18apply()
	}
	return nil
}

// g18apply makes the ObjectBucket, its Workspace and the binding of a
// committed file, or takes them away when the file is gone.
func (w *g18World) g18apply() {
	for _, f := range w.files {
		if m := g04NameLine.FindStringSubmatch(f.content); m != nil {
			w.ob, w.ws, w.binding, w.obName = true, true, !w.noBinding, m[1]
			return
		}
	}
	w.ob, w.ws, w.binding = w.obStays, w.wsStays, w.bindingStays && w.binding
}

func (w *g18World) objectBucket(name string) map[string]any {
	bucket, endpoint, path := fmt.Sprintf(g18Bucket, name), g18Endpoint, "mounted/data/"+name+"/shared/binding-g18/e1"
	if w.noBucket {
		bucket = ""
	}
	if w.badEndpoint {
		endpoint = "http://x"
	}
	if w.wrongPath {
		path = "mounted/data/other/shared/binding-g18/e1"
	}
	ready := g04Condition("Ready", "True", "Available", "")
	if w.obNotReady {
		ready = g04Condition("Ready", "False", "Creating", "")
	}
	return map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra"},
		"status": map[string]any{"bucket": bucket, "endpoint": endpoint, "bindingPath": path,
			"conditions": []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), ready}}}
}

func (w *g18World) workspace(name string) map[string]any {
	synced := g04Condition("Synced", "True", "ReconcileSuccess", "")
	if w.wsNotSynced || (w.wsStays && !w.ob) {
		synced = g04Condition("Synced", "False", "ReconcileError", "cannot run plan: BucketNotEmpty")
	}
	return map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra",
		"labels":      map[string]any{"crossplane.io/composite": cmp.Or(w.g18Composite, name), "compose.openova.io/workspace-class": cmp.Or(w.class, "unit")},
		"annotations": map[string]any{"crossplane.io/external-name": cmp.Or(w.external, "catalyst-infra-"+name)}},
		"status": map[string]any{"conditions": []any{synced, g04Condition("Ready", "True", "Available", "")}}}
}

func (w *g18World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	joined := strings.Join(args, " ")
	if m := regexp.MustCompile(`^get configmap ([a-z-]+) -n ([a-z-]+) -o json$`).FindStringSubmatch(joined); m != nil {
		return w.configMap(m[2], m[1])
	}
	ns := ""
	if len(args) > 2 && args[0] == "-n" {
		ns = args[1]
	}
	switch {
	case joined == "get kustomizations.kustomize.toolkit.fluxcd.io sovereign-region -n flux-system -o json":
		return g04JSON(w.t, map[string]any{"spec": map[string]any{"path": w.folder}}), nil
	case joined == "get compositeresourcedefinitions.apiextensions.crossplane.io objectbuckets.compose.openova.io -o json":
		spec := map[string]any{"group": "compose.openova.io", "names": map[string]any{"kind": "ObjectBucket"}}
		if w.defaultComp != "" {
			spec["defaultCompositionRef"] = map[string]any{"name": w.defaultComp}
		}
		o := map[string]any{"spec": spec}
		if w.gXRD != nil {
			w.gXRD(o)
		}
		return g04JSON(w.t, o), nil
	case len(args) == 5 && args[0] == "get" && args[1] == cldG04Compositions && strings.Join(args[3:], " ") == "-o json":
		if args[2] != "objectbucket-native" {
			return nil, fmt.Errorf(`[%s] kubectl get %s %s -o json: exit status 1: Error from server (NotFound): %s %q not found`, r.ID, cldG04Compositions, args[2], cldG04Compositions, args[2])
		}
		b, err := os.ReadFile(filepath.Join(cldG04Repo, "clusters/_template/providers/huawei/compositions/objectbucket-native.yaml"))
		if err != nil {
			w.t.Fatal(err)
		}
		s := strings.NewReplacer("${GITOPS_REPO_URL}", g04Gitea, "${GITOPS_REVISION}", w.revision).Replace(string(b))
		tree, err := bornLocalYAML([]byte(s))
		if err != nil {
			w.t.Fatal(err)
		}
		o, _ := tree.(map[string]any)
		if w.gComp != nil {
			w.gComp(o)
		}
		return g04JSON(w.t, o), nil
	case len(args) == 8 && (args[1] == cldG18Buckets || args[1] == cldG04Workspaces) && args[0] == "get" &&
		strings.Join(args[3:], " ") == "-n catalyst-infra --ignore-not-found -o json":
		bucket := args[1] == cldG18Buckets
		if len(w.commits) == 0 && ((bucket && w.exists == "ob") || (!bucket && w.exists == "ws")) {
			if bucket {
				return g04JSON(w.t, w.objectBucket(args[2])), nil
			}
			return g04JSON(w.t, w.workspace(args[2])), nil
		}
		if err := w.g18read(r, joined); err != nil {
			return nil, err
		}
		switch {
		case args[2] != w.obName:
			return nil, nil
		case bucket && w.ob:
			return g04JSON(w.t, w.objectBucket(args[2])), nil
		case !bucket && w.ws:
			return g04JSON(w.t, w.workspace(args[2])), nil
		}
		return nil, nil
	case len(args) == 6 && strings.Join(args[:1], " ") == "get" && args[1] == "namespace" && strings.Join(args[3:], " ") == "--ignore-not-found -o json":
		w.nsAsked = args[2]
		if w.exists == "ns" && len(w.commits) == 0 {
			return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": args[2]}}), nil
		}
		return nil, nil
	case len(args) == 3 && args[0] == "create" && args[1] == "namespace":
		// Only the run's own namespace, the one step 1 found free, is made.
		if !g18RunNS.MatchString(args[2]) || args[2] != w.nsAsked || w.nsMade != "" {
			w.t.Errorf("the check makes namespace %q; want once the run's own, %q", args[2], w.nsAsked)
			return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: Error from server (AlreadyExists)", r.ID, joined)
		}
		w.nsMade = args[2]
		return nil, nil
	case len(args) == 5 && ns != "" && strings.Join(args[2:], " ") == "create serviceaccount g18":
		if w.noSA {
			return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: Error from server (Forbidden): serviceaccounts is forbidden", r.ID, joined)
		}
		return nil, nil
	case len(args) == 9 && strings.Join(args[:8], " ") == "-n catalyst-system exec -i deploy/catalyst-api -- sh -c" && args[8] == cldG04Write:
		return w.change(r, stdin)
	case len(args) == 10 && strings.Join(args[:7], " ") == "-n catalyst-system exec deploy/catalyst-api -- sh -c" && args[7] == cldG04Read && args[8] == "sh":
		return w.contents(r, args[9])
	case joined == "-n openbao get pods -l app.kubernetes.io/name=openbao,component=server --field-selector=status.phase=Running -o jsonpath={.items[*].metadata.name}":
		return []byte("openbao-0"), nil
	case ns != "" && strings.Join(args[2:], " ") == "create token g18 --duration=10m --audience=openbao":
		return []byte("a.b.c\n"), nil
	case joined == "-n openbao exec -i openbao-0 -c openbao -- sh -s":
		b, _ := io.ReadAll(stdin)
		script := string(b)
		path := regexp.MustCompile(`(?m)^path='([^']*)'$`).FindStringSubmatch(script)
		if !strings.Contains(script, "\nop=get\n") || !strings.Contains(script, "\nrole='workload'\n") || path == nil {
			w.t.Errorf("the OpenBao script is not a get as workload: %q", script)
			return nil, errors.New("unexpected script")
		}
		w.baoPaths = append(w.baoPaths, path[1])
		if w.binding && path[1] == w.obName+"/shared/binding-g18/e1" {
			return []byte("login=ok\nresult=ok\n"), nil
		}
		return []byte("login=ok\nresult=absent\n"), nil
	case ns != "" && strings.Join(args[2:], " ") == "get secret ghcr-pull --ignore-not-found -o name":
		if w.noPull {
			return nil, nil
		}
		return []byte("secret/ghcr-pull\n"), nil
	case joined == "create -f -":
		return nil, w.create(stdin)
	case ns != "" && strings.Join(args[2:], " ") == "get pod probe -o json":
		return g04JSON(w.t, map[string]any{"status": map[string]any{"phase": cmp.Or(w.phase, "Succeeded")}}), nil
	case ns != "" && strings.Join(args[2:], " ") == "logs probe -c probe":
		line := fmt.Sprintf("PROBE pass object-storage-v1 put, got and deleted object g18-probe-1 in bucket %s at %s (provider bp-object-bucket-managed)", fmt.Sprintf(g18Bucket, w.obName), g18Endpoint)
		return []byte(cmp.Or(w.line, line) + "\n"), nil
	case ns != "" && strings.Join(args[2:], " ") == "get pod look --ignore-not-found -o json":
		if w.lookMade {
			return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": "look"}}), nil
		}
		return nil, nil
	case ns != "" && strings.Join(args[2:], " ") == "wait --for=condition=Ready pod/look --timeout=5m":
		return nil, nil
	case len(args) > 7 && ns != "" && strings.Join(args[2:7], " ") == "exec look -c look --" && args[7] == "wget":
		want := fmt.Sprintf("%s/%s", g18Endpoint, fmt.Sprintf(g18Bucket, w.obName))
		if args[len(args)-1] != want {
			w.t.Errorf("the anonymous look asks %q, want %q", args[len(args)-1], want)
		}
		a := cmp.Or(w.anonBefore, "403")
		if !w.ob {
			a = cmp.Or(w.anonAfter, "404")
		}
		switch a {
		case "200":
			return nil, nil
		case "none":
			return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: wget: bad address 'obs.me-east-215.example.cloud'", r.ID, joined)
		case "redirect":
			return nil, fmt.Errorf("[%s] kubectl %s: exit status 1:   HTTP/1.1 301 X\n  Location: x\n  HTTP/1.1 403 X\nwget: server returned error: HTTP/1.1 403 X\ncommand terminated with exit code 1", r.ID, joined)
		}
		return nil, fmt.Errorf("[%s] kubectl %s: exit status 1:   HTTP/1.1 %s X\nwget: server returned error: HTTP/1.1 %s X\ncommand terminated with exit code 1", r.ID, joined, a, a)
	case len(args) == 5 && args[0] == "delete" && args[1] == "namespace" && strings.Join(args[3:], " ") == "--wait=false --ignore-not-found":
		// Only the namespace the run made is deleted, never another.
		if w.nsMade == "" || args[2] != w.nsMade {
			w.t.Errorf("the check deletes namespace %q; want the one it made, %q", args[2], w.nsMade)
			return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: Error from server (Forbidden)", r.ID, joined)
		}
		w.nsMade = ""
		return nil, nil
	}
	w.t.Errorf("unexpected kubectl %q", joined)
	return nil, errors.New("unexpected question")
}

// create takes the probe's SecretProviderClass and Pod, or the look Pod.
func (w *g18World) create(stdin io.Reader) error {
	b, _ := io.ReadAll(stdin)
	var list struct {
		Kind  string           `json:"kind"`
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		w.t.Errorf("create -f - of %q: %v", b, err)
		return err
	}
	items := list.Items
	if list.Kind != "List" {
		var one map[string]any
		_ = json.Unmarshal(b, &one)
		items = []map[string]any{one}
	}
	keys := g18ContractKeys(w.t)
	for _, it := range items {
		o := kube.Object(it)
		switch o.Str("kind") + "/" + o.Name() {
		case "Pod/look":
			w.lookMade = true
		case "Pod/probe":
			w.probeSeen = true
			if o.Str("spec", "serviceAccountName") != "g18" || !strings.Contains(string(g04JSON(w.t, it)), `"imagePullSecrets":[{"name":"ghcr-pull"}]`) {
				w.t.Errorf("the probe Pod runs as %q with %s", o.Str("spec", "serviceAccountName"), g04JSON(w.t, it))
			}
			if cs := o.Objects("spec", "containers"); len(cs) != 1 || cs[0].Str("image") != g18ChartImage(w.t) {
				w.t.Errorf("the probe Pod runs %s, want the image of the probe chart, %s", g04JSON(w.t, it), g18ChartImage(w.t))
			}
		case "SecretProviderClass/probe":
			if role, aud := o.Str("spec", "parameters", "roleName"), o.Str("spec", "parameters", "audience"); role != "workload" || aud != "openbao" {
				w.t.Errorf("the SecretProviderClass logs in as role %q for audience %q, want workload for openbao", role, aud)
			}
			objects := o.Str("spec", "parameters", "objects")
			for _, k := range keys {
				if !strings.Contains(objects, `objectName: "`+k+`"`) {
					w.t.Errorf("the SecretProviderClass mounts no object %s: %q", k, objects)
				}
			}
			if want := `secretPath: "mounted/data/` + w.obName + `/shared/binding-g18/e1"`; strings.Count(objects, want) != len(keys) {
				w.t.Errorf("the SecretProviderClass reads %q, want every key at %s", objects, want)
			}
		default:
			w.t.Errorf("create -f - of an unexpected object %s", o.Str("kind")+"/"+o.Name())
		}
	}
	return nil
}

// g18ChartImage is image.repository:image.tag of the probe chart's values,
// read by line, apart from the check's reader.
func g18ChartImage(t *testing.T) string {
	t.Helper()
	v, err := os.ReadFile(filepath.Join(cldG04Repo, cldG18Values))
	if err != nil {
		t.Fatal(err)
	}
	repo := regexp.MustCompile(`(?m)^  repository: (\S+)$`).FindSubmatch(v)
	tag := regexp.MustCompile(`(?m)^  tag: "?([^"\s]+)"?$`).FindSubmatch(v)
	if repo == nil || tag == nil {
		t.Fatalf("the probe chart's values name no image.repository and image.tag")
	}
	return string(repo[1]) + ":" + string(tag[1])
}

func g18ContractKeys(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(cldG04Repo, cldG18Contract))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := cldG18Keys(b, cldG18Version)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestCLDG18Registered(t *testing.T) {
	c, ok := registry[cldG18ID].(cldG18Check)
	if !ok || cldG18ID != "CLD-G18" {
		t.Fatalf("the registry must hold the check CLD-G18")
	}
	if c.kubectl == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second || c.probe != 6*time.Minute {
		t.Errorf("the registered check waits %s every %s and %s for the probe (kubectl set: %t); want 30m0s every 15s and 6m0s", c.wait, c.interval, c.probe, c.kubectl != nil)
	}
	if c.git == nil || c.git.Attempts != 5 || c.git.FirstWait != 2*time.Second || c.git.Budget != 2*time.Minute || c.git.Sleep != nil || c.git.Now != nil {
		t.Errorf("the registered removal retries by %+v; want 5 attempts, a first wait of 2s, a budget of 2m, real waits and clock", c.git)
	}
}

func TestCLDG18Walk(t *testing.T) {
	var (
		step1  = []string{"CLD-G18.2: step 1 must pass first", "CLD-G18.3: step 1 must pass first", "CLD-G18.4: step 1 must pass first", "CLD-G18.5: step 1 must pass first", "CLD-G18.6: step 1 must pass first"}
		step2  = []string{"CLD-G18.3: step 2 must pass first", "CLD-G18.4: step 2 must pass first"}
		step3  = []string{"CLD-G18.4: step 3 must pass first"}
		both   = "create delete"
		resSet = func(f func(rs []any) []any) func(kube.Object) {
			return func(o kube.Object) { g04SetResources(o, f(g04Resources(o))) }
		}
	)
	tests := []struct {
		name     string
		provider string
		set      func(w *g18World)
		letters  string
		errs     []string
		skips    []string
		ops      string
	}{
		{name: "the bucket is made, probed, closed to anyone and removed", provider: "huawei", letters: "PPPPPP", ops: both},
		{name: "the local pack has no object bucket", provider: "local", letters: "FSSSSS", skips: step1,
			errs: []string{"has no object bucket template (infra/providers/local/workspaces/objectbucket.yaml)"}},
		{name: "the commit is refused", provider: "huawei", set: func(w *g18World) { w.answers["create"] = []string{"403"} },
			letters: "PFSSPP", skips: step2, errs: []string{"boom"}},
		{name: "the ObjectBucket is not Ready", provider: "huawei", set: func(w *g18World) { w.obNotReady = true },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{"ObjectBucket"}},
		{name: "the Workspace is not Synced", provider: "huawei", set: func(w *g18World) { w.wsNotSynced = true },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{"BucketNotEmpty"}},
		{name: "the Workspace belongs to another composite", provider: "huawei", set: func(w *g18World) { w.g18Composite = "x" },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{`crossplane.io/composite is "x"`}},
		{name: "the Workspace is a pool", provider: "huawei", set: func(w *g18World) { w.class = "pool" },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{`workspace-class is "pool", want "unit"`}},
		{name: "the Workspace has another external name", provider: "huawei", set: func(w *g18World) { w.external = "y" },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{`external-name is "y"`}},
		{name: "the status names no bucket", provider: "huawei", set: func(w *g18World) { w.noBucket = true },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{"status.bucket is empty"}},
		{name: "the endpoint is not https", provider: "huawei", set: func(w *g18World) { w.badEndpoint = true },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{`status.endpoint "http://x" is not https://<host>`}},
		{name: "the binding path is another", provider: "huawei", set: func(w *g18World) { w.wrongPath = true },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{"status.bindingPath is \"mounted/data/other"}},
		{name: "the module writes no binding", provider: "huawei", set: func(w *g18World) { w.noBinding = true },
			letters: "PFSSPP", skips: step2, ops: both, errs: []string{`gave "absent", not "ok"`}},
		{name: "the probe fails", provider: "huawei", set: func(w *g18World) {
			w.phase, w.line = "Failed", "PROBE fail object-storage-v1 put: AccessDenied"
		}, letters: "PPFSPP", skips: step3, ops: both, errs: []string{"the probe Pod ended Failed"}},
		{name: "the pull secret never comes", provider: "huawei", set: func(w *g18World) { w.noPull = true },
			letters: "PPFSPP", skips: step3, ops: both, errs: []string{"ghcr-pull"}},
		{name: "the probe prints another bucket", provider: "huawei", set: func(w *g18World) {
			w.line = "PROBE pass object-storage-v1 put, got and deleted object o in bucket other at " + g18Endpoint + " (provider bp-object-bucket-managed)"
		}, letters: "PPFSPP", skips: step3, ops: both, errs: []string{"the probe Pod ended Succeeded and printed"}},
		{name: "anyone may read the bucket", provider: "huawei", set: func(w *g18World) { w.anonBefore = "200" },
			letters: "PPPFPP", ops: both, errs: []string{"an anonymous request for"}},
		{name: "the bucket is not found while made", provider: "huawei", set: func(w *g18World) { w.anonBefore = "404" },
			letters: "PPPFPP", ops: both, errs: []string{"was answered 404, want 403"}},
		{name: "the cloud gives no answer", provider: "huawei", set: func(w *g18World) { w.anonBefore = "none" },
			letters: "PPPFPP", ops: both, errs: []string{"got no HTTP answer"}},
		{name: "the ObjectBucket stays", provider: "huawei", set: func(w *g18World) { w.obStays = true },
			letters: "PPPPFP", ops: both, errs: []string{"ObjectBucket present=true"}},
		{name: "the Workspace stays on a full bucket", provider: "huawei", set: func(w *g18World) { w.wsStays = true },
			letters: "PPPPFP", ops: both, errs: []string{"Workspace present=true", "BucketNotEmpty"}},
		{name: "the binding stays", provider: "huawei", set: func(w *g18World) { w.bindingStays = true },
			letters: "PPPPFP", ops: both, errs: []string{`gave "ok", not "absent"`}},
		{name: "the bucket stays", provider: "huawei", set: func(w *g18World) { w.anonAfter = "403" },
			letters: "PPPPFP", ops: both, errs: []string{"was answered 403, want 404"}},
		{name: "the ObjectBucket is there before", provider: "huawei", set: func(w *g18World) { w.exists = "ob" },
			letters: "FSSSSS", skips: step1, errs: []string{"exists before the check made it"}},
		{name: "the Workspace is there before", provider: "huawei", set: func(w *g18World) { w.exists = "ws" },
			letters: "FSSSSS", skips: step1, errs: []string{"exists before the check made it"}},
		{name: "the namespace is there before", provider: "huawei", set: func(w *g18World) { w.exists = "ns" },
			letters: "FSSSSS", skips: step1, errs: []string{"exists before the check made it"}},
		{name: "the provider is no pack", provider: "huawei", set: func(w *g18World) { w.vars["PROVIDER"] = "Huawei!" },
			letters: "FSSSSS", skips: step1, errs: []string{"not the name of a provider pack"}},
		{name: "the FQDN is no domain", provider: "huawei", set: func(w *g18World) { w.vars["SOVEREIGN_FQDN"] = "bad_fqdn" },
			letters: "FSSSSS", skips: step1, errs: []string{"not a domain name"}},
		{name: "the Kustomization applies another folder", provider: "huawei", set: func(w *g18World) { w.folder = "./clusters/other/regions/x" },
			letters: "FSSSSS", skips: step1, errs: []string{"want ./clusters/t42.omani.works/regions/<region-id>"}},
		{name: "the definition names no default Composition", provider: "huawei", set: func(w *g18World) { w.defaultComp = "" },
			letters: "FSSSSS", skips: step1, errs: []string{"names no default Composition"}},
		{name: "the Composition composes a NodePool", provider: "huawei", set: func(w *g18World) {
			w.gComp = func(o kube.Object) {
				o["spec"].(map[string]any)["compositeTypeRef"].(map[string]any)["kind"] = "NodePool"
			}
		}, letters: "FSSSSS", skips: step1, errs: []string{"want compose.openova.io/v1alpha1 ObjectBucket"}},
		{name: "the Composition makes two Workspaces", provider: "huawei", set: func(w *g18World) {
			w.gComp = resSet(func(rs []any) []any { return append(rs, rs[0]) })
		}, letters: "FSSSSS", skips: step1, errs: []string{"makes 2 Workspaces"}},
		{name: "the Composition makes another module", provider: "huawei", set: func(w *g18World) {
			w.gComp = resSet(func(rs []any) []any {
				base := rs[0].(map[string]any)["base"].(map[string]any)
				base["spec"].(map[string]any)["forProvider"].(map[string]any)["module"] = "git::x//y"
				return rs
			})
		}, letters: "FSSSSS", skips: step1, errs: []string{"want the module infra/providers/huawei/day2/objectbucket"}},
		{name: "the Composition makes the module of another unit", provider: "huawei", set: func(w *g18World) {
			w.gComp = resSet(func(rs []any) []any {
				fp := rs[0].(map[string]any)["base"].(map[string]any)["spec"].(map[string]any)["forProvider"].(map[string]any)
				fp["module"] = strings.Replace(fp["module"].(string), "/day2/objectbucket?ref=", "/day2/nodepool?ref=", 1)
				return rs
			})
		}, letters: "FSSSSS", skips: step1, errs: []string{"want the module infra/providers/huawei/day2/objectbucket"}},
		{name: "the Composition also makes a resource that is no Workspace", provider: "huawei", set: func(w *g18World) {
			w.gComp = resSet(func(rs []any) []any {
				return append(rs, map[string]any{"name": "note", "base": map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}})
			})
		}, letters: "PPPPPP", ops: both},
		{name: "the service account is refused", provider: "huawei", set: func(w *g18World) { w.noSA = true },
			letters: "PFSSSP", skips: append(step2[:2:2], "CLD-G18.5: step 2 sent no commit, so there is nothing to remove"),
			errs: []string{"serviceaccounts is forbidden"}},
		{name: "the probe ends Failed after printing a pass", provider: "huawei", set: func(w *g18World) { w.phase = "Failed" },
			letters: "PPFSPP", skips: step3, ops: both, errs: []string{"the probe Pod ended Failed"}},
		{name: "the cloud redirects, then refuses", provider: "huawei", set: func(w *g18World) { w.anonBefore = "redirect" },
			letters: "PPPPPP", ops: both},
		{name: "the Git host names no blob", provider: "huawei", set: func(w *g18World) { w.answers["read"] = []string{"200"} },
			letters: "PPPPFP", ops: "create", errs: []string{"names no blob"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newG18World(t, tt.provider)
			if tt.set != nil {
				tt.set(w)
			}
			var sleeps []time.Duration
			c := cldG18Check{kubectl: w.kubectl, wait: 100 * time.Millisecond, interval: time.Millisecond, probe: 50 * time.Millisecond, git: g04Policy(&sleeps)}
			r := runCheck(t, "cld-g18", c, &CheckContext{RepoRoot: cldG04Repo})
			letters, skips := g04Statuses(r)
			if letters != tt.letters {
				t.Fatalf("steps %s, want %s; failed %q, skipped %q", letters, tt.letters, failedSteps(r), skips)
			}
			want := tt.skips
			if want == nil {
				want = []string{}
			}
			if strings.Join(skips, "|") != strings.Join(want, "|") {
				t.Errorf("skipped %q, want %q", skips, want)
			}
			failed := strings.Join(failedSteps(r), "\n")
			for _, e := range tt.errs {
				if !strings.Contains(failed, e) {
					t.Errorf("the failed steps %q do not say %q", failed, e)
				}
			}
			ops := []string{}
			for _, cm := range w.commits {
				ops = append(ops, cm.operation)
			}
			if strings.Join(ops, " ") != tt.ops {
				t.Errorf("commits %q, want %q", ops, tt.ops)
			}
			if tt.ops == both {
				g18CheckFile(t, w)
			}
			if letters == "PPPPPP" && (!w.probeSeen || !w.lookMade || len(w.baoPaths) != 2) {
				t.Errorf("a passing run made the probe (%t) and the look (%t) and asked OpenBao %q", w.probeSeen, w.lookMade, w.baoPaths)
			}
			if w.nsMade != "" {
				t.Errorf("the check left the namespace %s it made", w.nsMade)
			}
		})
	}
}

// g18CheckFile checks the file the check committed and removed.
func g18CheckFile(t *testing.T, w *g18World) {
	t.Helper()
	made := w.commits[0]
	m := regexp.MustCompile(`^clusters/t42\.omani\.works/regions/me-east-215-a/platform/infrastructure/objectbuckets/(g18-[0-9]{6}-[0-9a-f]{4})\.yaml$`).FindStringSubmatch(made.path)
	if m == nil {
		t.Fatalf("the check committed %q", made.path)
	}
	for _, s := range []string{"kind: ObjectBucket", "  name: " + m[1] + "\n", "  namespace: catalyst-infra\n", "app.kubernetes.io/managed-by: flux",
		`catalyst.openova.io/change-id: "` + made.changeID + `"`, "mounted/data/" + m[1] + "/shared/binding-g18/e1"} {
		if !strings.Contains(made.content, s) {
			t.Errorf("the committed file does not hold %q:\n%s", s, made.content)
		}
	}
	if gone := w.commits[1]; gone.path != made.path || len(w.files) != 0 {
		t.Errorf("the check removed %q and left %d files", gone.path, len(w.files))
	}
}

func TestCLDG18NoCheckout(t *testing.T) {
	w := newG18World(t, "huawei")
	r := runCheck(t, "cld-g18", cldG18Check{kubectl: w.kubectl, wait: time.Millisecond, interval: time.Millisecond, probe: time.Millisecond}, &CheckContext{})
	if got := failedSteps(r); len(got) != 1 || got[0] != "the run has no checkout of the tree to read the object bucket template from" || len(w.commits) != 0 {
		t.Errorf("without a checkout: failed steps %q, %d commits", got, len(w.commits))
	}
}

func TestCLDG18Templates(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(cldG04Repo, "infra/providers/huawei/workspaces/objectbucket.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	real := string(b)
	const name = "g18-150405-ab12"
	got, err := cldG18Render(real, name, name, "c-1")
	if err != nil {
		t.Fatalf("the template of the pack: %v", err)
	}
	for _, s := range []string{"  name: " + name + "\n", "app.kubernetes.io/managed-by: flux", `catalyst.openova.io/change-id: "c-1"`, "mounted/data/" + name + "/shared/binding-g18/e1"} {
		if !strings.Contains(got, s) {
			t.Errorf("the rendered template does not hold %q:\n%s", s, got)
		}
	}
	tests := []struct{ name, template, want string }{
		{"two blocks metadata", real + "---\nmetadata:\n  name: x\n", "not exactly one block metadata"},
		{"a placeholder left", strings.Replace(real, "name: __NAME__", "name: __NAME__-__FOO__", 1), "keeps the placeholder __FOO__"},
		{"another kind", strings.Replace(real, "kind: ObjectBucket", "kind: NodePool", 1), "the template is a"},
		{"a fixed name", strings.Replace(real, "name: __NAME__", "name: fixed", 1), "the template names catalyst-infra/fixed"},
		{"another namespace", strings.Replace(real, "namespace: catalyst-infra", "namespace: other", 1), "the template names other/"},
		{"another binding path", strings.Replace(real, "/e__EPOCH__", "/x__EPOCH__", 1), "the template binds"},
		{"own labels", strings.Replace(real, "\nmetadata:\n", "\nmetadata:\n  labels:\n    app.kubernetes.io/managed-by: helm\n", 1), "is no new key of the mapping"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.template == real {
				t.Fatalf("the case changes nothing in the template")
			}
			_, err := cldG18Render(tt.template, name, name, "c-1")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("render: %v, want an error saying %q", err, tt.want)
			}
		})
	}
}

func TestCLDG18Names(t *testing.T) {
	if got := cldG18Name("20261207T150405Z-ab12"); got != "g18-150405-ab12" {
		t.Errorf("cldG18Name = %q, want g18-150405-ab12", got)
	}
	b, err := os.ReadFile(filepath.Join(cldG04Repo, "platform/crossplane-claims/chart/templates/xrds/objectbucket.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`pattern: '(\^mounted/data/[^']*)'`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("the definition of ObjectBucket has no pattern of binding.path")
	}
	path := regexp.MustCompile(string(m[1]))
	for i := 0; i < 20; i++ {
		name := cldG18Name(NewRunID(time.Now()))
		if !regexp.MustCompile(`^g18-[0-9]{6}-[0-9a-f]{4}$`).MatchString(name) || len(name) > 63 {
			t.Errorf("the name %q is not a name of the check", name)
		}
		if key := cldG18Prefix + name + "/shared/binding-" + cldG18Alias + "/e1"; !path.MatchString(key) {
			t.Errorf("the definition refuses the binding path %q", key)
		}
	}
}

func TestCLDG18ContractReader(t *testing.T) {
	keys := g18ContractKeys(t)
	b, err := os.ReadFile(filepath.Join(cldG04Repo, "platform/capability-probe/chart/templates/_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`"object-storage/v1".*\(list ((?:"[^"]+" ?)+)\)`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("the probe chart names no keys of object-storage/v1")
	}
	probe := strings.Fields(strings.ReplaceAll(string(m[1]), `"`, ""))
	if strings.Join(keys, " ") != strings.Join(probe, " ") {
		t.Errorf("the contract names %q, the probe reads %q", keys, probe)
	}
	tests := []struct{ name, text, want string }{
		{"a tab", "    - version: v1\n      keys:\n\t        - name: a\n", "holds a tab"},
		{"an empty list", "    - version: v1\n      keys:\n      other: x\n", "the list keys of contract v1 is empty"},
		{"a bad item", "    - version: v1\n      keys:\n        - name: A\n", `is not "        - name: <key>"`},
		{"no version", "    - version: v2\n      keys:\n        - name: a\n", "no list keys of contract v1"},
		{"a key twice", "    - version: v1\n      keys:\n        - name: a\n        - name: a\n", "names key a twice"},
		{"no list", "    - version: v1\n  other: x\n", "ends at line 2 with no list keys"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cldG18Keys([]byte(tt.text), "v1")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("keys %q, %v; want an error saying %q", got, err, tt.want)
			}
		})
	}
	got, err := cldG18Keys([]byte("    - version: v1\n      keys:\n        - name: a\n          required: true\n\n        - name: b.c\n    - version: v2\n"), "v1")
	if err != nil || strings.Join(got, " ") != "a b.c" {
		t.Errorf("keys %q, %v; want a b.c", got, err)
	}
}

func TestCLDG18Security(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(cldG04Repo, "platform/capability-probe/chart/templates/_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)define "capabilityProbe.securityContext" -}}\n(.*?)\{\{- end }}`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("the probe chart has no securityContext helper")
	}
	// The helper writes drop: [ALL], a flow list of plain words; the reader of
	// the suite takes flow collections in JSON only.
	block := regexp.MustCompile(`\[([A-Z_]+)\]`).ReplaceAll(m[1], []byte(`["$1"]`))
	tree, err := bornLocalYAML(block)
	if err != nil {
		t.Fatalf("the securityContext helper: %v", err)
	}
	if a, b := g18Canon(t, tree), g18Canon(t, cldG18Security()); a != b {
		t.Errorf("the probe chart runs the probe with %s, the check with %s", a, b)
	}
	v, err := os.ReadFile(filepath.Join(cldG04Repo, cldG18Values))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := cldG18ProbeImage(v); err != nil || got != g18ChartImage(t) {
		t.Errorf("the check reads the image %q, %v; the probe chart runs %s", got, err, g18ChartImage(t))
	}
	// The image of the probe is read whole or refused.
	for in, want := range map[string]string{
		"image: ghcr.io/a/b:1\n": "it has no mapping image",
		"name: x\n":              "it has no mapping image",
		"image:\n  tag: \"1\"\n": `image.repository is ""`,
		"image:\n  repository: ghcr.io/a/b:1\n  tag: \"1\"\n": `image.repository is "ghcr.io/a/b:1"`,
		"image:\n  repository: ghcr.io/a/b\n":                 `image.tag is ""`,
		"image:\n  repository: ghcr.io/a/b\n  tag: \"\"\n":    `image.tag is ""`,
		"image:\n  repository: ghcr.io/a/b\n  tag: \"-a\"\n":  `image.tag is "-a"`,
		"image:\n  repository: ghcr.io/a/b\n  tag: [\"1\"]\n": `image.tag is ""`,
	} {
		if got, err := cldG18ProbeImage([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the image of %q is %q, %v; want an error saying %q", in, got, err, want)
		}
	}
	if got, err := cldG18ProbeImage([]byte("image:\n  repository: ghcr.io/a/b-c\n  tag: 'v1.2_3'\n")); err != nil || got != "ghcr.io/a/b-c:v1.2_3" {
		t.Errorf("the image is %q, %v; want ghcr.io/a/b-c:v1.2_3", got, err)
	}
}

// g18Canon is v as JSON with its key order made alike and every scalar a
// string: the reader of the suite gives the plain scalars of YAML as strings.
func g18Canon(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var back any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(g18Words(back))
	return string(b)
}

func g18Words(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = g18Words(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = g18Words(e)
		}
		return x
	case string:
		return x
	}
	return fmt.Sprint(v)
}
