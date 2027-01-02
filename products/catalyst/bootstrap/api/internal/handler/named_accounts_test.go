// named_accounts_test.go — the parent holds several accounts of one cloud, and
// an installation uses the one that its creation named, for everything that the
// parent does for it later (CLD-603).
package handler

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const namedCloud = "s603fake"

// namedFake is a cloud of several accounts. An access opens the account whose
// name its key begins with. Each call is written down with the access it got.
type namedFake struct{ s5Fake }

func (p namedFake) TfVars(spec providers.ProvisionSpec, _ *cloudprofile.Profile) (map[string]any, error) {
	s5Record("variables", namedCloud, spec.DeploymentID, spec.Creds.Raw)
	return map[string]any{"access_key": spec.Creds.Get("access_key")}, nil
}

func (p namedFake) Preflight(_ context.Context, in providers.PreflightInput) (providers.PreflightResult, error) {
	s5Record("check", namedCloud, in.Spec.DeploymentID, in.Spec.Creds.Raw)
	return providers.PreflightResult{}, nil
}

func (p namedFake) HasLiveInfrastructure(_ context.Context, id, _ string, creds providers.ProviderCreds) (bool, error) {
	s5Record("alive", namedCloud, id, creds.Raw)
	return true, nil
}

func (p namedFake) SweepKinds() []string { return []string{"Named"} }

func (p namedFake) SweepOrphans(_ context.Context, in providers.SweepInput) (providers.SweepResult, error) {
	s5Record("sweep", namedCloud, "", in.Creds.Raw)
	for _, e := range in.Ended {
		s5Record("ended", namedCloud, e.ID, in.Creds.Raw)
	}
	return providers.SweepResult{}, nil
}

func (p namedFake) MatchAccount(_ context.Context, creds providers.ProviderCreds, made providers.Made) error {
	for _, r := range made.Resources {
		if opened, _, _ := strings.Cut(creds.Get("access_key"), "-"); r.Attribute("account") != opened {
			return &providers.FieldError{Field: "access_key", Message: "this key belongs to another account"}
		}
	}
	return nil
}

func init() { providers.RegisterProvider(namedCloud, namedFake{s5Fake{name: namedCloud}}) }

// namedTofu stands in for tofu: the apply leaves one resource in the account
// that the variables' key opens, and the run ends failed at its outputs.
const namedTofu = `#!/bin/sh
if [ "$1" = apply ]; then
  account=${TF_VAR_access_key%%-*}
  echo '{"version":4,"serial":1,"lineage":"x","resources":[{"mode":"managed","type":"machine","instances":[{"attributes":{"account":"'"$account"'"}}]}]}' > terraform.tfstate
fi
[ "$1" != output ]
`

// accountFiles are the files of the accounts, "" the one without a name; every
// value of an account begins with its name ("plain" without one) and ends in "-"+mark.
func accountFiles(mark string, accounts ...string) map[string]string {
	out := map[string]string{}
	for _, account := range accounts {
		owner := account
		if owner == "" {
			owner = "plain"
		}
		for _, key := range []string{"access_key", "object_storage_access_key", "object_storage_secret_key"} {
			out[provisioner.CredentialFileName(namedCloud, account, key)] = owner + "-" + strings.ReplaceAll(key, "_", "-") + "-VALUE-0123456789012345678901234567-" + mark
		}
	}
	return out
}

func namedInstall(t *testing.T) *twoCloudInstall {
	t.Helper()
	in := newTwoCloudInstall(t)
	packs := os.DirFS(filepath.Join(in.dir, "packs"))
	profile, err := fs.ReadFile(packs, s5A+"/profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(profile), "name: "+s5A+"\n", "name: "+namedCloud+"\n")
	text = strings.Replace(text, "    fields:\n", "    fields:\n      - {key: access_key, label: Access key, secret: true, required: true}\n", 1)
	dir := filepath.Join(in.dir, "packs", namedCloud)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{filepath.Join(dir, "profile.yaml"): text, filepath.Join(dir, "main.tf"): keptPack} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(in.dir, "bin", "tofu"), []byte(namedTofu), 0o700); err != nil { //nolint:gosec // the stand-in is a program
		t.Fatal(err)
	}
	twoCloudFiles(t, accountFiles("1", "", "first", "second"))
	return in
}

