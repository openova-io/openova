package fluxfirst

// SEC-656: the account of the step may do what the step does and nothing else,
// it is gone once Flux is there, and a run that failed or was cut off is
// replaced by the next one.

import (
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const folder = tree + "clusters/_template/bootstrap-secrets/"

// rule is one rule of a Role or a ClusterRole.
type rule struct {
	APIGroups       []string `json:"apiGroups"`
	Resources       []string `json:"resources"`
	ResourceNames   []string `json:"resourceNames"`
	NonResourceURLs []string `json:"nonResourceURLs"`
	Verbs           []string `json:"verbs"`
}

// account reads the rights of the manifest as "verb group/resource name", with
// the namespace in front for a Role and "*" for a rule that names no object.
func account(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(folder + "flux-first/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rights := map[string]bool{}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Rules []rule `json:"rules"`
		}
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatal(err)
		}
		for _, r := range o.Rules {
			if len(r.NonResourceURLs) != 0 {
				t.Errorf("%s: a right on %v", o.Kind, r.NonResourceURLs)
			}
			names := r.ResourceNames
			if len(names) == 0 {
				names = []string{"*"}
			}
			for _, g := range r.APIGroups {
				for _, res := range r.Resources {
					for _, n := range names {
						for _, v := range r.Verbs {
							rights[strings.TrimPrefix(o.Metadata.Namespace+" ", " ")+v+" "+g+"/"+res+" "+n] = true
						}
					}
				}
			}
		}
	}
	return rights
}

// guarded answers as the API server does to the account of the manifest: 403
// for what no rule grants. It keeps the rights the step used. The first write
// to each object meets a conflict, so that the step also reads one object.
type guarded struct {
	*cluster
	rights, used map[string]bool
	met          map[string]bool
}

func (g *guarded) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if r.URL.Path != "/version" { // every signed-in account may read it
		verb, group, rest, ns := "get", p[1], p[3:], ""
		if len(rest) > 2 && rest[0] == "namespaces" {
			ns, rest = rest[1]+" ", rest[2:]
		}
		resource, name := rest[0], "*"
		switch {
		case r.Method == http.MethodPatch:
			verb = "patch"
		case len(rest) == 1:
			verb = "list"
		}
		if len(rest) > 1 {
			name = rest[1]
		}
		if len(rest) > 2 {
			resource += "/" + rest[2]
		}
		right := ""
		for _, try := range []string{ns, ""} {
			for _, n := range []string{name, "*"} {
				if k := try + verb + " " + group + "/" + resource + " " + n; right == "" && g.rights[k] {
					right = k
				}
			}
		}
		g.mu.Lock()
		if right == "" {
			g.used["NOT GRANTED "+ns+verb+" "+group+"/"+resource+" "+name] = true
		} else {
			g.used[right] = true
		}
		first := verb == "patch" && name == "app" && !g.met[r.URL.Path]
		g.met[r.URL.Path] = true
		g.mu.Unlock()
		if right == "" {
			http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
			return
		}
		if first {
			http.Error(w, `{"message":"conflict"}`, http.StatusConflict)
			return
		}
	}
	g.cluster.ServeHTTP(w, r)
}

