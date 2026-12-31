package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// A change of an Organization's record holds also between two processes.
//
// Every change raises the version of the record and names the version it read
// as a condition (compare-and-set). The deployed document database checks a
// condition and writes the record in two steps, so the condition alone lets
// two writers in the same moment through. What it does keep, by a unique
// index, is that one id is inserted once. So a change first claims the version
// it is going to write by inserting that number (tenant_changes); of two
// changes that read the same version one gets the claim, the other waits and
// reads again. The condition on the version covers what a claim cannot: a
// change that read long ago and claims a number that was used and tidied away
// meanwhile finds another version in the record and reads again.
//
// A claim whose owner ended is passed over after claimLife. That its write no
// longer comes is not a matter of time: the database refuses it from then on
// (closed_version.go). The times below only say how long one waits for another,
// each measured by one clock; At is for the reader of the row.
const (
	// writeLimit bounds everything from the claim to the answer of the write.
	writeLimit = 5 * time.Second
	// readLimit bounds one read before the claim.
	readLimit = 5 * time.Second
	// claimLife is how long a claim holds others off when its owner ended, or
	// never learned what became of its write.
	claimLife = 30 * time.Second
	// The pause before a change looks again at a record another one is changing.
	firstPause, longestPause = 2 * time.Millisecond, 50 * time.Millisecond
)

// ErrAnotherChange says that the caller's time ended while another change of the
// same Organization had not. Nothing was written.
var ErrAnotherChange = errors.New("store: another change of the organization has not ended")

// errNothingToWrite is the answer of a write that decided to leave the record
// as it is. The change ends there, without an error.
var errNothingToWrite = errors.New("store: nothing to write")

// claim is one row of tenant_changes: somebody writes version N of the tenant.
type claim struct {
	ID       string    `bson:"_id"` // <tenant id>|<N>: the unique index decides
	TenantID string    `bson:"tenant_id"`
	N        int64     `bson:"n"`
	At       time.Time `bson:"at"`
}

func (s *Store) changes() *mongo.Collection { return s.db.Collection("tenant_changes") }

// seenClaims remembers when this process first saw the claim of another change.
// The zero value is ready.
type seenClaims struct {
	mu        sync.Mutex
	byTenants map[string]map[claimKey]time.Time
}

// claimKey names one claim: its number may be claimed again after it was tidied
// away.
type claimKey struct {
	id string
	at int64
}

// note takes the claims of a tenant as they are listed now and returns when
// each was seen first. What is no longer listed is forgotten.
func (s *seenClaims) note(tenantID string, claims []claim, now time.Time) []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.byTenants[tenantID]
	if len(claims) == 0 {
		delete(s.byTenants, tenantID)
		return nil
	}
	seen, first := map[claimKey]time.Time{}, make([]time.Time, len(claims))
	for i, c := range claims {
		key := claimKey{id: c.ID, at: c.At.UnixMilli()}
		at, known := before[key]
		if !known {
			at = now
		}
		seen[key], first[i] = at, at
	}
	if s.byTenants == nil {
		s.byTenants = map[string]map[claimKey]time.Time{}
	}
	s.byTenants[tenantID] = seen
	return first
}

// fencedChange is what the write of a change gets.
type fencedChange struct {
	current *Tenant // the record as it was read
	filter  bson.D  // the caller's condition and the version of current
	version int64   // the version the write leaves in the record
}

// key is the version_key of the write.
func (c fencedChange) key() string { return versionKey(c.current.ID, c.version) }

// raise adds the new version to an update.
func (c fencedChange) raise(update bson.D) bson.D {
	return withField(withField(update, "$set", "version", c.version), "$set", "version_key", c.key())
}

// withField returns the update with one field added to its operator op. The
// update itself stays as it is: a change that has to read again raises it once
// more.
func withField(update bson.D, op, key string, value any) bson.D {
	with := append(bson.D{}, update...)
	for i := range with {
		if fields, ok := with[i].Value.(bson.D); ok && with[i].Key == op {
			with[i].Value = append(append(bson.D{}, fields...), bson.E{Key: key, Value: value})
			return with
		}
	}
	return append(with, bson.E{Key: op, Value: bson.D{{Key: key, Value: value}}})
}

// detached gives a write its own time limit in place of its caller's: a caller
// who hangs up releases the lock, and a write that then still runs overlaps
// with the next change.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeLimit)
}

