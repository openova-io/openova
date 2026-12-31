package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A launch is written first and announced (tenant.created and the cart) after
// it. The record says in the same write that the announcement is due
// (transactional outbox, inside the document): announce_by goes when the
// announcement is out. A process that ends between the two leaves the mark,
// and whoever asks for this launch next takes the announcement over. It may
// then go out twice; its receivers do the work of one launch once, by its key.

// AnnounceLimit is how long the process that wrote a launch has the
// announcement to itself.
const AnnounceLimit = 30 * time.Second

// LaunchAnnounced notes that the announcement of the launch `run` is out. The
// order is launched then, so it is given up no longer.
func (s *Store) LaunchAnnounced(ctx context.Context, id, run string) error {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return err
	}
	defer o.Release()
	filter := append(bson.D{{Key: "_id", Value: id}}, runCondition(run),
		bson.E{Key: "announce_by", Value: bson.D{{Key: "$exists", Value: true}}})
	_, err = o.update(ctx, filter, func(*Tenant) bson.D {
		return bson.D{{Key: "$unset", Value: bson.D{{Key: "announce_by", Value: ""}, {Key: "launch_given_up", Value: ""}}}}
	})
	if err != nil {
		return fmt.Errorf("store: note the announced launch of tenant %s: %w", id, err)
	}
	return nil
}

// TakeOverAnnouncement gives the caller the announcement of a launch whose own
// process did not finish it in time, writes the purchase c onto the record in
// the same call, and returns the record as it is after it. nil: no announcement
// of this tenant is overdue and nothing was written.
func (s *Store) TakeOverAnnouncement(ctx context.Context, id, launched string, c Commerce) (*Tenant, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	defer o.Release()
	now := time.Now().UTC()
	filter := append(statusFilter(id, launched),
		bson.E{Key: "announce_by", Value: bson.D{{Key: "$lte", Value: now}}})
	t, err := o.updateAndRead(ctx, filter, func(*Tenant) bson.D {
		return withField(launchUpdate(c, launched, now), "$set", "announce_by", now.Add(AnnounceLimit))
	})
	if err != nil {
		return nil, fmt.Errorf("store: take over the announcement of tenant %s: %w", id, err)
	}
	return t, nil
}

// LaunchStatuses names the statuses GiveUpLaunch decides between.
type LaunchStatuses struct {
	Unpaid   string // the order waits for the word of billing that it is paid
	Launched string // the launch runs
	Failed   string // the launch ended without an Organization
}

// GiveUpLaunch writes down that provisioning gave up the launch `run`, and
// returns the status the tenant has now; "" when it does not wait for that
// launch and nothing was written.
//
// A launched tenant has failed. A tenant that is not launched yet stays as it
// is, so that billing's settlement still launches it, and remembers that the
// workflow of its first launch is gone: LaunchTenant then gives the launch a
// mark, which starts a new one. Neither says that the order is paid.
func (s *Store) GiveUpLaunch(ctx context.Context, id, run, reason string, is LaunchStatuses) (string, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return "", err
	}
	defer o.Release()
	status := ""
	done, err := o.update(ctx, giveUpFilter(id, run, is), func(cur *Tenant) bson.D {
		now := time.Now().UTC()
		if cur.Status == is.Unpaid {
			status = is.Unpaid
			return withField(endLaunchUpdate(status, reason, now), "$set", "launch_given_up", true)
		}
		status = is.Failed
		return withField(withField(endLaunchUpdate(status, reason, now),
			"$unset", "announce_by", ""), "$unset", "launch_given_up", "")
	})
	if err != nil {
		return "", fmt.Errorf("store: give up the launch of tenant %s: %w", id, err)
	}
	if !done {
		return "", nil
	}
	return status, nil
}

// giveUpFilter matches the tenant that still waits for the launch `run`: one
// that runs, was suspended or deleted, or is on a newer launch is not judged by
// the end of an older one.
func giveUpFilter(id, run string, is LaunchStatuses) bson.D {
	return bson.D{
		{Key: "_id", Value: id},
		{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{is.Launched, is.Unpaid}}}},
		runCondition(run),
	}
}

// update is a change that writes the update which `with` makes from the record
// as it was read.
func (o *LockedOrganization) update(ctx context.Context, filter bson.D, with func(cur *Tenant) bson.D) (bool, error) {
	return o.change(ctx, filter, func(ctx context.Context, c fencedChange) (bool, error) {
		res, err := o.store.tenants().UpdateOne(ctx, c.filter, c.raise(with(c.current)))
		if err != nil {
			return false, err
		}
		return res.MatchedCount > 0, nil
	})
}

// updateRecord is update for the record of the Organization, whatever it holds.
// false: there is none.
func (o *LockedOrganization) updateRecord(ctx context.Context, update bson.D) (bool, error) {
	return o.update(ctx, bson.D{{Key: "_id", Value: o.id}}, func(*Tenant) bson.D { return update })
}

// updateAndRead is update, and returns the record as that write left it; nil
// when no record fulfils the filter.
func (o *LockedOrganization) updateAndRead(ctx context.Context, filter bson.D, with func(cur *Tenant) bson.D) (*Tenant, error) {
	var after *Tenant
	_, err := o.change(ctx, filter, func(ctx context.Context, c fencedChange) (bool, error) {
		var t Tenant
		err := o.store.tenants().FindOneAndUpdate(ctx, c.filter, c.raise(with(c.current)),
			options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&t)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		after = &t
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return after, nil
}
