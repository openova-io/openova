// kept_keys_restart_test.go — the keys given for an installation or a wipe last
// until that work has ended, also through a restart of the program (SEC-654).
// Each test stops a first program in the middle of its work, by a copy of what
// it leaves on disk and in the secret store, and starts a second one on it.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/pdm"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// memVault is the secret store of the tests. A silent one answers no call.
type memVault struct {
	mu     sync.Mutex
	held   map[string][]byte
	silent bool
}

var errVaultSilent = errors.New("connection refused")

func newMemVault() *memVault { return &memVault{held: map[string][]byte{}} }

func (v *memVault) Seal(_ context.Context, id string, sealed []byte) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.silent {
		return errors.Join(provisioner.ErrNothingSealed, errVaultSilent)
	}
	v.held[id] = bytes.Clone(sealed)
	return nil
}

func (v *memVault) Open(_ context.Context, id string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.silent {
		return nil, errVaultSilent
	}
	if sealed, ok := v.held[id]; ok {
		return bytes.Clone(sealed), nil
	}
	return nil, provisioner.ErrNoKeptKeys
}

func (v *memVault) Remove(_ context.Context, id string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.silent {
		return errVaultSilent
	}
	delete(v.held, id)
	return nil
}

func (v *memVault) setSilent(silent bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.silent = silent
}

func (v *memVault) entry(id string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return string(v.held[id])
}

func (v *memVault) clone() *memVault {
	v.mu.Lock()
	defer v.mu.Unlock()
	return &memVault{held: maps.Clone(v.held), silent: v.silent}
}

// testsVault is the vault TestMain registers for every test of the package.
var testsVault = newMemVault()

// idVault tells the id of a new installation before its work starts.
type idVault struct {
	*memVault
	seen func(id string)
}

func (v *idVault) Seal(ctx context.Context, id string, sealed []byte) error {
	if !strings.HasSuffix(id, "-state") { // the key of a folder's state is an entry of its own
		v.seen(id)
	}
	return v.memVault.Seal(ctx, id, sealed)
}

// useVault makes v the secret store until the test ends.
func useVault(t *testing.T, v *memVault) *memVault {
	t.Helper()
	provisioner.SetKeyVault(v)
	t.Cleanup(func() { provisioner.SetKeyVault(testsVault) })
	return v
}

// useBounds sets the times of the kept keys until the test ends.
func useBounds(t *testing.T, change func(*provisioner.KeptKeysBounds)) {
	t.Helper()
	b := provisioner.KeptKeysBounds{Call: 5 * time.Second, Start: 30 * time.Second, First: 10 * time.Millisecond, Again: 10 * time.Millisecond, Failed: time.Hour}
	change(&b)
	was := provisioner.SetKeptKeysBounds(b)
	t.Cleanup(func() { provisioner.SetKeptKeysBounds(*was) })
}

func inAMinute(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if is() {
			return
		}
	}
	t.Fatalf("not within a minute: %s", what)
}

func stateOf(dep *Deployment) (status, text string) {
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return dep.Status, dep.Error
}

func loaded(t *testing.T, h *Handler, id string) *Deployment {
	t.Helper()
	val, ok := h.deployments.Load(id)
	if !ok {
		t.Fatalf("the program does not know the deployment %s", id)
	}
	return val.(*Deployment)
}

// recordText is the record of id on disk; "" when there is none.
func recordText(t *testing.T, storeDir, id string) string {
	t.Helper()
	raw, err := fs.ReadFile(os.DirFS(storeDir), id+".json")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(raw)
}

// markIn is the mark of a record: the one trace of the keys in it.
func markIn(t *testing.T, record string) bool {
	t.Helper()
	var rec store.Record
	if err := json.Unmarshal([]byte(record), &rec); err != nil {
		t.Fatalf("the record: %v: %s", err, record)
	}
	return rec.KeysSealed
}

// ── an installation on two clouds ─────────────────────────────────────

// twoCloudInstall is the ground of an installation on s5A and s5B: a pack for
// each, a stand-in for tofu, a store of records, work folders.
type twoCloudInstall struct {
	dir, storeDir, work string
	vault               *memVault
}

