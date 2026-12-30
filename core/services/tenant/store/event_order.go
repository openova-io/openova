package store

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Events arrive at least once and in no guaranteed order. The two fields below
// record the time of the newest event a Tenant record has taken in, so that an
// older or repeated one can be told apart. They are read and written only in
// this file and in UpdateTenantStatus, and are deliberately NOT part of the
// Tenant struct: the whole-document UpdateTenant would otherwise write a stale
// value back. An absent field means "no event yet", so existing records need no
// migration.
const (
	// appEventTimesField maps an application id to the time of the newest
	// provisioning event applied to it. The entry stays after a removal: it is
	// the tombstone that keeps the removed application removed.
	appEventTimesField = "app_event_times"
	// statusEventTimeField is the time of the newest event, or of the newest
	// administrator's decision, that set the status.
	statusEventTimeField = "status_event_time"
)

// eventTime brings t to the precision the database stores (milliseconds), so
// that a repeated event compares equal to the recorded time.
func eventTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Millisecond)
}

// notYetAt matches a record whose field is absent or older than at. The database
// does not hold the comparison and the write together (see recordLocks): the
// caller holds the record's lock.
func notYetAt(field string, at time.Time) bson.E {
	return bson.E{Key: field, Value: bson.D{{Key: "$not", Value: bson.D{{Key: "$gte", Value: at}}}}}
}

// ApplyProvisionStatus sets the status an event reports. It returns false, and
// changes nothing, when the record already holds the outcome of an event of the
// same or a later time, when the Organization is deleted, or when there is no
// such record any more.
func (s *Store) ApplyProvisionStatus(ctx context.Context, id, status string, at time.Time) (bool, error) {
	defer s.locks.acquire(id)()
	at = eventTime(at)
	res, err := s.tenants().UpdateOne(ctx,
		bson.D{
			{Key: "_id", Value: id},
			{Key: "status", Value: bson.D{{Key: "$ne", Value: "deleted"}}},
			notYetAt(statusEventTimeField, at),
		},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "status", Value: status},
			{Key: statusEventTimeField, Value: at},
			{Key: "updated_at", Value: time.Now().UTC()},
		}}})
	if err != nil {
		return false, fmt.Errorf("store: apply provision status %s: %w", id, err)
	}
	return res.MatchedCount > 0, nil
}

// statusIsNewerThan reports whether an event or a decision of the same or a
// later time than at brought the Organization back or kept it. False when there
// is no record, and always false for the status "deleted": however late it was
// written, it asks for the removal and does not stop it. The caller holds the
// record's lock until it has acted on the answer.
func (s *Store) statusIsNewerThan(ctx context.Context, id string, at time.Time) (bool, error) {
	n, err := s.tenants().CountDocuments(ctx, bson.D{
		{Key: "_id", Value: id},
		{Key: "status", Value: bson.D{{Key: "$ne", Value: "deleted"}}},
		{Key: statusEventTimeField, Value: bson.D{{Key: "$gte", Value: eventTime(at)}}},
	})
	if err != nil {
		return false, fmt.Errorf("store: compare status time %s: %w", id, err)
	}
	return n > 0, nil
}

// ApplyAppReady lists the application on the record and clears its in-flight
// state. Like the two methods after it, it returns false and changes nothing
// when an event of the same or a later time was already applied to this
// application, or when there is no such record.
func (s *Store) ApplyAppReady(ctx context.Context, tenantID, appID string, at time.Time) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, bson.D{
		{Key: "$addToSet", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}}},
	})
}

// ApplyAppRemoved takes the application and its state off the record.
func (s *Store) ApplyAppRemoved(ctx context.Context, tenantID, appID string, at time.Time) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, bson.D{
		{Key: "$pull", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}}},
	})
}

// ApplyAppFailed marks the application's state as failed.
func (s *Store) ApplyAppFailed(ctx context.Context, tenantID, appID string, at time.Time) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, nil, bson.E{Key: "app_states." + appID, Value: "failed"})
}

// applyAppEvent runs one conditional update for one application: the change
// itself and the event's time, or nothing.
func (s *Store) applyAppEvent(ctx context.Context, tenantID, appID string, at time.Time, change bson.D, set ...bson.E) (bool, error) {
	defer s.locks.acquire(tenantID)()
	at = eventTime(at)
	field := appEventTimesField + "." + appID
	setFields := append(bson.D{
		{Key: field, Value: at},
		{Key: "updated_at", Value: time.Now().UTC()},
	}, set...)
	res, err := s.tenants().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: tenantID}, notYetAt(field, at)},
		append(change, bson.E{Key: "$set", Value: setFields}))
	if err != nil {
		return false, fmt.Errorf("store: apply app event %s/%s: %w", tenantID, appID, err)
	}
	return res.MatchedCount > 0, nil
}
