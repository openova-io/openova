package release

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// handOver writes to the store as the api of the hand-over does.
type handOver struct{ s *fakeStore }

func (h handOver) Get(_ context.Context, path string) (map[string]any, error) {
	return h.s.data[path], nil
}

func (h handOver) Put(_ context.Context, path string, data map[string]any) error {
	h.s.data[path] = data
	return nil
}

// inParts stores the fixture's bundle the way the hand-over stores it now and
// returns the paths of its parts.
func (f *fixture) inParts(t *testing.T) []string {
	t.Helper()
	fields := f.store.data[custodyPath]
	var files map[string]string
	if err := json.Unmarshal([]byte(fields["files"].(string)), &files); err != nil {
		t.Fatal(err)
	}
	delete(fields, "files")
	delete(f.store.data, custodyPath)
	if err := custodybundle.Write(context.Background(), handOver{f.store}, fields, files); err != nil {
		t.Fatal(err)
	}
	if f.store.data[custodyPath]["parts"] == nil {
		t.Fatal("the bundle is not in parts")
	}
	var parts []string
	for path := range f.store.data {
		if strings.HasPrefix(path, custodyPath+"/") {
			parts = append(parts, path)
		}
	}
	return parts
}

// The step finds its release token in the index of a bundle stored in parts,
// and the state of the cloud in the parts.
func TestReleaseReadsABundleInParts(t *testing.T) {
	f := newFixture(t, "minted")
	f.withFiles("terraform.tfstate")
	f.inParts(t)
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatalf("run: %v", err)
	}
	if f.calls != 1 {
		t.Fatalf("the parent was called %d times, not once", f.calls)
	}
}

// A bundle that lacks a part does not prove that the Sovereign holds the state:
// the parent is not asked to erase its copy.
func TestReleaseStopsAtABundleThatIsNotWhole(t *testing.T) {
	f := newFixture(t, "minted")
	f.withFiles("terraform.tfstate")
	delete(f.store.data, f.inParts(t)[0])
	_, err := run(context.Background(), f.cfg, f.d)
	if err == nil || !strings.Contains(err.Error(), "part 1 of 1") {
		t.Fatalf("a bundle without one of its parts: %v", err)
	}
	if f.calls != 0 {
		t.Fatalf("the parent was called %d times", f.calls)
	}
}

// The settings of a probe come from the variables of this deployment's own
// bootstrap run; without them the cloud is not asked.
func TestTheProbeNeedsTheVariablesOfThisDeployment(t *testing.T) {
	for want, change := range map[string]func(rec map[string]any){
		"belongs to deployment":     func(rec map[string]any) { rec["deploymentId"] = "dep-other" },
		"holds no file " + varsName: func(rec map[string]any) { rec["files"] = "{}" },
	} {
		f := newFixture(t, "supplied")
		f.withFiles("terraform.tfstate")
		change(f.store.data[custodyPath])
		_, err := run(context.Background(), f.cfg, f.d)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
		if len(f.identity.probes) != 0 || f.calls != 0 {
			t.Errorf("%s: %d probes, %d calls of the parent", want, len(f.identity.probes), f.calls)
		}
	}
}