func namedCreate(name, account string) string {
	named := ""
	if account != "" {
		named = `"cloudAccounts":{"` + namedCloud + `":"` + account + `"},`
	}
	return `{` + named + `"orgName":"Acme","orgEmail":"ops@example.com","sovereignFQDN":"` + name + `.example.com","sovereignDomainMode":"byo",
 "sovereignSubdomain":"` + name + `","sshPublicKey":"ssh-ed25519 AAAA test","bcpTopology":"single-region","provider":"` + namedCloud + `",
 "objectStorageRegion":"local-1","objectStorageBucket":"` + name + `-example-com",
 "regions":[{"provider":"` + namedCloud + `","cloudRegion":"local-1","controlPlaneSize":"medium","workerSize":"small","workerCount":1}]}`
}

// ofAccount fails unless every call of op for id got every value of account,
// and returns how many there were.
func ofAccount(t *testing.T, op, id, account string) int {
	t.Helper()
	n := 0
	for _, c := range s5Calls(op) {
		if c.Provider != namedCloud || c.DepID != id {
			continue
		}
		n++
		for _, key := range []string{"access_key", "object_storage_access_key", "object_storage_secret_key"} {
			if v := c.Creds[key]; (v != "" || key == "access_key") && !strings.HasPrefix(v, account+"-") {
				t.Errorf("%s of the installation in the account %q ran with %s=%q", op, account, key, v)
			}
		}
	}
	return n
}

func failedRun(t *testing.T, dep *Deployment, text string) {
	t.Helper()
	inAMinute(t, text, func() bool { status, _ := stateOf(dep); return status == "failed" })
}

