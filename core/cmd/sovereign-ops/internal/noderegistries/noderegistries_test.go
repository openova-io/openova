package noderegistries

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// document is a variables document of a region that still consumes the
// origin registry, as it reads before the flip.
func document() map[string]string {
	return map[string]string{
		"SOVEREIGN_MODE":                     "sovereign",
		"SOVEREIGN_CONSUME":                  "origin",
		"HANDOVER_AUTO":                      "true",
		"HANDOVER_HOLD_SECONDS":              "600",
		"REGISTRY_HOST":                      "registry.parent.example.net",
		"REGISTRY_SCHEME":                    "https",
		"LOCAL_REGISTRY_HOST":                "registry.alpha.example.org",
		"ORIGIN_REGISTRY_HOST":               "registry.parent.example.net",
		"ORIGIN_REGISTRY_SCHEME":             "https",
		"ORIGIN_REGISTRY_CA_B64":             "",
		"ORIGIN_PROXY_ENDPOINTS_JSON":        `{"docker.io":"http://registry.parent.example.net:5002"}`,
		"REGISTRY_PULL_SECRET":               "ghcr-pull",
		"REGISTRY_PATH_CHARTS":               "openova-io",
		"REGISTRY_PATH_RELEASE":              "openova-io/release",
		"REGISTRY_PATH_PROVIDER_PACKS":       "openova-io/provider-packs",
		"REGISTRY_PATH_XPKG":                 "proxy-xpkg",
		"REGISTRY_PATH_TOFU_PROVIDERS":       "openova-io/tofu-providers-2",
		"REGISTRY_PATH_NODE_ARTIFACTS":       "node-artifacts",
		"REGISTRY_PATH_VULN_DB":              "proxy-vulndb/aquasecurity/trivy-db",
		"REGISTRY_PROXY_PROJECTS_JSON":       `{"docker.io":"proxy-dockerhub","gcr.io":"proxy-gcr","ghcr.io":"proxy-ghcr","public.ecr.aws":"proxy-ecr","quay.io":"proxy-quay","registry-1.docker.io":"proxy-dockerhub","registry.k8s.io":"proxy-k8s","xpkg.upbound.io":"proxy-xpkg"}`,
		"RELEASE_PUBLIC_KEY_B64":             "LS0tLS1CRUdJTiBQVUJMSUMgS0VZLS0tLS0K",
		"RELEASE_CHANNEL":                    "stable",
		"RELEASE_VERSION":                    "",
		"RELEASE_AUTO":                       "false",
		"RELEASE_SYNC_SCHEDULE":              "0 3 * * *",
		"ORIGIN_PARENT_FQDN":                 "parent.example.net",
		"ORIGIN_PARENT_API_URL":              "https://console.parent.example.net/sovereign",
		"ORIGIN_PARENT_MODEL_URL":            "https://models.parent.example.net",
		"ORIGIN_PARENT_MODEL_UPSTREAM":       "true",
		"ORIGIN_PARENT_NOTIFY_URL":           "https://notification.parent.example.net",
		"DNS_MODE":                           "delegated",
		"DNS_UPSTREAM_API_URL":               "",
		"MAIL_MODE":                          "local",
		"MAIL_RELAY_HOST":                    "",
		"MAIL_RELAY_PORT":                    "587",
		"MAIL_FROM":                          "",
		"MAIL_RELAY_SECRET":                  "",
		"K3S_VERSION":                        "v1.32.9+k3s1",
		"K3S_UPGRADE_CONCURRENCY":            "1",
		"CLOUD_CREDENTIAL_MODE":              "minted",
		"CLOUD_CREDENTIAL_ROTATION_SCHEDULE": "0 2 1 * *",
		"CLOUD_CREDENTIAL_ROTATION_NONCE":    "",
		"GITOPS_REPO_URL":                    "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack",
	}
}

// hosted is the rewrite map of the born node file for the hosted project.
const hosted = `{"ghcr.io":{"^openova-io/openova/(.*)":"openova-io/openova/$1"}}`

type mirror struct {
	Endpoint []string          `json:"endpoint"`
	Rewrite  map[string]string `json:"rewrite"`
}

func mirrors(t *testing.T, b []byte) map[string]mirror {
	t.Helper()
	var f struct {
		Mirrors map[string]mirror `json:"mirrors"`
	}
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		t.Fatalf("not a node registry file: %v\n%s", err, b)
	}
	return f.Mirrors
}

