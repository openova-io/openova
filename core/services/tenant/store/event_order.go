package store

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Events about an application arrive at least once and in no guaranteed order.
// appEventTimesField maps an application id to the time of the newest one
// applied to it, so that an older or repeated one can be told apart. The entry
// stays after a removal: it is the tombstone that keeps the removed application
// removed.
//
// It is read and written only in this file and is deliberately NOT part of the
// Tenant struct: the whole-document UpdateTenant would otherwise write a stale
// value back. An absent entry means "no event yet", so existing records need no
// migration. The events that end a launch need no time: they name the launch
// they are about (EndLaunch, GiveUpLaunch).
const appEventTimesField = "app_event_times"

// eventTime brings t to the precision the database stores (milliseconds), so
// that a repeated event compares equal to the recorded time.
func eventTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Millisecond)
}

// notYetAt matches a record whose field is absent or older than at.
func notYetAt(field string, at time.Time) bson.E {
	return bson.E{Key: field, Value: bson.D{{Key: "$not", Value: bson.D{{Key: "$gte", Value: at}}}}}
}

// The outcome of an install or uninstall that names its request needs no time
// either: the number decides (AppRequestEnded). The three methods below are for
// an outcome without one, from a provisioning service that does not send it yet.
// They also drop what the application would go back to, so that a request whose
// events were not taken does not undo the outcome afterwards.

// ApplyAppReady lists the application on the record and clears its in-flight
// state. Like the two methods after it, it returns false and changes nothing
// when an event of the same or a later time was already applied to this
// application, or when there is no such record.
func (s *Store) ApplyAppReady(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, tell, bson.D{
		{Key: "$addToSet", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}, {Key: "app_undos." + appID, Value: ""}}},
	})
}

// ApplyAppRemoved takes the application and its state off the record.
func (s *Store) ApplyAppRemoved(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, tell, bson.D{
		{Key: "$pull", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}, {Key: "app_undos." + appID, Value: ""}}},
	})
}

// ApplyAppFailed marks the application's state as failed.
func (s *Store) ApplyAppFailed(ctx context.Context, tenantID, appID string, at time.Time, tell ...AppResult) (bool, error) {
	return s.applyAppEvent(ctx, tenantID, appID, at, tell, bson.D{
		{Key: "$set", Value: bson.D{{Key: "app_states." + appID, Value: "failed"}}},
		{Key: "$unset", Value: bson.D{{Key: "app_undos." + appID, Value: ""}}},
	})
}

// applyAppEvent runs one conditional change for one application: the change
// itself, the event's time and the results that are to be told, or nothing.
func (s *Store) applyAppEvent(ctx context.Context, tenantID, appID string, at time.Time, tell []AppResult, update bson.D) (bool, error) {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return false, err
	}
	defer o.Release()
	if len(tell) > 0 {
		update = withField(update, "$push", "app_results", bson.D{{Key: "$each", Value: tell}})
	}
	at = eventTime(at)
	field := appEventTimesField + "." + appID
	applied, err := o.update(ctx, bson.D{{Key: "_id", Value: tenantID}, notYetAt(field, at)}, func(*Tenant) bson.D {
		return withField(withField(update, "$set", field, at), "$set", "updated_at", time.Now().UTC())
	})
	if err != nil {
		return false, fmt.Errorf("store: apply app event %s/%s: %w", tenantID, appID, err)
	}
	return applied, nil
}
