package clusterclass

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// repo is the root of the repository, from this package's folder.
const repo = "../../../../../.."

// doc returns a class file of name and provider with every flag true but those of off.
func doc(name, provider string, mayHost bool, off ...string) string {
	var b strings.Builder
	b.WriteString("# a class\nname: " + name + "\nkind: managed-byo-cilium\nprovider: " + provider +
		"\ndistribution: k3s\nmayHostControlPlane: " + map[bool]string{true: "true", false: "false"}[mayHost] + "\ncapabilities:\n")
	for _, k := range Flags {
		v := "true"
		for _, o := range off {
			if o == k {
				v = "false"
			}
		}
		b.WriteString("  " + k + ": " + v + "\n")
	}
	b.WriteString("notes: Some text.\n")
	return b.String()
}

// wantFeatures are the features of the ticket in their order, each with the
// flag it follows; the control plane, first, follows mayHostControlPlane and
// every flag. Written out here, never read from the code's own table.
var wantFeatures = []struct{ id, flag string }{
	{"control-plane", ""},
	{"organization-workloads", "policy.cilium"},
	{"dns-egress", "policy.fqdn"},
	{"l7-rules", "policy.l7"},
	{"multi-region", "mesh.cilium"},
	{"gateway", "gateway.cilium"},
	{"edge-listeners", "gateway.hostPort"},
	{"encryption-in-transit", "encryption.wireguard"},
	{"flows", "observability.hubble"},
}

// boundReason reports whether reason is the reason of a feature whose flag is
// false: the flag, then the consequence.
func boundReason(reason, flag string) bool {
	prefix := flag + " is false on this class: "
	return strings.HasPrefix(reason, prefix) && len(reason) > len(prefix)
}

// keys returns the keys of m, sorted and joined by spaces.
func keys(m map[string]any) string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func feature(t *testing.T, c Class, id string) Feature {
	t.Helper()
	for _, f := range c.Features {
		if f.ID == id {
			return f
		}
	}
	t.Fatalf("class %s lists no feature %s", c.Name, id)
	return Feature{}
}

// TestRepoClasses reads the class files of this repository: the reference
// class hosts the control plane with every feature; the managed class of the
// reference cloud hosts Organization workloads and lists the features it
// cannot have as not available.
func TestRepoClasses(t *testing.T) {
	classes, err := Load(filepath.Join(repo, "platform", "cluster-classes"), filepath.Join(repo, "infra", "providers"))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Class{}
	for _, c := range classes {
		byName[c.Name] = c
	}
	ref, managed := byName["reference-k3s-cilium"], byName["cce-standard-vpc"]
	if ref.Name == "" || managed.Name == "" {
		t.Fatalf("classes %v: want reference-k3s-cilium and cce-standard-vpc", byName)
	}
	for _, f := range ref.Features {
		if !f.Available || f.Reason != "" {
			t.Errorf("reference class: %+v, want available", f)
		}
	}
	for id, want := range map[string]bool{"control-plane": false, "organization-workloads": true, "dns-egress": true,
		"l7-rules": true, "gateway": true, "edge-listeners": true, "multi-region": false, "encryption-in-transit": false,
		"flows": true} {
		if f := feature(t, managed, id); f.Available != want || (f.Reason == "") == !want {
			t.Errorf("managed class: %+v, want available %v with a reason only when not", f, want)
		}
	}
	if f, want := feature(t, managed, "control-plane"), "the class file sets mayHostControlPlane to false; false on this class: "+
		"dataplane.kubeProxyFree, mesh.cilium, encryption.wireguard; the control plane needs every capability"; f.Reason != want {
		t.Errorf("managed class: control plane %q, want %q", f.Reason, want)
	}
	if got := Admitted(classes, "hetzner"); len(got) != 1 || got[0].Name != "reference-k3s-cilium" {
		t.Errorf("admitted on hetzner: %v, want the reference class only", got)
	}
	if got := Admitted(classes, "huawei"); len(got) != 2 {
		t.Errorf("admitted on huawei: %d classes, want 2", len(got))
	}
}

