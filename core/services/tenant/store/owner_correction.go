package store

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// CorrectOwner puts address in the place of the owner's address refused, of an
// order that has the status `from`, in one conditional call, and returns the
// record as it is after it. nil: the order has another status or another
// address by now, or was launched again meanwhile, and nothing was written; of
// two corrections at once therefore exactly one gets the record.
//
// An order that was launched already gets the status `to` and the mark run in
// the same write, as every launch again (LaunchTenant), and its announcement is
// due from here on, under a claim of its own (launch_announcement.go). run "" is an order that is not launched yet: it keeps its
// status and is launched by its payment.
func (s *Store) CorrectOwner(ctx context.Context, id, from, refused, address, to, run string) (*Tenant, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	defer o.Release()
	return o.CorrectOwner(ctx, id, from, refused, address, to, run)
}

// CorrectOwner is Store.CorrectOwner under the held lock.
func (o *LockedOrganization) CorrectOwner(ctx context.Context, id, from, refused, address, to, run string) (*Tenant, error) {
	if err := o.holds(id); err != nil {
		return nil, err
	}
	filter := append(launchFilter(id, from, run), bson.E{Key: "owner_email", Value: refused})
	t, err := o.updateAndRead(ctx, filter, func(cur *Tenant) bson.D {
		return correctOwnerUpdate(cur, address, to, run, o.store.now().UTC())
	})
	if err != nil {
		return nil, fmt.Errorf("store: correct the owner's address of tenant %s: %w", id, err)
	}
	return t, nil
}

func correctOwnerUpdate(cur *Tenant, address, to, run string, now time.Time) bson.D {
	if run == "" {
		return bson.D{{Key: "$set", Value: bson.D{{Key: "owner_email", Value: address}, {Key: "updated_at", Value: now}}}}
	}
	update := toAnnounce(withLaunchRun(launchUpdate(Commerce{}, to, now), run), cur, now)
	return withField(update, "$set", "owner_email", address)
}
