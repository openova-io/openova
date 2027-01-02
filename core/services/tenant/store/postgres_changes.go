package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// change holds the Organization id and writes the update that `with` makes of
// its record; nil says that the record is not one this change is for. It
// returns the record as it was written, nil when nothing was: `with` said so,
// or there is no record.
func (s *Tables) change(ctx context.Context, id, what string, with func(cur *Tenant) (bson.D, error)) (*Tenant, error) {
	var written *Tenant
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		written = nil
		cur, err := tx.hold(ctx, id)
		if err != nil || cur == nil {
			return err
		}
		update, err := with(cur.Tenant)
		if err != nil || update == nil {
			return err
		}
		after, err := tx.update(ctx, cur, update)
		if err != nil {
			return err
		}
		written = after.Tenant
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: %s of tenant %s: %w", what, id, err)
	}
	return written, nil
}

// errInsideAnother: a change was asked for in the steps of another one.
var errInsideAnother = errors.New("store: a change of an organization inside another one")

// Change is Organizations.Change: the record and its events in one transaction.
// Without its events the change is not written, so TakeBack is not needed.
func (s *Tables) Change(ctx context.Context, id string, c Change) (*Tenant, error) {
	if s.transactionOf(ctx) != nil {
		return nil, errInsideAnother
	}
	var written *Tenant
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		written = nil
		cur, err := tx.hold(ctx, id)
		if err != nil {
			return err
		}
		if cur == nil {
			return fmt.Errorf("%w: %s", ErrTenantNotFound, id)
		}
		after, err := tx.edit(ctx, cur, c.Edit)
		if err != nil {
			return err
		}
		if c.Announce != nil {
			handed, err := copyOf(after.Tenant)
			if err != nil {
				return err
			}
			if err := c.Announce(ctx, knownEvents{&waitingEvents{tables: s, tx: tx}}, handed); err != nil {
				return fmt.Errorf("%w: %w", ErrNotAnnounced, err)
			}
			if c.Taken != nil {
				if _, err := tx.edit(ctx, after, func(t *Tenant) error { c.Taken(t); return nil }); err != nil {
					return err
				}
			}
		}
		written = after.Tenant
		return nil
	})
	if err != nil {
		return nil, err
	}
	return written, nil
}

// edit writes the held record cur as edit changes it: only the fields that
// differ, so that what this program does not know stays.
func (tx *transaction) edit(ctx context.Context, cur *record, edit func(*Tenant) error) (*record, error) {
	t, err := copyOf(cur.Tenant)
	if err != nil {
		return nil, err
	}
	// copyOf ends a lost request as the read of cur did, so the copy no longer
	// shows that the stored record still has its mark.
	t.lostRequest = cur.lostRequest
	if err := edit(t); err != nil {
		return nil, err
	}
	t.UpdatedAt, t.Version, t.VersionKey = tx.tables.now(), cur.Version+1, ""
	if t.Status == "deleted" { // waits for no launch any more
		t.LaunchGivenUp = false
	}
	return tx.update(ctx, cur, changedFields(cur.Tenant, t))
}

// UpdateTenant is the change of a record that has no events.
func (s *Tables) UpdateTenant(ctx context.Context, id string, edit func(*Tenant) error) (*Tenant, error) {
	var written *Tenant
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		written = nil
		cur, err := tx.hold(ctx, id)
		if err != nil {
			return err
		}
		if cur == nil {
			return fmt.Errorf("%w: %s", ErrTenantNotFound, id)
		}
		after, err := tx.edit(ctx, cur, edit)
		if err != nil {
			return err
		}
		written = after.Tenant
		return nil
	})
	if err != nil {
		return nil, err
	}
	return written, nil
}

// CreateOwned stores the Organization and the member row of its owner in one
// transaction: there is never one without the other.
func (s *Tables) CreateOwned(ctx context.Context, t *Tenant) error {
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		t.ID = uuid.New().String()
		now := s.now()
		t.CreatedAt, t.UpdatedAt = now, now
		t.fillEmptyLists()
		if err := tx.insert(ctx, t); err != nil {
			return err
		}
		return tx.addMember(ctx, &Member{TenantID: t.ID, UserID: t.OwnerID, Role: RoleOwner})
	})
	if err != nil {
		return fmt.Errorf("store: create tenant: %w", err)
	}
	return nil
}

