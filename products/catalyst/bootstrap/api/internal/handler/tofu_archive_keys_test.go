// tofu_archive_keys_test.go: what the Sovereign gets of its work folder
// (ADR-0080): no key of a cloud, and everything else it reads from there.
package handler

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// sealedState encrypts state the way OpenTofu does for TF_ENCRYPTION with a
// pbkdf2 key provider and aes_gcm. The salt and the nonce are fixed: a test.
func sealedState(t *testing.T, state, key string) []byte {
	t.Helper()
	salt := bytes.Repeat([]byte{7}, 32)
	derived, err := pbkdf2.Key(sha512.New, key, salt, 200000, 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := bytes.Repeat([]byte{9}, gcm.NonceSize())
	meta, _ := json.Marshal(map[string]any{"salt": salt, "iterations": 200000, "hash_function": "sha512", "key_length": 32})
	out, _ := json.Marshal(map[string]any{
		"serial": 1, "lineage": "l", "encryption_version": "v0",
		"meta":           map[string]any{"key_provider.pbkdf2.k": meta},
		"encrypted_data": gcm.Seal(nonce, nonce, []byte(state), nil),
	})
	return out
}

// TestTheArchivesVariablesFileHoldsNoCloudKeyAndAllElse reads the archive of a
// folder of each of two clouds. The variables are the golden files of the
// engine, which are what it writes (TestTfvarsGolden). The state in the archive
// is the opened one: the Sovereign needs it, and it can repeat what the run was
// given.
func TestTheArchivesVariablesFileHoldsNoCloudKeyAndAllElse(t *testing.T) {
	for cloud, want := range map[string]map[string]any{
		"hetzner": {"hcloud_project_id": "test-hetzner-project", "object_storage_region": "fsn1", "object_storage_bucket_name": "golden-hz-bucket"},
		"huawei": {"object_storage_region": "region-1", "object_storage_bucket_name": "golden-hw-bucket", "huawei_project_id": "test-huawei-project",
			"cloud_api_domain": "golden-cloud.example.test", "cloud_api_insecure_tls": "true"},
	} {
		t.Run(cloud, func(t *testing.T) {
			id, root := "a658"+cloud, t.TempDir()
			dir := filepath.Join(root, id)
			vars, err := os.ReadFile(filepath.Join("..", "provisioner", "testdata", "tfvars-"+cloud+".golden.json")) //nolint:gosec // one of the two golden files
			if err != nil {
				t.Fatal(err)
			}
			state := `{"version":4,"resources":[{"name":"network"}]}`
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, raw := range map[string][]byte{"tofu.auto.tfvars.json": vars, "terraform.tfstate": sealedState(t, state, "the-key")} {
				if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := buildTofuArchive(dir); err == nil {
				t.Error("an archive was built with a state nobody can open")
			}
			if err := testsVault.Seal(context.Background(), id+"-state", []byte("the-key")); err != nil {
				t.Fatal(err)
			}
			archive, err := buildTofuArchive(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := base64.StdEncoding.DecodeString(archive["terraform.tfstate"]); string(got) != state {
				t.Errorf("the state of the archive is %q, want it opened", got)
			}
			raw, _ := base64.StdEncoding.DecodeString(archive["tofu.auto.tfvars.json"])
			var held map[string]any
			if err := json.Unmarshal(raw, &held); err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]any{"dynadot_key": "test-dynadot-key", "dynadot_secret": "test-dynadot-secret", "ghcr_pull_token": "test-ghcr-pull-token",
				"harbor_robot_token": "test-harbor-robot-token", "kubeconfig_bearer_token": "test-kubeconfig-bearer-token"} {
				want[name] = value
			}
			for name, value := range want {
				if held[name] != value {
					t.Errorf("%s is %v, want %v", name, held[name], value)
				}
			}
			if regions, _ := held["regions"].([]any); len(regions) != 2 {
				t.Errorf("regions are %v, want both", held["regions"])
			}
			for _, name := range []string{"hcloud_token", "huawei_access_key", "huawei_secret_key", "object_storage_access_key", "object_storage_secret_key"} {
				if value, there := held[name]; there {
					t.Errorf("%s is there (%d characters)", name, len(value.(string)))
				}
			}
			if err := provisioner.RemoveWorkdir(dir); err != nil {
				t.Fatal(err)
			}
			if _, err := testsVault.Open(context.Background(), id+"-state"); err == nil {
				t.Error("the key of the state outlives its folder")
			}
		})
	}
}