// keptTofu stands in for tofu. It writes down each apply. The apply in a folder
// that ends in the text of the file hold says "reached" and waits for the file
// cut, then fails, which nobody of the killed program sees. The outputs of the
// second cloud are refused, so a run that built both clouds ends there.
const keptTofu = `#!/bin/sh
ctl='CTL'
if [ "$1" = apply ]; then
  echo "$(basename "$PWD")" >> "$ctl/applied"
  echo '{"version":4,"serial":1,"lineage":"x","resources":[]}' > terraform.tfstate
  if [ -e "$ctl/hold" ] && [ "$(basename "$PWD")" = "$(cat "$ctl/hold")" ]; then
    : > "$ctl/reached"
    while [ ! -e "$ctl/cut" ]; do sleep 0.02; done
    exit 1
  fi
fi
if [ "$1" = output ]; then
  case "$PWD" in *~r1) exit 1 ;; esac
  echo '{"network_registry":{"value":"{\"regions\":[{\"code\":\"a\"}]}"}}'
fi
exit 0
`

// keptPack is the part of a pack that a create of more than one cloud asks for.
const keptPack = `output "network_registry" {
  value = jsonencode(local.network_registry)
}

locals {
  network_registry = {
    regions = [
      for c in local.region_keys : {
        code       = c
        siteTunnel = local.site_tunnel_by_region[c]
      }
    ]
  }
}
`

func newTwoCloudInstall(t *testing.T) *twoCloudInstall {
	t.Helper()
	s5Reset()
	in := &twoCloudInstall{dir: storeDirForBackgroundWriters(t), vault: useVault(t, newMemVault())}
	in.storeDir, in.work = filepath.Join(in.dir, "store"), filepath.Join(in.dir, "work")
	packs, bin := filepath.Join(in.dir, "packs"), filepath.Join(in.dir, "bin")

	repo, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers"))
	if err != nil {
		t.Fatal(err)
	}
	profile, err := fs.ReadFile(os.DirFS(repo), "local/profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	put := func(file, text string, mode os.FileMode) {
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{s5A, s5B} {
		put(filepath.Join(packs, name, "profile.yaml"), strings.ReplaceAll(string(profile), "name: local\n", "name: "+name+"\n"), 0o600)
		put(filepath.Join(packs, name, "main.tf"), keptPack, 0o600)
	}
	if err := os.Symlink(filepath.Join(repo, "_contract"), filepath.Join(packs, "_contract")); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(bin, "tofu"), strings.ReplaceAll(keptTofu, "CTL", in.dir), 0o700)

	was := provisioner.ProvidersDir
	provisioner.ProvidersDir = packs
	t.Cleanup(func() { provisioner.ProvidersDir = was })
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CATALYST_TOFU_MODULE_PATH", filepath.Join(packs, s5A))
	t.Setenv("CATALYST_TOFU_WORKDIR", in.work)
	t.Setenv("CATALYST_TF_PLUGIN_CACHE_DIR", filepath.Join(in.dir, "plugins"))
	t.Setenv("CATALYST_EGRESS_CIDRS", "192.0.2.10/32")
	t.Setenv("CATALYST_HARBOR_ROBOT_TOKEN", "harbor_TEST_PLACEHOLDER")
	t.Setenv("CATALYST_GHCR_PULL_TOKEN", "ghcr_TEST_PLACEHOLDER")
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "")
	pdm.ResetManagedDomains()
	twoCloudFiles(t, nil)
	return in
}

func (in *twoCloudInstall) program(t *testing.T, log *slog.Logger) *Handler {
	t.Helper()
	st, err := store.New(in.storeDir)
	if err != nil {
		t.Fatal(err)
	}
	return NewWithStore(log, &fakePDM{}, st)
}

func (in *twoCloudInstall) flag(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(in.dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (in *twoCloudInstall) applied(t *testing.T) []string {
	t.Helper()
	raw, err := fs.ReadFile(os.DirFS(in.dir), "applied")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Fields(string(raw))
}

const twoCloudCreate = `{"orgName":"Acme","orgEmail":"ops@example.com","sovereignFQDN":"t90.example.com","sovereignDomainMode":"byo",
 "sovereignSubdomain":"t90","sshPublicKey":"ssh-ed25519 AAAA test",
 "objectStorageRegion":"local-1","objectStorageBucket":"t90-example-com","objectStorageAccessKey":"OWN-VALUE-ACCESS-01","objectStorageSecretKey":"OWN-VALUE-SECRET-0123456789012345678901234",
 "credentials":{"token":"a-secret"},"credentialsByProvider":{"s5fakeb":{"token":"b-secret"}},
 "regions":[{"provider":"s5fakea","cloudRegion":"local-1","controlPlaneSize":"medium","workerSize":"small","workerCount":1},
            {"provider":"s5fakeb","cloudRegion":"local-1","controlPlaneSize":"medium","workerSize":"small","workerCount":1}]}`

func create(h *Handler, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.CreateDeployment(w, adminRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body)))
	return w
}

