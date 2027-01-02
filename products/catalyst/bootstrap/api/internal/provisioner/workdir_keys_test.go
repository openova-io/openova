package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/tofutest"
)

// engineModule writes what it is given into the state, as a cloud's module
// does, and reaches no cloud. Its second resource is made anew for another
// secret of the store; that fails while MADE is not set.
const engineModule = `variable "cred_access_key" {
  type      = string
  sensitive = true
}
variable "cred_secret_key" {
  type      = string
  sensitive = true
}
variable "object_storage_access_key" {
  type      = string
  sensitive = true
}
variable "object_storage_secret_key" {
  type      = string
  sensitive = true
}
resource "terraform_data" "first" {
  triggers_replace = [var.cred_access_key, var.cred_secret_key, var.object_storage_access_key, var.object_storage_secret_key]
}
resource "terraform_data" "second" {
  depends_on       = [terraform_data.first]
  triggers_replace = [var.object_storage_secret_key]
  provisioner "local-exec" {
    command = "test -n \"$MADE\""
  }
}
`

var engineKeys = []string{"id-of-the-clouds-key", "secret-of-the-clouds-key", "id-of-the-stores-key", "secret-of-the-stores-key"}

// realEngine puts OpenTofu on the PATH and engineModule into the local pack. It
// returns the vault and a request with engineKeys. The command that BREAK names
// fails before OpenTofu is asked.
func realEngine(t *testing.T) (*memoryVault, Request) {
	t.Helper()
	tofu := tofutest.Find(t)
	fakeTofuEnv(t) // the double of the adapter and the profile with a key pair
	tofutest.OnPath(t, tofu, `[ "$1" = "$BREAK" ] && exit 1`)
	local := filepath.Join(ProvidersDir, "local")
	entries, err := os.ReadDir(local)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "profile.yaml" {
			err = errors.Join(err, os.Remove(filepath.Join(local, e.Name())))
		}
	}
	if err = errors.Join(err, os.WriteFile(filepath.Join(local, "main.tf"), []byte(engineModule), 0o600)); err != nil {
		t.Fatal(err)
	}
	return withVault(t), engineRequest()
}

func withVault(t *testing.T) *memoryVault {
	t.Helper()
	v := newMemoryVault()
	SetKeyVault(v)
	t.Cleanup(func() { SetKeyVault(newMemoryVault()) })
	return v
}

func engineRequest() Request {
	req := mintedRequest()
	req.CloudCredentialMode = ""
	req.Credentials["access_key"], req.Credentials["secret_key"] = engineKeys[0], engineKeys[1]
	req.ObjectStorageAccessKey, req.ObjectStorageSecretKey = engineKeys[2], engineKeys[3]
	return req
}

