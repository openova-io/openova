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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// g19World is the cluster of gate check CLD-G19: the world of CLD-G04 (its
// variables, Kustomization, Git host and commits) with a PostgresInstance, its
// Workspace, the binding in OpenBao and the probe Pod.
type g19World struct {
	*g04World
	pi, ws, binding bool
	piName          string

	piNotReady, wsNotSynced        bool
	g19Composite, class, external  string
	host                           string            // status.host; "" is 10.0.0.5
	port                           any               // status.port when portSet; otherwise the number 5432
	portSet                        bool              //
	dbs                            func(string) any  // status.databases of the named instance; nil is the one database of the file
	noBinding                      bool              // the module made the server and wrote no binding
	noPull                         bool              //
	noSA                           bool              // the API server refuses the service account
	phase, line                    string            //
	piStays, wsStays, bindingStays bool              //
	exists                         string            // "pi", "ws" or "ns": the object is there before the check
	gComp                          func(kube.Object) //
	gXRD                           func(map[string]any)
	probeSeen                      bool
	baoPaths                       []string
	nsAsked, nsMade                string // the namespace step 1 looked for, and the one step 2 made
}

// g19RunNS is the name of a run's PostgresInstance and namespace (cldG19Name).
var g19RunNS = regexp.MustCompile(`^g19-[0-9]{6}-[0-9a-f]{4}$`)

func newG19World(t *testing.T, provider string) *g19World {
	w := &g19World{g04World: newG04World(t, provider)}
	w.defaultComp = "postgresinstance-native"
	return w
}

// g19read is the read of the CLD-G04 world with the apply of this world.
func (w *g19World) g19read(r kube.Region, joined string) error {
	if len(w.commits) > 0 && w.failing > 0 {
		w.failing--
		return fmt.Errorf("[%s] kubectl %s: exit status 1: %s", r.ID, joined, g04TLS)
	}
	if w.reads++; w.pending && w.reads > w.lag {
		w.pending = false
		w.g19apply()
	}
	return nil
}

// g19apply makes the PostgresInstance, its Workspace and the binding of a
// committed file, or takes them away when the file is gone.
func (w *g19World) g19apply() {
	for _, f := range w.files {
		if m := g04NameLine.FindStringSubmatch(f.content); m != nil {
			w.pi, w.ws, w.binding, w.piName = true, true, !w.noBinding, m[1]
			return
		}
	}
	w.pi, w.ws, w.binding = w.piStays, w.wsStays, w.bindingStays && w.binding
}

func (w *g19World) postgresInstance(name string) map[string]any {
	var port any = float64(5432)
	if w.portSet {
		port = w.port
	}
	var dbs any = []any{map[string]any{"name": "g19", "owner": "g19_owner", "bindingPath": "mounted/data/" + name + "/shared/binding-g19/e1"}}
	if w.dbs != nil {
		dbs = w.dbs(name)
	}
	ready := g04Condition("Ready", "True", "Available", "")
	if w.piNotReady {
		ready = g04Condition("Ready", "False", "Creating", "")
	}
	return map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra"},
		"status": map[string]any{"host": cmp.Or(w.host, "10.0.0.5"), "port": port, "databases": dbs,
			"conditions": []any{g04Condition("Synced", "True", "ReconcileSuccess", ""), ready}}}
}

func (w *g19World) workspace(name string) map[string]any {
	synced := g04Condition("Synced", "True", "ReconcileSuccess", "")
	if w.wsNotSynced || (w.wsStays && !w.pi) {
		synced = g04Condition("Synced", "False", "ReconcileError", "cannot run plan: DBInstanceBusy")
	}
	return map[string]any{"metadata": map[string]any{"name": name, "namespace": "catalyst-infra",
		"labels":      map[string]any{"crossplane.io/composite": cmp.Or(w.g19Composite, name), "compose.openova.io/workspace-class": cmp.Or(w.class, "unit")},
		"annotations": map[string]any{"crossplane.io/external-name": cmp.Or(w.external, "catalyst-infra-"+name)}},
		"status": map[string]any{"conditions": []any{synced, g04Condition("Ready", "True", "Available", "")}}}
}

