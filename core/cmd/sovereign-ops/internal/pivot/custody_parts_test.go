package pivot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// kvStore is the world's OpenBao as the api of the hand-over writes to it.
type kvStore struct{ w *world }

func (s kvStore) Get(ctx context.Context, path string) (map[string]any, error) {
	return s.w.get(ctx, path)
}

func (s kvStore) Put(ctx context.Context, path string, data map[string]any) error {
	return s.w.put(ctx, path, data)
}

// inParts stores the world's bundle again the way the hand-over stores it now,
// with a second provider's folder beside it, and returns the paths of its parts.
func inParts(t *testing.T, w *world) []string {
	t.Helper()
	old := w.kv[custodyPath]
	var files map[string]string
	if err := json.Unmarshal([]byte(old["files"].(string)), &files); err != nil {
		t.Fatal(err)
	}
	second := make([]byte, 1<<20)
	if _, err := rand.Read(second); err != nil {
		t.Fatal(err)
	}
	files[deployment+"~r1/terraform.tfstate"] = base64.StdEncoding.EncodeToString(second)
	delete(w.kv, custodyPath)
	fields := map[string]any{"deploymentId": old["deploymentId"], "sovereignFqdn": old["sovereignFqdn"]}
	if err := custodybundle.Write(context.Background(), kvStore{w}, fields, files); err != nil {
		t.Fatal(err)
	}
	var parts []string
	for path := range w.kv {
		if strings.HasPrefix(path, custodyPath+"/") {
			parts = append(parts, path)
		}
	}
	if len(parts) < 2 {
		t.Fatalf("the bundle has %d parts", len(parts))
	}
	return parts
}

// The pivot pushes the same state from a bundle in parts as from one entry.
func TestCustodyBundleInParts(t *testing.T) {
	pushed := func(split bool) string {
		w := newWorld(t, "local", "supplied")
		w.setOwnKey(ownKeyFix)
		if split {
			inParts(t, w)
		}
		if _, err := w.run(); err != nil {
			t.Fatalf("in parts %v: %v", split, err)
		}
		if len(w.pushes) == 0 {
			t.Fatalf("in parts %v: no state was pushed", split)
		}
		return string(w.pushes[0])
	}
	if pushed(true) != pushed(false) {
		t.Fatal("the state from the parts is not the state from the one entry")
	}
}

// A bundle that is not whole is an error of its own, never a missing file.
func TestCustodyBundleNotWhole(t *testing.T) {
	w := newWorld(t, "local", "supplied")
	w.setOwnKey(ownKeyFix)
	delete(w.kv, inParts(t, w)[0])
	_, err := w.run()
	if err == nil || !strings.Contains(err.Error(), "part ") {
		t.Fatalf("a bundle without one of its parts: %v", err)
	}
	if len(w.pushes) != 0 {
		t.Fatal("a state was pushed from a bundle that is not whole")
	}
}