// files reads every file below root; holding returns those that hold a value.
func files(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(filepath.Clean(path))
		out[strings.TrimPrefix(path, root+"/")] = raw
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func holding(read map[string][]byte, values []string) (out []string) {
	for name, raw := range read {
		for _, v := range values {
			if bytes.Contains(raw, []byte(v)) {
				out = append(out, name+" holds "+v)
			}
		}
	}
	slices.Sort(out)
	return out
}

// runEngine runs Provision, or Destroy, in root and returns the error and the
// text of the events.
func runEngine(t *testing.T, root string, req Request, destroy bool) (string, error) {
	t.Helper()
	p, events := &Provisioner{WorkDir: root, ModulePath: filepath.Join(ProvidersDir, "hetzner")}, make(chan Event, 4096)
	var err error
	if destroy {
		err = p.Destroy(context.Background(), req, events)
	} else {
		_, err = p.Provision(context.Background(), req, events)
	}
	close(events)
	var text strings.Builder
	for ev := range events {
		text.WriteString(ev.Message + "\n")
	}
	return text.String(), err
}

// TestNoFileHoldsAKey_RealEngine reads every file below the work root after an
// installation that failed, its second try, one more run and the wipe: no file
// holds a key, no saved plan is left, and the state is encrypted with the key
// of the store, which opens it.
func TestNoFileHoldsAKey_RealEngine(t *testing.T) {
	vault, req := realEngine(t)
	root := t.TempDir()
	state := filepath.Join(root, req.DeploymentID, stateFile)
	seals := 0
	for _, step := range []struct {
		name, made      string
		fails, destroys bool
	}{{"an installation that fails", "", true, false}, {"the second try", "yes", false, false}, {"one more run", "yes", false, false}, {"the wipe", "yes", false, true}} {
		t.Setenv("MADE", step.made)
		text, err := runEngine(t, root, req, step.destroys)
		if (err != nil) != step.fails {
			t.Fatalf("%s: %v\n%s", step.name, err, text)
		}
		read := files(t, root)
		if got := holding(read, engineKeys); len(got) > 0 {
			t.Errorf("after %s: %q", step.name, got)
		}
		if got := holding(map[string][]byte{"the events": []byte(text)}, engineKeys); len(got) > 0 {
			t.Errorf("after %s: %q", step.name, got)
		}
		for name := range read {
			if filepath.Base(name) == planFile {
				t.Errorf("after %s the saved plan %s is left", step.name, name)
			}
		}
		raw := read[filepath.Join(req.DeploymentID, stateFile)]
		opened, err := ReadWorkFile(state)
		if err != nil || !isSealedState(raw) {
			t.Fatalf("after %s: the state is encrypted %t, opened: %v", step.name, isSealedState(raw), err)
		}
		if held := bytes.Contains(opened, []byte(engineKeys[1])); held == step.destroys {
			t.Errorf("after %s: the opened state holds what was made: %t", step.name, held)
		}
		if seals == 0 {
			seals = vault.seals
		}
	}
	if got := vault.ids(); !slices.Equal(got, []string{req.DeploymentID + "-state"}) || seals != 1 || vault.seals != 1 {
		t.Errorf("the store holds %q after %d writes, want the one key of the state, written once", got, vault.seals)
	}
	if err := RemoveWorkdir(filepath.Dir(state)); err != nil || len(vault.ids()) != 0 {
		t.Errorf("after the folder was removed (%v) the store holds %q", err, vault.ids())
	}
}

// olderFolder makes the folder of an installation whose files hold engineKeys:
// the variables file and what a replacement of it left, a saved plan, and the
// state with its copies, in the folder and in a bootstrap unit, unencrypted. It
// returns the folder, its state, and the copies that no run writes again.
func olderFolder(t *testing.T, vault *memoryVault, root string, req Request) (dir string, state []byte, copies []string) {
	t.Helper()
	dir = filepath.Join(root, req.DeploymentID)
	t.Setenv("BREAK", "")
	t.Setenv("MADE", "yes")
	if text, err := runEngine(t, root, req, false); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if got := holding(files(t, root), engineKeys); len(got) > 0 {
		t.Errorf("after the installation: %q", got)
	}
	state, err := ReadWorkFile(filepath.Join(dir, stateFile))
	if err != nil {
		t.Fatal(err)
	}
	vars := readTfvars(t, dir)
	for i, v := range []string{"cred_access_key", "cred_secret_key", "object_storage_access_key", "object_storage_secret_key"} {
		vars[v] = engineKeys[i]
	}
	older, err := json.Marshal(vars)
	unit := filepath.Join(bootstrapUnitsDir, "seal")
	copies = []string{stateFile + ".1700000000.backup", "errored.tfstate", filepath.Join(unit, stateFile), filepath.Join(unit, stateFile+".backup")}
	err = errors.Join(err, vault.Remove(context.Background(), req.DeploymentID+"-state"), os.MkdirAll(filepath.Join(dir, unit), 0o700),
		os.WriteFile(filepath.Join(dir, tfvarsFile), older, 0o600), os.WriteFile(filepath.Join(dir, tfvarsFile+".next"), older, 0o600),
		os.WriteFile(filepath.Join(dir, planFile), []byte(engineKeys[0]), 0o600))
	for _, name := range append([]string{stateFile, stateFile + ".backup"}, copies...) {
		err = errors.Join(err, os.WriteFile(filepath.Join(dir, name), state, 0o600))
	}
	if err != nil {
		t.Fatal(err)
	}
	return dir, state, copies
}

// TestAnOlderFolderIsTakenOver_RealEngine: an installation whose files hold the
// keys goes on with its state, also when the wipe is given no key. After each
// kind of run no file of the folder holds a key, and no copy of the state is
// lost. A try that fails is followed by one that does not.
func TestAnOlderFolderIsTakenOver_RealEngine(t *testing.T) {
	vault, req := realEngine(t)
	for name, tc := range map[string]struct {
		broken                            string // the tofu command that does not run
		made                              string
		changes, fails, destroys, without bool
	}{
		"a run that changes nothing":     {made: "yes"},
		"a run with changes":             {made: "yes", changes: true},
		"a run whose apply fails":        {changes: true, fails: true},
		"a run that ends before tofu":    {broken: "init", made: "yes", fails: true},
		"a wipe":                         {made: "yes", destroys: true},
		"a wipe without the keys":        {made: "yes", destroys: true, without: true},
		"a wipe that fails":              {broken: "destroy", made: "yes", destroys: true, fails: true},
		"a wipe that ends before tofu":   {broken: "init", made: "yes", destroys: true, fails: true},
		"a failed wipe without the keys": {broken: "destroy", made: "yes", destroys: true, fails: true, without: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir, state, copies := olderFolder(t, vault, root, req)
			next, keys := engineRequest(), engineKeys
			if tc.changes {
				next.ObjectStorageSecretKey = "another-secret-of-the-store"
				keys = append(slices.Clone(engineKeys), next.ObjectStorageSecretKey)
			}
			if tc.without {
				delete(next.Credentials, "access_key")
				delete(next.Credentials, "secret_key")
				next.ObjectStorageAccessKey, next.ObjectStorageSecretKey = "", ""
			}
			t.Setenv("BREAK", tc.broken)
			t.Setenv("MADE", tc.made)
			step := func(step string, fails bool) {
				text, err := runEngine(t, root, next, tc.destroys)
				if (err != nil) != fails {
					t.Fatalf("%s: %v\n%s", step, err, text)
				}
				if got := holding(files(t, root), keys); len(got) > 0 {
					t.Errorf("after %s: %q", step, got)
				}
				for _, name := range copies {
					if opened, err := ReadWorkFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(opened, state) {
						t.Errorf("after %s: %s is not what it was (%v)", step, name, err)
					}
				}
			}
			step("the run", tc.fails)
			if tc.fails {
				t.Setenv("BREAK", "")
				t.Setenv("MADE", "yes")
				next = engineRequest()
				step("the next try", false)
			}
			after, err := ReadWorkFile(filepath.Join(dir, stateFile))
			if err != nil {
				t.Fatal(err)
			}
			var was, is struct {
				Lineage   string `json:"lineage"`
				Resources []any  `json:"resources"`
			}
			if json.Unmarshal(state, &was) != nil || json.Unmarshal(after, &is) != nil || was.Lineage == "" || was.Lineage != is.Lineage || (len(is.Resources) == 0) != tc.destroys {
				t.Errorf("the state went on as %s with %d resources, from %s", is.Lineage, len(is.Resources), was.Lineage)
			}
		})
	}
}