// killedInTheMiddle creates an installation and returns its id with everything
// that a program leaves which is killed while tofu applies the cloud during.
// The ground of in is that copy from here on.
func (in *twoCloudInstall) killedInTheMiddle(t *testing.T, during string) (id string) {
	t.Helper()
	suffix := map[string]string{s5A: "", s5B: "~r1"}[during]
	first := in.program(t, silentLogger())
	provisioner.SetKeyVault(&idVault{memVault: in.vault, seen: func(id string) { in.flag(t, "hold", id+suffix) }})
	w := create(first, twoCloudCreate)
	if w.Code != http.StatusCreated {
		t.Fatalf("the create answered %d: %s", w.Code, w.Body)
	}
	var got struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	dep := loaded(t, first, got.ID)
	inAMinute(t, "the installation builds "+during, func() bool {
		if _, err := os.Stat(filepath.Join(in.dir, "reached")); err == nil {
			return true
		}
		if status, text := stateOf(dep); status == "failed" {
			t.Fatalf("the first run failed before it built %s: %s", during, text)
		}
		return false
	})
	storeDir, work, vault := filepath.Join(in.dir, "store-2"), filepath.Join(in.dir, "work-2"), in.vault.clone()
	// The first program still writes its record: its temporary file can be renamed in the middle of a copy.
	var notCopied error
	inAMinute(t, "a whole copy of the store", func() bool {
		notCopied = errors.Join(os.RemoveAll(storeDir), os.CopyFS(storeDir, os.DirFS(in.storeDir)))
		return !errors.Is(notCopied, os.ErrNotExist)
	})
	if err := errors.Join(notCopied, os.CopyFS(work, os.DirFS(in.work))); err != nil {
		t.Fatal(err)
	}
	in.flag(t, "cut", "")
	waitForGoroutine(t, first, got.ID)
	in.flag(t, "hold", "")
	in.storeDir, in.work, in.vault = storeDir, work, useVault(t, vault)
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	s5Reset()
	return got.ID
}

// wantKeys asserts that the clouds built, and no other, were built each with its
// own access, and that the installation holds the access of both.
func wantKeys(t *testing.T, dep *Deployment, built ...string) {
	t.Helper()
	own, want, got := map[string]string{s5A: "a-secret", s5B: "b-secret"}, map[string]string{}, map[string]string{}
	for _, cloud := range built {
		want[cloud] = own[cloud]
	}
	calls := slices.DeleteFunc(s5Calls("variables"), func(c s5Call) bool { return c.DepID == "" }) // one without an installation asks for names only
	for _, c := range calls {
		if used := accessOf(c); used != own[c.Provider] {
			t.Errorf("%s was run with %q", c.Provider, used)
		}
		got[c.Provider] = accessOf(c)
	}
	// A cloud that an earlier run built is asked too, for its outputs are read.
	maps.DeleteFunc(got, func(cloud, _ string) bool { return !slices.Contains(built, cloud) })
	if !maps.Equal(got, want) {
		t.Errorf("the clouds were built with %v, want %v", got, want)
	}
	s5NoForeignCreds(t, calls)
	dep.mu.Lock()
	defer dep.mu.Unlock()
	if a, b := dep.Request.Credential("token"), dep.Request.CredentialsByProvider[s5B]["token"]; a != "a-secret" || b != "b-secret" {
		t.Errorf("the installation holds %q and %q", a, b)
	}
}

