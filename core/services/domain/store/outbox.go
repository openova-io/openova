package store

// outbox.go: the event of a registered domain, kept in the domain's own
// document until it is sent.
//
// The document store writes one document at a time and has no transaction over
// two, so the event_outbox table of the PostgreSQL services has no counterpart
// here: the domain's document holds its event in the field `outgoing`, and the
// one write of the document is the transaction. outbox.Relay sends the event
// and the field is removed after the bus acknowledged it. A domain that is
// deleted before that takes its event with it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/shared/outbox"
)

// SubjectRegistered is the subject of the event of a registered domain.
const SubjectRegistered = "catalyst.domain.registered"

var _ outbox.Store = (*Store)(nil)

// registration is the document of a domain whose event is not yet sent.
type registration struct {
	Domain   `bson:",inline"`
	Outgoing *outgoing `bson:"outgoing,omitempty"`
}

// outgoing is the event; what it is about is the document's tenant_id.
type outgoing struct {
	ID        string    `bson:"id"`
	Subject   string    `bson:"subject"`
	Payload   string    `bson:"payload"`
	CreatedAt time.Time `bson:"created_at"`
	Attempts  int       `bson:"attempts"`
	LastError string    `bson:"last_error"`
}

// newRegistration returns d's document with its event. An event the relay could
// never send is refused here, before anything is written.
func newRegistration(d *Domain) (*registration, error) {
	payload, err := json.Marshal(d)
	if err != nil {
		return nil, fmt.Errorf("store: create domain: encode the event: %w", err)
	}
	event, err := outbox.NewForOrganization(SubjectRegistered, d.TenantID, payload)
	if err != nil {
		return nil, fmt.Errorf("store: create domain: %w", err)
	}
	return &registration{Domain: *d, Outgoing: &outgoing{
		ID:        event.ID,
		Subject:   event.Subject,
		Payload:   string(event.Payload),
		CreatedAt: event.CreatedAt,
	}}, nil
}

// event returns the document's event as the relay sends it.
func (r *registration) event() outbox.Event {
	return outbox.Event{
		ID:        r.Outgoing.ID,
		Subject:   r.Outgoing.Subject,
		CESubject: r.TenantID,
		Payload:   json.RawMessage(r.Outgoing.Payload),
		CreatedAt: r.Outgoing.CreatedAt,
		Attempts:  r.Outgoing.Attempts,
	}
}

// ListDueOutbox returns the events not yet sent, the oldest domain first.
func (s *Store) ListDueOutbox(ctx context.Context, limit int) ([]outbox.Event, error) {
	cursor, err := s.domains().Find(ctx,
		bson.D{{Key: "outgoing", Value: bson.D{{Key: "$exists", Value: true}}}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit)))
	if err != nil {
		return nil, fmt.Errorf("store: list due events: %w", err)
	}
	var due []registration
	if err := cursor.All(ctx, &due); err != nil {
		return nil, fmt.Errorf("store: decode due events: %w", err)
	}
	out := make([]outbox.Event, 0, len(due))
	for i := range due {
		if due[i].Outgoing != nil {
			out = append(out, due[i].event())
		}
	}
	return out, nil
}

// MarkOutboxPublished removes the event the bus acknowledged.
func (s *Store) MarkOutboxPublished(ctx context.Context, id string) error {
	err := s.changeEvent(ctx, id, bson.D{{Key: "$unset", Value: bson.D{{Key: "outgoing", Value: ""}}}})
	if err != nil {
		return fmt.Errorf("store: mark event %s published: %w", id, err)
	}
	return nil
}

// RecordOutboxFailure counts a failed sending and keeps its reason.
func (s *Store) RecordOutboxFailure(ctx context.Context, id, reason string) error {
	err := s.changeEvent(ctx, id, bson.D{
		{Key: "$inc", Value: bson.D{{Key: "outgoing.attempts", Value: 1}}},
		{Key: "$set", Value: bson.D{{Key: "outgoing.last_error", Value: reason}}},
	})
	if err != nil {
		return fmt.Errorf("store: record the failure of event %s: %w", id, err)
	}
	return nil
}

// changeEvent writes update to the document that holds the event id. The event
// shares its document with the domain, and the database writes a document back
// whole, so this change waits for its turn like every other change of the domain
// (domain_lock.go): without it, the result of a DNS check written at the same
// moment would be lost. updated_at stays, so a check that runs is not disturbed.
//
// An event that is gone, with its domain or without, is no error.
func (s *Store) changeEvent(ctx context.Context, id string, update bson.D) error {
	var holder struct {
		ID string `bson:"_id"`
	}
	err := s.domains().FindOne(ctx, bson.D{{Key: "outgoing.id", Value: id}},
		options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}})).Decode(&holder)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	if err != nil {
		return err
	}
	ctx, done, err := s.beginChange(ctx, holder.ID)
	if err != nil {
		return err
	}
	defer done()
	_, err = s.domains().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: holder.ID}, {Key: "outgoing.id", Value: id}}, update)
	return err
}