// The file of a region that still consumes the origin lists the region's
// own registry alone for every name, keeps the per-name rewrites and has
// no entry for the origin host and no Dragonfly proxy.
func TestRenderListsOnlyTheLocalRegistry(t *testing.T) {
	b, err := Render(document(), []byte(hosted))
	if err != nil {
		t.Fatal(err)
	}
	got := mirrors(t, b)
	if len(got) != 8+2 {
		t.Errorf("%d names, want the 8 proxied names, the local host and *:\n%s", len(got), b)
	}
	if m, ok := got["*"]; !ok || len(m.Rewrite) != 0 {
		t.Errorf("* must list the local registry with no rewrite: %v %v", ok, m)
	}
	for n, m := range got {
		if !reflect.DeepEqual(m.Endpoint, []string{"https://registry.alpha.example.org"}) {
			t.Errorf("%s pulls from %v, want only the local registry", n, m.Endpoint)
		}
	}
	if _, ok := got["registry.parent.example.net"]; ok {
		t.Error("the origin host has an entry")
	}
	if r := got["quay.io"].Rewrite; !reflect.DeepEqual(r, map[string]string{"(.*)": "proxy-quay/$1"}) {
		t.Errorf("quay.io rewrite %v", r)
	}
	if r := got["ghcr.io"].Rewrite; !reflect.DeepEqual(r, map[string]string{"^openova-io/openova/(.*)": "openova-io/openova/$1"}) {
		t.Errorf("ghcr.io must take the hosted rewrite: %v", r)
	}
	if strings.Contains(string(b), "parent.example.net") || strings.Contains(string(b), "5002") {
		t.Errorf("the file names the origin:\n%s", b)
	}
	again, err := Render(document(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := mirrors(t, again)["ghcr.io"].Rewrite; !reflect.DeepEqual(r, map[string]string{"(.*)": "proxy-ghcr/$1"}) {
		t.Errorf("without hosted rewrites ghcr.io takes its project: %v", r)
	}
}

// chartRewrites is registryPivot.hostedRewrites of the chart's values: the
// map the DaemonSet passes to the render.
func chartRewrites(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "platform", "self-sovereign-cutover", "chart", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		RegistryPivot struct {
			HostedRewrites map[string]map[string]string `json:"hostedRewrites"`
		} `json:"registryPivot"`
	}
	if err := yaml.Unmarshal(b, &v); err != nil || len(v.RegistryPivot.HostedRewrites) == 0 {
		t.Fatalf("no registryPivot.hostedRewrites in the chart values: %v", err)
	}
	j, err := json.Marshal(v.RegistryPivot.HostedRewrites)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// The chart's own map renders: ghcr.io keeps both of its rules, and a
// region that already consumes its own registry renders the same file.
func TestRenderTakesTheChartDefaultRewrites(t *testing.T) {
	rw := chartRewrites(t)
	b, err := Render(document(), rw)
	if err != nil {
		t.Fatal(err)
	}
	got := mirrors(t, b)
	var want map[string]map[string]string
	if err := json.Unmarshal(rw, &want); err != nil {
		t.Fatal(err)
	}
	if r := got["ghcr.io"].Rewrite; len(r) != 2 || !reflect.DeepEqual(r, want["ghcr.io"]) {
		t.Errorf("ghcr.io rewrite %v, want the chart's two rules %v", r, want["ghcr.io"])
	}
	if m := got["*"]; !reflect.DeepEqual(m.Endpoint, []string{"https://registry.alpha.example.org"}) || len(m.Rewrite) != 0 {
		t.Errorf("* is %v, want the local registry alone and no rewrite", m)
	}
	local := document()
	local["SOVEREIGN_CONSUME"] = "local"
	again, err := Render(local, rw)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(b) {
		t.Errorf("a region that consumes local renders\n%s\nwant\n%s", again, b)
	}
}

func TestRenderRefusesABadDocument(t *testing.T) {
	cases := map[string]func(map[string]string){
		"no local registry": func(d map[string]string) { d["LOCAL_REGISTRY_HOST"] = "" },
		"unknown consume":   func(d map[string]string) { d["SOVEREIGN_CONSUME"] = "both" },
		"a secret value":    func(d map[string]string) { d["ROBOT_TOKEN"] = "x" },
	}
	for name, change := range cases {
		d := document()
		change(d)
		if _, err := Render(d, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := Render(document(), []byte(`{"not-a-proxied-name.example":{"(.*)":"x/$1"}}`)); err == nil {
		t.Error("a rewrite for a name that is not proxied: no error")
	}
}

// cluster serves the API of a cluster on TLS, points the service account
// and the service address at it and returns the paths it was asked for. A
// string data is the answer's body as it is; any other is the ConfigMap's data.
func cluster(t *testing.T, status int, data any) *[]string {
	t.Helper()
	var asked []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Method != http.MethodGet {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		asked = append(asked, r.URL.Path)
		w.WriteHeader(status)
		if body, ok := data.(string); ok {
			_, _ = io.WriteString(w, body)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.crt"), ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := serviceAccount
	serviceAccount = dir
	t.Cleanup(func() { serviceAccount = old })
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	return &asked
}

func TestMainWritesTheFileFromTheVariablesDocument(t *testing.T) {
	asked := cluster(t, http.StatusOK, document())
	to := filepath.Join(t.TempDir(), "registries.yaml")
	if err := os.WriteFile(to, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence, err := Main(context.Background(), []string{"--to", to, "--hosted-rewrites", hosted}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/api/v1/namespaces/flux-system/configmaps/sovereign-variables"}; !reflect.DeepEqual(*asked, want) {
		t.Errorf("asked %v, want %v", *asked, want)
	}
	got, err := os.ReadFile(filepath.Clean(to))
	if err != nil {
		t.Fatal(err)
	}
	// The pivot container, which runs as another user, copies the file.
	if info, err := os.Stat(to); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, %v; want 0644", info, err)
	}
	want, err := Render(document(), []byte(hosted))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("wrote\n%s\nwant\n%s", got, want)
	}
	if len(evidence) != 2 || !strings.Contains(evidence[0], "flux-system/sovereign-variables") || !strings.Contains(evidence[1], "ghcr.io.hosts.toml") {
		t.Errorf("evidence %v", evidence)
	}
	// Beside it, for the pivot's hosts.toml, the same rules as a block of the local registry.
	block := filepath.Join(filepath.Dir(to), "ghcr.io.hosts.toml")
	toml, err := os.ReadFile(filepath.Clean(block))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(toml), "[host.\"https://registry.alpha.example.org/v2\"]\n") ||
		!strings.Contains(string(toml), "\n    \"^openova-io/openova/(.*)\" = \"openova-io/openova/$1\"\n") {
		t.Errorf("the block of ghcr.io:\n%s", toml)
	}
	if info, err := os.Stat(block); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode of the block %v, %v; want 0644", info, err)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(to), ".*"))
	if len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// A region whose first boot also wrote its own pod range and the switch of
// its route controller (the pack aws) gets the same complete file: a document
// contract C5 refuses would leave the file empty.
func TestMainWritesTheFileOfARegionWithRouteKeys(t *testing.T) {
	doc := document()
	doc["REGION_POD_CIDR"] = "10.42.0.0/16"
	doc["REGION_CLOUD_ROUTES"] = "true"
	cluster(t, http.StatusOK, doc)
	to := filepath.Join(t.TempDir(), "registries.yaml")
	evidence, err := Main(context.Background(), []string{"--to", to, "--hosted-rewrites", hosted}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Clean(to))
	if err != nil {
		t.Fatal(err)
	}
	want, err := Render(document(), []byte(hosted))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("wrote %q\nwant the file of the same document without the two keys\n%s\nevidence %v", got, want, evidence)
	}
	if n := len(mirrors(t, got)); n != 8+2 {
		t.Errorf("%d names, want the 8 proxied names, the local host and *", n)
	}
}

// A transient failure fails the run and writes nothing, so the init
// container retries: an error status, a throttled read, an answer that is
// no JSON and no answer at all say nothing about the document.
func TestMainFailsWhenTheAPIServerIsDown(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		data   any
	}{
		"unavailable":    {http.StatusServiceUnavailable, nil},
		"a server error": {http.StatusInternalServerError, nil},
		"throttled":      {http.StatusTooManyRequests, nil},
		"no JSON":        {http.StatusOK, "<html>"},
		"no answer":      {0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			cluster(t, c.status, c.data)
			if c.status == 0 {
				t.Setenv("KUBERNETES_SERVICE_PORT", "1")
			}
			to := filepath.Join(t.TempDir(), "registries.yaml")
			_, err := Main(context.Background(), []string{"--to", to}, io.Discard)
			if !errors.Is(err, ops.ErrTransient) {
				t.Fatalf("want a transient error: %v", err)
			}
			if _, serr := os.Stat(to); !os.IsNotExist(serr) {
				t.Errorf("a file was written: %v", serr)
			}
		})
	}
}

// A refused token says nothing about the document: the run fails as
// transient and writes nothing, so the init container reads again.
func TestMainFailsWhenTheTokenIsRefused(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			cluster(t, status, document())
			to := filepath.Join(t.TempDir(), "registries.yaml")
			_, err := Main(context.Background(), []string{"--to", to}, io.Discard)
			if !errors.Is(err, ops.ErrTransient) {
				t.Fatalf("want a transient error: %v", err)
			}
			if _, serr := os.Stat(to); !os.IsNotExist(serr) {
				t.Errorf("a file was written: %v", serr)
			}
		})
	}
}