// The proof of the row for an installation: a restart in the middle, and it
// goes on by itself, on both clouds, each with its own keys; the record holds
// the mark and no key; after the end the entry is gone, and so is the mark.
func TestInstallationOfTwoClouds_GoesOnAfterARestartInTheMiddle(t *testing.T) {
	// What was built before the restart is not built again.
	for during, builds := range map[string]struct{ clouds, folders []string }{
		s5A: {[]string{s5A, s5B}, []string{"", "~r1"}},
		s5B: {[]string{s5B}, []string{"~r1"}},
	} {
		t.Run(during, func(t *testing.T) {
			useBounds(t, func(*provisioner.KeptKeysBounds) {})
			in := newTwoCloudInstall(t)
			id := in.killedInTheMiddle(t, during)
			before := len(in.applied(t))

			record := recordText(t, in.storeDir, id)
			if !markIn(t, record) {
				t.Errorf("the record does not say that keys are kept: %s", record)
			}
			noCredentialValue(t, "the record of the killed program", record)
			for _, value := range []string{"a-secret", "b-secret", "OWN-VALUE-ACCESS-01", "OWN-VALUE-SECRET-0123456789012345678901234"} {
				if !strings.Contains(in.vault.entry(id), value) {
					t.Fatalf("the secret store does not hold %q", value)
				}
			}

			// The secret store comes up after the program does.
			in.vault.setSilent(true)
			useBounds(t, func(b *provisioner.KeptKeysBounds) { b.Failed = 0 })
			logs := &lockedBuffer{}
			second := in.program(t, slog.New(slog.NewJSONHandler(logs, nil)))
			dep := loaded(t, second, id)
			if status, text := stateOf(dep); status != "provisioning" || text != "" {
				t.Errorf("after the restart: status %q, error %q; want it to go on", status, text)
			}
			time.Sleep(50 * time.Millisecond)
			in.vault.setSilent(false)
			waitForGoroutine(t, second, id)

			applied := in.applied(t)[before:]
			for i := range applied {
				applied[i] = strings.TrimPrefix(applied[i], id)
			}
			if !slices.Equal(applied, builds.folders) {
				t.Errorf("after the restart tofu applied %q, want %q", applied, builds.folders)
			}
			wantKeys(t, dep, builds.clouds...)
			if _, text := stateOf(dep); !strings.Contains(text, "read tofu outputs") {
				t.Errorf("the second run did not end at the outputs: %s", text)
			}
			dep.mu.Lock()
			bucketKeys, history := dep.Request.ObjectStorageAccessKey+"/"+dep.Request.ObjectStorageSecretKey, slices.Clone(dep.eventsBuf)
			dep.mu.Unlock()
			if bucketKeys != "OWN-VALUE-ACCESS-01/OWN-VALUE-SECRET-0123456789012345678901234" {
				t.Errorf("the second run had the object storage keys %q", bucketKeys)
			}

			inAMinute(t, "the entry of the secret store is gone after the end", func() bool { return in.vault.entry(id) == "" })
			inAMinute(t, "the record drops the mark", func() bool { return !markIn(t, recordText(t, in.storeDir, id)) })
			said, err := json.Marshal(history)
			if err != nil {
				t.Fatal(err)
			}
			for where, text := range map[string]string{"the record": recordText(t, in.storeDir, id), "the log": logs.String(), "the events": string(said)} {
				noCredentialValue(t, where, text)
			}
		})
	}
}

// Without an entry in the secret store the installation cannot go on: it is
// "failed" as before and its reserved name is given back.
func TestInstallation_WhoseKeysAreGoneFailsAfterARestart(t *testing.T) {
	useBounds(t, func(*provisioner.KeptKeysBounds) {})
	in := newTwoCloudInstall(t)
	id := in.killedInTheMiddle(t, s5B)
	useVault(t, newMemVault())
	before := len(in.applied(t))
	second := in.program(t, silentLogger())
	dep := loaded(t, second, id)
	waitForGoroutine(t, second, id)
	if status, text := stateOf(dep); status != "failed" || !strings.Contains(text, "abandoned mid-apply") || !strings.Contains(text, provisioner.ErrNoKeptKeys.Error()) {
		t.Errorf("status %q, error %q", status, text)
	}
	if got := in.applied(t)[before:]; len(got) != 0 {
		t.Errorf("without its keys tofu applied %v", got)
	}
	if markIn(t, recordText(t, in.storeDir, id)) {
		t.Error("the record still names an entry that is not there")
	}
}