// TakeUp is Organizations.TakeUp. It asks for the order first and writes the
// missing row of its owner only for one it takes up.
func (s *Tables) TakeUp(ctx context.Context, t *Tenant, unpaid string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, takeUpLimit)
	defer cancel()
	taken := false
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		taken = false
		cur, err := tx.hold(ctx, t.ID)
		if err != nil || cur == nil || cur.OwnerID != t.OwnerID || cur.Status != unpaid {
			return err
		}
		switch role, err := tx.role(ctx, t.ID, t.OwnerID); {
		case err != nil:
			return err
		case role == "":
			if err := tx.addMember(ctx, &Member{TenantID: t.ID, UserID: t.OwnerID, Role: RoleOwner}); err != nil {
				return err
			}
		case role != RoleOwner:
			return nil
		}
		t.UpdatedAt = s.now()
		t.fillEmptyLists()
		t.Version, t.VersionKey, t.AnnounceClaim = cur.Version+1, "", cur.AnnounceClaim
		// The marks of a launch stay, whatever is ordered now (ReplaceUnpaidTenant).
		t.LaunchGivenUp, t.LaunchRun, t.FailureReason = cur.LaunchGivenUp, cur.LaunchRun, cur.FailureReason
		doc, err := plain(t)
		if err != nil {
			return err
		}
		if _, err := tx.replace(ctx, cur, doc.(bson.D)); err != nil {
			return err
		}
		taken = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("store: take up the order %s: %w", t.ID, err)
	}
	return taken, nil
}

// remove removes the record of the Organization when it is one that may go,
// with its members and with those of its events that are published. An event
// that still waits stays until it is out: it says that the Organization is
// gone. gone: there was no record any more.
func (s *Tables) remove(ctx context.Context, id string, may func(*Tenant) bool) (removed, gone bool, err error) {
	err = s.write(ctx, func(ctx context.Context, tx *transaction) error {
		removed, gone = false, false
		cur, err := tx.hold(ctx, id)
		if err != nil {
			return err
		}
		if cur == nil {
			gone = true
			return nil
		}
		if !may(cur.Tenant) {
			return nil
		}
		for _, statement := range []string{
			`DELETE FROM organization_members WHERE organization_id = $1`,
			`DELETE FROM event_outbox WHERE ce_subject = $1 AND published_at IS NOT NULL`,
			`DELETE FROM organizations WHERE id = $1`,
		} {
			if _, err := tx.exec(ctx, statement, id); err != nil {
				return err
			}
		}
		removed = true
		return nil
	})
	return removed, gone, err
}

// EndOrder is Organizations.EndOrder.
func (s *Tables) EndOrder(ctx context.Context, id, is string, unchangedSince time.Time) (bool, error) {
	ended, _, err := s.remove(ctx, id, func(t *Tenant) bool {
		return t.Status == is && !t.UpdatedAt.After(unchangedSince) && !t.LaunchedOnce()
	})
	if err != nil {
		return false, fmt.Errorf("store: end the order %s: %w", id, err)
	}
	return ended, nil
}

// Remove is Organizations.Remove. A repeated event finds no record any more;
// that is a success, so that its consumer does not get it for ever.
func (s *Tables) Remove(ctx context.Context, id string) (bool, error) {
	removed, gone, err := s.remove(ctx, id, func(t *Tenant) bool { return t.Status == "deleted" })
	if err != nil {
		return false, fmt.Errorf("store: delete tenant %s: %w", id, err)
	}
	return removed || gone, nil
}

// FailDeletion is Organizations.FailDeletion.
func (s *Tables) FailDeletion(ctx context.Context, id, sentence string) (bool, error) {
	t, err := s.change(ctx, id, "fail the deletion", func(cur *Tenant) (bson.D, error) {
		if cur.Status != "deleted" {
			return nil, nil
		}
		return deletionFailedUpdate(sentence, s.now()), nil
	})
	return t != nil, err
}

// The events about an application.

// ApplyAppReady is Organizations.ApplyAppReady.
func (s *Tables) ApplyAppReady(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, tell, appReadyUpdate)
}

// ApplyAppRemoved is Organizations.ApplyAppRemoved.
func (s *Tables) ApplyAppRemoved(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, tell, appRemovedUpdate)
}

// ApplyAppFailed is Organizations.ApplyAppFailed.
func (s *Tables) ApplyAppFailed(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, tell, appFailedUpdate)
}