// A document that cannot give the file leaves an EMPTY file and no error:
// the Pod starts, install refuses the file, and v1 and rollback still run.
// The evidence says why: an answer other than 200 is never read as a document.
func TestMainLeavesAnEmptyFileWhenTheDocumentCannotGiveOne(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		data   map[string]string
		says   string
	}{
		"no variables document":   {http.StatusNotFound, nil, "the ConfigMap does not exist"},
		"an invalid document":     {http.StatusOK, map[string]string{"SOVEREIGN_CONSUME": "origin"}, "ConfigMap flux-system/sovereign-variables: "},
		"an answer other than OK": {http.StatusBadRequest, document(), ": HTTP 400"},
	} {
		t.Run(name, func(t *testing.T) {
			cluster(t, c.status, c.data)
			to := filepath.Join(t.TempDir(), "registries.yaml")
			evidence, err := Main(context.Background(), []string{"--to", to}, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if fi, serr := os.Stat(to); serr != nil || fi.Size() != 0 {
				t.Errorf("want an empty file: %v %v", fi, serr)
			}
			if len(evidence) != 1 || !strings.Contains(evidence[0], "EMPTY") || !strings.Contains(evidence[0], c.says) {
				t.Errorf("want the evidence of an EMPTY file that says %q, got %v", c.says, evidence)
			}
			node := filepath.Join(t.TempDir(), "node.yaml")
			if _, err := Keep(node); err != nil {
				t.Fatal(err)
			}
			if _, err := Install(to, node); err == nil || !strings.Contains(err.Error(), "is empty") {
				t.Errorf("install took the empty file: %v", err)
			}
			if _, serr := os.Stat(node); !os.IsNotExist(serr) {
				t.Errorf("install wrote the node file: %v", serr)
			}
		})
	}
}

