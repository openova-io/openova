package store

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// copyOf returns a copy of the record that shares no list and no map with it.
func copyOf(t *Tenant) (*Tenant, error) {
	raw, err := bson.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("store: copy the record: %w", err)
	}
	var c Tenant
	if err := bson.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("store: copy the record: %w", err)
	}
	return &c, nil
}

// appFields are what the record holds about its apps (app_requests.go).
var appFields = []string{"apps", "app_states", "app_requests", "app_ended", "app_undos"}

// changedFields is the update that makes the record before into after. It names
// only the fields that differ, so a change leaves every other field alone, and
// it removes a field that is empty now and is not stored when it is empty: a
// plain $set of the whole record would leave the old value there. The subdomain
// is always named: a stored one that is not the slug is read as the slug
// (Tenant.UnmarshalBSON), so the difference does not show here. For the same
// reason the five fields of an app are named together when a request was read as
// taken back: one of them alone would leave the others with the lost request.
func changedFields(before, after *Tenant) bson.D {
	set, unset := bson.D{}, bson.D{}
	b, a := reflect.ValueOf(before).Elem(), reflect.ValueOf(after).Elem()
	for i := range a.NumField() {
		name, options, _ := strings.Cut(a.Type().Field(i).Tag.Get("bson"), ",")
		if name == "" || name == "-" || name == "_id" {
			continue
		}
		value := a.Field(i)
		always := name == "updated_at" || name == "version" || name == "subdomain" ||
			after.lostRequest && slices.Contains(appFields, name)
		if !always && reflect.DeepEqual(b.Field(i).Interface(), value.Interface()) {
			continue
		}
		if strings.Contains(options, "omitempty") && isEmpty(value) {
			unset = append(unset, bson.E{Key: name, Value: ""})
			continue
		}
		set = append(set, bson.E{Key: name, Value: value.Interface()})
	}
	update := bson.D{{Key: "$set", Value: set}}
	if len(unset) > 0 {
		update = append(update, bson.E{Key: "$unset", Value: unset})
	}
	return update
}

func isEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	default:
		return v.IsZero()
	}
}
