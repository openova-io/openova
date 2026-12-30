package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// machineWindowBody is a valid spec of a MaintenanceWindow.
const machineWindowBody = `{"timeZone":"UTC","spans":[{"days":["mo"],"start":"02:00","duration":"2h"}]}`

const machineWindowURL = "/api/v1/sovereign/machine-ops/maintenancewindows/catalyst-infra/w1"

// giteaRegions is the Gitea of giteaCommits whose fleet repository holds the
// region folders fsn1 and hel1 of the Sovereign t1.omani.works, and a file
// beside them that is no region.
type giteaRegions struct{ *giteaCommits }

func (g giteaRegions) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/repos/openova/sovereign-regions/contents/clusters/t1.omani.works/regions") {
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`[{"name":"fsn1","path":"clusters/t1.omani.works/regions/fsn1","type":"dir"},` +
			`{"name":"hel1","path":"clusters/t1.omani.works/regions/hel1","type":"dir"},` +
			`{"name":"README.md","path":"clusters/t1.omani.works/regions/README.md","type":"file"}]`))
		return
	}
	g.giteaCommits.ServeHTTP(rw, r)
}

// machineIntentRequest is a request of the sovereign-admin admin@example.invalid.
func machineIntentRequest(method, body string) *http.Request {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, machineWindowURL, rd)
	req.Header.Set("Content-Type", "application/json")
	return req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "admin@example.invalid", Tier: "admin"}))
}

// machineIntentError is the error field of an answer.
func machineIntentError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct{ Error string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("the answer is no JSON object: HTTP %d %q", rec.Code, rec.Body.String())
	}
	return body.Error
}

// machineOpsFiles are the committed files of the machine operations folders.
func machineOpsFiles(g *giteaCommits) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var files []string
	for p := range g.files {
		if strings.Contains(p, "/platform/machine-ops/") {
			files = append(files, p)
		}
	}
	return files
}