// TestNamedAccounts_EachInstallationUsesItsOwn holds three accounts of one
// cloud beside each other, two with a name, and runs the creation, the check
// before it, the retry, the cleaner and the wipe for an installation in each, the
// later ones in a program that started again. Each call gets the access of the
// installation's account; no record, log and answer holds a value of any.
func TestNamedAccounts_EachInstallationUsesItsOwn(t *testing.T) {
	in := namedInstall(t)
	logs := &lockedBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := in.program(t, log)
	var answers strings.Builder
	accounts := map[string]string{"plain": "", "first": "first", "second": "second"}
	ids := map[string]string{}
	for account, name := range accounts {
		w := create(h, namedCreate("t-"+account, name))
		answers.WriteString(w.Body.String())
		var got struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusCreated || err != nil {
			t.Fatalf("the create in %q answered %d: %s", account, w.Code, w.Body)
		}
		ids[account] = got.ID
	}
	for account, id := range ids {
		waitForGoroutine(t, h, id)
		failedRun(t, loaded(t, h, id), "the first run ended")
		for _, op := range []string{"variables", "check"} {
			if n := ofAccount(t, op, id, account); n == 0 || op == "check" && n != 1 {
				_, text := stateOf(loaded(t, h, id))
				t.Errorf("creation in %q: %d calls %q (%s)", account, n, op, text)
			}
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// The program starts again: what it knows is what the record says.
	s5Reset()
	h = in.program(t, log)
	router := admissionRouter(h)
	for account, id := range ids {
		if got := loaded(t, h, id).Request.CloudAccount(namedCloud); got != accounts[account] {
			t.Fatalf("the record names the account %q, want %q", got, accounts[account])
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, sessionRequest(http.MethodPost, "/d/"+id+"/phases/tofu-apply/retry", "{}", admissionAdmin, "admin"))
		answers.WriteString(w.Body.String())
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			t.Fatalf("the retry in %q answered %d: %s", account, w.Code, w.Body)
		}
	}
	retriesEnded(t, h)
	for account, id := range ids {
		failedRun(t, loaded(t, h, id), "the retry ended")
		if v, c := ofAccount(t, "variables", id, account), ofAccount(t, "check", id, account); v == 0 || c != 1 {
			t.Errorf("retry in %q: %d calls for the variables and %d checks", account, v, c)
		}
	}

	// The cleaner: the probe of a failed installation, and its pass over the cloud.
	s5Reset()
	h = in.program(t, log)
	for account, id := range ids {
		if alive, err := h.failedDeploymentInfraAlive(context.Background(), loaded(t, h, id), in.work); err != nil || !alive || ofAccount(t, "alive", id, account) != 1 {
			t.Errorf("the probe in %q: %v, %v", account, alive, err)
		}
	}
	h.cleanCloudOrphans(in.work)
	swept := map[string]int{}
	for _, c := range s5Calls("sweep") {
		opened, _, _ := strings.Cut(c.Creds["access_key"], "-")
		swept[opened]++
	}
	if len(swept) != 3 || swept["plain"] != 1 || swept["first"] != 1 || swept["second"] != 1 {
		t.Errorf("the cleaner looked into %v, want each account once", swept)
	}

	// The wipes, all at the same time and after the keys of every account were replaced.
	s5Reset()
	twoCloudFiles(t, accountFiles("2", "", "first", "second"))
	h = in.program(t, log)
	for account, id := range ids {
		w := callWipeDeployment(h, id, "", `{}`)
		answers.WriteString(w.Body.String())
		if w.Code != http.StatusAccepted {
			t.Fatalf("the wipe in %q answered %d: %s", account, w.Code, w.Body)
		}
	}
	for account, id := range ids {
		dep := loaded(t, h, id)
		waitForWipeDone(t, dep, 60*time.Second)
		if status, text := stateOf(dep); status != "wiped" || ofAccount(t, "wipe", id, account) != 1 {
			t.Errorf("the wipe in %q ended %q (%s)", account, status, text)
		}
	}
	for _, c := range s5Calls("wipe") {
		if c.DepID != ids["plain"] && !strings.HasSuffix(c.Creds["access_key"], "-2") {
			t.Errorf("a wipe ran with a replaced key: %q", c.Creds["access_key"])
		}
	}

	// What an ended installation left is looked for in its own account only.
	h.cleanCloudOrphans(in.work)
	for account, id := range ids {
		if ofAccount(t, "ended", id, account) != 1 {
			t.Errorf("the ended installation in %q was not looked for once", account)
		}
	}

	noAccountValue(t, "a log", logs.String())
	noAccountValue(t, "an answer", answers.String())
	records := os.DirFS(in.storeDir)
	err := fs.WalkDir(records, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(records, name)
		noAccountValue(t, "the record "+name, string(raw))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func noAccountValue(t *testing.T, where, text string) {
	t.Helper()
	if text == "" {
		t.Errorf("%s: nothing was searched", where)
	}
	if k := strings.Index(text, "-VALUE-"); k >= 0 {
		t.Errorf("%s holds the value of an account: %s", where, text[max(0, k-80):min(len(text), k+60)])
	}
}

// What a creation may not say is refused before anything is made: no record, no
// call, no work folder.
func TestNamedAccounts_ARefusedCreationMakesNothing(t *testing.T) {
	in := namedInstall(t)
	named := namedCreate("t-refused", "first")
	with := func(field string) string { return strings.Replace(named, `{`, `{`+field+`,`, 1) }
	for _, c := range []struct {
		name, body, tier, says string
		code                   int
	}{
		{"an unknown name", namedCreate("t-refused", "third"), "admin", `no account \"third\"`, http.StatusBadRequest},
		{"no name at all", strings.Replace(named, `"first"`, `""`, 1), "admin", "is not the name of an account", http.StatusBadRequest},
		{"a path for a name", strings.Replace(named, `"first"`, `"../first"`, 1), "admin", "is not the name of an account", http.StatusBadRequest},
		{"a cloud that no region uses", strings.Replace(named, `{"`+namedCloud+`":"first"}`, `{"`+s5A+`":"first"}`, 1), "admin", "no region uses provider", http.StatusBadRequest},
		{"a name beside a credential", with(`"credentials":{"token":"second-VALUE"}`), "admin", "not both", http.StatusBadRequest},
		{"a name beside a storage key", with(`"objectStorageAccessKey":"second-VALUE"`), "admin", "not both", http.StatusBadRequest},
		{"somebody below sovereign-admin", named, "viewer", "only a sovereign-admin may name an account", http.StatusForbidden},
		{"the same with a name that is unknown", namedCreate("t-refused", "third"), "viewer", "only a sovereign-admin may name an account", http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			s5Reset()
			h := in.program(t, silentLogger())
			t.Setenv("SOVEREIGN_FQDN", "")
			w := httptest.NewRecorder()
			h.CreateDeployment(w, sessionRequest(http.MethodPost, "/api/v1/deployments", c.body, "ops@example.com", c.tier))
			if w.Code != c.code || !strings.Contains(w.Body.String(), c.says) {
				t.Errorf("answered %d %s; want %d that says %q", w.Code, w.Body, c.code, c.says)
			}
			noAccountValue(t, "the answer", strings.ReplaceAll(w.Body.String(), "second-VALUE-", ""))
			if dep := created(h); dep != nil {
				waitForGoroutine(t, h, dep.ID)
				t.Error("a refused creation left a record")
			}
			if n := len(s5Calls("variables")) + len(s5Calls("check")); n != 0 {
				t.Errorf("a refused creation asked the cloud %d times", n)
			}
			if left, _ := fs.Glob(os.DirFS(in.work), "*"); len(left) != 0 {
				t.Errorf("a refused creation left %v", left)
			}
		})
	}
}

// What changes at the parent while an installation stands never lets another
// account's key act for it.
func TestNamedAccounts_TheWipeNeverTakesAnotherAccount(t *testing.T) {
	another := accountFiles("1", "", "first", "second")
	for _, key := range []string{"access_key", "object_storage_access_key", "object_storage_secret_key"} {
		another[provisioner.CredentialFileName(namedCloud, "first", key)] = another[provisioner.CredentialFileName(namedCloud, "second", key)]
	}
	for _, c := range []struct {
		name, body, says string
		files            map[string]string
		variables        bool // the variables file is there and names the key
		wiped            bool
	}{
		{"the account is gone, and the variables file too", `{}`, "cloud-credential." + namedCloud + ".first.access_key", accountFiles("1", "", "second"), false, false},
		{"the account is gone, the variables file names its key", `{}`, "", accountFiles("1", "", "second"), true, true},
		{"the name now holds another account", `{}`, "another account", another, true, false},
		{"the request brings another account's key", `{"credentials":{"access_key":"second-VALUE"}}`, `account \"first\"`, accountFiles("1", "", "first", "second"), true, false},
		{"the account is gone and the request brings another's key", `{"credentials":{"access_key":"second-VALUE"}}`, "another account", accountFiles("1", "", "second"), true, false},
		{"the account is gone and the request brings its key", `{"credentials":{"access_key":"first-VALUE"}}`, "", accountFiles("1", "", "second"), false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := namedInstall(t)
			h := in.program(t, silentLogger())
			if w := create(h, namedCreate("t-wrong", "first")); w.Code != http.StatusCreated {
				t.Fatalf("the create answered %d: %s", w.Code, w.Body)
			}
			id := created(h).ID
			waitForGoroutine(t, h, id)
			failedRun(t, loaded(t, h, id), "the first run ended")
			twoCloudFiles(t, c.files)
			file := filepath.Join(in.work, id, "tofu.auto.tfvars.json")
			raw, err := fs.ReadFile(os.DirFS(in.work), id+"/tofu.auto.tfvars.json")
			if err != nil || strings.Contains(string(raw), "-VALUE-") {
				t.Fatalf("the variables file of the creation: %v: %s", err, raw)
			}
			if c.variables {
				key := accountFiles("1", "first")[provisioner.CredentialFileName(namedCloud, "first", "access_key")]
				err = os.WriteFile(file, []byte(strings.Replace(string(raw), "{", `{"access_key": "`+key+`",`, 1)), 0o600) //nolint:gosec // a file of the test's own folder
			} else {
				err = os.Remove(file)
			}
			if err != nil {
				t.Fatal(err)
			}
			useVault(t, newMemVault()) // the sealed keys are gone as well
			s5Reset()
			h = in.program(t, silentLogger())
			dep := loaded(t, h, id)
			w := callWipeDeployment(h, id, "", c.body)
			if c.wiped {
				if w.Code != http.StatusAccepted {
					t.Fatalf("the wipe answered %d: %s", w.Code, w.Body)
				}
				waitForWipeDone(t, dep, 60*time.Second)
				if status, text := stateOf(dep); status != "wiped" || ofAccount(t, "wipe", id, "first") != 1 {
					t.Errorf("the wipe ended %q (%s)", status, text)
				}
				return
			}
			if w.Code == http.StatusAccepted {
				waitForWipeDone(t, dep, 60*time.Second)
			}
			if len(s5Calls("wipe")) != 0 || w.Code == http.StatusAccepted || !strings.Contains(w.Body.String(), c.says) {
				t.Errorf("answered %d %s after %d destroys; want a refusal that says %q", w.Code, w.Body, len(s5Calls("wipe")), c.says)
			}
			if !recordStands(t, in.storeDir, id) {
				t.Error("the record is closed")
			}
			// The retry and the cleaner take no other account either.
			if !c.variables {
				r := httptest.NewRecorder()
				admissionRouter(h).ServeHTTP(r, sessionRequest(http.MethodPost, "/d/"+id+"/phases/tofu-apply/retry", "{}", admissionAdmin, "admin"))
				retriesEnded(t, h)
				_, _ = h.failedDeploymentInfraAlive(context.Background(), dep, in.work)
				if n := len(s5Calls("variables")) + len(s5Calls("check")); n != 0 || r.Code != http.StatusBadRequest {
					t.Errorf("%d calls without the account (%d %s)", n, r.Code, r.Body)
				}
				for _, c := range s5Calls("alive") { // without an access the cloud answers nothing, and the record stays
					if c.Creds["access_key"] != "" {
						t.Errorf("the cleaner asked with %q", c.Creds["access_key"])
					}
				}
			}
		})
	}
}

// A wipe that a restart broke off goes on with the account that the record
// names, or, when the parent held it no longer, with the access of that account
// that the request brought.
func TestNamedAccounts_AResumedWipeUsesTheSame(t *testing.T) {
	for _, c := range []struct {
		name, body string
		files      map[string]string
	}{
		{"the parent's account", `{}`, accountFiles("1", "", "first", "second")},
		{"the access of the request", `{"credentials":{"access_key":"second-brought-VALUE"}}`, accountFiles("1", "", "first")},
	} {
		t.Run(c.name, func(t *testing.T) { resumedInSecond(t, c.body, c.files) })
	}
}

func resumedInSecond(t *testing.T, body string, files map[string]string) {
	in := namedInstall(t)
	vault, left := useVault(t, newMemVault()), newMemVault()
	h := in.program(t, silentLogger())
	if w := create(h, namedCreate("t-resumed", "second")); w.Code != http.StatusCreated {
		t.Fatalf("the create answered %d: %s", w.Code, w.Body)
	}
	dep := created(h)
	waitForGoroutine(t, h, dep.ID)
	failedRun(t, dep, "the first run ended")
	twoCloudFiles(t, files)
	storeDir, work := filepath.Join(in.dir, "store-2"), filepath.Join(in.dir, "work-2")
	s5Reset()
	copied := make(chan error, 2)
	s5During(namedCloud, func() {
		left = vault.clone()
		copied <- os.CopyFS(storeDir, os.DirFS(in.storeDir))
		copied <- os.CopyFS(work, os.DirFS(in.work))
	})
	if w := callWipeDeployment(h, dep.ID, "", body); w.Code != http.StatusAccepted {
		t.Fatalf("the wipe answered %d: %s", w.Code, w.Body)
	}
	waitForWipeDone(t, dep, 60*time.Second)
	for range 2 {
		if err := <-copied; err != nil {
			t.Fatal(err)
		}
	}
	s5Reset()
	useVault(t, left)
	again, resumed, _ := restarted(t, storeDir, dep.ID)
	t.Setenv("CATALYST_TOFU_WORKDIR", work)
	StartRestored(again)
	waitForWipeDone(t, resumed, 60*time.Second)
	if status, text := stateOf(resumed); status != "wiped" || ofAccount(t, "wipe", dep.ID, "second") != 1 {
		t.Errorf("the wipe that went on ended %q (%s)", status, text)
	}
}
