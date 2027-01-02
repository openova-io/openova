package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// testVaultEnv names the folder of the secret store of these tests: one file
// per entry, so that the command as a process of its own reads it too.
const testVaultEnv = "TFVARS_REGENERATE_TEST_VAULT"

type fileVault struct{}

func (fileVault) entry(id string) string { return filepath.Join(os.Getenv(testVaultEnv), id) }

func (v fileVault) Seal(_ context.Context, id string, sealed []byte) error {
	return os.WriteFile(v.entry(id), sealed, 0o600)
}

func (v fileVault) Open(_ context.Context, id string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Clean(v.entry(id)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, provisioner.ErrNoKeptKeys
	}
	return raw, err
}

func (v fileVault) Remove(_ context.Context, id string) error { return os.RemoveAll(v.entry(id)) }

func init() { provisioner.SetKeyVault(fileVault{}) }

// sealKeys keeps the keys of req as the engine does while req is installed.
func sealKeys(t *testing.T, req provisioner.Request) {
	t.Helper()
	t.Setenv(testVaultEnv, t.TempDir())
	raw, err := json.Marshal(map[string]any{
		"credentials": req.Credentials, "credentialsByProvider": req.CredentialsByProvider,
		"objectStorageAccessKey": req.ObjectStorageAccessKey, "objectStorageSecretKey": req.ObjectStorageSecretKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (fileVault{}).Seal(context.Background(), req.DeploymentID, raw); err != nil {
		t.Fatal(err)
	}
}

// became runs the command with -run and returns what it would have become.
func became(t *testing.T, args ...string) (code int, argv, env []string, dir, stderr string) {
	t.Helper()
	before := replace
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { replace = before })
	replace = func(_ string, a, e []string) error {
		argv, env = a, e
		dir, _ = os.Getwd()
		return errors.New("replaced")
	}
	var out, errs bytes.Buffer
	code = run(args, &out, &errs)
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	return code, argv, env, dir, errs.String()
}

// TestRunGivesTheKeysOfTheGroup: the command of a group gets the keys of that
// group's cloud and of no other, over a value of the same name that the process
// had, in the copy of its directory; the kept files are not written.
func TestRunGivesTheKeysOfTheGroup(t *testing.T) {
	recordPath, dirs := pair(t)
	copied := filepath.Join(t.TempDir(), filepath.Base(dirs[0]))
	for _, suffix := range []string{"", "~r1"} {
		if err := os.MkdirAll(copied+suffix, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	want := readFile(t, filepath.Join(dirs[0], tfvarsName))
	t.Setenv("TF_VAR_huawei_access_key", "of-the-process")
	for suffix, c := range map[string]struct{ has, lacks []string }{
		"-":   {[]string{"TF_VAR_huawei_access_key=test-huawei-access-key", "TF_VAR_huawei_secret_key=test-huawei-secret-key", "TF_VAR_object_storage_access_key=test-object-storage-access-key"}, []string{secondCloudKey, "of-the-process"}},
		"~r1": {[]string{"TF_VAR_aws_access_key=" + secondCloudKey}, []string{"test-huawei-secret-key"}},
	} {
		code, argv, env, dir, stderr := became(t, "-record", recordPath, "-dir", copied, "-kept", dirs[0], "-run", suffix, "--", "true", "plan", "-no-color")
		if code != 3 || !strings.Contains(stderr, "replaced") || !slices.Equal(argv, []string{"true", "plan", "-no-color"}) {
			t.Fatalf("group %s: exit code %d, arguments %q, stderr %s", suffix, code, argv, stderr)
		}
		if at, _ := filepath.EvalSymlinks(copied + strings.TrimPrefix(suffix, "-")); dir != at {
			t.Errorf("group %s: it ran in %s, want %s", suffix, dir, at)
		}
		for _, kv := range c.has {
			if !slices.Contains(env, kv) {
				t.Errorf("group %s: the command does not get %s", suffix, strings.SplitN(kv, "=", 2)[0])
			}
		}
		for _, value := range c.lacks {
			if strings.Contains(strings.Join(env, "\n"), value) {
				t.Errorf("group %s: the command gets %s", suffix, value)
			}
		}
	}
	if !bytes.Equal(readFile(t, filepath.Join(dirs[0], tfvarsName)), want) {
		t.Error("-run wrote the kept file")
	}
	for name, args := range map[string][]string{
		"no command": {"-record", recordPath, "-dir", copied, "-kept", dirs[0], "-run", "-"},
		"no -kept":   {"-record", recordPath, "-dir", copied, "-run", "-", "--", "true"},
		"no -run":    {"-record", recordPath, "-dir", copied, "-kept", dirs[0]},
	} {
		if code, argv, _, _, _ := became(t, args...); code != 2 || argv != nil {
			t.Errorf("%s: exit code %d, ran %q; want 2 and nothing run", name, code, argv)
		}
	}
	if code, argv, _, _, stderr := became(t, "-record", recordPath, "-dir", copied, "-kept", dirs[0], "-run", "~r7", "--", "true"); code != 3 || argv != nil || !strings.Contains(stderr, "no provider group") {
		t.Errorf("a group that is not there: exit code %d, ran %q, stderr %s", code, argv, stderr)
	}
}

// TestKeysOfTheKeptFile: keys of the kept file serve where the store has none.
// The file written again holds no key; the report names them without a value.
func TestKeysOfTheKeptFile(t *testing.T) {
	pinEnv(t)
	recordPath, work := deployment(t, request("huawei"))
	path := filepath.Join(work, tfvarsName)
	var doc map[string]any
	if err := json.Unmarshal(readFile(t, path), &doc); err != nil {
		t.Fatal(err)
	}
	older := map[string]string{"huawei_access_key": "test-huawei-access-key", "huawei_secret_key": "test-huawei-secret-key",
		"object_storage_access_key": "test-object-storage-access-key", "object_storage_secret_key": "test-object-storage-secret-key"}
	for name, value := range older {
		doc[name] = value
	}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(testVaultEnv, t.TempDir())
	_, _, env, _, stderr := became(t, "-record", recordPath, "-dir", work, "-kept", work, "-run", "-", "--", "true")
	for name, value := range older {
		if !slices.Contains(env, "TF_VAR_"+name+"="+value) {
			t.Errorf("the command does not get %s of the older file; stderr %s", name, stderr)
		}
	}
	var stdout, errs bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &errs); code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, errs.String())
	}
	if got, want := stdout.String(), "removed huawei_access_key\nremoved huawei_secret_key\nremoved object_storage_access_key\nremoved object_storage_secret_key\n"; got != want {
		t.Errorf("reported %q, want %q", got, want)
	}
	for name, value := range older {
		if bytes.Contains(readFile(t, path), []byte(value)) {
			t.Errorf("the file written again holds %s", name)
		}
	}
}

// TestAStoreThatDoesNotAnswerIsNamed: a key that is missing while the store
// cannot be read is reported with the store's own words.
func TestAStoreThatDoesNotAnswerIsNamed(t *testing.T) {
	pinEnv(t)
	recordPath, work := deployment(t, request("huawei"))
	broken := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(broken, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(testVaultEnv, broken)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", work}, &stdout, &stderr); code != 3 || !strings.Contains(stderr.String(), "not a directory") || !strings.Contains(stderr.String(), "access_key") {
		t.Errorf("exit code %d, stderr %s; want 3, the missing key and the store's words", code, stderr.String())
	}
}