// change runs write for the record that fulfils filter, as the only change of
// that record. false: no record fulfils the filter and nothing was written.
//
// ctx is the caller's and bounds only the reading and the waiting. A wait that
// ends without its turn is an ErrAnotherChange, also when the end of the time
// reaches the database first and comes back as an error of its own, and also
// when the time was spent waiting for the lock. From the
// claim on the change has its own time limit: a caller who hangs up would
// otherwise leave a write behind that nobody waits for and nobody announces.
//
// An error therefore does not say that nothing was written. The claim then
// stays, and holds the next change off for a while; that one then closes the
// version, so a write that comes later still is refused.
func (o *LockedOrganization) change(ctx context.Context, filter bson.D,
	write func(context.Context, fencedChange) (bool, error)) (bool, error) {
	pause, began, told, waiting := firstPause, time.Now(), false, o.waited
	unread := func(err error) error {
		if waiting {
			return fmt.Errorf("%w: %w", ErrAnotherChange, err)
		}
		return err
	}
	for {
		cur, err := o.read(ctx, filter)
		if err != nil {
			return false, unread(err)
		}
		if cur == nil {
			return false, nil
		}
		next, busy, err := o.nextVersion(ctx, cur.Version)
		if err != nil {
			return false, unread(err)
		}
		if !busy {
			c := fencedChange{current: cur, filter: fence(filter, cur.Version), version: next}
			done, err := o.claimAndWrite(ctx, c, write)
			if done || err != nil {
				return done, err
			}
		}
		waiting = true
		if waited := time.Since(began); waited > writeLimit && !told {
			told = true
			slog.Warn("store: another change of this organization has not ended in time; waiting for it",
				"tenant_id", o.id, "waited", waited.Round(time.Second).String())
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("%w: organization %s: %w", ErrAnotherChange, o.id, ctx.Err())
		case <-time.After(pause):
			pause = min(2*pause, longestPause)
		}
	}
}

// claimAndWrite is one attempt. false: another change was first.
func (o *LockedOrganization) claimAndWrite(ctx context.Context, c fencedChange,
	write func(context.Context, fencedChange) (bool, error)) (bool, error) {
	if err := o.holds(o.id); err != nil {
		return false, err
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	_, err := o.store.changes().InsertOne(ctx, claim{
		ID:       versionKey(o.id, c.version),
		TenantID: o.id, N: c.version, At: time.Now().UTC(),
	})
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: claim a change of organization %s: %w", o.id, err)
	}
	done, err := write(ctx, c)
	if errors.Is(err, errNothingToWrite) {
		// The record keeps its version, so a claim that was passed over is
		// still needed: it says that its version is closed.
		_, _ = o.store.changes().DeleteOne(ctx, bson.D{{Key: "_id", Value: versionKey(o.id, c.version)}})
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// The write has its answer. A claim that cannot be removed now costs the
	// next change nothing (its number is not above the record's version), or
	// claimLife when the write did not fit.
	_, _ = o.store.changes().DeleteMany(ctx, bson.D{
		{Key: "tenant_id", Value: o.id},
		{Key: "n", Value: bson.D{{Key: "$lte", Value: c.version}}},
	})
	return done, nil
}

// asRead says under the claim whether the record still is the one the change
// read. A write of the record itself names c.filter and needs no question; one
// that also changes rows of another collection asks before the first of them,
// because those rows carry no version. While the claim stands nobody else
// changes the record, so the answer holds until the write ends.
func (o *LockedOrganization) asRead(ctx context.Context, c fencedChange) (bool, error) {
	t, err := o.read(ctx, c.filter)
	return t != nil, err
}

// read returns the record that fulfils filter, nil when none does.
func (o *LockedOrganization) read(ctx context.Context, filter bson.D) (*Tenant, error) {
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	var t Tenant
	err := o.store.tenants().FindOne(ctx, filter).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read organization %s before a change: %w", o.id, err)
	}
	return &t, nil
}

// nextVersion is the number a change of the record at version has to claim.
// busy: another change has claimed one and may still write, or has just written.
// Every claim it passes over is closed first.
func (o *LockedOrganization) nextVersion(ctx context.Context, version int64) (next int64, busy bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	cur, err := o.store.changes().Find(ctx, bson.D{
		{Key: "tenant_id", Value: o.id},
		{Key: "n", Value: bson.D{{Key: "$gt", Value: version}}},
	})
	if err != nil {
		return 0, false, fmt.Errorf("store: read the changes of organization %s: %w", o.id, err)
	}
	var claims []claim
	if err := cur.All(ctx, &claims); err != nil {
		return 0, false, fmt.Errorf("store: read the changes of organization %s: %w", o.id, err)
	}
	now := o.store.now()
	next, busy = nextClaim(version, claims, o.store.seen.note(o.id, claims, now), now)
	if len(claims) == 0 || busy {
		return next, busy, nil
	}
	for _, c := range claims {
		if closed, err := o.closeVersion(ctx, c.N); err != nil || !closed {
			return 0, true, err
		}
	}
	slog.Warn("store: a change of this organization was claimed and never finished; passing over it",
		"tenant_id", o.id, "version", version, "claims", len(claims))
	return next, false, nil
}

// nextClaim decides on the claims above version; seen[i] is when this process
// saw claims[i] first. Pure.
func nextClaim(version int64, claims []claim, seen []time.Time, now time.Time) (next int64, busy bool) {
	next = version + 1
	for i, c := range claims {
		if now.Sub(seen[i]) < claimLife {
			return 0, true
		}
		next = max(next, c.N+1)
	}
	return next, false
}

// fence adds the version that was read to a condition. A record nobody has
// changed since the version exists has none.
func fence(filter bson.D, version int64) bson.D { return withCount(filter, "version", version) }

// withCount adds to a condition that the counter key stands at n; a counter
// that never counted is absent.
func withCount(filter bson.D, key string, n int64) bson.D {
	var is any = n
	if n == 0 {
		is = bson.D{{Key: "$exists", Value: false}}
	}
	return append(append(bson.D{}, filter...), bson.E{Key: key, Value: is})
}
