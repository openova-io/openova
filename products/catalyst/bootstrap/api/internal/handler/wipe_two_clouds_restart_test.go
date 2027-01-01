// wipe_two_clouds_restart_test.go — a wipe of an installation on two clouds
// ends also after the program restarted in the middle of it (SOV-631). The
// record keeps no credential. While the secret store, which keeps the keys of
// the first request (kept_keys_restart_test.go), is silent, the start ends a wipe
// whose access came with the create as failed (wipe_taken_up_test.go), and the access to each
// cloud comes from the next request, in the form of a create, or from the
// parent's mounted files; a wipe without the access to one cloud is refused by
// that cloud's name before anything is removed.
package handler

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// twoCloudFiles mounts the parent's own access to several clouds, by file
// name, for the length of the test.
func twoCloudFiles(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	was := provisioner.CloudCredentialsDir()
	provisioner.SetCloudCredentialsDir(dir)
	t.Cleanup(func() { provisioner.SetCloudCredentialsDir(was) })
}

// wipeRestartedDuring starts a wipe of a deployment on two clouds and returns
// what a program that is killed while it wipes the cloud duringCloud leaves:
// the store and the work folders, copied at that moment. s5Dep's credentials
// live in the first program's memory only.
func wipeRestartedDuring(t *testing.T, id, duringCloud string) (storeDir string) {
	t.Helper()
	return wipeOfRestartedDuring(t, id, duringCloud, func(*Deployment) {})
}