// TestRouterWiresTheMachineOperationsPolicies: the router of catalyst-api
// registers the writes of the machine operations policies over the
// dependencies of newMachineIntentDeps. Without the configuration of the
// commit library a write answers 503 git-not-configured; before the informer
// cache has started it answers 503 intent-not-ready with a Retry-After; once
// both are there and the cache has listed the kind a PUT commits the object to the folder of every region of
// the fleet repository, as the fleet robot with that robot's token read from
// OpenBao, and a DELETE of an object no region holds answers 404 not-found.
func TestRouterWiresTheMachineOperationsPolicies(t *testing.T) {
	g := &giteaCommits{files: map[string][]byte{}, auth: map[string]string{}}
	srv := httptest.NewServer(giteaRegions{g})
	t.Cleanup(srv.Close)
	bao := httptest.NewServer(http.HandlerFunc(fleetRobotBao))
	t.Cleanup(bao.Close)
	saToken := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(saToken, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prior := robotTokenFile
	robotTokenFile = saToken
	t.Cleanup(func() { robotTokenFile = prior })
	for k, v := range map[string]string{
		"SOVEREIGN_FQDN":              "",
		"CATALYST_SELF_DEPLOYMENT_ID": "",
		"CATALYST_GITEA_URL":          srv.URL,
		"CATALYST_OPENBAO_ADDR":       bao.URL,
		"CATALYST_INTENT_SYNC_WAIT":   "50ms",
	} {
		t.Setenv(k, v)
	}
	d := goldenDeps()
	d.h = handler.NewWithJobsStore(d.log, nil)

	// No Sovereign FQDN: the commit library is not configured.
	rec := httptest.NewRecorder()
	buildRouter(d).ServeHTTP(rec, machineIntentRequest(http.MethodPut, machineWindowBody))
	if got := machineIntentError(t, rec); rec.Code != http.StatusServiceUnavailable || got != "git-not-configured" {
		t.Fatalf("PUT without SOVEREIGN_FQDN: HTTP %d %s; want 503 git-not-configured", rec.Code, rec.Body.String())
	}

	// Configured, the informer cache not started yet.
	t.Setenv("SOVEREIGN_FQDN", "t1.omani.works")
	rec = httptest.NewRecorder()
	buildRouter(d).ServeHTTP(rec, machineIntentRequest(http.MethodPut, machineWindowBody))
	if got := machineIntentError(t, rec); rec.Code != http.StatusServiceUnavailable || got != "intent-not-ready" || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("PUT before the cache started: HTTP %d Retry-After %q %s; want 503 intent-not-ready, Retry-After 5", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	// The writers buildRouter starts with SOVEREIGN_FQDN set commit their own
	// files in the background (the commerce offer, the policy values); a
	// refused write commits no machine operations file.
	if refused := machineOpsFiles(g); len(refused) != 0 {
		t.Fatalf("a refused write committed the machine operations files %v", refused)
	}

	// The cache of this Sovereign's own cluster and of its second region's
	// cluster, with the MaintenanceWindows: an add reads the cluster of every
	// region folder.
	reg, listKinds := k8scache.NewRegistry(), map[schema.GroupVersionResource]string{}
	for _, k := range k8scache.DefaultKinds {
		if k.Name == k8scache.KindMaintenanceWindow {
			if err := reg.Add(k); err != nil {
				t.Fatal(err)
			}
			listKinds[k.GVR] = "MaintenanceWindowList"
		}
	}
	if len(listKinds) != 1 {
		t.Fatalf("the default kinds hold %d MaintenanceWindow kinds; want 1", len(listKinds))
	}
	// The kind is optional: a cluster watches it only when its discovery
	// serves the CRD.
	var clusters []k8scache.ClusterRef
	for _, id := range []string{"sovereign-t1.omani.works", "t1-hel1"} {
		core := kfake.NewSimpleClientset()
		core.Resources = []*metav1.APIResourceList{{GroupVersion: "machines.openova.io/v1alpha1", APIResources: []metav1.APIResource{
			{Name: "maintenancewindows", Namespaced: true, Kind: "MaintenanceWindow"},
		}}}
		clusters = append(clusters, k8scache.ClusterRef{
			ID:            id,
			DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds),
			CoreClient:    core,
		})
	}
	f, err := k8scache.NewFactory(k8scache.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: reg, Clusters: clusters})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An add answers 503 region-not-read while a cluster has not listed the
	// kind: the PUT below waits for both informers, as the gateway firewall's
	// wire test does.
	for deadline := time.Now().Add(5 * time.Second); !f.Synced()["sovereign-t1.omani.works"][k8scache.KindMaintenanceWindow] || !f.Synced()["t1-hel1"][k8scache.KindMaintenanceWindow]; {
		if time.Now().After(deadline) {
			t.Fatalf("the cache never listed the MaintenanceWindows: %v", f.Synced())
		}
		time.Sleep(20 * time.Millisecond)
	}
	// main sets the cache before it builds the router (main.go setK8sCache);
	// the routers above started readers of the first Handler, so the cache
	// goes to a new Handler before the next router is built.
	d.h = handler.NewWithJobsStore(d.log, nil)
	d.h.SetK8sCache(f, k8scache.NewSARCache(), "")

	rec = httptest.NewRecorder()
	buildRouter(d).ServeHTTP(rec, machineIntentRequest(http.MethodPut, machineWindowBody))
	var out struct {
		ChangeID string `json:"changeId"`
		State    string `json:"state"`
		Repo     string `json:"repo"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusAccepted || out.State != "committed" || out.Repo != "openova/sovereign-regions" || out.ChangeID == "" {
		t.Fatalf("PUT: HTTP %d %s; want 202, state committed, repo openova/sovereign-regions and a change id", rec.Code, rec.Body.String())
	}
	// The machine operations files are the PUT's; the files of the writers
	// buildRouter starts are not counted.
	if committed := machineOpsFiles(g); len(committed) != 2 {
		t.Fatalf("the PUT committed the machine operations files %v; want one in each of the 2 region folders", committed)
	}
	for _, region := range []string{"fsn1", "hel1"} {
		p := "clusters/t1.omani.works/regions/" + region + "/platform/machine-ops/maintenancewindows/catalyst-infra/w1.yaml"
		b := g.file(p)
		if b == nil {
			t.Fatalf("no commit holds %s", p)
		}
		var obj struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct{ Namespace, Name string }
			Spec       struct {
				TimeZone string `json:"timeZone"`
			}
		}
		if err := yaml.Unmarshal(b, &obj); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if obj.APIVersion != "machines.openova.io/v1alpha1" || obj.Kind != "MaintenanceWindow" || obj.Metadata.Namespace != "catalyst-infra" || obj.Metadata.Name != "w1" || obj.Spec.TimeZone != "UTC" {
			t.Fatalf("%s holds %+v; want the MaintenanceWindow catalyst-infra/w1 of time zone UTC", p, obj)
		}
		g.mu.Lock()
		a := g.auth[p]
		g.mu.Unlock()
		if a != "token fleet-robot-token" {
			t.Fatalf("%s is committed with Authorization %q; want the fleet robot's token from OpenBao", p, a)
		}
	}

	// This Gitea serves no file, so no region folder holds the object.
	rec = httptest.NewRecorder()
	buildRouter(d).ServeHTTP(rec, machineIntentRequest(http.MethodDelete, ""))
	if got := machineIntentError(t, rec); rec.Code != http.StatusNotFound || got != "not-found" {
		t.Fatalf("DELETE: HTTP %d %s; want 404 not-found from the machine operations routes", rec.Code, rec.Body.String())
	}
}
