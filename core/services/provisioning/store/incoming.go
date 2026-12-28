package store

import (
	"context"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Incoming remembers an event this service received, under the event's own id.
// A broker delivers an event again when it did not hear that it is done; the
// record then says so, and the effect is not repeated.
//
// The write that marks the event done stores the answer it owes, so there is no
// done event whose answer is unknown.
type Incoming struct {
	ID string `bson:"_id"`
	// Org is the Organization the event is about, by its own id: a slug can be
	// given to another Organization later.
	Org  string `bson:"org"`
	Type string `bson:"type"`
	// Event is the event itself. It is kept until the event is done, no longer:
	// it may name a person.
	Event      []byte     `bson:"event,omitempty"`
	Done       bool       `bson:"done"`
	ReceivedAt time.Time  `bson:"received_at"`
	DoneAt     *time.Time `bson:"done_at,omitempty"`
	// Answer is the event this record still owes the broker (see Outgoing).
	Answer *Outgoing `bson:"answer,omitempty"`
}

func nowUTC() time.Time { return time.Now().UTC() }

func (s *Store) incoming() *mongo.Collection { return s.db.Collection("incoming_events") }

// TakeIncoming stores the event, or returns what is stored under its id.
func (s *Store) TakeIncoming(ctx context.Context, in Incoming) (Incoming, error) {
	in.ReceivedAt = nowUTC()
	_, err := s.incoming().InsertOne(ctx, in)
	if err == nil {
		return in, nil
	}
	if !mongo.IsDuplicateKeyError(err) {
		return in, fmt.Errorf("store: take event %s: %w", in.ID, err)
	}
	var stored Incoming
	if err := s.incoming().FindOne(ctx, bson.D{{Key: "_id", Value: in.ID}}).Decode(&stored); err != nil {
		return in, fmt.Errorf("store: read event %s: %w", in.ID, err)
	}
	return stored, nil
}

// EndIncoming marks the event done and stores its answer; nil: it has none.
// Done once is done: a second call changes nothing.
func (s *Store) EndIncoming(ctx context.Context, id string, answer *Outgoing) error {
	set := bson.D{{Key: "done", Value: true}, {Key: "done_at", Value: nowUTC()}}
	if answer != nil {
		set = append(set, bson.E{Key: string(IncomingAnswer), Value: answer}, bson.E{Key: IncomingAnswer.mark(), Value: markOf(answer)})
	}
	_, err := s.incoming().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "done", Value: false}},
		bson.D{{Key: "$set", Value: set}, {Key: "$unset", Value: bson.D{{Key: "event", Value: ""}}}},
	)
	if err != nil {
		return fmt.Errorf("store: end event %s: %w", id, err)
	}
	return nil
}

// OpenIncoming returns the events received before the given time that are not
// done.
func (s *Store) OpenIncoming(ctx context.Context, before time.Time) ([]Incoming, error) {
	cursor, err := s.incoming().Find(ctx, bson.D{
		{Key: "done", Value: false}, {Key: "received_at", Value: bson.D{{Key: "$lt", Value: before}}},
	})
	if err != nil {
		return nil, fmt.Errorf("store: list open events: %w", err)
	}
	var open []Incoming
	if err := cursor.All(ctx, &open); err != nil {
		return nil, fmt.Errorf("store: read open events: %w", err)
	}
	return open, nil
}

// ReceivedFor says whether an event of the type was received for the
// Organization, done or not.
func (s *Store) ReceivedFor(ctx context.Context, org, eventType string) (bool, error) {
	n, err := s.incoming().CountDocuments(ctx, bson.D{{Key: "org", Value: org}, {Key: "type", Value: eventType}})
	if err != nil {
		return false, fmt.Errorf("store: look for %s of %s: %w", eventType, org, err)
	}
	return n > 0, nil
}

// ForgetIncoming deletes the events that were done before the given time and
// whose answer is sent.
func (s *Store) ForgetIncoming(ctx context.Context, before time.Time) error {
	_, err := s.incoming().DeleteMany(ctx, bson.D{
		{Key: "done", Value: true},
		{Key: "done_at", Value: bson.D{{Key: "$lt", Value: before}}},
		{Key: string(IncomingAnswer), Value: bson.D{{Key: "$exists", Value: false}}},
	})
	if err != nil {
		return fmt.Errorf("store: forget events: %w", err)
	}
	return nil
}