// A second try after a restart has the keys of the create: nobody gives them
// again. While the secret store is silent the try is refused and starts nothing.
func TestRetryOfTwoClouds_AfterARestartHasTheKeysOfTheCreate(t *testing.T) {
	useBounds(t, func(*provisioner.KeptKeysBounds) {})
	in := newTwoCloudInstall(t)
	first := in.program(t, silentLogger())
	w := create(first, twoCloudCreate)
	if w.Code != http.StatusCreated {
		t.Fatalf("the create answered %d: %s", w.Code, w.Body)
	}
	var got struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	waitForGoroutine(t, first, got.ID)
	if status, text := stateOf(loaded(t, first, got.ID)); status != "partial-failure" || !strings.Contains(text, "read tofu outputs") {
		t.Fatalf("the first run: %q %s", status, text)
	}
	if in.vault.entry(got.ID) == "" {
		t.Fatal("the keys of a failed installation went before its second try")
	}
	s5Reset()

	second := in.program(t, silentLogger())
	dep := loaded(t, second, got.ID)
	in.vault.setSilent(true)
	rr, _ := postRetryPhase(t, second, got.ID, "tofu-apply")
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "nothing was started") {
		t.Errorf("with a silent secret store the retry answered %d: %s", rr.Code, rr.Body)
	}
	if status, _ := stateOf(dep); status != "partial-failure" || len(s5Calls("variables")) != 0 {
		t.Errorf("a refused retry left status %q and %d calls", status, len(s5Calls("variables")))
	}
	in.vault.setSilent(false)
	before := len(in.applied(t))
	if rr, _ = postRetryPhase(t, second, got.ID, "tofu-apply"); rr.Code != http.StatusOK {
		t.Fatalf("the retry answered %d: %s", rr.Code, rr.Body)
	}
	waitForGoroutine(t, second, got.ID)
	if again := in.applied(t)[before:]; !slices.Equal(again, []string{got.ID + "~r1"}) {
		t.Errorf("the retry built %v, want the second cloud alone", again)
	}
	wantKeys(t, dep, s5B)
	if in.vault.entry(got.ID) == "" || !markIn(t, recordText(t, in.storeDir, got.ID)) {
		t.Error("the retry did not keep the keys for the next try")
	}
}

// Where the secret store does not answer, a create is refused with a plain
// sentence before a name is reserved, a record stays or a cloud is called.
func TestCreate_RefusedWhileTheSecretStoreIsSilent(t *testing.T) {
	in := newTwoCloudInstall(t)
	in.vault.setSilent(true)
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()
	t.Cleanup(pdm.ResetManagedDomains)
	logs, names := &lockedBuffer{}, &fakePDM{}
	st, err := store.New(in.storeDir)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStore(slog.New(slog.NewJSONHandler(logs, nil)), names, st)
	body := strings.NewReplacer("t90.example.com", "t90.omani.works", `"byo"`, `"pool","sovereignPoolDomain":"omani.works"`).Replace(twoCloudCreate)

	w := create(h, body)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "does not answer, so nothing was created. Try again in a few minutes.") {
		t.Fatalf("the create answered %d: %s", w.Code, w.Body)
	}
	names.mu.Lock()
	reserves := len(names.reserves)
	names.mu.Unlock()
	if reserves != 0 {
		t.Errorf("%d names were reserved", reserves)
	}
	if records, _ := fs.Glob(os.DirFS(in.storeDir), "*.json"); len(records) != 0 {
		t.Errorf("records stay: %v", records)
	}
	h.deployments.Range(func(id, _ any) bool { t.Errorf("the deployment %v stays", id); return true })
	if calls := s5Calls("variables"); len(calls) != 0 || len(in.applied(t)) != 0 {
		t.Errorf("a cloud was called: %v", calls)
	}
	noCredentialValue(t, "the answer", w.Body.String())
	noCredentialValue(t, "the log", logs.String())

	in.vault.setSilent(false)
	if w = create(h, body); w.Code != http.StatusCreated {
		t.Fatalf("the create after the store answers again: %d %s", w.Code, w.Body)
	}
	var got struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	waitForGoroutine(t, h, got.ID)
}