func (w *g19World) kubectl(r kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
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
	case joined == "get compositeresourcedefinitions.apiextensions.crossplane.io postgresinstances.compose.openova.io -o json":
		spec := map[string]any{"group": "compose.openova.io", "names": map[string]any{"kind": "PostgresInstance"}}
		if w.defaultComp != "" {
			spec["defaultCompositionRef"] = map[string]any{"name": w.defaultComp}
		}
		o := map[string]any{"spec": spec}
		if w.gXRD != nil {
			w.gXRD(o)
		}
		return g04JSON(w.t, o), nil
	case len(args) == 5 && args[0] == "get" && args[1] == cldG04Compositions && strings.Join(args[3:], " ") == "-o json":
		if args[2] != "postgresinstance-native" {
			return nil, fmt.Errorf(`[%s] kubectl get %s %s -o json: exit status 1: Error from server (NotFound): %s %q not found`, r.ID, cldG04Compositions, args[2], cldG04Compositions, args[2])
		}
		b, err := os.ReadFile(filepath.Join(cldG04Repo, "clusters/_template/providers/huawei/compositions/postgresinstance-native.yaml"))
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
	case len(args) == 8 && (args[1] == cldG19Instances || args[1] == cldG04Workspaces) && args[0] == "get" &&
		strings.Join(args[3:], " ") == "-n catalyst-infra --ignore-not-found -o json":
		instance := args[1] == cldG19Instances
		if len(w.commits) == 0 && ((instance && w.exists == "pi") || (!instance && w.exists == "ws")) {
			if instance {
				return g04JSON(w.t, w.postgresInstance(args[2])), nil
			}
			return g04JSON(w.t, w.workspace(args[2])), nil
		}
		if err := w.g19read(r, joined); err != nil {
			return nil, err
		}
		switch {
		case args[2] != w.piName:
			return nil, nil
		case instance && w.pi:
			return g04JSON(w.t, w.postgresInstance(args[2])), nil
		case !instance && w.ws:
			return g04JSON(w.t, w.workspace(args[2])), nil
		}
		return nil, nil
	case len(args) == 6 && args[0] == "get" && args[1] == "namespace" && strings.Join(args[3:], " ") == "--ignore-not-found -o json":
		w.nsAsked = args[2]
		if w.exists == "ns" && len(w.commits) == 0 {
			return g04JSON(w.t, map[string]any{"metadata": map[string]any{"name": args[2]}}), nil
		}
		return nil, nil
	case len(args) == 3 && args[0] == "create" && args[1] == "namespace":
		// Only the run's own namespace, the one step 1 found free, is made.
		if !g19RunNS.MatchString(args[2]) || args[2] != w.nsAsked || w.nsMade != "" {
			w.t.Errorf("the check makes namespace %q; want once the run's own, %q", args[2], w.nsAsked)
			return nil, fmt.Errorf("[%s] kubectl %s: exit status 1: Error from server (AlreadyExists)", r.ID, joined)
		}
		w.nsMade = args[2]
		return nil, nil
	case len(args) == 5 && ns != "" && strings.Join(args[2:], " ") == "create serviceaccount g19":
		if ns != w.nsMade {
			w.t.Errorf("the check makes its service account in %q, want the namespace it made, %q", ns, w.nsMade)
		}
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
	case ns != "" && strings.Join(args[2:], " ") == "create token g19 --duration=10m --audience=openbao":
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
		if w.binding && path[1] == w.piName+"/shared/binding-g19/e1" {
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
		line := fmt.Sprintf("PROBE pass postgres-v1 connected to %s:5432/g19 as g19_owner over TLS (sslmode require), wrote and read back a row, the role owns the database", cmp.Or(w.host, "10.0.0.5"))
		return []byte(cmp.Or(w.line, line) + "\n"), nil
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

// create takes the probe's SecretProviderClass and Pod.
func (w *g19World) create(stdin io.Reader) error {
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
	keys := g19ContractKeys(w.t)
	for _, it := range items {
		o := kube.Object(it)
		switch o.Str("kind") + "/" + o.Name() {
		case "Pod/probe":
			w.probeSeen = true
			if o.Str("spec", "serviceAccountName") != "g19" || !strings.Contains(string(g04JSON(w.t, it)), `"imagePullSecrets":[{"name":"ghcr-pull"}]`) {
				w.t.Errorf("the probe Pod runs as %q with %s", o.Str("spec", "serviceAccountName"), g04JSON(w.t, it))
			}
			cs := o.Objects("spec", "containers")
			if len(cs) != 1 || cs[0].Str("image") != g18ChartImage(w.t) {
				w.t.Errorf("the probe Pod runs %s, want the image of the probe chart, %s", g04JSON(w.t, it), g18ChartImage(w.t))
			} else if a := string(g04JSON(w.t, cs[0].Get("args"))); a != `["--probe","postgres-v1","--binding-dir","/bindings/g19"]` {
				w.t.Errorf("the probe Pod runs the probe with %s, want postgres-v1 on the binding at /bindings/g19", a)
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
			if want := `secretPath: "mounted/data/` + w.piName + `/shared/binding-g19/e1"`; strings.Count(objects, want) != len(keys) {
				w.t.Errorf("the SecretProviderClass reads %q, want every key at %s", objects, want)
			}
		default:
			w.t.Errorf("create -f - of an unexpected object %s", o.Str("kind")+"/"+o.Name())
		}
	}
	return nil
}

func g19ContractKeys(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(cldG04Repo, cldG19Contract))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := cldG18Keys(b, cldG19Version)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestCLDG19Registered(t *testing.T) {
	c, ok := registry[cldG19ID].(cldG19Check)
	if !ok || cldG19ID != "CLD-G19" {
		t.Fatalf("the registry must hold the check CLD-G19")
	}
	if c.kubectl == nil || c.wait != 30*time.Minute || c.interval != 15*time.Second || c.probe != 6*time.Minute {
		t.Errorf("the registered check waits %s every %s and %s for the probe (kubectl set: %t); want 30m0s every 15s and 6m0s", c.wait, c.interval, c.probe, c.kubectl != nil)
	}
	if c.git == nil || c.git.Attempts != 5 || c.git.FirstWait != 2*time.Second || c.git.Budget != 2*time.Minute || c.git.Sleep != nil || c.git.Now != nil {
		t.Errorf("the registered removal retries by %+v; want 5 attempts, a first wait of 2s, a budget of 2m, real waits and clock", c.git)
	}
}

func TestCLDG19Walk(t *testing.T) {
	var (
		step1  = []string{"CLD-G19.2: step 1 must pass first", "CLD-G19.3: step 1 must pass first", "CLD-G19.4: step 1 must pass first", "CLD-G19.5: step 1 must pass first"}
		step2  = []string{"CLD-G19.3: step 2 must pass first"}
		both   = "create delete"
		module = "want git::<Git address>//infra/providers/huawei/day2/postgresinstance?ref=<revision>"
		resSet = func(f func(rs []any) []any) func(kube.Object) {
			return func(o kube.Object) { g04SetResources(o, f(g04Resources(o))) }
		}
		db = func(name, owner, path string) map[string]any {
			return map[string]any{"name": name, "owner": owner, "bindingPath": path}
		}
		own = func(name string) string { return "mounted/data/" + name + "/shared/binding-g19/e1" }
	)
	port := func(v any) func(w *g19World) { return func(w *g19World) { w.port, w.portSet = v, true } }
	dbs := func(f func(name string) any) func(w *g19World) { return func(w *g19World) { w.dbs = f } }
	line := func(l string) func(w *g19World) { return func(w *g19World) { w.line = l } }
	tests := []struct {
		name     string
		provider string
		set      func(w *g19World)
		letters  string
		errs     []string
		skips    []string
		ops      string
	}{
		{name: "the server is made, probed and removed", provider: "huawei", letters: "PPPPP", ops: both},
		{name: "the local pack offers no server", provider: "local", letters: "FSSSS", skips: step1,
			errs: []string{"the pack local does not offer postgresinstance (infra/providers/local/profile.yaml spec.day2.contracts)"}},
		{name: "the hetzner pack offers no server", provider: "hetzner", letters: "FSSSS", skips: step1,
			errs: []string{"the pack hetzner does not offer postgresinstance"}},
		{name: "the commit is refused", provider: "huawei", set: func(w *g19World) { w.answers["create"] = []string{"403"} },
			letters: "PFSPP", skips: step2, errs: []string{"boom"}},
		{name: "the PostgresInstance is not Ready", provider: "huawei", set: func(w *g19World) { w.piNotReady = true },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"PostgresInstance Synced=True (ReconcileSuccess: ), Ready=False (Creating: )"}},
		{name: "the Workspace is not Synced", provider: "huawei", set: func(w *g19World) { w.wsNotSynced = true },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"DBInstanceBusy"}},
		{name: "the Workspace belongs to another composite", provider: "huawei", set: func(w *g19World) { w.g19Composite = "x" },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`crossplane.io/composite is "x"`}},
		{name: "the Workspace is a pool", provider: "huawei", set: func(w *g19World) { w.class = "pool" },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`workspace-class is "pool", want "unit"`}},
		{name: "the Workspace has another external name", provider: "huawei", set: func(w *g19World) { w.external = "y" },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`external-name is "y"`}},
		{name: "the host is an IPv6 address", provider: "huawei", set: func(w *g19World) { w.host = "fe80::1" },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`status.host "fe80::1" is not an address or a host name`}},
		{name: "the host is no host name", provider: "huawei", set: func(w *g19World) { w.host = "bad_host" },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`status.host "bad_host" is not an address or a host name`}},
		{name: "the port is 0", provider: "huawei", set: port(float64(0)),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.port 0 is not a port"}},
		{name: "the port is above 65535", provider: "huawei", set: port(float64(70000)),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.port 70000 is not a port"}},
		{name: "the port text has a leading zero", provider: "huawei", set: port("05432"),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.port 05432 is not a port"}},
		{name: "the port is no whole number", provider: "huawei", set: port(5432.5),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.port 5432.5 is not a port"}},
		{name: "the status names no port", provider: "huawei", set: port(nil),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.port <nil> is not a port"}},
		{name: "the database has another owner", provider: "huawei", set: dbs(func(n string) any { return []any{db("g19", "postgres", own(n))} }),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`status.databases[0] is {name "g19", owner "postgres"`}},
		{name: "the database binds another path", provider: "huawei", set: dbs(func(string) any { return []any{db("g19", "g19_owner", own("other"))} }),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`bindingPath "mounted/data/other/shared/binding-g19/e1"}, want`}},
		{name: "the status names no database", provider: "huawei", set: dbs(func(string) any { return []any{} }),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.databases holds 0 entries, want one"}},
		{name: "the status names two databases", provider: "huawei", set: dbs(func(n string) any { return []any{db("g19", "g19_owner", own(n)), db("g19", "g19_owner", own(n))} }),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"status.databases holds 2 entries, want one"}},
		{name: "the databases are no list", provider: "huawei", set: dbs(func(n string) any { return db("g19", "g19_owner", own(n)) }),
			letters: "PFSPP", skips: step2, ops: both, errs: []string{"not a list"}},
		{name: "the module writes no binding", provider: "huawei", set: func(w *g19World) { w.noBinding = true },
			letters: "PFSPP", skips: step2, ops: both, errs: []string{`gave "absent", not "ok"`}},
		{name: "the probe fails", provider: "huawei", set: func(w *g19World) {
			w.phase, w.line = "Failed", "PROBE fail postgres-v1 connect: pq: password authentication failed"
		}, letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Failed"}},
		{name: "the pull secret never comes", provider: "huawei", set: func(w *g19World) { w.noPull = true },
			letters: "PPFPP", ops: both, errs: []string{"ghcr-pull"}},
		{name: "the probe connects to another server", provider: "huawei", set: func(w *g19World) {
			w.line = "PROBE pass postgres-v1 connected to 10.0.0.6:5432/g19 as g19_owner over TLS (sslmode require), wrote and read back a row, the role owns the database"
		}, letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Succeeded and printed", "want the probe to connect to 10.0.0.5:5432/g19 as g19_owner"}},
		{name: "the probe connects without TLS", provider: "huawei", set: func(w *g19World) {
			w.line = "PROBE pass postgres-v1 connected to 10.0.0.5:5432/g19 as g19_owner over TLS (sslmode disable), wrote and read back a row, the role owns the database"
		}, letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Succeeded and printed"}},
		{name: "the probe connects to another port", provider: "huawei", set: line("PROBE pass postgres-v1 connected to 10.0.0.5:5433/g19 as g19_owner over TLS (sslmode require), wrote and read back a row, the role owns the database"), letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Succeeded and printed"}},
		{name: "the probe connects to another database", provider: "huawei", set: line("PROBE pass postgres-v1 connected to 10.0.0.5:5432/postgres as g19_owner over TLS (sslmode require), wrote and read back a row, the role owns the database"), letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Succeeded and printed"}},
		{name: "the probe connects as another role", provider: "huawei", set: line("PROBE pass postgres-v1 connected to 10.0.0.5:5432/g19 as postgres over TLS (sslmode require), wrote and read back a row, the role owns the database"), letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Succeeded and printed"}},
		{name: "the probe does not find the role owns the database", provider: "huawei", set: line("PROBE pass postgres-v1 connected to 10.0.0.5:5432/g19 as g19_owner over TLS (sslmode require), wrote and read back a row"), letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Succeeded and printed"}},
		{name: "the probe ends Failed after printing a pass", provider: "huawei", set: func(w *g19World) { w.phase = "Failed" },
			letters: "PPFPP", ops: both, errs: []string{"the probe Pod ended Failed"}},
		{name: "the PostgresInstance stays", provider: "huawei", set: func(w *g19World) { w.piStays = true },
			letters: "PPPFP", ops: both, errs: []string{"PostgresInstance present=true"}},
		{name: "the Workspace stays on a busy server", provider: "huawei", set: func(w *g19World) { w.wsStays = true },
			letters: "PPPFP", ops: both, errs: []string{"Workspace present=true", "DBInstanceBusy"}},
		{name: "the binding stays", provider: "huawei", set: func(w *g19World) { w.bindingStays = true },
			letters: "PPPFP", ops: both, errs: []string{`gave "ok", not "absent"`}},
		{name: "the PostgresInstance is there before", provider: "huawei", set: func(w *g19World) { w.exists = "pi" },
			letters: "FSSSS", skips: step1, errs: []string{"the postgresinstances.compose.openova.io g19-", "exists before the check made it"}},
		{name: "the Workspace is there before", provider: "huawei", set: func(w *g19World) { w.exists = "ws" },
			letters: "FSSSS", skips: step1, errs: []string{"exists before the check made it"}},
		{name: "the namespace is there before", provider: "huawei", set: func(w *g19World) { w.exists = "ns" },
			letters: "FSSSS", skips: step1, errs: []string{"the namespace g19-", "exists before the check made it"}},
		{name: "the provider is no pack", provider: "huawei", set: func(w *g19World) { w.vars["PROVIDER"] = "Huawei!" },
			letters: "FSSSS", skips: step1, errs: []string{"not the name of a provider pack"}},
		{name: "the FQDN is no domain", provider: "huawei", set: func(w *g19World) { w.vars["SOVEREIGN_FQDN"] = "bad_fqdn" },
			letters: "FSSSS", skips: step1, errs: []string{"not a domain name"}},
		{name: "the Kustomization applies another folder", provider: "huawei", set: func(w *g19World) { w.folder = "./clusters/other/regions/x" },
			letters: "FSSSS", skips: step1, errs: []string{"want ./clusters/t42.omani.works/regions/<region-id>"}},
		{name: "the definition names no default Composition", provider: "huawei", set: func(w *g19World) { w.defaultComp = "" },
			letters: "FSSSS", skips: step1, errs: []string{"the definition postgresinstances.compose.openova.io names no default Composition"}},
		{name: "the default Composition is another", provider: "huawei", set: func(w *g19World) { w.defaultComp = "objectbucket-native" },
			letters: "FSSSS", skips: step1, errs: []string{`"objectbucket-native" not found`}},
		{name: "the Composition composes a NodePool", provider: "huawei", set: func(w *g19World) {
			w.gComp = func(o kube.Object) {
				o["spec"].(map[string]any)["compositeTypeRef"].(map[string]any)["kind"] = "NodePool"
			}
		}, letters: "FSSSS", skips: step1, errs: []string{"not PostgresInstance of compose.openova.io/v1alpha1"}},
		{name: "the Composition makes two Workspaces", provider: "huawei", set: func(w *g19World) {
			w.gComp = resSet(func(rs []any) []any { return append(rs, rs[0]) })
		}, letters: "FSSSS", skips: step1, errs: []string{"makes 2 Workspaces"}},
		{name: "the Composition makes another module", provider: "huawei", set: func(w *g19World) {
			w.gComp = resSet(func(rs []any) []any {
				base := rs[0].(map[string]any)["base"].(map[string]any)
				base["spec"].(map[string]any)["forProvider"].(map[string]any)["module"] = "git::x//y"
				return rs
			})
		}, letters: "FSSSS", skips: step1, errs: []string{"the server's Workspace the module", module}},
		{name: "the Composition makes the module of another unit", provider: "huawei", set: func(w *g19World) {
			w.gComp = resSet(func(rs []any) []any {
				fp := rs[0].(map[string]any)["base"].(map[string]any)["spec"].(map[string]any)["forProvider"].(map[string]any)
				fp["module"] = strings.Replace(fp["module"].(string), "/day2/postgresinstance?ref=", "/day2/nodepool?ref=", 1)
				return rs
			})
		}, letters: "FSSSS", skips: step1, errs: []string{module}},
		{name: "the Composition also makes a resource that is no Workspace", provider: "huawei", set: func(w *g19World) {
			w.gComp = resSet(func(rs []any) []any {
				return append(rs, map[string]any{"name": "note", "base": map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}})
			})
		}, letters: "PPPPP", ops: both},
		{name: "the service account is refused", provider: "huawei", set: func(w *g19World) { w.noSA = true },
			letters: "PFSSP", skips: []string{"CLD-G19.3: step 2 must pass first", "CLD-G19.4: step 2 sent no commit, so there is nothing to remove"},
			errs: []string{"serviceaccounts is forbidden"}},
		{name: "the Git host names no blob", provider: "huawei", set: func(w *g19World) { w.answers["read"] = []string{"200"} },
			letters: "PPPFP", ops: "create", errs: []string{"names no blob"}},
		{name: "the port is text and the host a name", provider: "huawei", set: func(w *g19World) { w.port, w.portSet, w.host = "5432", true, "pg.internal" },
			letters: "PPPPP", ops: both},
		{name: "the reads fail a while after the commit", provider: "huawei", set: func(w *g19World) { w.failing = 3 },
			letters: "PPPPP", ops: both},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newG19World(t, tt.provider)
			if tt.set != nil {
				tt.set(w)
			}
			var sleeps []time.Duration
			c := cldG19Check{kubectl: w.kubectl, wait: 100 * time.Millisecond, interval: time.Millisecond, probe: 50 * time.Millisecond, git: g04Policy(&sleeps)}
			r := runCheck(t, "cld-g19", c, &CheckContext{RepoRoot: cldG04Repo})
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
				g19CheckFile(t, w)
			}
			if letters == "PPPPP" && (!w.probeSeen || len(w.baoPaths) != 2) {
				t.Errorf("a passing run made the probe (%t) and asked OpenBao %q", w.probeSeen, w.baoPaths)
			}
			if w.nsMade != "" {
				t.Errorf("the check left the namespace %s it made", w.nsMade)
			}
		})
	}
}

// g19CheckFile checks the file the check committed and removed.
func g19CheckFile(t *testing.T, w *g19World) {
	t.Helper()
	made := w.commits[0]
	m := regexp.MustCompile(`^clusters/t42\.omani\.works/regions/me-east-215-a/platform/infrastructure/postgresinstances/(g19-[0-9]{6}-[0-9a-f]{4})\.yaml$`).FindStringSubmatch(made.path)
	if m == nil {
		t.Fatalf("the check committed %q", made.path)
	}
	for _, s := range []string{"apiVersion: compose.openova.io/v1alpha1\n", "kind: PostgresInstance\n", "  name: " + m[1] + "\n", "  namespace: catalyst-infra\n",
		"app.kubernetes.io/managed-by: flux", `catalyst.openova.io/change-id: "` + made.changeID + `"`,
		"spec:\n  version: \"17\"\n  size: small\n  storageGiB: 40\n  highAvailability: false\n  backupRetentionDays: 7\n  databases:\n    - name: g19\n      owner: g19_owner\n      binding:\n        path: mounted/data/" + m[1] + "/shared/binding-g19/e1\n"} {
		if !strings.Contains(made.content, s) {
			t.Errorf("the committed file does not hold %q:\n%s", s, made.content)
		}
	}
	if gone := w.commits[1]; gone.path != made.path || len(w.files) != 0 {
		t.Errorf("the check removed %q and left %d files", gone.path, len(w.files))
	}
}

func TestCLDG19NoCheckout(t *testing.T) {
	w := newG19World(t, "huawei")
	r := runCheck(t, "cld-g19", cldG19Check{kubectl: w.kubectl, wait: time.Millisecond, interval: time.Millisecond, probe: time.Millisecond}, &CheckContext{})
	if got := failedSteps(r); len(got) != 1 || got[0] != "the run has no checkout of the tree to read the pack's profile from" || len(w.commits) != 0 {
		t.Errorf("without a checkout: failed steps %q, %d commits", got, len(w.commits))
	}
}

// TestCLDG19Names holds the names of the check to the module's own rules: the
// instance name and the binding path of a database, read from its variables.
func TestCLDG19Names(t *testing.T) {
	if got := cldG19Name("20261207T150405Z-ab12"); got != "g19-150405-ab12" {
		t.Errorf("cldG19Name = %q, want g19-150405-ab12", got)
	}
	b, err := os.ReadFile(filepath.Join(cldG04Repo, "infra/providers/huawei/day2/postgresinstance/variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	name := regexp.MustCompile(`regex\("([^"]*)", var\.instance_name\)`).FindSubmatch(b)
	path := regexp.MustCompile(`regex\("(\^mounted/data/[^"]*)"`).FindSubmatch(b)
	if name == nil || path == nil {
		t.Fatalf("the module's variables hold no rule of the instance name (%t) or of the binding path (%t)", name != nil, path != nil)
	}
	nameRule, pathRule := regexp.MustCompile(string(name[1])), regexp.MustCompile(string(path[1]))
	for i := 0; i < 20; i++ {
		n := cldG19Name(NewRunID(time.Now()))
		if !g19RunNS.MatchString(n) || !nameRule.MatchString(n) {
			t.Errorf("the module refuses the instance name %q", n)
		}
		if key := cldG18Prefix + n + "/shared/binding-" + cldG19Alias + "/e1"; !pathRule.MatchString(key) {
			t.Errorf("the module refuses the binding path %q", key)
		}
	}
	if file := cldG19File("g19-150405-ab12", "g19-150405-ab12/shared/binding-g19/e1", "c-1"); !strings.Contains(file, "        path: mounted/data/g19-150405-ab12/shared/binding-g19/e1\n") {
		t.Errorf("the file binds another path:\n%s", file)
	}
}

func TestCLDG19Contracts(t *testing.T) {
	for _, tt := range []struct {
		pack  string
		offer bool
	}{{"huawei", true}, {"local", false}, {"hetzner", false}, {"given-server", false}, {"no-such-pack", false}} {
		got, err := cldG19Offers(cldG04Repo, tt.pack)
		if err != nil || got == nil || slices.Contains(got, cldG19Offer) != tt.offer {
			t.Errorf("the pack %s offers %q, %v; want postgresinstance offered: %t", tt.pack, got, err, tt.offer)
		}
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "infra", "providers", "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "infra", "providers", "x", "profile.yaml"), []byte("spec:\n  day2:\n    contracts: [postgresinstance]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := cldG19Offers(root, "x"); err == nil || !strings.Contains(err.Error(), `infra/providers/x/profile.yaml: the line "  day2:" is not`) {
		t.Errorf("a profile of another layout offers %q, %v; want an error naming the file and the line", got, err)
	}
	for _, tt := range []struct{ name, text, want string }{
		{"two lines", "spec:\n  day2: {contracts: [a]}\n  day2: {contracts: [b]}\n", "it holds 2 lines day2, want one"},
		{"no line", "spec:\n  name: x\n", "it holds 0 lines day2, want one"},
		{"no space after the comma", "spec:\n  day2: {contracts: [a,b]}\n", "is not"},
		{"another indent", "spec:\n    day2: {contracts: [a]}\n", "is not"},
		{"a capital", "spec:\n  day2: {contracts: [A]}\n", "is not"},
		{"a block list", "spec:\n  day2:\n    contracts: [a]\n", "is not"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cldG19Contracts([]byte(tt.text))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("offers %q, %v; want an error saying %q", got, err, tt.want)
			}
		})
	}
	for text, want := range map[string]string{
		"spec:\n  day2: {contracts: []}\n":                "",
		"spec:\n  day2: {contracts: [a]}\n":               "a",
		"spec:\n  day2: {contracts: [a, b2, postgres]}\n": "a b2 postgres",
	} {
		got, err := cldG19Contracts([]byte(text))
		if err != nil || got == nil || strings.Join(got, " ") != want {
			t.Errorf("the offers of %q are %q, %v; want %q", text, got, err, want)
		}
	}
}

func TestCLDG19ContractReader(t *testing.T) {
	keys := g19ContractKeys(t)
	b, err := os.ReadFile(filepath.Join(cldG04Repo, "platform/capability-probe/chart/templates/_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`"postgres/v1".*\(list ((?:"[^"]+" ?)+)\)`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("the probe chart names no keys of postgres/v1")
	}
	probe := strings.Fields(strings.ReplaceAll(string(m[1]), `"`, ""))
	if strings.Join(keys, " ") != strings.Join(probe, " ") {
		t.Errorf("the contract names %q, the probe reads %q", keys, probe)
	}
}

// TestCLDG19Outputs holds the Composition to the module: every output it
// copies to the status is an output of the unit module, and each variable of
// the module it sets comes from the field of the PostgresInstance of its name.
func TestCLDG19Outputs(t *testing.T) {
	comp, err := os.ReadFile(filepath.Join(cldG04Repo, "clusters/_template/providers/huawei/compositions/postgresinstance-native.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	outputs, err := os.ReadFile(filepath.Join(cldG04Repo, "infra/providers/huawei/day2/postgresinstance/outputs.tf"))
	if err != nil {
		t.Fatal(err)
	}
	copied := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^ *fromFieldPath: status\.atProvider\.outputs\.([a-z_]+)\n *toFieldPath: (status\.[a-z]+)$`).FindAllSubmatch(comp, -1) {
		copied[string(m[1])] = string(m[2])
	}
	want := map[string]string{"endpoint_host": "status.host", "endpoint_port": "status.port", "databases": "status.databases"}
	if fmt.Sprint(copied) != fmt.Sprint(want) {
		t.Errorf("the Composition copies the outputs %v, want %v", copied, want)
	}
	keys, set := regexp.MustCompile(`(?m)^ *- key: ([a-z_]+)$`).FindAllSubmatch(comp, -1), map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^ *fromFieldPath: ((?:metadata|spec)\.[a-zA-Z]+)\n *toFieldPath: spec\.forProvider\.vars\[(\d)\]\.value$`).FindAllSubmatch(comp, -1) {
		if i := int(m[2][0] - '0'); i < len(keys) {
			set[string(keys[i][1])] = string(m[1])
		}
	}
	want = map[string]string{"instance_name": "metadata.name", "pg_version": "spec.version", "size": "spec.size", "storage_gib": "spec.storageGiB", "high_availability": "spec.highAvailability", "backup_retention_days": "spec.backupRetentionDays", "region": "spec.region", "databases": "spec.databases"}
	if len(keys) != len(want) || fmt.Sprint(set) != fmt.Sprint(want) {
		t.Errorf("the Composition sets %d variables of the module, from the fields %v, want %v", len(keys), set, want)
	}
	for out := range copied {
		if !regexp.MustCompile(`(?m)^output "` + out + `" \{$`).Match(outputs) {
			t.Errorf("the Composition copies the output %s, which the module does not have", out)
		}
	}
}

func TestCLDG19Port(t *testing.T) {
	for _, tt := range []struct {
		in   any
		want string
	}{
		{float64(5432), "5432"}, {1, "1"}, {int64(65535), "65535"}, {json.Number("6432"), "6432"}, {"5432", "5432"}, {"65535", "65535"}, {"1", "1"},
		{float64(0), ""}, {float64(65536), ""}, {float64(5432.5), ""}, {float64(-1), ""}, {json.Number("x"), ""}, {json.Number("5432.5"), ""},
		{"0", ""}, {"05432", ""}, {"+5432", ""}, {"65536", ""}, {"99999", ""}, {"", ""}, {"54 32", ""}, {nil, ""}, {true, ""}, {[]any{5432}, ""},
	} {
		got, ok := cldG19Port(tt.in)
		if got != tt.want || ok != (tt.want != "") {
			t.Errorf("cldG19Port(%#v) = %q, %t; want %q", tt.in, got, ok, tt.want)
		}
	}
}

func TestCLDG19IsHost(t *testing.T) {
	for host, want := range map[string]bool{
		"10.0.0.5": true, "pg.internal": true, "a": true, "db-1.rds.example.cloud": true,
		strings.Repeat("a.", 126) + "a": true, strings.Repeat("a.", 127) + "a": false,
		"fe80::1": false, "::ffff:10.0.0.5": false, "10.0.0.5:5432": false, "bad_host": false, "": false,
		"-a": false, "a-": false, "A.b": false, "a..b": false, ".a": false, "a.": false,
	} {
		if got := cldG19IsHost(host); got != want {
			t.Errorf("cldG19IsHost(%q) = %t, want %t", host, got, want)
		}
	}
}

func TestCLDG19Databases(t *testing.T) {
	const path = "mounted/data/g19-150405-ab12/shared/binding-g19/e1"
	one := func(name, owner, p string) []any {
		return []any{map[string]any{"name": name, "owner": owner, "bindingPath": p}}
	}
	if err := cldG19Databases(one("g19", "g19_owner", path), path); err != nil {
		t.Errorf("the one database of the file: %v", err)
	}
	for _, tt := range []struct {
		name string
		in   any
		want string
	}{
		{"absent", nil, "status.databases is <nil>, not a list"},
		{"a mapping", map[string]any{"name": "g19"}, "not a list"},
		{"empty", []any{}, "holds 0 entries, want one"},
		{"two", append(one("g19", "g19_owner", path), one("g19", "g19_owner", path)...), "holds 2 entries, want one"},
		{"no mapping", []any{"g19"}, `status.databases[0] is {name "", owner "", bindingPath ""}`},
		{"another name", one("app", "g19_owner", path), `{name "app", owner "g19_owner"`},
		{"another owner", one("g19", "app", path), `owner "app"`},
		{"another path", one("g19", "g19_owner", "mounted/data/x/shared/binding-g19/e1"), `bindingPath "mounted/data/x/shared/binding-g19/e1"}, want {name "g19", owner "g19_owner", bindingPath "` + path + `"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := cldG19Databases(tt.in, path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("cldG19Databases: %v, want an error saying %q", err, tt.want)
			}
		})
	}
}
