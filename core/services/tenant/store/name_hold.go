package store

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// TenantsBySlug returns every record that has the name slug. There is more than
// one only while two orders of the same moment sort out whose name it is; the
// oldest is the first.
func (s *Store) TenantsBySlug(ctx context.Context, slug string) ([]Tenant, error) {
	named, err := findAll[Tenant](ctx, s.tenants(), bson.D{{Key: "slug", Value: slug}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store: read the records named %s: %w", slug, err)
	}
	return named, nil
}

// EndOrder removes the record id with its member rows, but only while it has
// the status `is`, was not changed after `unchangedSince` and carries no mark
// of a launch. false: it is no longer such a record (it was paid or placed
// again), and nothing was removed.
func (s *Store) EndOrder(ctx context.Context, id, is string, unchangedSince time.Time) (bool, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return false, err
	}
	defer o.Release()
	return o.EndOrder(ctx, id, is, unchangedSince)
}

// EndOrder is Store.EndOrder under the held lock. The record goes first, unlike
// in DeleteTenant: only its condition says that the member rows may go. Rows
// that a failure leaves behind open nothing, because no other Organization gets
// the id.
func (o *LockedOrganization) EndOrder(ctx context.Context, id, is string, unchangedSince time.Time) (bool, error) {
	if err := o.holds(id); err != nil {
		return false, err
	}
	ended, err := o.change(ctx, unlaunchedFilter(id, is, unchangedSince), func(ctx context.Context, c fencedChange) (bool, error) {
		res, err := o.store.tenants().DeleteOne(ctx, c.filter)
		if err != nil {
			return false, err
		}
		return res.DeletedCount > 0, nil
	})
	if err != nil {
		return false, fmt.Errorf("store: end the order %s: %w", id, err)
	}
	if !ended {
		return false, nil
	}
	if _, _, err := o.deleteMembersWithoutTenant(ctx, id); err != nil {
		return true, err
	}
	// A late write finds no record any more, so its version need not stay closed.
	if _, err := o.store.tenants().DeleteMany(ctx, bson.D{{Key: "closed_for", Value: id}}); err != nil {
		return true, fmt.Errorf("store: delete the closed versions of the order %s: %w", id, err)
	}
	return true, nil
}

// unlaunchedFilter: billing launches what is paid, so an order with any mark of
// a launch was paid, also when it waits at the unpaid status again.
func unlaunchedFilter(id, is string, unchangedSince time.Time) bson.D {
	absent := bson.D{{Key: "$exists", Value: false}}
	return bson.D{
		{Key: "_id", Value: id},
		{Key: "status", Value: is},
		{Key: "updated_at", Value: bson.D{{Key: "$lte", Value: unchangedSince}}},
		{Key: "launch_given_up", Value: absent},
		{Key: "launch_run", Value: absent},
		{Key: "failure_reason", Value: absent},
	}
}

// LaunchedOnce says that the record carries a mark of a launch, see
// unlaunchedFilter.
func (t *Tenant) LaunchedOnce() bool {
	return t.LaunchGivenUp || t.LaunchRun != "" || t.FailureReason != ""
}
