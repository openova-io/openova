package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// CorrectionRecords is what the correction of an owner's address writes.
type CorrectionRecords interface {
	LaunchWrites
	UpdateTenant(ctx context.Context, id string, edit func(*Tenant) error) (*Tenant, error)
	CorrectOwner(ctx context.Context, id, from, refused, address, to, run string, c Commerce) (*Tenant, error)
}

// CorrectOwner is Organizations.CorrectOwner; c is what the settled order of a
// launched one bought. Of two corrections at once exactly
// one wins, and so exactly one sends the order again: as a launch again with a
// mark of its own, so that what the launch with the former address still reports
// does not end this one.
func CorrectOwner(ctx context.Context, s CorrectionRecords, t *Tenant, address string, c Commerce, is LaunchStatuses, send Announce) (*Tenant, error) {
	var corrected *Tenant
	err := s.Together(ctx, func(ctx context.Context) (err error) {
		corrected, err = correctOwnerTogether(ctx, s, t, address, c, is, send)
		return err
	})
	return answered(corrected, err)
}

// correctOwnerTogether are the steps of CorrectOwner.
func correctOwnerTogether(ctx context.Context, s CorrectionRecords, t *Tenant, address string, c Commerce, is LaunchStatuses, send Announce) (*Tenant, error) {
	run := ""
	if t.Status != is.Unpaid {
		run = NewLaunchRun(time.Now())
	}
	corrected, err := s.CorrectOwner(ctx, t.ID, t.Status, t.OwnerEmail, address, is.Launched, run, c)
	if err != nil || corrected == nil || run == "" {
		return corrected, err
	}
	err = announceLaunch(ctx, s, corrected, is.Failed, send)
	if errors.Is(err, ErrCartNotSent) {
		return corrected, nil // the launch is out with the new address; the next offer sends the rest
	}
	if err != nil {
		putAddressBack(ctx, s, corrected, t.OwnerEmail, is.Failed)
		return nil, fmt.Errorf("%w: %w", ErrNotAnnounced, err)
	}
	return corrected, nil
}

// errOrderMovedOn: another change came first, and the record stays as it is.
var errOrderMovedOn = errors.New("the order has changed since the correction")

// putAddressBack undoes the address of a correction whose launch was not
// announced, so that the person can send the order again, also when he has hung
// up meanwhile. announceLaunch has taken the launch back, and the status failed
// says so: any other status means that another process has taken the
// announcement over, with the corrected address.
func putAddressBack(ctx context.Context, s CorrectionRecords, corrected *Tenant, former, failed string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HandOverLimit)
	defer cancel()
	_, err := s.UpdateTenant(ctx, corrected.ID, func(cur *Tenant) error {
		if cur.LaunchRun != corrected.LaunchRun || cur.OwnerEmail != corrected.OwnerEmail || cur.Status != failed {
			return errOrderMovedOn
		}
		cur.OwnerEmail = former
		return nil
	})
	if err != nil {
		slog.Error("correct owner address: putting the address back failed", "tenant_id", corrected.ID, "error", err)
	}
}

// CorrectOwner puts address in the place of the owner's address refused, of an
// order that has the status `from`, in one conditional call, and returns the
// record as it is after it. nil: the order has another status or another
// address by now, or was launched again meanwhile, and nothing was written; of
// two corrections at once therefore exactly one gets the record.
//
// An order that was launched already gets the status `to`, the mark run and the
// purchase c in the same write, as every launch again (LaunchTenant), and its announcement is
// due from here on, under a claim of its own (launch_announcement.go). run "" is
// an order that is not launched yet: it keeps its status and is launched by its
// payment.
func (s *Store) CorrectOwner(ctx context.Context, id, from, refused, address, to, run string, c Commerce) (*Tenant, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	defer o.Release()
	return o.CorrectOwner(ctx, id, from, refused, address, to, run, c)
}

// CorrectOwner is Store.CorrectOwner under the held lock.
func (o *LockedOrganization) CorrectOwner(ctx context.Context, id, from, refused, address, to, run string, c Commerce) (*Tenant, error) {
	if err := o.holds(id); err != nil {
		return nil, err
	}
	filter := append(launchFilter(id, from, run), bson.E{Key: "owner_email", Value: refused})
	t, err := o.updateAndRead(ctx, filter, func(cur *Tenant) bson.D {
		return correctOwnerUpdate(cur, address, to, run, c, o.store.now().UTC())
	})
	if err != nil {
		return nil, fmt.Errorf("store: correct the owner's address of tenant %s: %w", id, err)
	}
	return t, nil
}

func correctOwnerUpdate(cur *Tenant, address, to, run string, c Commerce, now time.Time) bson.D {
	if run == "" {
		return bson.D{{Key: "$set", Value: bson.D{{Key: "owner_email", Value: address}, {Key: "updated_at", Value: now}}}}
	}
	return withField(launchedUpdate(cur, to, run, c, now), "$set", "owner_email", address)
}
