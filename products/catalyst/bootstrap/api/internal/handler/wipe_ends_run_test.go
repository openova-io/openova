package handler

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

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

// waiterDeployment is an installation at the stand-in cloud.
func waiterDeployment(id, status string) *Deployment {
	return &Deployment{ID: id, Status: status, StartedAt: time.Now(),
		eventsCh: make(chan provisioner.Event, 256), done: make(chan struct{}), Request: provisioner.Request{
			DeploymentID: id, SovereignFQDN: id + ".omani.works", SovereignDomainMode: "byo", Provider: addressWaiterName,
			Region: "local-1", ControlPlaneSize: "medium", OrgName: "Example", OrgEmail: "ops@example.com",
			ObjectStorageRegion: "local-1", ObjectStorageAccessKey: "placeholder", ObjectStorageSecretKey: "placeholder",
			ObjectStorageBucket: id, Credentials: map[string]string{"token": "placeholder"},
		}}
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
			dep := waiterDeployment(id, "provisioning")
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

// CLD-605: a removal of a record ends its run before it removes any file. The row
// and the record stand, with the note of the removal, until the run has returned:
// its last save lands in a record that goes after it. The kubeconfig, the working
// folder and the stored record go only then.
func TestRemovalOfARecord_EndsItsRunFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		remove  func(h *Handler, id, root string) bool
		workdir bool // left by a record-only delete
	}{
		"delete": {func(h *Handler, id, _ string) bool { return deleteAnswer(h, id).Code == http.StatusOK }, true},
		"reap":   {func(h *Handler, id, root string) bool { return reapNow(h, id, "test", root) == nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, dep, st, root, kubeconfig := diskLeftRecord(t, "0a1b2c3d4e5f6b05")
			var ended, returned bool
			var during [4]bool
			h.Provisioning.Run(dep.ID, func(run context.Context) {
				select {
				case <-run.Done():
					ended = true
				case <-time.After(10 * time.Second):
				}
				time.Sleep(50 * time.Millisecond) // a removal that does not wait gets its time
				during = kept(h, st, dep.ID, root, kubeconfig)
				h.persistDeployment(dep) // the run's last write
				returned = true
			})
			removed := tc.remove(h, dep.ID, root)
			joined := !h.Provisioning.End(dep.ID)
			if !removed {
				t.Error("the record was not removed")
			}
			if !joined || !returned {
				t.Fatal("the removal ended while the run still ran")
			}
			if !ended {
				t.Error("the removal did not end the run")
			}
			if want := keptWhole; during != want {
				t.Errorf("while the run still ran: in memory, record, kubeconfig, working directory: %v, want %v", during, want)
			}
			if got, want := kept(h, st, dep.ID, root, kubeconfig), [4]bool{false, false, false, tc.workdir}; got != want {
				t.Errorf("after the removal: in memory, record, kubeconfig, working directory: %v, want %v", got, want)
			}
		})
	}
}

// CLD-605: a removal that is refused ends nothing. A retry begins after the
// removal has read the record as failed: the removal stands at that moment in
// its read of the cloud key from the working folder, here a named pipe.
func TestRefusedRemoval_LeavesTheRetryRunning(t *testing.T) {
	for name, refused := range map[string]func(h *Handler, target reapTarget, root string) bool{
		"delete": func(h *Handler, target reapTarget, _ string) bool {
			return deleteAnswer(h, target.ID).Code == http.StatusConflict
		},
		"reap": func(h *Handler, target reapTarget, root string) bool { return h.reapDeployment(target, root) != nil },
	} {
		t.Run(name, func(t *testing.T) {
			s5Reset()
			cloudGives = make(chan struct{}) // never closed: the retry waits until it is ended
			h, _ := parentWithTokens(t)
			waiterCloud(t)
			profile := filepath.Join(provisioner.ProvidersDir, addressWaiterName, "profile.yaml")
			raw, err := os.ReadFile(filepath.Clean(profile))
			if err != nil {
				t.Fatal(err)
			}
			keyed := strings.Replace(string(raw), `keySecretField: ""`, "keySecretField: token", 1)
			if err := os.WriteFile(profile, []byte(keyed), 0o600); err != nil {
				t.Fatal(err)
			}
			root := os.Getenv("CATALYST_TOFU_WORKDIR")
			dep := waiterDeployment("cld605refused"+name, "failed")
			dep.FinishedAt = time.Now()
			dep.Request.Credentials["token"] = provisioner.RedactedMarker // as after a restart: the key is read from the folder
			h.deployments.Store(dep.ID, dep)
			pipe := filepath.Join(root, dep.ID, "tofu.auto.tfvars.json")
			if err := os.MkdirAll(filepath.Dir(pipe), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(pipe, 0o600); err != nil {
				t.Fatal(err)
			}

			answer, target := make(chan bool, 1), judgedNow(h, dep.ID, "test")
			go func() { answer <- refused(h, target, root) }()
			var key *os.File
			if !waitUntil(30*time.Second, func() bool { // opens only once the removal reads
				key, err = os.OpenFile(filepath.Clean(pipe), os.O_WRONLY|syscall.O_NONBLOCK, 0)
				return err == nil
			}) {
				t.Fatalf("the removal did not read the key: %v", err)
			}
			if err := os.Remove(pipe); err != nil { // the retry writes a file of its own there
				t.Fatal(err)
			}
			if w, body := postRetryPhase(t, h, dep.ID, "tofu-apply"); w.Code != http.StatusOK {
				t.Fatalf("retry: %d %v", w.Code, body)
			}
			if !waitUntil(30*time.Second, func() bool { return slices.Contains(s5Ops(), "take") }) {
				t.Fatal("the retry did not come to its wait")
			}
			if err := key.Close(); err != nil { // the removal goes on
				t.Fatal(err)
			}

			select {
			case ok := <-answer:
				if !ok {
					t.Error("the removal was not refused although a retry had begun")
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the removal did not answer")
			}
			if got, want := s5Ops(), []string{"take"}; !slices.Equal(got, want) {
				t.Errorf("the cloud saw %q; want %q: the refused removal ended the retry", got, want)
			}
			if !holdsRecord(h, dep) {
				t.Error("the refused removal dropped the row")
			}
			if _, err := os.Stat(filepath.Dir(pipe)); err != nil {
				t.Errorf("the refused removal took the working folder: %v", err)
			}
			if !h.Provisioning.End(dep.ID) {
				t.Error("the retry no longer ran after the refused removal")
			}
		})
	}
}