func (s *Tables) applyAppEvent(ctx context.Context, tenantID, appID string, at time.Time, tell []AppResult, update func(appID string) bson.D) (bool, error) {
	at = eventTime(at)
	applied := false
	err := s.write(ctx, func(ctx context.Context, tx *transaction) error {
		applied = false
		cur, err := tx.hold(ctx, tenantID)
		if err != nil || cur == nil {
			return err
		}
		if newest, ok := cur.appEventTime(appID); ok && !newest.Before(at) {
			return nil
		}
		if _, err := tx.update(ctx, cur, appEventUpdate(update(appID), appID, at, tell, s.now())); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("store: apply app event %s/%s: %w", tenantID, appID, err)
	}
	return applied, nil
}

// appEventTime is the time of the newest event that was applied to the
// application. Tenant does not have this field (event_order.go).
func (r *record) appEventTime(appID string) (time.Time, bool) {
	for _, field := range r.doc {
		times, ok := field.Value.(bson.D)
		if field.Key != appEventTimesField || !ok {
			continue
		}
		for _, e := range times {
			if newest, ok := e.Value.(bson.DateTime); ok && e.Key == appID {
				return newest.Time(), true
			}
		}
	}
	return time.Time{}, false
}

// The writes of a launch. What each of them means stands at the method of the
// same name of Store; here the mark of a launch is counted (nextLaunch) and the
// caller's own mark only says that it is a launch again.

// LaunchTenant is LaunchWrites.LaunchTenant.
func (s *Tables) LaunchTenant(ctx context.Context, id, from, to, run string, c Commerce) (*Tenant, error) {
	return s.change(ctx, id, "launch", func(cur *Tenant) (bson.D, error) {
		if cur.Status != from {
			return nil, nil
		}
		mark, err := "", error(nil)
		if run != "" || cur.LaunchGivenUp {
			mark, err = nextLaunch(cur)
		}
		return launchedUpdate(cur, to, mark, c, s.now()), err
	})
}

// LaunchAnnounced is LaunchWrites.LaunchAnnounced.
func (s *Tables) LaunchAnnounced(ctx context.Context, id, run string) error {
	_, err := s.change(ctx, id, "note the announced launch", func(cur *Tenant) (bson.D, error) {
		if cur.LaunchRun != run || cur.AnnounceBy == nil || cur.firstRunGivenUp() {
			return nil, nil
		}
		return announcedUpdate(), nil
	})
	return err
}

// TakeOverAnnouncement is LaunchWrites.TakeOverAnnouncement. Here a launch and
// its events are one transaction, so an announcement is missing only on a
// record that came from the documents, or after an application of the order that
// the outbox refused (ErrCartNotSent).
func (s *Tables) TakeOverAnnouncement(ctx context.Context, id, launched string, c Commerce) (*Tenant, error) {
	missing := false
	t, err := s.change(ctx, id, "take over the announcement", func(cur *Tenant) (bson.D, error) {
		now := s.now()
		missing = cur.Status == launched && cur.AnnounceBy != nil
		if !missing || !s.unannounced.overdue(id, cur.AnnounceClaim, now) {
			return nil, nil
		}
		mark, err := nextLaunch(cur)
		return takenOverUpdate(cur, launched, mark, c, now), err
	})
	if err == nil && (t != nil || !missing) {
		s.unannounced.forget(id)
	}
	return t, err
}

// TakeBackLaunch is LaunchWrites.TakeBackLaunch.
func (s *Tables) TakeBackLaunch(ctx context.Context, t *Tenant, to, reason string) (bool, error) {
	back, err := s.change(ctx, t.ID, "take back the launch", func(cur *Tenant) (bson.D, error) {
		if cur.Status != t.Status || cur.LaunchRun != t.LaunchRun || cur.AnnounceClaim != t.AnnounceClaim || cur.AnnounceBy == nil {
			return nil, nil
		}
		return takenBackUpdate(to, reason, s.now()), nil
	})
	return back != nil, err
}

// EndLaunch is LaunchWrites.EndLaunch.
func (s *Tables) EndLaunch(ctx context.Context, id, from, run, to, reason string) (bool, error) {
	t, err := s.change(ctx, id, "end the launch", func(cur *Tenant) (bson.D, error) {
		if cur.Status != from || cur.LaunchRun != run {
			return nil, nil
		}
		return endedUpdate(cur, to, reason, s.now()), nil
	})
	return t != nil, err
}

// GiveUpLaunch is LaunchWrites.GiveUpLaunch.
func (s *Tables) GiveUpLaunch(ctx context.Context, id, run, reason string, is LaunchStatuses) (string, error) {
	status := ""
	t, err := s.change(ctx, id, "give up the launch", func(cur *Tenant) (update bson.D, err error) {
		if cur.Status != is.Launched && cur.Status != is.Unpaid || cur.LaunchRun != run {
			return nil, nil
		}
		status, update = givenUpUpdate(cur, run, reason, is, s.now())
		return update, nil
	})
	if err != nil || t == nil {
		return "", err
	}
	return status, nil
}

// CorrectOwner is Organizations.CorrectOwner.
func (s *Tables) CorrectOwner(ctx context.Context, t *Tenant, address string, c Commerce, is LaunchStatuses, send Announce) (*Tenant, error) {
	return CorrectOwner(ctx, corrections{s}, t, address, c, is, send)
}

// corrections is CorrectionRecords on the tables: its CorrectOwner is one write
// of the correction that Organizations.CorrectOwner is.
type corrections struct{ *Tables }

// CorrectOwner is CorrectionRecords.CorrectOwner.
func (s corrections) CorrectOwner(ctx context.Context, id, from, refused, address, to, run string, c Commerce) (*Tenant, error) {
	return s.change(ctx, id, "correct the owner's address", func(cur *Tenant) (bson.D, error) {
		if cur.Status != from || cur.OwnerEmail != refused {
			return nil, nil
		}
		mark, err := "", error(nil)
		if run != "" {
			mark, err = nextLaunch(cur)
		}
		return correctOwnerUpdate(cur, address, to, mark, c, s.now()), err
	})
}
