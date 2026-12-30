package firstboot

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// tree records every entry under root: its mode and, for a file, its bytes.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := info.Mode().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(p) // #nosec G304 -- a file of the test's own fake root
			if err != nil {
				return err
			}
			entry += " " + string(data)
		}
		out[p] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const wantMissing = "values: missing required keys: cluster_cidr, variables.RELEASE_PUBLIC_KEY_B64"

func dropTwo(v Values) {
	delete(v, "cluster_cidr")
	delete(v["variables"].(map[string]any), "RELEASE_PUBLIC_KEY_B64")
}

// TestMissingRequiredKeysRefusedBeforeAnyChange: values lacking two required
// keys are refused with one message naming both, before the content check
// and before any step: the fake root is the same entry for entry, byte for
// byte, and no command ran.
func TestMissingRequiredKeysRefusedBeforeAnyChange(t *testing.T) {
	srv := newLogServer(t, http.StatusOK)
	b, f, log := newTestBoot(t, srv.URL, dropTwo)
	put(t, b.root, contentVersion, "v0\n")
	before := tree(t, b.root)
	_, err := runBoot(context.Background(), b, "v1")
	if err == nil || err.Error() != wantMissing {
		t.Fatalf("got %v, want %q", err, wantMissing)
	}
	if after := tree(t, b.root); !maps.Equal(before, after) {
		t.Errorf("the fake root changed: %d entries before, %d after", len(before), len(after))
	}
	if len(f.cmds) != 0 || len(f.started) != 0 {
		t.Errorf("%d commands ran, %d started", len(f.cmds), len(f.started))
	}
	if !strings.Contains(log.String(), "FATAL: "+wantMissing) {
		t.Errorf("refusal not logged: %q", log.String())
	}

	v, err := LoadValues(filepath.Join("testdata", "aws-6-secondary", "values.json"))
	if err != nil {
		t.Fatal(err)
	}
	dropTwo(v)
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	vals := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(vals, data, 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	var stderr bytes.Buffer
	if _, err := Main(context.Background(), []string{"render", "--values=" + vals, "--root=" + root}, &stderr); err == nil || err.Error() != wantMissing {
		t.Fatalf("render: got %v, want %q", err, wantMissing)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("render wrote %d entries although it refused", len(entries))
	}
}

// TestRequiredKeysMatchTheContract holds the program's required keys to the
// contract's, kept as test data with its source named in the file.
func TestRequiredKeysMatchTheContract(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "contract-required.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var contract []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			contract = append(contract, l)
		}
	}
	if !slices.Equal(requiredKeys, contract) {
		t.Errorf("required keys differ from the contract:\nprogram  %v\ncontract %v", requiredKeys, contract)
	}
}

// TestEveryLayoutCarriesTheRequiredKeys: the values of every golden layout,
// the template's own output, pass the check.
func TestEveryLayoutCarriesTheRequiredKeys(t *testing.T) {
	for _, name := range layouts(t) {
		v, err := LoadValues(filepath.Join("testdata", name, "values.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkRequired(v); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
