package writerlease

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
)

// The register keeps its value after the expiry of its slot, and of two writers
// that read the same value only one gets through.
func TestRights_OnlyOneOfTwoWritersGetsThrough(t *testing.T) {
	w, clk, srv := witness(t)
	ctx, r := context.Background(), (&Promoter{FQDN: fqdn, Holder: testHolder(srv, clk, "fsn")}).Rights()
	none, err := r.Read(ctx, "acme/wp")
	if err != nil || none != (controller.Right{}) {
		t.Fatalf("never written: %+v, %v", none, err)
	}
	if _, err := r.Swap(ctx, "acme/wp", "fsn+hel", none); err != nil {
		t.Fatal(err)
	}
	clk.Add(time.Hour)
	both, err := r.Read(ctx, "acme/wp")
	if err != nil || both.Regions != "fsn+hel" || !both.Since.Equal(clk.Now().Add(-time.Hour)) {
		t.Fatalf("after an hour: %+v, %v", both, err)
	}
	if _, err := r.Swap(ctx, "acme/wp", "hel", both); err != nil {
		t.Fatal(err)
	}
	clk.Add(10 * time.Second)
	if _, err := r.Swap(ctx, "acme/wp", "fsn", both); !errors.Is(err, controller.ErrConflict) {
		t.Errorf("the second one: %v, want a conflict", err)
	}
	if got, err := r.Read(ctx, "acme/wp"); err != nil || got.Regions != "hel" {
		t.Errorf("the register says %+v, %v", got, err)
	}
	if got, err := r.Read(ctx, "acme/other"); err != nil || got.Generation != 0 {
		t.Errorf("another database: %+v, %v", got, err)
	}
	w.down = true
	if _, err := r.Read(ctx, "acme/wp"); err == nil {
		t.Error("a witness that does not answer reads as a value")
	}
}

// A record that names no region is no answer: "nobody ever" would let a writer go on.
func TestRights_ABrokenRecordIsAnError(t *testing.T) {
	w, clk, srv := witness(t)
	r := (&Promoter{FQDN: fqdn, Holder: testHolder(srv, clk, "fsn")}).Rights()
	w.slots[fqdn+"/alone/acme/wp"] = Lease{Generation: 3, AcquiredAt: "2026-12-01T10:00:00Z", ExpiresAt: "2026-12-01T10:00:01Z"}
	if got, err := r.Read(context.Background(), "acme/wp"); err == nil {
		t.Errorf("read %+v", got)
	}
}
