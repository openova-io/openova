package store

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Outgoing is an event that a state change of this service owes the broker.
//
// It is stored in the document of the record that changed, in the same write
// as the change: a write to one document is atomic, so there is no moment in
// which a Job is failed and nothing knows that its `provision.app_failed` was
// never accepted. The database speaks the MongoDB wire protocol and gives no
// transaction over two documents, so a separate table of outgoing events
// could not promise that.
//
// Each place an event can wait in is a field of its own and not an entry of a
// map or list: "does this field exist" is then one plain query.
type Outgoing struct {
	// ID is the event's own id. The broker drops a second copy by it, and a
	// send clears only the event it sent.
	ID string `bson:"id"`
	// Body is the event as it goes out.
	Body []byte `bson:"body"`
}

// Slot names the field of a record in which an outgoing event waits.
type Slot string

const (
	// JobOutgoing holds the outcome of a Job.
	JobOutgoing Slot = "outgoing"
	// ProvisionOutgoingStart holds `provision.started`.
	ProvisionOutgoingStart Slot = "outgoing_start"
	// ProvisionOutgoingEnd holds `provision.completed` or `provision.failed`.
	// It is apart from the start, so that an end never replaces a start that
	// still waits.
	ProvisionOutgoingEnd Slot = "outgoing_end"
)

// Pending is one event that still waits, with the record it waits in.
type Pending struct {
	RecordID string
	Slot     Slot
	Event    Outgoing
}

// withoutOutgoing is what an ordinary update writes: the slots are left out of
// the write. A record read a moment ago may still carry an event that has
// since been sent, and writing it back would send it again.
func (j *Job) withoutOutgoing() *Job {
	c := *j
	c.Outgoing = nil
	return &c
}

func (p *Provision) withoutOutgoing() *Provision {
	c := *p
	c.OutgoingStart, c.OutgoingEnd = nil, nil
	return &c
}

// EndJob writes the Job and, in the same write, the event that announces its end.
func (s *Store) EndJob(ctx context.Context, id string, j *Job, out Outgoing) error {
	c := j.withoutOutgoing()
	c.Outgoing = &out
	return s.setJob(ctx, id, j, c)
}

// EndProvision writes the Provision and, in the same write, the event that
// announces its end.
func (s *Store) EndProvision(ctx context.Context, id string, p *Provision, out Outgoing) error {
	c := p.withoutOutgoing()
	c.OutgoingEnd = &out
	return s.setProvision(ctx, id, p, c)
}

// ClearOutgoing removes a sent event from its record. It names the event, so
// it never removes another one that took the slot since. No match is no error.
func (s *Store) ClearOutgoing(ctx context.Context, p Pending) error {
	col := s.provisions()
	if p.Slot == JobOutgoing {
		col = s.jobs()
	}
	_, err := col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: p.RecordID}, {Key: string(p.Slot) + ".id", Value: p.Event.ID}},
		bson.D{{Key: "$unset", Value: bson.D{{Key: string(p.Slot), Value: ""}}}},
	)
	if err != nil {
		return fmt.Errorf("store: clear outgoing event %s of %s: %w", p.Event.ID, p.RecordID, err)
	}
	return nil
}

// ListOutgoing returns every event that still waits. The service reads it once
// when it starts: an event an earlier process stored and never sent.
func (s *Store) ListOutgoing(ctx context.Context) ([]Pending, error) {
	var pending []Pending
	add := func(id string, slot Slot, out *Outgoing) {
		if out != nil {
			pending = append(pending, Pending{RecordID: id, Slot: slot, Event: *out})
		}
	}
	waits := func(slot Slot) bson.D {
		return bson.D{{Key: string(slot), Value: bson.D{{Key: "$exists", Value: true}}}}
	}

	// The start comes before the end of the same Provision.
	for _, slot := range []Slot{ProvisionOutgoingStart, ProvisionOutgoingEnd} {
		cursor, err := s.provisions().Find(ctx, waits(slot))
		if err != nil {
			return nil, fmt.Errorf("store: list outgoing of provisions: %w", err)
		}
		var provisions []Provision
		if err := cursor.All(ctx, &provisions); err != nil {
			return nil, fmt.Errorf("store: decode outgoing of provisions: %w", err)
		}
		for i := range provisions {
			if slot == ProvisionOutgoingStart {
				add(provisions[i].ID, slot, provisions[i].OutgoingStart)
			} else {
				add(provisions[i].ID, slot, provisions[i].OutgoingEnd)
			}
		}
	}

	cursor, err := s.jobs().Find(ctx, waits(JobOutgoing))
	if err != nil {
		return nil, fmt.Errorf("store: list outgoing of jobs: %w", err)
	}
	var jobs []Job
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode outgoing of jobs: %w", err)
	}
	for i := range jobs {
		add(jobs[i].ID, JobOutgoing, jobs[i].Outgoing)
	}
	return pending, nil
}