// wipeOfRestartedDuring is wipeRestartedDuring of s5Dep as change leaves it.
func wipeOfRestartedDuring(t *testing.T, id, duringCloud string, change func(*Deployment)) (storeDir string) {
	t.Helper()
	s5Reset()
	liveStore, liveRoot := storeDirForBackgroundWriters(t), storeDirForBackgroundWriters(t)
	storeDir, root := filepath.Join(storeDirForBackgroundWriters(t), "store"), filepath.Join(storeDirForBackgroundWriters(t), "work")
	t.Setenv("CATALYST_TOFU_WORKDIR", liveRoot)
	st, err := store.New(liveStore)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStore(silentLogger(), &fakePDM{}, st)
	dep := s5Dep(id, true)
	change(dep)
	s5Seed(t, filepath.Join(liveRoot, id), `{"a":1}`)
	s5Seed(t, filepath.Join(liveRoot, id+"~r1"), `{"b":1}`)
	h.deployments.Store(id, dep)

	copied := make(chan error, 1)
	s5During(duringCloud, func() {
		if s5DuringKilled != nil {
			s5DuringKilled()
		}
		err := os.CopyFS(storeDir, os.DirFS(liveStore))
		if err == nil {
			err = os.CopyFS(root, os.DirFS(liveRoot))
		}
		copied <- err
	})
	if w := callWipeDeployment(h, id, "", `{}`); w.Code != http.StatusAccepted {
		t.Fatalf("the first wipe answered %d: %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, 60*time.Second)
	select {
	case err := <-copied:
		if err != nil {
			t.Fatalf("copy what the killed program leaves: %v", err)
		}
	default:
		t.Fatalf("the wipe never reached %s", duringCloud)
	}
	s5Reset()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	return storeDir
}

func TestWipeOfTwoClouds_EndsAfterARestartInTheMiddle(t *testing.T) {
	const bothByProvider = `{"credentialsByProvider":{"s5fakea":{"token":"a-secret"},"s5fakeb":{"token":"b-secret"}}}`
	for _, c := range []struct {
		name, during, body string
		mounted            map[string]string
	}{
		{name: "the request, in the form of a create", during: s5B,
			body: `{"credentials":{"token":"a-secret"},"credentialsByProvider":{"s5fakeb":{"token":"b-secret"}}}`},
		{name: "the request, each cloud by its name", during: s5B, body: bothByProvider},
		{name: "the request, one cloud already gone", during: s5A, body: bothByProvider},
		{name: "the parent's mounted files", during: s5B, body: `{}`,
			mounted: map[string]string{"cloud-credential.s5fakea.access_key": "a-secret", "cloud-credential.s5fakeb.access_key": "b-secret"}},
		{name: "one cloud from the request, one mounted", during: s5B, body: `{"credentialsByProvider":{"s5fakeb":{"token":"b-secret"}}}`,
			mounted: map[string]string{"cloud-credential.s5fakea.access_key": "a-secret"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			twoCloudFiles(t, nil)
			useVault(t, newMemVault()).setSilent(true)
			const id = "dep-two-clouds-restart"
			storeDir := wipeRestartedDuring(t, id, c.during)

			st, err := store.New(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			logs := &lockedBuffer{}
			h := NewWithStore(slog.New(slog.NewJSONHandler(logs, nil)), &fakePDM{}, st)
			val, ok := h.deployments.Load(id)
			if !ok {
				t.Fatal("the restarted program does not know the deployment")
			}
			dep := val.(*Deployment)
			if got := dep.Request.Credential("token"); got != "" {
				t.Fatalf("the record brought a credential back: %q", got)
			}
			waitForWipeDone(t, dep, 60*time.Second)
			if got := s5Calls("wipe"); len(got) != 0 {
				t.Fatalf("the start wiped %v without their access", got)
			}

			if c.mounted != nil {
				twoCloudFiles(t, c.mounted)
			}
			w := callWipeDeployment(h, id, "", c.body)
			if w.Code != http.StatusAccepted {
				t.Fatalf("the wipe after the restart answered %d: %s", w.Code, w.Body)
			}
			waitForWipeDone(t, dep, 60*time.Second)

			dep.mu.Lock()
			status, report := dep.Status, dep.lastWipeReport
			dep.mu.Unlock()
			if status != "wiped" {
				t.Errorf("status = %q, want wiped", status)
			}
			wipes := s5Calls("wipe")
			if got, want := s5Providers(wipes), []string{s5B, s5A}; !reflect.DeepEqual(got, want) {
				t.Fatalf("wiped %v, want %v", got, want)
			}
			if b, a := accessOf(wipes[0]), accessOf(wipes[1]); b != "b-secret" || a != "a-secret" {
				t.Errorf("%s was wiped with %q and %s with %q, want each cloud's own access", s5B, b, s5A, a)
			}
			s5NoForeignCreds(t, wipes)

			said, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			noCredentialValue(t, "the log", logs.String())
			noCredentialValue(t, "the answer", w.Body.String())
			noCredentialValue(t, "the report", string(said))
			records := os.DirFS(storeDir)
			names, err := fs.Glob(records, "*.json")
			if err != nil || len(names) == 0 {
				t.Fatalf("no record to read: %v, %v", names, err)
			}
			for _, name := range names {
				raw, err := fs.ReadFile(records, name)
				if err != nil {
					t.Fatal(err)
				}
				noCredentialValue(t, "the record "+name, string(raw))
			}
		})
	}
}

// accessOf is the access a fake cloud was wiped with: token from a request,
// access_key from a mounted file (the fakes have no profile that names token,
// and a mounted file is read only under a key the server knows).
func accessOf(c s5Call) string { return c.Creds["token"] + c.Creds["access_key"] }

func noCredentialValue(t *testing.T, where, text string) {
	t.Helper()
	for _, value := range []string{"a-secret", "b-secret", "OWN-VALUE"} {
		if strings.Contains(text, value) {
			t.Errorf("%s carries the credential value %q: %s", where, value, text)
		}
	}
}

// huaweiAndHetzner is a failed deployment on two real clouds, as its record
// comes back after a restart: no credential.
func huaweiAndHetzner(t *testing.T, id string) (*Handler, *Deployment, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	s5Seed(t, filepath.Join(root, id), `{"a":1}`)
	s5Seed(t, filepath.Join(root, id+"~r1"), `{"b":1}`)
	dep := &Deployment{ID: id, Status: "failed", StartedAt: time.Now().Add(-45 * time.Minute), Request: provisioner.Request{
		SovereignFQDN:       id + ".example.com",
		SovereignDomainMode: "byo",
		Provider:            "huawei",
		Regions: []provisioner.RegionSpec{
			{Provider: "huawei", CloudRegion: "region-a"},
			{Provider: "hetzner", CloudRegion: "fsn1"},
		},
	}}
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.deployments.Store(id, dep)
	return h, dep, root
}

// refusedWipe asserts a 400 on field that removed nothing and shows no value,
// and returns its message.
func refusedWipe(t *testing.T, w *httptest.ResponseRecorder, dep *Deployment, root, field string) string {
	t.Helper()
	var got struct{ Error, Field, Message string }
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusBadRequest || got.Error != "invalid-field" || got.Field != field {
		t.Fatalf("got %d %s; want 400 invalid-field on %s", w.Code, w.Body, field)
	}
	noCredentialValue(t, "the refusal", w.Body.String())
	dep.mu.Lock()
	status, asked := dep.Status, dep.wipeAskedAt
	dep.mu.Unlock()
	if status != "failed" || asked != nil {
		t.Errorf("a refused wipe left status %q, asked %v; want failed and never asked", status, asked)
	}
	for _, dir := range []string{dep.ID, dep.ID + "~r1"} {
		if _, err := os.Stat(filepath.Join(root, dir, "terraform.tfstate")); err != nil {
			t.Errorf("a refused wipe touched the work folder %s: %v", dir, err)
		}
	}
	return got.Message
}

func TestWipeOfTwoClouds_RefusedByTheNameOfTheCloudWithoutAccess(t *testing.T) {
	const huaweiKeys = `"access_key":"OWN-VALUE-1","secret_key":"OWN-VALUE-2","project_id":"OWN-VALUE-3"`
	for _, c := range []struct {
		name, body, cloud, field, file string
	}{
		{"the second cloud", `{"credentials":{` + huaweiKeys + `}}`,
			"hetzner", "credentialsByProvider.hetzner.hcloud_token", "cloud-credential.hetzner.hcloud_token"},
		{"the first cloud", `{"credentialsByProvider":{"hetzner":{"hcloud_token":"OWN-VALUE-4","hcloud_project_id":"OWN-VALUE-5"}}}`,
			"huawei", "credentials.access_key", "cloud-credential.huawei.access_key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			twoCloudFiles(t, nil)
			h, dep, root := huaweiAndHetzner(t, "dep-two-clouds-refused")
			message := refusedWipe(t, callWipeDeployment(h, dep.ID, "", c.body), dep, root, c.field)
			for _, want := range []string{`no access to the cloud "` + c.cloud + `"`, "in the request (" + c.field + ")", "record", "the keys kept while it was made or removed", c.file, "Nothing was removed"} {
				if !strings.Contains(message, want) {
					t.Errorf("the refusal does not say %q: %s", want, message)
				}
			}
		})
	}
}

// The body is held to the form of a create: one entry per provider the
// regions use, and no setting that says where a cloud answers.
func TestWipeOfTwoClouds_RefusesABodyACreateRefuses(t *testing.T) {
	for _, c := range []struct{ name, body, field, says string }{
		{"a provider no region uses", `{"credentialsByProvider":{"aws":{"access_key_id":"OWN-VALUE"}}}`, "credentialsByProvider.aws", "no region uses"},
		{"a provider named twice", `{"credentialsByProvider":{"hetzner":{"hcloud_token":"OWN-VALUE"},"Hetzner":{"hcloud_token":"OWN-VALUE"}}}`, "credentialsByProvider.hetzner", "twice"},
		{"where the second cloud answers", `{"credentialsByProvider":{"hetzner":{"` + provisioner.CloudAPIDomainKey + `":"OWN-VALUE"}}}`,
			"credentialsByProvider.hetzner." + provisioner.CloudAPIDomainKey, "server-only"},
		{"where the first cloud answers", `{"credentials":{"` + provisioner.CloudAPIDomainKey + `":"OWN-VALUE"}}`,
			"credentials." + provisioner.CloudAPIDomainKey, "server-only"},
	} {
		t.Run(c.name, func(t *testing.T) {
			twoCloudFiles(t, nil)
			h, dep, root := huaweiAndHetzner(t, "dep-two-clouds-form")
			message := refusedWipe(t, callWipeDeployment(h, dep.ID, "", c.body), dep, root, c.field)
			if !strings.Contains(message, c.says) {
				t.Errorf("the refusal does not say %q: %s", c.says, message)
			}
		})
	}
}

// A caller below sovereign-admin never wipes with the parent's own access to
// the second cloud; with an access of its own it wipes both.
func TestWipeOfTwoClouds_AnOwnerBringsTheAccessToEachCloud(t *testing.T) {
	s5Reset()
	twoCloudFiles(t, map[string]string{"cloud-credential.s5fakeb.access_key": "parents-value"})
	t.Setenv("SOVEREIGN_FQDN", "")
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-two-clouds-owner", true)
	dep.OwnerEmail = admissionStranger
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"b":1}`)
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.deployments.Store(dep.ID, dep)
	ask := func(body string) *httptest.ResponseRecorder {
		r := chi.NewRouter()
		r.Post("/api/v1/deployments/{id}/wipe", h.WipeDeployment)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, sessionRequest(http.MethodPost, "/api/v1/deployments/"+dep.ID+"/wipe", body, admissionStranger, "viewer"))
		return w
	}

	const field = "credentialsByProvider.s5fakeb.access_key"
	message := wantCredentialsRequired(t, ask(`{}`), field)
	if !strings.Contains(message, "send your own "+field) {
		t.Errorf("the refusal does not ask for the caller's own access: %s", message)
	}
	if got := s5Calls("wipe"); len(got) != 0 {
		t.Fatalf("a refused wipe reached the clouds: %v", got)
	}

	if w := ask(`{"credentialsByProvider":{"s5fakeb":{"access_key":"own-value"}}}`); w.Code != http.StatusAccepted {
		t.Fatalf("the owner's own access was answered %d: %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, 60*time.Second)
	wipes := s5Calls("wipe")
	if len(wipes) != 2 || wipes[0].Creds["access_key"] != "own-value" || wipes[1].Creds["access_key"] != "" {
		t.Errorf("the clouds were wiped with %v, want %s with the owner's own access and %s without it", wipes, s5B, s5A)
	}
}