// --self-to places the running binary, executable, for the pivot container.
func TestMainPlacesItself(t *testing.T) {
	cluster(t, http.StatusOK, document())
	dir := t.TempDir()
	self := filepath.Join(dir, "sovereign-ops")
	evidence, err := Main(context.Background(), []string{"--to", filepath.Join(dir, "registries.yaml"), "--self-to", self}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Clean(exe))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Clean(self))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the placed binary is not this one: %v", err)
	}
	if fi, _ := os.Stat(self); fi.Mode().Perm() != 0o555 {
		t.Errorf("mode %v, want 0555", fi.Mode().Perm())
	}
	if len(evidence) != 2 {
		t.Errorf("evidence %v", evidence)
	}
}

func TestKeepKeepsTheNodesOwnFileOnce(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "registries.yaml")
	put(t, node, "born\n", 0o640)
	if ev, err := Keep(node); err != nil || !strings.Contains(ev[0], "kept the node's own") {
		t.Fatalf("keep: %v %v", ev, err)
	}
	read(t, node+Kept, "born\n")
	if fi, _ := os.Stat(node + Kept); fi.Mode().Perm() != 0o640 {
		t.Errorf("kept mode %v, want the node's own 0640", fi.Mode().Perm())
	}
	read(t, node, "born\n")
	// The node file changes: a second keep keeps the first copy.
	put(t, node, "changed\n", 0o600)
	if ev, err := Keep(node); err != nil || !strings.Contains(ev[0], "already kept") {
		t.Fatalf("a second keep: %v %v", ev, err)
	}
	read(t, node+Kept, "born\n")
	// A node without a file keeps an empty copy, mode 0600.
	none := filepath.Join(dir, "none.yaml")
	if _, err := Keep(none); err != nil {
		t.Fatal(err)
	}
	read(t, none+Kept, "")
	if fi, _ := os.Stat(none + Kept); fi.Mode().Perm() != 0o600 {
		t.Errorf("empty kept mode %v, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(none); !os.IsNotExist(err) {
		t.Errorf("keep made the node file: %v", err)
	}
}

