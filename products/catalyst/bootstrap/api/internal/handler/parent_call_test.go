package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentcall"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/retrycall"
)

// TestParentSignsItsHandoverCalls: each of the parent's five senders reaches a
// Sovereign that verifies the parent's token for that one route.
func TestParentSignsItsHandoverCalls(t *testing.T) {
	const archive, record, jobRows = "/api/v1/handover/tofu-archive", "/api/v1/internal/deployments/import", "/api/v1/internal/jobs/import"
	const peers = "/api/v1/sovereign/secondary-kubeconfig"
	purposes := map[string]parentcall.Purpose{
		archive: parentcall.TofuArchive, record: parentcall.DeploymentsImport, jobRows: parentcall.JobsImport,
		peers: parentcall.SecondaryKubeconfig,
	}
	for _, tc := range []struct {
		name, path string
		send       func(f *relFixture, srv *httptest.Server, fqdn string)
	}{
		{"archive", archive, func(f *relFixture, srv *httptest.Server, fqdn string) {
			f.h.handoverTargetURL, f.h.handoverHTTPClient = srv.URL+archive, srv.Client()
			f.h.exportTofuArchiveToChild(relID, fqdn)
		}},
		{"deployment record", record, func(f *relFixture, _ *httptest.Server, fqdn string) {
			f.h.exportDeploymentToChild(f.dep, fqdn)
		}},
		{"job rows", jobRows, func(f *relFixture, _ *httptest.Server, fqdn string) {
			seedTwoRegionJobsStore(t, f.h.jobs, relID)
			f.h.exportJobsToChild(relID, fqdn)
		}},
		{"peer kubeconfig", peers, func(f *relFixture, _ *httptest.Server, fqdn string) {
			dir := t.TempDir()
			t.Setenv("CATALYST_K8SCACHE_KUBECONFIGS_DIR", dir)
			mustWrite(t, filepath.Join(dir, relID+"-region-b-1.yaml"), taggedKubeconfig("region-b"))
			f.h.exportSecondaryKubeconfigsToChild(f.dep, fqdn, relID)
		}},
		{"retry calls", record, func(f *relFixture, srv *httptest.Server, fqdn string) {
			saved := retrycall.ChildImportURL
			retrycall.ChildImportURL = func(string) string { return srv.URL + record }
			t.Cleanup(func() { retrycall.ChildImportURL = saved })
			fired := time.Now().UTC()
			f.dep.Request.SovereignFQDN = fqdn
			f.dep.Result = &provisioner.Result{HandoverFiredAt: &fired}
			f.dep.retries.Start()
			RecordRetryCall(f.h, f.dep, "", retrycall.RouteRepublishDNS, "DNS records", httptest.NewRequest(http.MethodPost, "/", nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", "")
			t.Setenv("CATALYST_HANDOVER_EXPORT_BUDGET_SECONDS", "2")
			f := newRelFixture(t)
			signer := newParentCallSigner(t)
			f.h.handoverSigner = signer

			var name string
			answers := make(chan int, 16)
			verifier := parentcall.Verifier{OwnFQDN: func() string { return name }, ParentKey: signer.PublicRSAKey, Gate: func(context.Context) error { return nil }}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				purpose, known := purposes[r.URL.Path]
				if !known {
					return
				}
				rec := httptest.NewRecorder()
				verifier.Only(purpose)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})).ServeHTTP(rec, r)
				if r.URL.Path == tc.path {
					answers <- rec.Code
				}
				w.WriteHeader(rec.Code)
			}))
			defer srv.Close()
			// "https://api."+name is the test server: what stands before the @
			// is no part of the host.
			name = "x@" + strings.TrimPrefix(srv.URL, "https://")

			tc.send(f, srv, name)
			select {
			case code := <-answers:
				if code != http.StatusOK {
					t.Fatalf("the Sovereign answered %d to the parent's own call, want 200", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no call reached the Sovereign; parent's log:\n%s", f.logs.String())
			}
		})
	}
}

func newParentCallSigner(t *testing.T) *handoverjwt.Signer {
	t.Helper()
	priv, _, err := handoverjwt.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	s, err := handoverjwt.New(priv, "https://parent.example.test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestReceiveTofuArchive_RepeatStartsNothing: the parent repeats its archive
// after a lost answer. The archive is sealed again and the cutover engine is
// not started a second time.
func TestReceiveTofuArchive_RepeatStartsNothing(t *testing.T) {
	h := newTestHandler(t)
	var seals, starts atomic.Int32
	store := &fakeBaoKV{}
	bao := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.URL.Path == archiveEntry {
			seals.Add(1)
		}
		store.ServeHTTP(w, r)
	}))
	defer bao.Close()
	c := openbao.New(bao.URL, "test-token")
	c.HTTP = bao.Client()
	h.SetOpenBao(c)
	core := fake.NewSimpleClientset() // one cluster for both requests
	h.SetCutoverDepsFactory(func() (*cutoverDeps, error) { return &cutoverDeps{core: core, ns: "catalyst"}, nil })
	started := make(chan struct{}, 2)
	h.spawnCutoverEngineFn = func(context.Context, *cutoverDeps, string) (cutoverSpawnResult, error) {
		starts.Add(1)
		started <- struct{}{}
		return cutoverSpawnResult{outcome: cutoverSpawnStarted}, nil
	}
	body, err := json.Marshal(tofuArchiveRequest{
		DeploymentID: "dep-repeat", SovereignFQDN: "child.example.test", CapturedAt: "2026-12-01T00:00:00Z",
		Files: map[string]string{"terraform.tfstate": base64.StdEncoding.EncodeToString([]byte(`{}`))},
	})
	if err != nil {
		t.Fatal(err)
	}
	send := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ReceiveTofuArchive(rec, httptest.NewRequest(http.MethodPost, "/api/v1/handover/tofu-archive", bytes.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	}

	send()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first archive did not start the engine")
	}
	send()
	select {
	case <-started:
	case <-time.After(300 * time.Millisecond): // the start is a goroutine
	}
	if n := starts.Load(); n != 1 {
		t.Errorf("two accepted archives started the engine %d times, want 1", n)
	}
	if n := seals.Load(); n != 2 {
		t.Errorf("the archive was sealed %d times, want 2", n)
	}
}
