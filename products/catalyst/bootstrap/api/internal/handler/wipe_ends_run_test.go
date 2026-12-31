package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// addressWaiter stands in for a cloud with no free public address: its
// pre-flight takes one address, then waits for the next one as the first
// cloud's adapter does (CLD-605), until the run ends or cloudGives is closed.
type addressWaiter struct{ s5Fake }

const addressWaiterName = "addresswaiter"

var cloudGives chan struct{} // of the running test

func init() {
	providers.RegisterProvider(addressWaiterName, addressWaiter{s5Fake{name: addressWaiterName}})
}

func (p addressWaiter) Preflight(ctx context.Context, in providers.PreflightInput) (providers.PreflightResult, error) {
	s5Record("take", p.name, in.Spec.DeploymentID, nil)
	select {
	case <-ctx.Done():
		s5Record("ended", p.name, in.Spec.DeploymentID, nil)
		return providers.PreflightResult{}, ctx.Err()
	case <-cloudGives:
	}
	s5Record("take", p.name, in.Spec.DeploymentID, nil)
	return providers.PreflightResult{Imports: []providers.StateImport{{Address: "x.eip[0]", ID: "eip-1", Label: "203.0.113.24"}}}, nil
}

// waiterCloud gives the engine a pack of the stand-in, made from the local
// pack's profile, and a tofu that writes its arguments into the returned file.
func waiterCloud(t *testing.T) (tofuLog string) {
	t.Helper()
	root, real, bin := t.TempDir(), filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers"), t.TempDir()
	tofuLog = filepath.Join(bin, "calls.log")
	if err := os.CopyFS(filepath.Join(root, "_contract"), os.DirFS(filepath.Join(real, "_contract"))); err != nil {
		t.Fatal(err)
	}
	profile, err := os.ReadFile(filepath.Join(real, "local", "profile.yaml")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(root, addressWaiterName)
	if err := os.MkdirAll(pack, 0o750); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{
		filepath.Join(pack, "profile.yaml"): strings.Replace(string(profile), "\n  name: local\n", "\n  name: "+addressWaiterName+"\n", 1),
		filepath.Join(pack, "main.tf"):      "# stand-in\n",
		filepath.Join(bin, "tofu"):          "#!/bin/sh\necho \"$*\" >> '" + tofuLog + "'\n[ \"$1\" = output ] && echo '{}'\nexit 0\n",
	} {
		if err := os.WriteFile(file, []byte(body), 0o700); err != nil { //nolint:gosec // the fake program must be executable
			t.Fatal(err)
		}
	}
	prev := provisioner.ProvidersDir
	provisioner.ProvidersDir = root
	t.Cleanup(func() { provisioner.ProvidersDir = prev })
	t.Setenv("CATALYST_TOFU_MODULE_PATH", filepath.Join(root, addressWaiterName))
	t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
	t.Setenv("CATALYST_TF_PLUGIN_CACHE_DIR", t.TempDir())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return tofuLog
}

func s5Ops() []string {
	s5Mu.Lock()
	defer s5Mu.Unlock()
	ops := make([]string, 0, len(s5Seen))
	for _, c := range s5Seen {
		ops = append(ops, c.Op)
	}
	return ops
}

// CLD-605: a wipe while the installation waits for a public address ends the
// run before it removes anything. The address that comes free afterwards is
// neither taken nor imported, and the record's end is the wipe's.
func TestWipe_EndsTheRunThatWaitsForAnAddress(t *testing.T) {
	for name, start := range map[string]func(t *testing.T, h *Handler, dep *Deployment){
		"create": func(_ *testing.T, h *Handler, dep *Deployment) {
			h.Provisioning.Run(dep.ID, func(run context.Context) { h.runProvisioning(run, dep, nil) })
		},
		"retry": func(t *testing.T, h *Handler, dep *Deployment) {
			dep.mu.Lock()
			dep.Status = "failed"
			dep.mu.Unlock()
			if w, body := postRetryPhase(t, h, dep.ID, "tofu-apply"); w.Code != http.StatusOK {
				t.Fatalf("retry: %d %v", w.Code, body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s5Reset()
			cloudGives = make(chan struct{})
			h, fake := parentWithTokens(t)
			tofuLog := waiterCloud(t)
			id := "cld605" + name
			dep := &Deployment{ID: id, Status: "provisioning", StartedAt: time.Now(),
				eventsCh: make(chan provisioner.Event, 256), done: make(chan struct{}), Request: provisioner.Request{
					DeploymentID: id, SovereignFQDN: name + ".omani.works", SovereignDomainMode: "byo", Provider: addressWaiterName,
					Region: "local-1", ControlPlaneSize: "medium", OrgName: "Example", OrgEmail: "ops@example.com",
					ObjectStorageRegion: "local-1", ObjectStorageAccessKey: "placeholder", ObjectStorageSecretKey: "placeholder",
					ObjectStorageBucket: "cld605-" + name, Credentials: map[string]string{"token": "placeholder"},
				}}
			h.deployments.Store(id, dep)
			start(t, h, dep)
			if !waitUntil(30*time.Second, func() bool {
				dep.mu.Lock()
				defer dep.mu.Unlock()
				if dep.Status == "failed" {
					t.Fatalf("the run failed before its wait: %s", dep.Error)
				}
				return slices.Contains(s5Ops(), "take")
			}) {
				t.Fatal("the run did not come to its wait")
			}

			if w := callWipeDeployment(h, id, "", hetznerWipeBody); w.Code != http.StatusAccepted {
				t.Fatalf("wipe: %d %s", w.Code, w.Body)
			}
			waitForWipeDone(t, dep, 60*time.Second)
			close(cloudGives) // an address comes free after the wipe
			joined, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if !h.Provisioning.Wait(joined) {
				t.Fatal("the run still runs")
			}

			if got, want := s5Ops(), []string{"take", "ended", "wipe"}; !slices.Equal(got, want) {
				t.Errorf("the cloud saw %q; want %q", got, want)
			}
			if raw, err := os.ReadFile(filepath.Clean(tofuLog)); err == nil {
				t.Errorf("tofu ran after the wait:\n%s", raw)
			}
			dep.mu.Lock()
			defer dep.mu.Unlock()
			if dep.Status != "wiped" {
				t.Errorf("status %q, error %q; want the wipe's", dep.Status, dep.Error)
			}
			if n := len(fake.commits); n != 0 {
				t.Errorf("%d names committed after the wipe", n)
			}
		})
	}
}

// CLD-605: a record leaves only when no run of it is left: the run's last
// writes come before the first removal.
func TestRemovalOfARecord_EndsItsRunFirst(t *testing.T) {
	for name, remove := range map[string]func(h *Handler, id string){
		"delete": func(h *Handler, id string) {
			r := chi.NewRouter()
			r.Delete("/api/v1/deployments/{id}", h.DeleteDeployment)
			r.ServeHTTP(httptest.NewRecorder(), adminRequest(http.MethodDelete, "/api/v1/deployments/"+id, nil))
		},
		"reap": func(h *Handler, id string) { _ = h.reapDeployment(id, "test", t.TempDir()) },
	} {
		t.Run(name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			dep := &Deployment{ID: "cld605" + name, Status: "failed", StartedAt: time.Now(), Request: provisioner.Request{SovereignFQDN: name + ".omani.works"}}
			h.deployments.Store(dep.ID, dep)
			held := make(chan bool, 1)
			h.Provisioning.Run(dep.ID, func(run context.Context) {
				select {
				case <-run.Done():
				case <-time.After(10 * time.Second):
				}
				_, ok := h.deployments.Load(dep.ID)
				held <- ok
			})
			remove(h, dep.ID)
			if _, ok := h.deployments.Load(dep.ID); ok {
				t.Error("the record was not removed")
			}
			if !<-held {
				t.Error("the record was gone while its run still ran")
			}
		})
	}
}