func TestInstallNeedsAKeptCopyAndARenderedFile(t *testing.T) {
	dir := t.TempDir()
	from, node := filepath.Join(dir, "rendered"), filepath.Join(dir, "registries.yaml")
	put(t, from, "local-only\n", 0o644)
	put(t, node, "born\n", 0o640)
	if _, err := Install(from, node); err == nil || !strings.Contains(err.Error(), "keep first") {
		t.Errorf("install without a kept copy: %v", err)
	}
	read(t, node, "born\n")
	if _, err := os.Stat(node + Kept); !os.IsNotExist(err) {
		t.Errorf("install kept the file itself: %v", err)
	}
	if _, err := Keep(node); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	put(t, empty, "", 0o644)
	if _, err := Install(empty, node); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("install of an empty rendered file: %v", err)
	}
	if _, err := Install(filepath.Join(dir, "missing"), node); err == nil {
		t.Error("install of a missing rendered file")
	}
	read(t, node, "born\n")
	if ev, err := Install(from, node); err != nil || !strings.Contains(ev[0], "names only the local registry") {
		t.Fatalf("install: %v %v", ev, err)
	}
	read(t, node, "local-only\n")
	if fi, _ := os.Stat(node); fi.Mode().Perm() != 0o600 {
		t.Errorf("node mode %v, want 0600", fi.Mode().Perm())
	}
	if ev, err := Install(from, node); err != nil || ev[0] != "unchanged "+node {
		t.Errorf("a second install: %v %v", ev, err)
	}
}

func TestOwnFailsWhileACopyIsKept(t *testing.T) {
	node := filepath.Join(t.TempDir(), "registries.yaml")
	put(t, node, "born\n", 0o640)
	if _, err := Own(node); err != nil {
		t.Errorf("own with nothing kept: %v", err)
	}
	if _, err := Keep(node); err != nil {
		t.Fatal(err)
	}
	if _, err := Own(node); err == nil || !strings.Contains(err.Error(), "is kept") {
		t.Errorf("own while a copy is kept: %v", err)
	}
	if _, err := Restore(node); err != nil {
		t.Fatal(err)
	}
	if _, err := Own(node); err != nil {
		t.Errorf("own after restore: %v", err)
	}
}

func TestKeepInstallAndRestorePutTheNodesFileBack(t *testing.T) {
	dir := t.TempDir()
	from, node := filepath.Join(dir, "rendered"), filepath.Join(dir, "registries.yaml")
	put(t, from, "local-only\n", 0o644)
	put(t, node, "born\n", 0o640)
	for i := 0; i < 2; i++ {
		if _, err := Keep(node); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(from, node); err != nil {
			t.Fatal(err)
		}
	}
	read(t, node, "local-only\n")
	read(t, node+Kept, "born\n")
	if _, err := Compare(from, node); err != nil {
		t.Error(err)
	}
	// Something other than the pivot changed the file (k3s only reads it):
	// compare sees it, install writes it again and the kept copy stays the
	// born one.
	put(t, node, "edited\n", 0o600)
	if _, err := Compare(from, node); err == nil {
		t.Error("compare: a changed file is the rendered one")
	}
	if _, err := Keep(node); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(from, node); err != nil {
		t.Fatal(err)
	}
	read(t, node+Kept, "born\n")
	if _, err := Compare(from, node); err != nil {
		t.Error(err)
	}
	if _, err := Restore(node); err != nil {
		t.Fatal(err)
	}
	read(t, node, "born\n")
	if fi, _ := os.Stat(node); fi.Mode().Perm() != 0o640 {
		t.Errorf("restored mode %v, want the node's own 0640", fi.Mode().Perm())
	}
	if _, err := os.Stat(node + Kept); !os.IsNotExist(err) {
		t.Errorf("the kept file is left: %v", err)
	}
	if ev, err := Restore(node); err != nil || !strings.Contains(ev[0], "nothing kept") {
		t.Errorf("a second restore: %v %v", ev, err)
	}
	read(t, node, "born\n")
}

