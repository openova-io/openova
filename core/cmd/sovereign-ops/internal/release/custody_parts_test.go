package release

import (
	"context"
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

// The step finds its release token in the index of a bundle stored in parts.
func TestReleaseReadsTheIndexOfABundleInParts(t *testing.T) {
	f := newFixture(t, "minted")
	fields := f.store.data[custodyPath]
	delete(f.store.data, custodyPath)
	if err := custodybundle.Write(context.Background(), handOver{f.store}, fields,
		map[string]string{"terraform.tfstate": "e30="}); err != nil {
		t.Fatal(err)
	}
	if f.store.data[custodyPath]["parts"] == nil {
		t.Fatal("the bundle is not in parts")
	}
	if _, err := run(context.Background(), f.cfg, f.d); err != nil {
		t.Fatalf("run: %v", err)
	}
	if f.calls != 1 {
		t.Fatalf("the parent was called %d times, not once", f.calls)
	}
}