// The rights of the manifest are the ones a whole run uses: one that is missing
// and one that is not needed are both a finding. The list stands here in words,
// so that a change of the account is read as one.
func TestTheAccountHoldsTheRightsTheStepUsesAndNoOther(t *testing.T) {
	c := older()
	c.stored = map[string][]string{}
	for _, d := range definitions {
		c.stored[d] = []string{"v2beta2", "v2"}
	}
	g := &guarded{cluster: c, rights: account(t), used: map[string]bool{}, met: map[string]bool{}}
	if _, err := run(t, g); err != nil {
		t.Errorf("the step cannot run with the account: %v", err)
	}
	if !reflect.DeepEqual(g.used, g.rights) {
		for k := range g.rights {
			if !g.used[k] {
				t.Errorf("granted and not needed: %s", k)
			}
		}
		for k := range g.used {
			if !g.rights[k] {
				t.Errorf("needed: %s", k)
			}
		}
	}
	want := []string{}
	for _, n := range []string{"source", "kustomize", "helm"} {
		want = append(want, "flux-system get apps/deployments "+n+"-controller")
	}
	for _, d := range definitions {
		plural, group, _ := strings.Cut(d, ".")
		for _, v := range []string{"get", "list", "patch"} {
			want = append(want, v+" "+group+"/"+plural+" *")
		}
		want = append(want, "get apiextensions.k8s.io/customresourcedefinitions "+d,
			"patch apiextensions.k8s.io/customresourcedefinitions/status "+d)
	}
	got := make([]string, 0, len(g.rights))
	for k := range g.rights {
		got = append(got, k)
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the account may\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// dying answers n requests and then none: the run is cut off there.
type dying struct {
	*cluster
	n, asked int
}

func (d *dying) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.asked++
	over := d.asked > d.n
	d.mu.Unlock()
	if over {
		http.Error(w, `{"message":"cut off"}`, http.StatusServiceUnavailable)
		return
	}
	d.cluster.ServeHTTP(w, r)
}

// A run that failed is followed by one that finishes, wherever it was cut off,
// and the account is never gone before Flux is there.
func TestTheNextRunFinishesWhatOneCutOffBegan(t *testing.T) {
	whole := &dying{cluster: older(), n: 1 << 20}
	if _, err := run(t, whole); err != nil {
		t.Fatal(err)
	}
	if whole.asked < 15 {
		t.Fatalf("a whole run asks %d times: the cuts below prove little", whole.asked)
	}
	for n := 0; n < whole.asked; n++ {
		c := older()
		if _, err := run(t, &dying{cluster: c, n: n}); err == nil {
			t.Errorf("cut off after %d requests, the run ended well", n)
		}
		if c.left != 0 {
			t.Errorf("cut off after %d requests, the account was already gone", n)
		}
		if _, err := run(t, c); err != nil || c.left != 1 || c.early || c.chart != "9.9.9" {
			t.Errorf("the run after one cut off after %d requests: %v, left %d times, early %v, chart %s", n, err, c.left, c.early, c.chart)
		}
	}
}

// A state only a repair changes: the run fails, and the one after the repair
// finishes, with nothing else done.
func TestTheRunAfterARepairFinishes(t *testing.T) {
	c := older()
	c.suspended = true
	if _, err := run(t, c); err == nil || c.left != 0 {
		t.Fatalf("suspended: %v, left %d times", err, c.left)
	}
	c.suspended = false
	if _, err := run(t, c); err != nil || c.left != 1 {
		t.Errorf("after the repair: %v, left %d times", err, c.left)
	}
}

// Without the Kustomization the account would stay: the run says so.
func TestAnAccountThatCannotBeTakenAwayIsAFailure(t *testing.T) {
	c := older()
	c.roll("2.8.8")
	c.no = true
	if _, err := run(t, c); err == nil || !strings.Contains(err.Error(), "flux-first-2-8-0") {
		t.Errorf("err = %v", err)
	}
}

// The name in the command, in the manifest and in Minimum is one.
func TestTheStepIsNamedAfterTheVersionItBrings(t *testing.T) {
	raw, err := os.ReadFile(folder + "flux-first.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec map[string]any `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &k); err != nil {
		t.Fatal(err)
	}
	want := "flux-first-" + strings.ReplaceAll(Minimum, ".", "-")
	if k.Metadata.Name != want || !strings.HasSuffix(own, "/"+want) {
		t.Errorf("the manifest names %s, the command %s, want %s", k.Metadata.Name, own, want)
	}
	if _, stated := k.Spec["components"]; stated {
		t.Error("the manifest states spec.components: Flux then writes it over the value of the step")
	}
	if _, err := os.Stat(folder + "flux-first/" + moved + "/kustomization.yaml"); err != nil {
		t.Error(err)
	}
}