func TestRestoreRemovesTheFileANodeDidNotHave(t *testing.T) {
	dir := t.TempDir()
	from, node := filepath.Join(dir, "rendered"), filepath.Join(dir, "registries.yaml")
	put(t, from, "local-only\n", 0o644)
	if _, err := Keep(node); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(from, node); err != nil {
		t.Fatal(err)
	}
	read(t, node+Kept, "")
	if _, err := Restore(node); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{node, node + Kept} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s is left: %v", f, err)
		}
	}
}

// A restore cut after it removed the node file and before it removed the
// empty kept file is finished by the next restore.
func TestRestoreFinishesARestoreCutBetweenItsRemovals(t *testing.T) {
	dir := t.TempDir()
	from, node := filepath.Join(dir, "rendered"), filepath.Join(dir, "registries.yaml")
	put(t, from, "local-only\n", 0o644)
	if _, err := Keep(node); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(from, node); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(node); err != nil {
		t.Fatal(err)
	}
	if ev, err := Restore(node); err != nil || len(ev) != 1 || !strings.Contains(ev[0], "the node had none") {
		t.Fatalf("the second restore: %v %v", ev, err)
	}
	for _, f := range []string{node, node + Kept} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s is left: %v", f, err)
		}
	}
}

func TestCompareNeedsBothFilesEqual(t *testing.T) {
	dir := t.TempDir()
	from, node := filepath.Join(dir, "rendered"), filepath.Join(dir, "registries.yaml")
	put(t, from, "x", 0o644)
	if _, err := Compare(from, node); err == nil {
		t.Error("a missing node file is the rendered one")
	}
	if _, err := Compare(filepath.Join(dir, "missing"), from); err == nil {
		t.Error("a missing rendered file is the node one")
	}
	put(t, node, "y", 0o600)
	if _, err := Compare(from, node); err == nil {
		t.Error("different bytes are the rendered file")
	}
	put(t, node, "x", 0o600)
	if _, err := Compare(from, node); err != nil {
		t.Errorf("equal files: %v", err)
	}
}

func TestMainRunsTheActions(t *testing.T) {
	dir := t.TempDir()
	from, node := filepath.Join(dir, "rendered"), filepath.Join(dir, "registries.yaml")
	put(t, from, "local-only\n", 0o644)
	for _, args := range [][]string{
		{"keep", "--node", node},
		{"install", "--from", from, "--node", node},
		{"compare", "--from", from, "--node", node},
	} {
		if _, err := Main(context.Background(), args, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if _, err := Main(context.Background(), []string{"own", "--node", node}, io.Discard); err == nil {
		t.Error("own while a copy is kept")
	}
	for _, args := range [][]string{
		{"restore", "--node", node},
		{"own", "--node", node},
	} {
		if _, err := Main(context.Background(), args, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if _, err := os.Stat(node); !os.IsNotExist(err) {
		t.Errorf("restore left %v", err)
	}
	for _, args := range [][]string{
		{"install", "--node", node},
		{"compare", "--from", from},
		{"compare", "--node", node},
		{"restore", "--from", from, "--node", node},
		{"keep", "--from", from, "--node", node},
		{"own", "--from", from, "--node", node},
		{"own"},
		{"install", "--from", from, "--node", node, "extra"},
	} {
		if _, err := Main(context.Background(), args, io.Discard); err == nil || err.Error() != actionUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func put(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil || string(got) != want {
		t.Errorf("%s holds %q (%v), want %q", path, got, err, want)
	}
}

func TestMainNeedsAPodAndFlags(t *testing.T) {
	if _, err := Main(context.Background(), nil, io.Discard); err == nil || err.Error() != usage {
		t.Errorf("no --to: %v", err)
	}
	if _, err := Main(context.Background(), []string{"--to", "x", "extra"}, io.Discard); err == nil || err.Error() != usage {
		t.Errorf("an argument: %v", err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := Main(context.Background(), []string{"--to", filepath.Join(t.TempDir(), "f")}, io.Discard); err == nil || !strings.Contains(err.Error(), "runs in a Pod") {
		t.Errorf("outside a Pod: %v", err)
	}
}