// A create that the pool domain manager refuses leaves no key behind.
func TestCreate_RefusedNameLeavesNoKeys(t *testing.T) {
	in := newTwoCloudInstall(t)
	t.Setenv("DYNADOT_MANAGED_DOMAINS", "omani.works")
	pdm.ResetManagedDomains()
	t.Cleanup(pdm.ResetManagedDomains)
	st, err := store.New(in.storeDir)
	if err != nil {
		t.Fatal(err)
	}
	sealed := ""
	h := NewWithStore(silentLogger(), &fakePDM{reserve: func(_ context.Context, _, _, by string) (*pdm.Reservation, error) {
		sealed = in.vault.entry(strings.TrimPrefix(by, "catalyst-api/deployment-"))
		return nil, pdm.ErrConflict
	}}, st)
	body := strings.NewReplacer("t90.example.com", "t90.omani.works", `"byo"`, `"pool","sovereignPoolDomain":"omani.works"`).Replace(twoCloudCreate)
	if w := create(h, body); w.Code != http.StatusConflict {
		t.Fatalf("the create answered %d: %s", w.Code, w.Body)
	}
	if sealed == "" {
		t.Error("the keys were not sealed before the name was asked for")
	}
	if left := in.vault.clone().held; len(left) != 0 {
		t.Errorf("%d entries stay in the secret store", len(left))
	}
	if records, _ := fs.Glob(os.DirFS(in.storeDir), "*.json"); len(records) != 0 {
		t.Errorf("records stay: %v", records)
	}
}

// ── a wipe of two clouds ──────────────────────────────────────────────

// The proof of the row for a wipe: a restart in the middle, and it goes on by
// itself with the keys of the request that asked for it.
func TestWipeOfTwoClouds_GoesOnByItselfAfterARestart(t *testing.T) {
	for _, during := range []string{s5B, s5A} {
		t.Run(during, func(t *testing.T) {
			useBounds(t, func(*provisioner.KeptKeysBounds) {})
			twoCloudFiles(t, nil)
			vault := useVault(t, newMemVault())
			const id = "dep-two-clouds-goes-on"
			var left *memVault
			s5DuringKilled = func() { left = vault.clone() }
			t.Cleanup(func() { s5DuringKilled = nil })
			storeDir := wipeRestartedDuring(t, id, during)
			if vault.entry(id) != "" {
				t.Error("a wipe that ended left its keys in the secret store")
			}
			useVault(t, left)
			record := recordText(t, storeDir, id)
			if !markIn(t, record) || !strings.Contains(left.entry(id), "a-secret") || !strings.Contains(left.entry(id), "b-secret") {
				t.Fatalf("the killed program kept no keys: %s", record)
			}
			noCredentialValue(t, "the record of the killed program", record)

			st, err := store.New(storeDir)
			if err != nil {
				t.Fatal(err)
			}
			logs := &lockedBuffer{}
			h := NewWithStore(slog.New(slog.NewJSONHandler(logs, nil)), &fakePDM{}, st)
			dep := loaded(t, h, id)
			waitForWipeDone(t, dep, 60*time.Second)

			if status, text := stateOf(dep); status != "wiped" {
				t.Errorf("status %q, error %q; want wiped", status, text)
			}
			wipes := s5Calls("wipe")
			if got := s5Providers(wipes); !slices.Equal(got, []string{s5B, s5A}) {
				t.Fatalf("wiped %v, want both clouds", got)
			}
			if b, a := accessOf(wipes[0]), accessOf(wipes[1]); b != "b-secret" || a != "a-secret" {
				t.Errorf("%s was wiped with %q and %s with %q", s5B, b, s5A, a)
			}
			if left.entry(id) != "" {
				t.Error("the entry stays after the end of the wipe")
			}
			record = recordText(t, storeDir, id)
			if markIn(t, record) {
				t.Errorf("the record of the ended wipe still names kept keys: %s", record)
			}
			noCredentialValue(t, "the record of the ended wipe", record)
			noCredentialValue(t, "the log", logs.String())
		})
	}
}

