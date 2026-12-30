// SOV-761: the create request's optional map kitKeys sets kit keys at
// provisioning. AdmitRequest refuses a key that SettableKitKeys (the list
// docs/contracts/c5-kit-keys-settable.txt) does not hold, Validate refuses a
// value that is not one line of text, and each pair travels in the module
// input `variables` into variables.env.

package provisioner

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// kitKey is a kit key of docs/contracts/c5-kit-keys.txt; the tests make it settable.
const kitKey = "SOVEREIGN_CNPG_INSTANCES"

// settable sets SettableKitKeys to keys for the length of the test.
func settable(t *testing.T, keys ...string) {
	t.Helper()
	before := SettableKitKeys
	t.Cleanup(func() { SettableKitKeys = before })
	SettableKitKeys = map[string]bool{}
	for _, k := range keys {
		SettableKitKeys[k] = true
	}
}

// fieldOf returns the field that err names as a *providers.FieldError, or "".
func fieldOf(err error) string {
	var fe *providers.FieldError
	if errors.As(err, &fe) {
		return fe.Field
	}
	return ""
}

func TestAdmitRequestKitKeys(t *testing.T) {
	t.Setenv(EnvEgressCIDRs, cpsEgress)
	t.Setenv(EnvDefaultAdminCIDRs, cpsAdmin)
	settable(t, kitKey)
	for _, tc := range []struct {
		name   string
		keys   map[string]string
		status int
		field  string
	}{
		{"no kit keys", nil, http.StatusOK, ""},
		{"a settable key", map[string]string{kitKey: "3"}, http.StatusOK, ""},
		{"a kit key that is not settable", map[string]string{kitKey: "3", "CONTINUUM_ENABLED": "true"}, http.StatusBadRequest, "kitKeys.CONTINUUM_ENABLED"},
		{"a contract key", map[string]string{"HANDOVER_AUTO": "false"}, http.StatusBadRequest, "kitKeys.HANDOVER_AUTO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cpsRequest()
			req.KitKeys = tc.keys
			status, err := AdmitRequest(&req)
			if status != tc.status || fieldOf(err) != tc.field || (tc.status == http.StatusOK) != (err == nil) {
				t.Fatalf("AdmitRequest = %d, %v; want %d with field %q", status, err, tc.status, tc.field)
			}
		})
	}
	settable(t)
	req := cpsRequest()
	req.KitKeys = map[string]string{kitKey: "3"}
	if status, err := AdmitRequest(&req); status != http.StatusBadRequest || fieldOf(err) != "kitKeys."+kitKey {
		t.Fatalf("an empty settable list: AdmitRequest = %d, %v; want 400 naming kitKeys.%s", status, err, kitKey)
	}
}

func TestValidateKitKeyValues(t *testing.T) {
	for _, v := range []string{"3\nSOVEREIGN_MODE=standalone", "a\tb", "a\rb", "\x00", "a\x7fb", "\u0085", "\xff"} {
		req := cpsRequest()
		req.KitKeys = map[string]string{kitKey: v}
		if err := req.Validate(); fieldOf(err) != "kitKeys."+kitKey {
			t.Errorf("value %q: Validate = %v; want the field error kitKeys.%s", v, err, kitKey)
		}
	}
	for _, v := range []string{"", "3", "a b = c", "Asia/Muscat", "ü"} {
		req := cpsRequest()
		req.KitKeys = map[string]string{kitKey: v}
		if err := req.Validate(); err != nil {
			t.Errorf("value %q: Validate = %v", v, err)
		}
	}
}

func TestKitKeysReachTheModuleInput(t *testing.T) {
	req := cpsRequest()
	contract, err := childVariables(req, "https://console.openova.io/sovereign")
	if err != nil {
		t.Fatalf("childVariables without kit keys: %v", err)
	}
	req.KitKeys = map[string]string{kitKey: "3"}
	var parsed struct {
		Variables map[string]string `json:"variables"`
	}
	raw, err := json.Marshal(readTfvarsOf(t, req))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("variables is not a map of strings: %v", err)
	}
	want := maps.Clone(contract)
	want[kitKey] = "3"
	if !reflect.DeepEqual(parsed.Variables, want) {
		t.Fatalf("variables = %v\nwant the contract document with %s=3: %v", parsed.Variables, kitKey, want)
	}
	for _, tc := range []struct{ key, want string }{
		{"HANDOVER_AUTO", "kitKeys holds HANDOVER_AUTO, a key of contract C5"},
		{"NOT_A_KIT_KEY", "NOT_A_KIT_KEY"},
	} {
		req.KitKeys = map[string]string{tc.key: "false"}
		if _, err := childVariables(req, "https://console.openova.io/sovereign"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("kitKeys %s: childVariables = %v; want an error naming %q", tc.key, err, tc.want)
		}
	}
}

// The mark of the cloud key says "alone" only together with the fingerprint of
// the key it speaks of; everything else reads as shared (SOV-674).
func TestTheMarkTravelsWithItsKey(t *testing.T) {
	alone, shared, print := false, true, strings.Repeat("0a", 32)
	for _, tc := range []struct {
		name      string
		mark      *bool
		keys      map[string]string
		want, key string
	}{
		{"alone", &alone, map[string]string{"huawei": print, "aws": "other"}, "false", print},
		{"alone without its key", &alone, map[string]string{"aws": print}, "true", ""},
		{"shared", &shared, map[string]string{"huawei": print}, "true", ""},
		{"no mark", nil, map[string]string{"huawei": print}, "true", ""},
	} {
		req := cpsRequest()
		req.Provider, req.CloudCredentialShared, req.CloudCredentialFingerprint = "huawei", tc.mark, tc.keys
		doc, err := childVariables(req, "https://console.parent.example/sovereign")
		if err != nil || doc["CLOUD_CREDENTIAL_SHARED"] != tc.want || doc["CLOUD_CREDENTIAL_FINGERPRINT"] != tc.key {
			t.Errorf("%s: %q %q %v", tc.name, doc["CLOUD_CREDENTIAL_SHARED"], doc["CLOUD_CREDENTIAL_FINGERPRINT"], err)
		}
	}
}

// A kept tfvars file keeps the kit keys it holds; a key that is neither a
// contract key nor a kit key is still dropped, and a file whose document has
// only those keys is not rewritten.
func TestAddVariablesIfMissingKeepsKitKeys(t *testing.T) {
	const apiURL = "https://console.openova.io/sovereign"
	req := Request{SovereignFQDN: "t31.omani.works"}
	fresh, err := childVariables(req, apiURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		retired bool
	}{{"kit key and retired key", true}, {"kit key only", false}} {
		t.Run(tc.name, func(t *testing.T) {
			doc := maps.Clone(fresh)
			doc[kitKey] = "3"
			want := maps.Clone(doc)
			if tc.retired {
				doc["REGISTRY_PATH_RETIRED"] = "retired"
			}
			old, err := json.Marshal(map[string]any{"catalyst_api_url": apiURL, "variables": doc})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
			if err := os.WriteFile(path, old, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := addVariablesIfMissing(path, req); err != nil {
				t.Fatalf("addVariablesIfMissing: %v", err)
			}
			raw, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatal(err)
			}
			if !tc.retired && string(raw) != string(old) {
				t.Errorf("a file whose document has only contract keys and kit keys was rewritten")
			}
			var parsed struct {
				Variables map[string]string `json:"variables"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(parsed.Variables, want) {
				t.Errorf("variables = %v\nwant %v", parsed.Variables, want)
			}
		})
	}
}
