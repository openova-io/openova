package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// A launch is written first and announced (tenant.created and the cart) after
// it. The record says in the same write that the announcement is due
// (transactional outbox, inside the document): announce_by goes when the
// announcement is out. A process that ends between the two leaves the mark,
// and another caller who asks for this launch takes the announcement over. It
// may then go out twice; its receivers do the work of one launch once, by its
// key.
//
// announce_claim counts who had the announcement: the launch and every take-over
// raise it, and it never goes back. It is the fencing token of the announcer:
// one whose announcement was taken over can no longer take the launch back.

// AnnounceLimit is how long the process that wrote a launch has the
// announcement to itself. Whoever takes it over measures that itself, from when
// it saw the announcement missing first: announce_by comes from another
// machine's clock and is for the reader of the record.
const AnnounceLimit = 30 * time.Second

// seenAnnouncements remembers when this process first saw which announcement
// missing. The zero value is ready.
type seenAnnouncements struct {
	mu       sync.Mutex
	byTenant map[string]seenAnnouncement
}

type seenAnnouncement struct {
	claim int64
	first time.Time
}

// overdue notes the missing announcement and says whether its owner had its time.
func (s *seenAnnouncements) overdue(id string, claim int64, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.byTenant[id]
	if !ok || seen.claim != claim {
		if s.byTenant == nil {
			s.byTenant = map[string]seenAnnouncement{}
		}
		s.byTenant[id] = seenAnnouncement{claim: claim, first: now}
		return false
	}
	return now.Sub(seen.first) >= AnnounceLimit
}

func (s *seenAnnouncements) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byTenant, id)
}

// toAnnounce adds to an update of the record cur that the caller announces its
// launch.
func toAnnounce(update bson.D, cur *Tenant, now time.Time) bson.D {
	return withField(withField(update, "$set", "announce_by", now.Add(AnnounceLimit)),
		"$set", "announce_claim", cur.AnnounceClaim+1)
}

var notAnnounced = bson.E{Key: "announce_by", Value: bson.D{{Key: "$exists", Value: true}}}

// TakeBackLaunch gives the launch t, which the caller could not announce, the
// status `to` and the reason. false: another caller has taken the announcement
// over, or it is out, or the launch has ended; the record keeps what it says.
// t is the record as LaunchTenant or TakeOverAnnouncement returned it.
func (s *Store) TakeBackLaunch(ctx context.Context, t *Tenant, to, reason string) (bool, error) {
	o, err := s.LockOrganization(ctx, t.ID)
	if err != nil {
		return false, err
	}
	defer o.Release()
	filter := append(withCount(endLaunchFilter(t.ID, t.Status, t.LaunchRun), "announce_claim", t.AnnounceClaim), notAnnounced)
	done, err := o.update(ctx, filter, func(*Tenant) bson.D {
		// launch_given_up stays: the next launch still needs its new workflow.
		return withField(endLaunchUpdate(to, reason, time.Now().UTC()), "$unset", "announce_by", "")
	})
	if err != nil {
		return false, fmt.Errorf("store: take back the launch of tenant %s: %w", t.ID, err)
	}
	return done, nil
}

// LaunchAnnounced notes that the announcement of the launch `run` is out. The
// order is launched then, so it is given up no longer. It is out whoever sent
// it, so this asks for no announce_claim.
func (s *Store) LaunchAnnounced(ctx context.Context, id, run string) error {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return err
	}
	defer o.Release()
	filter := append(bson.D{{Key: "_id", Value: id}}, runCondition(run), notAnnounced)
	if run == "" {
		// Its workflow gave up meanwhile (GiveUpLaunch): what went out reaches
		// nobody who waits for it, so it stays to be announced, with a mark.
		filter = append(filter, bson.E{Key: "launch_given_up", Value: bson.D{{Key: "$exists", Value: false}}})
	}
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
// of this tenant is overdue and nothing was written. The first call that finds
// one missing only notes it: a later one, AnnounceLimit after it, takes it over.
//
// A first launch whose workflow gave up before the announcement went out gets a
// mark here, as LaunchTenant gives it, so that the announcement starts a new one.
func (s *Store) TakeOverAnnouncement(ctx context.Context, id, launched string, c Commerce) (*Tenant, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	defer o.Release()
	now := s.now().UTC()
	missing := append(statusFilter(id, launched), notAnnounced)
	cur, err := o.read(ctx, missing)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		s.unannounced.forget(id)
		return nil, nil
	}
	if !s.unannounced.overdue(id, cur.AnnounceClaim, now) {
		return nil, nil
	}
	t, err := o.updateAndRead(ctx, withCount(missing, "announce_claim", cur.AnnounceClaim), func(cur *Tenant) bson.D {
		update := launchUpdate(c, launched, now)
		if cur.firstRunGivenUp() {
			update = withLaunchRun(withLaunchRequest(update, c, cur), NewLaunchRun(now))
		}
		return toAnnounce(update, cur, now)
	})
	if err != nil {
		return nil, fmt.Errorf("store: take over the announcement of tenant %s: %w", id, err)
	}
	s.unannounced.forget(id)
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
// A launched tenant has failed, but for one case: the workflow of the first
// launch starts with the order and not with the announcement, so it can give up
// while the record says that the announcement never went out. That is the end of
// a wait, not of the creation: the launch goes on, and whoever takes the
// announcement over gives it a mark (TakeOverAnnouncement). The record decides
// this and no length of time. A tenant that is not launched yet stays as it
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
		if run == "" && cur.AnnounceBy != nil {
			status = is.Launched
			return withField(endLaunchUpdate(status, "", now), "$set", "launch_given_up", true)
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

// firstRunGivenUp: the first launch is written and its workflow is gone.
func (t *Tenant) firstRunGivenUp() bool { return t.LaunchGivenUp && t.LaunchRun == "" }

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