// TestALostKeyStartsNothing: an encrypted state whose key the store does not
// hold, and a store that is not there, end the run before any command; no file
// of the folder changes and no new key is made.
func TestALostKeyStartsNothing(t *testing.T) {
	tofu := fakeTofuEnv(t)
	vault, req := withVault(t), engineRequest()
	root := t.TempDir()
	dir := filepath.Join(root, req.DeploymentID)
	sealed := `{"meta":{},"encrypted_data":"eA==","encryption_version":"v0"}`
	vars := `{"cred_secret_key":"of-the-file"}`
	if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, stateFile), []byte(sealed), 0o600), os.WriteFile(filepath.Join(dir, tfvarsFile), []byte(vars), 0o600)); err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]KeyVault{"no key": vault, "no answer": refusingVault{}} {
		SetKeyVault(store)
		for _, destroy := range []bool{false, true} {
			_, err := runEngine(t, root, req, destroy)
			if err == nil || !strings.Contains(err.Error(), "the key of the state") && !strings.Contains(err.Error(), "the secret store holds no key for it") {
				t.Errorf("%s, destroy %t: %v", name, destroy, err)
			}
		}
	}
	ran, _ := filepath.Glob(filepath.Join(tofu, "env.*"))
	read := files(t, dir)
	if len(ran) > 0 || string(read[stateFile]) != sealed || string(read[tfvarsFile]) != vars || len(vault.ids()) != 0 {
		t.Errorf("it ran %q, the store holds %q, the variables are %s", ran, vault.ids(), read[tfvarsFile])
	}
}

type refusingVault struct{}

var errStoreDown = errors.New("the store does not answer")

func (refusingVault) Seal(context.Context, string, []byte) error   { return errStoreDown }
func (refusingVault) Open(context.Context, string) ([]byte, error) { return nil, errStoreDown }
func (refusingVault) Remove(context.Context, string) error         { return errStoreDown }

