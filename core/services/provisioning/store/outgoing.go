package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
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
// map or list. Beside it, and only while an event waits there, stands its mark
// (waits), written and removed in the same write as the event: ListOutgoing
// finds the waiting events by the index of the mark.
type Outgoing struct {
	// ID is the event's own id. The broker drops a second copy by it, and a
	// send clears only the event it sent.
	ID string `bson:"id"`
	// Org is the Organization the event is about. The events of one
	// Organization leave in the order of Seq.
	Org string `bson:"org"`
	// Seq is the event's place among the Organization's events (NextSequence).
	Seq int64 `bson:"seq"`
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
	// IncomingAnswer holds the answer to an incoming event (Incoming).
	IncomingAnswer Slot = "answer"
)

var slots = []Slot{ProvisionOutgoingStart, ProvisionOutgoingEnd, JobOutgoing, IncomingAnswer}

// waits is the value of every mark. "The mark is waits" is true in any store.
// The installed one, however, reads every document of the collection for
// "$exists", for a field inside another one, and for an ordinary value: it asks
// its database by an index only for a whole number above 2^53-1.
const waits int64 = math.MaxInt64

func (slot Slot) mark() string { return string(slot) + "_waits" }

func markOf(out *Outgoing) int64 {
	if out == nil {
		return 0
	}
	return waits
}

// Pending is one event that still waits, with the record it waits in.
type Pending struct {
	RecordID string
	Slot     Slot
	Event    Outgoing
}

// ErrNoRecord is returned for a change of a record that does not exist.
var ErrNoRecord = errors.New("store: the record does not exist")

// withoutOutgoing is what an ordinary update writes: the slots are left out of
// the write. A record read a moment ago may still carry an event that has
// since been sent, and writing it back would send it again.
func (j *Job) withoutOutgoing() *Job {
	c := *j
	c.Outgoing, c.OutgoingWaits = nil, 0
	return &c
}

// marked is what an insert or an end writes: the mark follows the slot.
func (j *Job) marked() *Job {
	c := *j
	c.OutgoingWaits = markOf(c.Outgoing)
	return &c
}

func (p *Provision) withoutOutgoing() *Provision {
	c := *p
	c.OutgoingStart, c.OutgoingStartWaits = nil, 0
	c.OutgoingEnd, c.OutgoingEndWaits = nil, 0
	return &c
}

func (p *Provision) marked() *Provision {
	c := *p
	c.OutgoingStartWaits, c.OutgoingEndWaits = markOf(c.OutgoingStart), markOf(c.OutgoingEnd)
	return &c
}

// EnsureOutgoingIndexes creates the index of every mark. Safe to call at every
// start.
func (s *Store) EnsureOutgoingIndexes(ctx context.Context) error {
	for _, slot := range slots {
		if _, err := s.slotCollection(slot).Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: slot.mark(), Value: 1}},
			Options: options.Index().SetName(slot.mark()),
		}); err != nil {
			return fmt.Errorf("store: ensure the index of the waiting %s events: %w", slot, err)
		}
	}
	return nil
}

// NextSequence gives the next number of the Organization's outgoing events.
// The caller takes it right before the write that stores the event, and lets
// no other write of that Organization come between.
//
// No number is given twice, also not to two processes that ask at once: a
// number belongs to whoever inserts its document in `outgoing_numbers`, and the
// key of a document is unique in the database itself. An update could not
// promise that: the installed document store reads, adds and writes in separate
// steps. Those documents stay: a removed one could be inserted again by a
// process that read `last` before.
//
// `last` in `outgoing_sequences` only says where to begin. It may lag behind,
// which costs one more insert per number, and is never ahead of the numbers
// given: every number up to it is taken.
func (s *Store) NextSequence(ctx context.Context, org string) (int64, error) {
	var begin struct {
		Last int64 `bson:"last"`
	}
	sequences, key := s.db.Collection("outgoing_sequences"), bson.D{{Key: "_id", Value: org}}
	if err := sequences.FindOne(ctx, key).Decode(&begin); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return 0, fmt.Errorf("store: next sequence of %s: %w", org, err)
	}
	for n := begin.Last + 1; ; n++ {
		_, err := s.db.Collection("outgoing_numbers").InsertOne(ctx,
			bson.D{{Key: "_id", Value: fmt.Sprintf("%s/%d", org, n)}})
		if mongo.IsDuplicateKeyError(err) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("store: next sequence of %s: %w", org, err)
		}
		if _, err := sequences.UpdateOne(ctx, key,
			bson.D{{Key: "$max", Value: bson.D{{Key: "last", Value: n}}}},
			options.UpdateOne().SetUpsert(true),
		); err != nil {
			slog.Warn("the next number of an Organization's events is searched from an earlier one", "org", org, "number", n, "error", err)
		}
		return n, nil
	}
}