// While the removal of the entry is not confirmed, the record that names it
// stays; the removal is tried again by itself, and the next delete works.
func TestDelete_KeepsTheRecordUntilTheKeysAreGone(t *testing.T) {
	useBounds(t, func(*provisioner.KeptKeysBounds) {})
	vault := useVault(t, newMemVault())
	storeDir := storeDirForBackgroundWriters(t)
	st, err := store.New(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithStore(silentLogger(), &fakePDM{}, st)
	dep := s5Dep("dep-kept-delete", true)
	dep.FinishedAt = time.Now()
	h.deployments.Store(dep.ID, dep)
	if err := keepKeys(h, dep, dep.Request, true); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Delete("/api/v1/deployments/{id}", h.DeleteDeployment)
	remove := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, adminRequest(http.MethodDelete, "/api/v1/deployments/"+dep.ID, nil))
		return w
	}

	vault.setSilent(true)
	if w := remove(); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "nothing was deleted") {
		t.Errorf("with a silent secret store the delete answered %d: %s", w.Code, w.Body)
	}
	if err := h.reapDeployment(judgedNow(h, dep.ID, "failed-too-long"), storeDir); err == nil || !strings.Contains(err.Error(), "nothing was reaped") {
		t.Errorf("with a silent secret store the janitor answered %v", err)
	}
	if !markIn(t, recordText(t, storeDir, dep.ID)) {
		t.Error("the record lost the mark of an entry that stands")
	}
	vault.setSilent(false)
	inAMinute(t, "the removal is tried again by itself", func() bool { return vault.entry(dep.ID) == "" })
	inAMinute(t, "the mark goes", func() bool { return !markIn(t, recordText(t, storeDir, dep.ID)) })
	if w := remove(); w.Code != http.StatusOK {
		t.Errorf("the delete answered %d: %s", w.Code, w.Body)
	}
	if text := recordText(t, storeDir, dep.ID); text != "" {
		t.Errorf("the record stays: %s", text)
	}
}

// removingVault calls during once, in the middle of a removal.
type removingVault struct {
	*memVault
	during func()
}

func (v *removingVault) Remove(ctx context.Context, id string) error {
	if f := v.during; f != nil {
		v.during = nil
		f()
	}
	return v.memVault.Remove(ctx, id)
}

// sealedFailure is a failed installation past its 24 hours whose keys still lie in the store.
func sealedFailure(t *testing.T, id string) (h *Handler, dep *Deployment, st *store.Store, root string, vault *memVault) {
	t.Helper()
	useBounds(t, func(b *provisioner.KeptKeysBounds) { b.Failed = 100 * time.Hour })
	vault = useVault(t, newMemVault())
	h, dep, st, root, _ = diskLeftRecord(t, id)
	t.Cleanup(func() { retriesEnded(t, h) })
	if err := keepKeys(h, dep, dep.Request, true); err != nil {
		t.Fatal(err)
	}
	return h, dep, st, root, vault
}

// The keys of a wipe or a retry that began after the record was judged stay.
func TestEndKeys_RefusedOnceTheRecordMoved(t *testing.T) {
	for name, move := range map[string]func(dep *Deployment){
		"a retry began":        func(dep *Deployment) { dep.Status, dep.FinishedAt = "provisioning", time.Time{} },
		"a retry failed again": func(dep *Deployment) { dep.FinishedAt = time.Now() },
		"a wipe runs":          func(dep *Deployment) { dep.wipeInFlight = true },
	} {
		t.Run(name, func(t *testing.T) {
			h, dep, _, _, vault := sealedFailure(t, "0a1b2c3d4e5f6c01")
			target := judgedNow(h, dep.ID, "")
			dep.mu.Lock()
			move(dep)
			dep.mu.Unlock()
			if err := target.endKeys(h, dep); !errors.Is(err, provisioner.ErrKeysInUse) || vault.entry(dep.ID) == "" || !dep.keys.Marked() {
				t.Errorf("%v; entry kept %v, marked %v", err, vault.entry(dep.ID) != "", dep.keys.Marked())
			}
		})
	}
}

// A retry that begins while the janitor or a delete ends the keys keeps its
// record, and the store holds its keys again.
func TestRetryDuringTheEndOfTheKeysKeepsRecordAndKeys(t *testing.T) {
	for name, remove := range map[string]func(h *Handler, id, root string) bool{
		"janitor": func(h *Handler, id, root string) bool { return reapNow(h, id, "failed-too-long", root) != nil },
		"delete":  func(h *Handler, id, _ string) bool { return deleteAnswer(h, id).Code == http.StatusConflict },
	} {
		t.Run(name, func(t *testing.T) {
			h, dep, st, root, vault := sealedFailure(t, "0a1b2c3d4e5f6c02")
			provisioner.SetKeyVault(&removingVault{memVault: vault, during: func() {
				w := httptest.NewRecorder()
				if h.retryPhase0(w, dep, "tofu-apply"); w.Code != http.StatusOK {
					t.Errorf("the retry answered %d %s", w.Code, w.Body)
				}
			}})
			if !remove(h, dep.ID, root) {
				t.Error("the removal was not refused")
			}
			retriesEnded(t, h)
			rec, err := st.Load(dep.ID)
			if err != nil || !rec.KeysSealed || !holdsRecord(h, dep) || vault.entry(dep.ID) == "" {
				t.Errorf("record %v, mark %v, held %v, entry %v; want all", err, rec.KeysSealed, holdsRecord(h, dep), vault.entry(dep.ID) != "")
			}
		})
	}
}

