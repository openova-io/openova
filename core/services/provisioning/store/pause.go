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

// Pause says when the events of one Organization are tried again after a
// refusal. It is a row of its own and not a part of the event's: a change of a
// row writes the whole row, and a pause that is written late would make an event
// wait again that has left. A Pause counts only for the event it names, so one
// that stays behind holds nothing up, and an earlier version of the service does
// not know it.
type Pause struct {
	Organization string `bson:"_id"`
	// Event is the id of the event that was refused: the oldest one that waits.
	Event string `bson:"event"`
	// Tries is how many times in a row it was refused.
	Tries int       `bson:"tries"`
	Until time.Time `bson:"until"`
}

func (s *Store) pauses() *mongo.Collection { return s.db.Collection("outgoing_pauses") }

// PauseOf returns the pause of an Organization, or nil.
func (s *Store) PauseOf(ctx context.Context, organization string) (*Pause, error) {
	var p Pause
	err := s.pauses().FindOne(ctx, bson.D{{Key: "_id", Value: organization}}).Decode(&p)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read the pause of %s: %w", organization, err)
	}
	return &p, nil
}

// KeepPause writes the pause of an Organization over the one before it.
func (s *Store) KeepPause(ctx context.Context, p Pause) error {
	_, err := s.pauses().ReplaceOne(ctx, bson.D{{Key: "_id", Value: p.Organization}}, p, options.Replace().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("store: keep the pause of %s: %w", p.Organization, err)
	}
	return nil
}

// EndPause removes the pause of an Organization. None is no error.
func (s *Store) EndPause(ctx context.Context, organization string) error {
	if _, err := s.pauses().DeleteOne(ctx, bson.D{{Key: "_id", Value: organization}}); err != nil {
		return fmt.Errorf("store: end the pause of %s: %w", organization, err)
	}
	return nil
}

// OldestWaiting is when the oldest waiting event was recorded; zero: none waits.
func (s *Store) OldestWaiting(ctx context.Context) (time.Time, error) {
	var row Outgoing
	err := s.outgoing().FindOne(ctx, theWaiting(), options.FindOne().
		SetSort(bson.D{{Key: "created_at", Value: 1}}).
		SetProjection(bson.D{{Key: "created_at", Value: 1}})).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("store: look for the oldest waiting event: %w", err)
	}
	return row.CreatedAt, nil
}