// EndJob writes the Job and, in the same write, the event that announces its
// end. When the write arrives and only its confirmation is lost, the caller
// comes again: the Job then remembers the event's id, and nothing is written a
// second time, also when the event has been sent and cleared since.
func (s *Store) EndJob(ctx context.Context, id string, j *Job, out Outgoing) error {
	c := j.withoutOutgoing()
	c.Outgoing, c.Announced = &out, out.ID
	c.UpdatedAt = nowUTC()
	j.UpdatedAt = c.UpdatedAt
	return endOnce(ctx, s.jobs(), id, out.ID, c.marked())
}

// EndProvision is EndJob for a Provision.
func (s *Store) EndProvision(ctx context.Context, id string, p *Provision, out Outgoing) error {
	c := p.withoutOutgoing()
	c.OutgoingEnd, c.Announced = &out, out.ID
	c.UpdatedAt = nowUTC()
	p.UpdatedAt = c.UpdatedAt
	return endOnce(ctx, s.provisions(), id, out.ID, c.marked())
}

func endOnce(ctx context.Context, col *mongo.Collection, id, eventID string, doc any) error {
	res, err := col.UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "announced", Value: bson.D{{Key: "$ne", Value: eventID}}}},
		bson.D{{Key: "$set", Value: doc}},
	)
	if err != nil {
		return fmt.Errorf("store: end %s %s: %w", col.Name(), id, err)
	}
	if res.MatchedCount > 0 {
		return nil
	}
	n, err := col.CountDocuments(ctx, bson.D{{Key: "_id", Value: id}})
	if err != nil {
		return fmt.Errorf("store: end %s %s: %w", col.Name(), id, err)
	}
	if n == 0 {
		return fmt.Errorf("end %s %s: %w", col.Name(), id, ErrNoRecord)
	}
	return nil
}

func (s *Store) slotCollection(slot Slot) *mongo.Collection {
	switch slot {
	case JobOutgoing:
		return s.jobs()
	case IncomingAnswer:
		return s.incoming()
	default:
		return s.provisions()
	}
}

// ClearOutgoing removes a sent event from its record. It names the event, so
// it never removes another one that took the slot since. No match is no error.
func (s *Store) ClearOutgoing(ctx context.Context, p Pending) error {
	_, err := s.slotCollection(p.Slot).UpdateOne(ctx,
		bson.D{{Key: "_id", Value: p.RecordID}, {Key: string(p.Slot) + ".id", Value: p.Event.ID}},
		bson.D{{Key: "$unset", Value: bson.D{{Key: string(p.Slot), Value: ""}, {Key: p.Slot.mark(), Value: ""}}}},
	)
	if err != nil {
		return fmt.Errorf("store: clear outgoing event %s of %s: %w", p.Event.ID, p.RecordID, err)
	}
	return nil
}

// ListOutgoing returns the events of the Organization that still wait, oldest
// first; an empty org returns those of every Organization. An entry that
// cannot be read is logged and left out: it must not hold back the others. The
// time it takes follows the number of waiting events, not of the records.
func (s *Store) ListOutgoing(ctx context.Context, org string) ([]Pending, error) {
	var pending []Pending
	for _, slot := range slots {
		filter := bson.D{{Key: slot.mark(), Value: waits}}
		if org != "" {
			filter = append(filter, bson.E{Key: string(slot) + ".org", Value: org})
		}
		cursor, err := s.slotCollection(slot).Find(ctx, filter,
			options.Find().SetProjection(bson.D{{Key: string(slot), Value: 1}}))
		if err != nil {
			return nil, fmt.Errorf("store: list %s events: %w", slot, err)
		}
		for cursor.Next(ctx) {
			p := Pending{Slot: slot}
			p.RecordID, _ = cursor.Current.Lookup("_id").StringValueOK()
			if err := cursor.Current.Lookup(string(slot)).Unmarshal(&p.Event); err != nil || p.RecordID == "" {
				slog.Error("a stored outgoing event cannot be read; it stays in its record", "record", p.RecordID, "slot", slot, "error", err)
				continue
			}
			pending = append(pending, p)
		}
		err = cursor.Err()
		_ = cursor.Close(ctx)
		if err != nil {
			return nil, fmt.Errorf("store: list %s events: %w", slot, err)
		}
	}
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Event.Seq < pending[j].Event.Seq })
	return pending, nil
}