// TestFeatures turns each flag off alone: the feature bound to it, and the
// control plane, become not available with a reason naming the flag; every
// other feature stays available; no feature is ever left out, and the order
// is the ticket's. With mayHostControlPlane false the control plane names it,
// and names the flags that are false too, never claiming a feature the class
// cannot have.
func TestFeatures(t *testing.T) {
	for _, flag := range Flags {
		if flag == "lb.noNodePort" {
			continue
		}
		c, err := Parse([]byte(doc("x", "any", true, flag)))
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Features) != len(wantFeatures) {
			t.Fatalf("%s off: %d features, want %d", flag, len(c.Features), len(wantFeatures))
		}
		for i, w := range wantFeatures {
			f := c.Features[i]
			off := w.flag == "" || w.flag == flag
			switch {
			case f.ID != w.id || f.Title == "":
				t.Errorf("%s off: feature %d is %+v, want %s with a title", flag, i, f, w.id)
			case f.Available == off:
				t.Errorf("%s off: %+v, want available %v", flag, f, !off)
			case !off && f.Reason != "":
				t.Errorf("%s off: %+v, want no reason", flag, f)
			case off && w.flag == "" && f.Reason != "false on this class: "+flag+"; the control plane needs every capability":
				t.Errorf("%s off: control plane %q, want the flag named", flag, f.Reason)
			case off && w.flag != "" && !boundReason(f.Reason, flag):
				t.Errorf("%s off: %q, want %q and the consequence", flag, f.Reason, flag+" is false on this class: ")
			}
		}
	}
	c, err := Parse([]byte(doc("x", "any", false)))
	if err != nil {
		t.Fatal(err)
	}
	if f := c.Features[0]; f.ID != "control-plane" || f.Available || f.Reason != "the class file sets mayHostControlPlane to false" {
		t.Errorf("mayHostControlPlane false: %+v", f)
	}
	if f := feature(t, c, "organization-workloads"); !f.Available || f.Reason != "" {
		t.Errorf("mayHostControlPlane false: %+v, want Organization workloads", f)
	}
	c, err = Parse([]byte(doc("x", "any", false, "policy.cilium")))
	if err != nil {
		t.Fatal(err)
	}
	if f, want := c.Features[0], "the class file sets mayHostControlPlane to false; false on this class: policy.cilium; "+
		"the control plane needs every capability"; f.Available || f.Reason != want {
		t.Errorf("mayHostControlPlane and policy.cilium false: control plane %+v, want the reason %q", f, want)
	}
	if f := feature(t, c, "organization-workloads"); f.Available || !boundReason(f.Reason, "policy.cilium") {
		t.Errorf("mayHostControlPlane and policy.cilium false: %+v, want refused for Organizations", f)
	}
}

// TestParseRefuses refuses every document the schema refuses, each for its
// own reason.
func TestParseRefuses(t *testing.T) {
	good := doc("x", "any", true)
	if _, err := Parse([]byte(good)); err != nil {
		t.Fatalf("the good document: %v", err)
	}
	for name, tc := range map[string]struct{ doc, want string }{
		"unknown key":          {good + "colour: red\n", `"colour"`},
		"unknown flag":         {strings.Replace(good, "  policy.k8s: true\n", "  policy.k8s: true\n  policy.dns: true\n", 1), "capabilities.policy.dns is not a capability flag"},
		"missing flag":         {strings.Replace(good, "  mesh.cilium: true\n", "", 1), "capabilities.mesh.cilium is not given"},
		"flag is text":         {strings.Replace(good, "  mesh.cilium: true\n", "  mesh.cilium: maybe\n", 1), "unmarshal"},
		"node port needed":     {doc("x", "any", true, "lb.noNodePort"), "lb.noNodePort is false"},
		"no mayHost":           {strings.Replace(good, "mayHostControlPlane: true\n", "", 1), "mayHostControlPlane is not given"},
		"bad kind":             {strings.Replace(good, "kind: managed-byo-cilium", "kind: managed", 1), `kind "managed"`},
		"bad name":             {doc("X_1", "any", true), `name "X_1"`},
		"bad provider":         {doc("x", "Huawei", true), `provider "Huawei"`},
		"bad distribution":     {strings.Replace(good, "distribution: k3s", "distribution: K3S", 1), `distribution "K3S"`},
		"key given twice":      {good + "name: y\n", `"name"`},
		"capabilities missing": {strings.Split(good, "capabilities:")[0], "capabilities.policy.k8s is not given"},
	} {
		if _, err := Parse([]byte(tc.doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want one naming %s", name, err, tc.want)
		}
	}
}

// tree puts the files of files under a new folder and returns it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// TestLoadRefuses refuses a file named otherwise than its class, a provider
// other than its folder's, a class with two files, and a reference folder
// without a class.
func TestLoadRefuses(t *testing.T) {
	pack := "packs/huawei/cluster-classes/"
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"name not the file":  {map[string]string{"ref/a.yaml": doc("b", "any", true)}, "not the file name"},
		"reference provider": {map[string]string{"ref/a.yaml": doc("a", "huawei", true)}, `provider is "huawei", want "any"`},
		"pack provider":      {map[string]string{"ref/a.yaml": doc("a", "any", true), pack + "m.yaml": doc("m", "hetzner", false)}, `provider is "hetzner", want "huawei"`},
		"two files":          {map[string]string{"ref/a.yaml": doc("a", "any", true), pack + "a.yaml": doc("a", "huawei", false)}, "the class a has two files"},
		"no reference class": {map[string]string{pack + "m.yaml": doc("m", "huawei", false)}, "holds no class file"},
		"invalid pack class": {map[string]string{"ref/a.yaml": doc("a", "any", true), pack + "m.yaml": "name: m\n"}, `m.yaml: kind ""`},
	} {
		root := tree(t, tc.files)
		if _, err := Load(filepath.Join(root, "ref"), filepath.Join(root, "packs")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want one naming %s", name, err, tc.want)
		}
	}
	// The reference class is read first and its name sorts last: the classes
	// come back sorted by name.
	root := tree(t, map[string]string{"ref/r.yaml": doc("r", "any", true), pack + "m.yaml": doc("m", "huawei", false)})
	if got, err := Load(filepath.Join(root, "ref"), filepath.Join(root, "packs")); err != nil || len(got) != 2 ||
		got[0].Name != "m" || got[1].Name != "r" {
		t.Errorf("a good tree: %v, error %v, want the classes m and r in that order and no error", got, err)
	}
}

