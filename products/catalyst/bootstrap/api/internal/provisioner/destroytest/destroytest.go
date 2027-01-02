// Package destroytest proves for an adapter that the request its wipe makes
// can destroy what this engine installed: with the real OpenTofu and the
// variables that the pack's module declares, their rules included. Only test
// files import it.
package destroytest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/tofutest"
)

// The pair of the object storage of the installations of these tests.
const (
	StorageID     = "TESTACCESSKEY1234567"
	StorageSecret = "TESTSECRETKEYTESTSECRETKEYTESTSECRETKEYT" //nolint:gosec // made up
)

const stateFile = "terraform.tfstate"

// vault is the secret store of these tests.
type vault struct {
	entries sync.Map
	silent  atomic.Bool
}

var errSilent = errors.New("the secret store does not answer")

func (v *vault) Seal(_ context.Context, id string, sealed []byte) error {
	v.entries.Store(id, sealed)
	return nil
}

func (v *vault) Open(_ context.Context, id string) ([]byte, error) {
	if v.silent.Load() {
		return nil, errSilent
	}
	raw, held := v.entries.Load(id)
	if !held {
		return nil, provisioner.ErrNoKeptKeys
	}
	return raw.([]byte), nil
}

func (v *vault) Remove(_ context.Context, id string) error {
	v.entries.Delete(id)
	return nil
}

var declared = regexp.MustCompile(`(?m)^variable "([a-z0-9_]+)"`)

// Installed makes the work folder of an installation of create, which names
// the provider, the ids, the credentials and the regions: the variables file
// as the engine writes it and a state with one resource that holds every key.
// The module has the pack's own variables.tf and reaches no cloud. After it the
// adapter's wipe runs the engine on that folder: the returned function calls it
// twice. While the secret store does not answer, no destroy may run, and the
// wipe must say so. When it answers, the destroy must get each key that the
// create got and empty the state.
func Installed(t *testing.T, create provisioner.Request) (check func(wipe func() (*providers.WipeResult, error))) {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	packs := filepath.Join(filepath.Dir(here), "..", "..", "..", "..", "..", "..", "..", "infra", "providers")
	root := t.TempDir()
	seen := filepath.Join(root, "destroy.env")
	tofutest.OnPath(t, tofutest.Find(t), `[ "$1" = destroy ] && env | grep '^TF_VAR_' > '`+seen+`'`)

	providersDir, own := provisioner.ProvidersDir, provisioner.OwnVariables
	provisioner.ProvidersDir = packs
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) { return upstream.Variables{}, false, nil }
	t.Cleanup(func() { provisioner.ProvidersDir, provisioner.OwnVariables = providersDir, own })
	store := &vault{}
	provisioner.SetKeyVault(store)

	create.OrgName, create.OrgEmail = "Example", "owner@example.com"
	create.SSHPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA owner@example.com"
	create.GHCRPullToken, create.HarborRobotToken = "test-pull-token", "test-robot-token"
	create.KubeconfigBearerToken = strings.Repeat("0123456789abcdef", 4)
	create.ObjectStorageAccessKey, create.ObjectStorageSecretKey = StorageID, StorageSecret
	create.ObjectStorageBucket = "catalyst-example-bucket"
	create.AdminCIDRs = []string{"192.0.2.0/28"}
	create.NodeContentVersion, create.NodeContentDigest = "1.0.0", "sha256:"+strings.Repeat("0", 64)
	t.Setenv("CATALYST_API_PUBLIC_URL", "https://console.parent.example/sovereign")
	t.Setenv("CATALYST_EGRESS_CIDRS", "198.51.100.10/32")

	variables, err := os.ReadFile(filepath.Clean(filepath.Join(packs, create.Provider, "variables.tf")))
	must(t, err)
	module, dir := filepath.Join(root, "modules", create.Provider), filepath.Join(root, "work", create.DeploymentID)
	must(t, os.MkdirAll(module, 0o700))
	must(t, os.MkdirAll(dir, 0o700))
	t.Setenv("CATALYST_TOFU_MODULE_PATH", module)
	t.Setenv("CATALYST_TOFU_WORKDIR", filepath.Dir(dir))

	must(t, provisioner.WriteTfvars(context.Background(), dir, create))
	given, err := provisioner.WorkdirEnv(create, dir)
	must(t, err)
	var keys []string // TF_VAR_<name>=<value> of what the module declares
	var refs []string
	for _, m := range declared.FindAllStringSubmatch(string(variables), -1) {
		for _, kv := range given {
			if strings.HasPrefix(kv, "TF_VAR_"+m[1]+"=") {
				keys, refs = append(keys, kv), append(refs, "var."+m[1])
			}
		}
	}
	made := "resource \"terraform_data\" \"made\" {\n  triggers_replace = [" + strings.Join(refs, ", ") + "]\n}\n"
	for name, text := range map[string]string{"variables.tf": string(variables), "main.tf": made} {
		must(t, os.WriteFile(filepath.Join(module, name), []byte(text), 0o600))
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
	for _, args := range [][]string{{"init", "-input=false", "-no-color"}, {"apply", "-input=false", "-no-color", "-auto-approve"}} {
		cmd := exec.Command("tofu", args...) //nolint:gosec // fixed arguments
		cmd.Dir, cmd.Env = dir, append(os.Environ(), given...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("the installation: tofu %s: %v\n%s", args[0], err, out)
		}
	}
	if n := resources(t, dir); n != 1 {
		t.Fatalf("the installation made %d resources, want 1", n)
	}
	return func(wipe func() (*providers.WipeResult, error)) {
		t.Helper()
		store.silent.Store(true)
		res, err := wipe()
		must(t, err)
		if res.TofuDestroyed || !strings.Contains(strings.Join(res.Errors, "; "), "tofu destroy: ") ||
			!strings.Contains(strings.Join(res.Errors, "; "), errSilent.Error()) {
			t.Errorf("a wipe while the secret store is silent reports destroyed=%t, %q", res.TofuDestroyed, res.Errors)
		}
		if n := resources(t, dir); n != 1 {
			t.Errorf("%d resources stand in the state after a wipe while the secret store is silent, want 1", n)
		}
		store.silent.Store(false)
		res, err = wipe()
		must(t, err)
		if !res.TofuDestroyed {
			t.Errorf("the destroy did not end well: %q", res.Errors)
		}
		raw, err := os.ReadFile(filepath.Clean(seen))
		if err != nil {
			t.Fatalf("no destroy ran: %v", err)
		}
		got := strings.Split(string(raw), "\n")
		for _, kv := range keys {
			if !slices.Contains(got, kv) {
				name, _, _ := strings.Cut(kv, "=")
				t.Errorf("the destroy does not get %s as the create did", name)
			}
		}
		if n := resources(t, dir); n != 0 {
			t.Errorf("%d resources stand in the state after the destroy", n)
		}
	}
}

func resources(t *testing.T, dir string) int {
	t.Helper()
	raw, err := provisioner.ReadWorkFile(filepath.Join(dir, stateFile))
	must(t, err)
	var state struct {
		Resources []any `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(fmt.Errorf("the state: %w", err))
	}
	return len(state.Resources)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
