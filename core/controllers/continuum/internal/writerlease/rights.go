package writerlease

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
)

// Rights keeps the right to confirm alone of every database (controller.Rights)
// at the same witness as the writer lease, one slot per database under Prefix.
//
// The slot is used as a register: what it says is its holder, and that stays
// readable after the expiry, which the Worker only compares and never acts on.
// The expiry is as short as it can be, so that another value can be written at
// the next tick; a write goes through only on the generation that was read.
type Rights struct {
	Client Client
	Prefix string
}

const rightTTL = time.Second

// Rights is the register beside the writer lease of this Sovereign.
func (p *Promoter) Rights() Rights {
	return Rights{Client: p.Holder.Client, Prefix: p.FQDN + "/alone/"}
}

func (r Rights) Read(ctx context.Context, key string) (controller.Right, error) {
	l, found, err := r.Client.Get(ctx, r.Prefix+key)
	if err != nil || !found {
		return controller.Right{}, err
	}
	return right(l)
}

func (r Rights) Swap(ctx context.Context, key, regions string, from controller.Right) (controller.Right, error) {
	l, err := r.Client.Acquire(ctx, r.Prefix+key, regions, rightTTL, from.Generation)
	if errors.Is(err, ErrLost) {
		return controller.Right{}, controller.ErrConflict
	}
	if err != nil {
		return controller.Right{}, err
	}
	return right(l)
}

func right(l Lease) (controller.Right, error) {
	since, err := time.Parse(time.RFC3339Nano, l.AcquiredAt)
	if err != nil || l.Holder == "" || l.Generation <= 0 {
		return controller.Right{}, fmt.Errorf("the witness answered with a record that names no region or no time (generation %d)", l.Generation)
	}
	return controller.Right{Regions: l.Holder, Generation: l.Generation, Since: since}, nil
}
