// wipe_taken_up_test.go: a wipe that a restart of the API broke off goes on at
// the start without a new request, or ends as failed with its reason (SOV-701).
package handler

import (
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

var parentsAccessToBoth = map[string]string{"cloud-credential.s5fakea.access_key": "a-secret", "cloud-credential.s5fakeb.access_key": "b-secret"}

// restarted is the program that starts on what a killed one left. Its restored
// work is held, as in production, until StartRestored.
func restarted(t *testing.T, storeDir, id string) (*Handler, *Deployment, *lockedBuffer) {
	t.Helper()
	dir := storeDirForBackgroundWriters(t)
	for _, name := range pvcDirEnvs {
		t.Setenv(name, filepath.Join(dir, name))
	}
	t.Setenv("CATALYST_DEPLOYMENTS_DIR", storeDir)
	logs := &lockedBuffer{}
	h := New(slog.New(slog.NewJSONHandler(logs, nil)))
	h.pdm = &fakePDM{}
	val, ok := h.deployments.Load(id)
	if !ok {
		t.Fatal("the restarted program does not know the deployment")
	}
	return h, val.(*Deployment), logs
}

func noCredentialInRecords(t *testing.T, storeDir string) {
	t.Helper()
	records := os.DirFS(storeDir)
	names, err := fs.Glob(records, "*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		raw, err := fs.ReadFile(records, name)
		if err != nil {
			t.Fatal(err)
		}
		noCredentialValue(t, "the record "+name, string(raw))
	}
}

// The process ends in the middle of a wipe that a sovereign-admin started with
// the parent's own access. The next start ends the wipe without a request, each
// cloud with its own access, and refuses a second request meanwhile.
func TestWipeBrokenOffByARestart_GoesOnWithoutARequest(t *testing.T) {
	twoCloudFiles(t, parentsAccessToBoth)
	const id = "dep-taken-up"
	storeDir := wipeOfRestartedDuring(t, id, s5A, func(dep *Deployment) {
		dep.Request.Credentials, dep.Request.CredentialsByProvider = nil, nil
	})
	noCredentialInRecords(t, storeDir)

	shortLease(t) // of the killed program
	h, dep, logs := restarted(t, storeDir, id)
	reached, release := make(chan struct{}), make(chan struct{})
	s5During(s5B, func() { close(reached); <-release })
	StartRestored(h)
	if w := callWipeDeployment(h, id, "", `{}`); w.Code != http.StatusConflict {
		t.Errorf("a second request right after the start answered %d: %s", w.Code, w.Body)
	}
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		t.Fatal("the wipe was not taken up")
	}
	if w := callWipeDeployment(h, id, "", `{}`); w.Code != http.StatusConflict {
		t.Errorf("a second request during the taken-up wipe answered %d: %s", w.Code, w.Body)
	}
	close(release)
	waitForWipeDone(t, dep, 60*time.Second)

	dep.mu.Lock()
	status, watched := dep.Status, dep.phase1Started
	dep.mu.Unlock()
	if status != "wiped" || watched {
		t.Errorf("status = %q, installation watched = %v; want wiped, false", status, watched)
	}
	wipes := s5Calls("wipe")
	if got, want := s5Providers(wipes), []string{s5B, s5A}; !reflect.DeepEqual(got, want) {
		t.Fatalf("wiped %v, want %v", got, want)
	}
	if b, a := accessOf(wipes[0]), accessOf(wipes[1]); b != "b-secret" || a != "a-secret" {
		t.Errorf("wiped with %q and %q, want each cloud's own access", b, a)
	}
	noCredentialValue(t, "the log", logs.String())
	noCredentialInRecords(t, storeDir)
}

// The access to a cloud ended with the process: the record is failed and says
// which cloud, no cloud is called, and nothing that the next request needs is
// gone. The parent's own access, which the request did not use, never takes
// its place.
func TestWipeBrokenOffByARestart_FailsWithTheReasonWhenAnAccessIsMissing(t *testing.T) {
	for _, c := range []struct {
		name, cloud, field string
		mounted            map[string]string
		created            func(*Deployment)
	}{
		{name: "both came with the create", cloud: s5A, field: "(credentials)"},
		{name: "another access is mounted", cloud: s5A, field: "(credentials)",
			mounted: map[string]string{"cloud-credential.s5fakea.access_key": "another", "cloud-credential.s5fakeb.access_key": "another"}},
		{name: "the second cloud's only", cloud: s5B, field: "(credentialsByProvider.s5fakeb)", mounted: parentsAccessToBoth,
			created: func(dep *Deployment) { dep.Request.Credentials = nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			twoCloudFiles(t, c.mounted)
			const id = "dep-taken-up-no-access"
			storeDir := wipeOfRestartedDuring(t, id, s5A, func(dep *Deployment) {
				if c.created != nil {
					c.created(dep)
				}
			})
			shortLease(t) // of the killed program
			h, dep, logs := restarted(t, storeDir, id)
			StartRestored(h)
			waitForWipeDone(t, dep, 60*time.Second)

			st, err := store.New(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := st.Load(id)
			if err != nil {
				t.Fatalf("the record is gone: %v", err)
			}
			if rec.Status != "failed" || rec.FinishedAt.IsZero() {
				t.Errorf("the record is %q, finished %v; want failed and a time", rec.Status, rec.FinishedAt)
			}
			for _, want := range []string{`the access to the cloud "` + c.cloud + `" is missing`, c.field, "ended with it", "ask for the wipe again"} {
				if !strings.Contains(rec.Error, want) {
					t.Errorf("the reason does not say %q: %s", want, rec.Error)
				}
			}
			if got := s5Calls("wipe"); len(got) != 0 {
				t.Errorf("a wipe that cannot go on reached the clouds: %v", got)
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("CATALYST_TOFU_WORKDIR"), id, "terraform.tfstate")); err != nil {
				t.Errorf("the work folder is gone: %v", err)
			}
			noCredentialValue(t, "the log", logs.String())
			noCredentialInRecords(t, storeDir)

			const both = `{"credentialsByProvider":{"s5fakea":{"token":"a-secret"},"s5fakeb":{"token":"b-secret"}}}`
			if w := callWipeDeployment(h, id, "", both); w.Code != http.StatusAccepted {
				t.Fatalf("the next request answered %d: %s", w.Code, w.Body)
			}
			waitForWipeDone(t, dep, 60*time.Second)
			dep.mu.Lock()
			defer dep.mu.Unlock()
			if dep.Status != "wiped" || strings.HasPrefix(dep.Error, wipeNotComplete) {
				t.Errorf("after the next request: %q, %q; want wiped", dep.Status, dep.Error)
			}
		})
	}
}