// TestRoute answers the admitted classes of the Sovereign's cloud, a 503 when
// the cloud is not known and a 500 with the error when a class file is invalid.
func TestRoute(t *testing.T) {
	root := tree(t, map[string]string{
		"ref/a.yaml":                           doc("a", "any", true),
		"packs/huawei/cluster-classes/m.yaml":  doc("m", "huawei", false, "mesh.cilium"),
		"packs/hetzner/cluster-classes/h.yaml": doc("h", "hetzner", false),
	})
	get := func(rt *Routes) (int, map[string]any) {
		w := httptest.NewRecorder()
		rt.Sovereign(w, httptest.NewRequest(http.MethodGet, "/api/v1/sovereign/cluster-classes", nil))
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return w.Code, body
	}
	rt := New(filepath.Join(root, "ref"), filepath.Join(root, "packs"))
	t.Setenv(cloudprofile.ProviderEnv, "")
	if code, body := get(rt); code != http.StatusServiceUnavailable || body["error"] != "cloud-provider-missing" ||
		body["detail"] != cloudprofile.ProviderEnv+" is not set: the cloud of this Sovereign is not known" {
		t.Errorf("no provider: %d %v", code, body)
	}
	t.Setenv(cloudprofile.ProviderEnv, "huawei")
	code, body := get(rt)
	classes, _ := body["classes"].([]any)
	if code != http.StatusOK || body["provider"] != "huawei" || len(classes) != 2 || keys(body) != "classes provider" {
		t.Fatalf("huawei: %d %v, want the provider and the classes a and m", code, body)
	}
	// The JSON the console reads: the keys of a class, and of a feature with
	// the key reason only when the feature is not available.
	m, _ := classes[1].(map[string]any)
	features, _ := m["features"].([]any)
	if m["name"] != "m" || len(features) != len(wantFeatures) {
		t.Fatalf("class m: %v, want every feature", m)
	}
	if got := keys(m); got != "capabilities distribution features kind mayHostControlPlane name notes provider" {
		t.Errorf("class m: keys %s", got)
	}
	if caps, _ := m["capabilities"].(map[string]any); m["mayHostControlPlane"] != false || len(caps) != len(Flags) ||
		caps["mesh.cilium"] != false || caps["policy.cilium"] != true {
		t.Errorf("class m: mayHostControlPlane %v, capabilities %v", m["mayHostControlPlane"], caps)
	}
	for i, w := range wantFeatures {
		f, _ := features[i].(map[string]any)
		off := w.flag == "" || w.flag == "mesh.cilium"
		want := "available id title"
		if off {
			want = "available id reason title"
		}
		if f["id"] != w.id || f["available"] != !off || keys(f) != want {
			t.Errorf("class m, feature %d: %v, want %s available %v with the keys %s", i, f, w.id, !off, want)
		}
	}
	bad := New(filepath.Join(root, "ref"), filepath.Join(tree(t, map[string]string{"huawei/cluster-classes/m.yaml": "name: m\n"})))
	if code, body := get(bad); code != http.StatusInternalServerError || body["error"] != "cluster-class-invalid" {
		t.Errorf("invalid file: %d %v", code, body)
	} else if detail, _ := body["detail"].(string); !strings.Contains(detail, `m.yaml: kind "" is not a class kind`) {
		t.Errorf("invalid file: detail %q, want the file and its error", detail)
	}
}
