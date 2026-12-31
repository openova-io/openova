package writerlease

import (
	"context"
	"errors"
	"sync"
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

// Both regions swap at the same moment, from the same reading: one gets through,
// the other one is told, and the register names the first.
func TestRights_TwoRegionsAtOnce(t *testing.T) {
	_, clk, srv := witness(t)
	ctx, regions := context.Background(), []string{"fsn", "hel"}
	rights := map[string]Rights{}
	for _, r := range regions {
		rights[r] = (&Promoter{FQDN: fqdn, Holder: testHolder(srv, clk, r)}).Rights()
	}
	for round := range 50 {
		var wg sync.WaitGroup
		var read sync.WaitGroup
		errs := make([]error, len(regions))
		read.Add(len(regions))
		for i, r := range regions {
			wg.Add(1)
			go func() {
				defer wg.Done()
				from, err := rights[r].Read(ctx, "acme/wp")
				read.Done()
				read.Wait()
				if err == nil {
					_, err = rights[r].Swap(ctx, "acme/wp", r, from)
				}
				errs[i] = err
			}()
		}
		wg.Wait()
		won := 0
		if errs[0] != nil {
			won = 1
		}
		if errs[won] != nil || !errors.Is(errs[1-won], controller.ErrConflict) {
			t.Fatalf("round %d: %v, want one conflict", round, errs)
		}
		got, err := rights[regions[1-won]].Read(ctx, "acme/wp")
		if err != nil || got.Regions != regions[won] || got.Generation != int64(round)+1 {
			t.Fatalf("round %d: the register says %+v, %v, and %s got through", round, got, err, regions[won])
		}
		clk.Add(10 * time.Second)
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