// A retry of a removed deployment writes neither its record nor its keys, and
// the wipe that a restart interrupted does not go on for it.
func TestNothingOfARemovedDeploymentComesBack(t *testing.T) {
	h, dep, st, _, vault := sealedFailure(t, "0a1b2c3d4e5f6c03")
	if w := deleteAnswer(h, dep.ID); w.Code != http.StatusOK {
		t.Fatalf("the removal answered %d %s", w.Code, w.Body)
	}
	w := httptest.NewRecorder()
	if h.retryPhase0(w, dep, "tofu-apply"); w.Code != http.StatusConflict {
		t.Errorf("the retry answered %d %s, want 409", w.Code, w.Body)
	}
	retriesEnded(t, h)
	if keepKeys(h, dep, dep.Request, true) == nil {
		t.Error("keys were sealed for a removed deployment")
	}
	dep.mu.Lock()
	dep.Status = "wiping"
	events := dep.eventsCh
	dep.mu.Unlock()
	goOnWithKeptKeys(h, dep, "")
	dep.mu.Lock()
	wiping := dep.eventsCh != events // a wipe that goes on opens a channel of its own
	dep.mu.Unlock()
	if _, err := st.Load(dep.ID); err == nil || wiping || vault.entry(dep.ID) != "" {
		t.Errorf("record on disk %v, wipe went on %v, entry %v; want none", err == nil, wiping, vault.entry(dep.ID) != "")
	}
}

// Every field of a request is in the record or in the sealed entry: a new
// field that the record leaves out has to be kept too, or be named here.
func TestKeptKeys_NoFieldOfARequestIsLostByARestart(t *testing.T) {
	useVault(t, newMemVault())
	var req provisioner.Request
	fields := reflect.ValueOf(&req).Elem()
	for i := range fields.NumField() {
		f := fields.Field(i)
		if !f.CanSet() {
			continue // unexported: no caller gives it
		}
		switch f.Kind() {
		case reflect.String:
			f.SetString("value-of-" + fields.Type().Field(i).Name)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int:
			f.SetInt(7)
		case reflect.Map:
			f.Set(reflect.MakeMap(f.Type()))
		}
	}
	req.Credentials = map[string]string{"token": "a-secret"}
	req.CredentialsByProvider = map[string]map[string]string{s5B: {"token": "b-secret"}}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{log: silentLogger(), store: st}
	dep := &Deployment{ID: "dep-fields", Status: "provisioning", Request: req}
	h.deployments.Store(dep.ID, dep)
	if err := keepKeys(h, dep, req, true); err != nil {
		t.Fatal(err)
	}
	rec, err := st.Load("dep-fields")
	if err != nil {
		t.Fatal(err)
	}
	after := &Deployment{ID: rec.ID, Status: rec.Status, Request: rec.Request.ToProvisionerRequest()}
	after.keys.SetMark(rec.KeysSealed)
	if err := after.keys.Open(keyOwner(h, after)); err != nil {
		t.Fatal(err)
	}
	got := reflect.ValueOf(after.Request)
	for i := range fields.NumField() {
		name := fields.Type().Field(i).Name
		// DeploymentID is the id of the record itself; ModelUpstreamKey is issued
		// by the run, which reads it again from its work folder.
		if name == "DeploymentID" || name == "ModelUpstreamKey" || !fields.Field(i).CanSet() {
			continue
		}
		if f := fields.Field(i); f.Kind() != reflect.Map || f.Len() > 0 {
			if !reflect.DeepEqual(f.Interface(), got.Field(i).Interface()) {
				t.Errorf("%s: %v came back as %v", name, f.Interface(), got.Field(i).Interface())
			}
		}
	}
}