// TestTheKeyOfTheStateIsOne: runs of two groups and a unit at once get one key,
// and it goes with the last folder of the deployment, not before.
func TestTheKeyOfTheStateIsOne(t *testing.T) {
	vault, root := withVault(t), t.TempDir()
	first, second := filepath.Join(root, "0123abcd"), filepath.Join(root, "0123abcd~r1")
	unit := filepath.Join(first, bootstrapUnitsDir, "seal")
	if err := errors.Join(os.MkdirAll(unit, 0o700), os.Mkdir(second, 0o700)); err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	var keys sync.Map
	for _, dir := range []string{first, second, unit, first, second, unit} {
		wait.Go(func() {
			key, err := stateKey(dir)
			if err != nil {
				t.Error(err)
			}
			keys.Store(key, true)
		})
	}
	wait.Wait()
	count := 0
	keys.Range(func(k, _ any) bool { count++; return len(k.(string)) == 64 })
	if count != 1 || vault.seals != 1 {
		t.Errorf("%d keys, written %d times; want one", count, vault.seals)
	}
	if err := RemoveWorkdir(first); err != nil || len(vault.ids()) != 1 {
		t.Errorf("the key went with the first folder (%v)", err)
	}
	if err := RemoveWorkdir(second); err != nil || len(vault.ids()) != 0 {
		t.Errorf("the key stayed after the last folder (%v)", err)
	}
}

// TestTheKeysOfTheRequestWinOverTheFile: a wipe with a new key runs with it and
// not with the one of the variables file, which keeps neither.
func TestTheKeysOfTheRequestWinOverTheFile(t *testing.T) {
	fakeTofuEnv(t)
	withVault(t)
	req, dir := engineRequest(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, tfvarsFile), []byte(`{"cred_secret_key":"older","cred_access_key":"older-id","org_name":"kept"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(req.Credentials, "access_key")
	ctx, done, err := (&Provisioner{}).keyedRun(context.Background(), req, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	vars := keysOfRun(ctx).vars
	if vars["cred_secret_key"] != engineKeys[1] || vars["cred_access_key"] != "older-id" {
		t.Errorf("the run gets %q", vars)
	}
	if left := readTfvars(t, dir); len(left) != 1 || left["org_name"] != "kept" {
		t.Errorf("the variables file holds %v", left)
	}

	// what a replacement left goes also when the file itself holds no key
	left := filepath.Join(dir, tfvarsFile+".next")
	if err := os.WriteFile(left, []byte(`{"cred_secret_key":"older"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, again, err := (&Provisioner{}).keyedRun(context.Background(), req, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer again()
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is left (%v)", filepath.Base(left), err)
	}
}

// TestTheFolderTellsTwoKeysApart: the prints of a run answer for its key and for
// no other, and hold none.
func TestTheFolderTellsTwoKeysApart(t *testing.T) {
	fakeTofuEnv(t)
	profile := filepath.Join(ProvidersDir, "local", "profile.yaml")
	raw, err := os.ReadFile(filepath.Clean(profile))
	if err != nil {
		t.Fatal(err)
	}
	own := strings.Replace(string(raw), `keyIdField: "", keySecretField: ""`, "keyIdField: access_key, keySecretField: secret_key", 1)
	if err := os.WriteFile(profile, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, req := t.TempDir(), engineRequest()
	if err := writeAccessPrints(dir, req, map[string]string{"cred_access_key": engineKeys[0], "cred_secret_key": engineKeys[1]}); err != nil {
		t.Fatal(err)
	}
	if got := holding(files(t, dir), engineKeys); len(got) > 0 {
		t.Errorf("%q", got)
	}
	prints := WorkdirPrints(dir)
	if len(prints) != 2 || WorkdirOwnPrint(dir) == "" {
		t.Fatalf("the folder holds the prints %v, want one for each part of the key", prints)
	}
	made := providers.Made{Prints: prints}
	for field := range prints {
		same := providers.ProviderCreds{Raw: map[string]string{field: " " + req.Credentials[field] + "\n"}}
		other := providers.ProviderCreds{Raw: map[string]string{field: "another"}}
		if !made.Kept(field) || !made.SameAccess(same, field) || made.SameAccess(other, field) || made.SameAccess(providers.ProviderCreds{}, field) {
			t.Errorf("the print of %s does not tell its key", field)
		}
	}
}
