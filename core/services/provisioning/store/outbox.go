package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The outbox: an event this service owes others is a row of its own until the
// broker has accepted it (handlers/outbox.go sends it).
//
// What is atomic: the INSERT of the row, and nothing else. The document store
// has no transaction over two documents, and a change of a row is a read and a
// write of the whole row, which a second writer can undo. An insert cannot be
// undone that way, and the id refuses a second one. So the end of a Job or of a
// provision travels INSIDE the row of the event that tells it: both are kept, or
// neither. The write of that end to its own row follows from the outbox row and
// is repeated until it is done; so is the publish, and so is the mark that the
// event was sent.

// Outgoing is one event on its way out.
type Outgoing struct {
	// ID is the id of the event. It is made from what the event tells
	// (handlers.ending), so a second try to record the same thing changes nothing,
	// and the broker and the receivers know a copy by it.
	ID string `bson:"_id"`
	// Organization is the ordering boundary: its events leave in the order of Seq
	// and wait for each other, not for those of another Organization.
	Organization string `bson:"organization"`
	Seq          int64  `bson:"seq"`
	// Cause is the id of the received event that this one answers, if any. The
	// received one is acknowledged once no answer to it waits.
	Cause string `bson:"cause,omitempty"`
	// Waiting is there until the event was sent, or withdrawn (Outcome). Mark is
	// there as long, and the waiting rows are found by it (waits).
	Waiting bool   `bson:"waiting,omitempty"`
	Mark    int64  `bson:"mark,omitempty"`
	Outcome string `bson:"outcome,omitempty"`
	// Body is the event and the end it tells. It goes when the row is finished:
	// what stays is the proof that this was said, without anybody's data.
	Body []byte `bson:"body,omitempty"`

	CreatedAt  time.Time `bson:"created_at"`
	FinishedAt time.Time `bson:"finished_at,omitempty"`

	OutgoingBody `bson:"-"`
}

// OutgoingBody is what Body holds.
type OutgoingBody struct {
	Event     []byte     `bson:"event"`               // the envelope, as JSON
	Job       *Job       `bson:"job,omitempty"`       // the Job as it ended
	Provision *Provision `bson:"provision,omitempty"` // the provision as it ended
}

// How an outbox row ends.
const (
	OutgoingSent      = "sent"      // the broker accepted the event
	OutgoingWithdrawn = "withdrawn" // the end it tells was not the end: refused or replaced
)

// waits is the Mark of a waiting row. FerretDB on PostgreSQL answers a condition
// from an index only when it is an equality with a whole number above 2^53, and
// reads the whole collection for every other one, true and a text among them. So
// the waiting rows are found as fast among a million finished ones as among ten.
const waits int64 = math.MaxInt64

// theWaiting is the condition of a waiting row. Waiting decides: an earlier
// version that runs beside this one, or again, finishes a row and leaves its Mark.
func theWaiting(more ...bson.E) bson.D {
	return append(bson.D{{Key: "mark", Value: waits}, {Key: "waiting", Value: true}}, more...)
}

func (s *Store) outgoing() *mongo.Collection { return s.db.Collection("outgoing_events") }

// MarkWaiting gives the waiting rows of an earlier version their Mark.
func (s *Store) MarkWaiting(ctx context.Context) error {
	_, err := s.outgoing().UpdateMany(ctx,
		bson.D{{Key: "waiting", Value: true}, {Key: "mark", Value: bson.D{{Key: "$exists", Value: false}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "mark", Value: waits}}}})
	if err != nil {
		return fmt.Errorf("store: mark the waiting events: %w", err)
	}
	return nil
}

// EnsureOutboxIndexes creates the index the waiting rows are found by, and the
// one that gives each order number of an Organization once. Safe to call at
// every start: index creation is idempotent.
func (s *Store) EnsureOutboxIndexes(ctx context.Context) error {
	if _, err := s.outgoing().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "mark", Value: 1}},
		Options: options.Index().SetName("waiting_mark"),
	}); err != nil {
		return fmt.Errorf("store: ensure outbox indexes: %w", err)
	}
	if err := s.MarkWaiting(ctx); err != nil {
		return err
	}
	numbers := mongo.IndexModel{
		Keys:    bson.D{{Key: "organization", Value: 1}, {Key: "seq", Value: 1}},
		Options: options.Index().SetName("uniq_organization_seq").SetUnique(true),
	}
	_, err := s.outgoing().Indexes().CreateOne(ctx, numbers)
	if err != nil {
		// Rows from before this index may share a number.
		changed, sepErr := s.separateNumbers(ctx)
		if sepErr != nil || !changed {
			return fmt.Errorf("store: ensure outbox indexes: %w", errors.Join(err, sepErr))
		}
		if _, err = s.outgoing().Indexes().CreateOne(ctx, numbers); err != nil {
			return fmt.Errorf("store: ensure outbox indexes: %w", err)
		}
	}
	return nil
}

// separateNumbers gives the later one of two rows with the same number the next
// one, and reports whether there were any.
func (s *Store) separateNumbers(ctx context.Context) (changed bool, err error) {
	cursor, err := s.outgoing().Find(ctx, bson.D{},
		options.Find().SetProjection(bson.D{{Key: "organization", Value: 1}, {Key: "seq", Value: 1}}))
	if err != nil {
		return false, fmt.Errorf("store: read the order numbers: %w", err)
	}
	var rows []Outgoing
	if err := cursor.All(ctx, &rows); err != nil {
		return false, fmt.Errorf("store: read the order numbers: %w", err)
	}
	slices.SortFunc(rows, func(a, b Outgoing) int {
		return cmp.Or(cmp.Compare(a.Organization, b.Organization), cmp.Compare(a.Seq, b.Seq), cmp.Compare(a.ID, b.ID))
	})
	for i := 1; i < len(rows); i++ {
		before, row := rows[i-1], &rows[i]
		if row.Organization != before.Organization || row.Seq > before.Seq {
			continue
		}
		row.Seq, changed = before.Seq+1, true
		if _, err := s.outgoing().UpdateOne(ctx, bson.D{{Key: "_id", Value: row.ID}},
			bson.D{{Key: "$set", Value: bson.D{{Key: "seq", Value: row.Seq}}}}); err != nil {
			return false, fmt.Errorf("store: number the event %s: %w", row.ID, err)
		}
	}
	return changed, nil
}

var lastSeq atomic.Int64

// nextSeq is the order number this process proposes for a new row: the time, and
// always more than the number before it in this process. Two processes order
// their rows by their clocks, and may propose the same number: the store gives
// it to one of them (AddOutgoing).
func nextSeq() int64 {
	for {
		last := lastSeq.Load()
		next := max(time.Now().UnixNano(), last+1)
		if lastSeq.CompareAndSwap(last, next) {
			return next
		}
	}
}

// AddOutgoing records an event to send. An event that is recorded already stays
// as it is, sent or not, and that is no error. The insert takes the order number
// too: the unique index refuses a number that another row of the Organization
// has, whichever process wrote it, and the next one is proposed.
func (s *Store) AddOutgoing(ctx context.Context, o *Outgoing) error {
	body, err := bson.Marshal(o.OutgoingBody)
	if err != nil {
		return fmt.Errorf("store: encode the event %s: %w", o.ID, err)
	}
	o.Body, o.Waiting, o.Mark, o.CreatedAt = body, true, waits, time.Now().UTC()
	for {
		o.Seq = nextSeq()
		_, err := s.outgoing().InsertOne(ctx, o)
		if err == nil {
			return nil
		}
		if !mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("store: record the event %s: %w", o.ID, err)
		}
		// The event is there, or only its number is taken.
		if there, err := s.HasOutgoing(ctx, o.ID); err != nil || there {
			return err
		}
	}
}

// HasOutgoing says whether the event was recorded, sent or not.
func (s *Store) HasOutgoing(ctx context.Context, id string) (bool, error) {
	err := s.outgoing().FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Err()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: look for the event %s: %w", id, err)
	}
	return true, nil
}

// WaitingOutgoing returns the waiting events of one Organization in their order.
func (s *Store) WaitingOutgoing(ctx context.Context, organization string) ([]Outgoing, error) {
	cursor, err := s.outgoing().Find(ctx,
		theWaiting(bson.E{Key: "organization", Value: organization}),
		options.Find().SetSort(bson.D{{Key: "seq", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store: list the waiting events of %s: %w", organization, err)
	}
	var rows []Outgoing
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, fmt.Errorf("store: read the waiting events of %s: %w", organization, err)
	}
	for i := range rows {
		if err := bson.Unmarshal(rows[i].Body, &rows[i].OutgoingBody); err != nil {
			return nil, fmt.Errorf("store: decode the event %s: %w", rows[i].ID, err)
		}
	}
	return rows, nil
}

// OrganizationsWaiting names the Organizations that have a waiting event, each
// once. With a cause only the answers to that received event count.
func (s *Store) OrganizationsWaiting(ctx context.Context, cause string) ([]string, error) {
	filter := theWaiting()
	if cause != "" {
		filter = append(filter, bson.E{Key: "cause", Value: cause})
	}
	cursor, err := s.outgoing().Find(ctx, filter,
		options.Find().SetProjection(bson.D{{Key: "organization", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("store: list who waits for an event: %w", err)
	}
	var rows []Outgoing
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, fmt.Errorf("store: read who waits for an event: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range rows {
		if !seen[r.Organization] {
			seen[r.Organization] = true
			out = append(out, r.Organization)
		}
	}
	return out, nil
}

// FinishOutgoing marks an event as sent or withdrawn. Twice is as good as once.
func (s *Store) FinishOutgoing(ctx context.Context, id, outcome string) error {
	_, err := s.outgoing().UpdateOne(ctx, bson.D{{Key: "_id", Value: id}}, bson.D{
		{Key: "$set", Value: bson.D{{Key: "outcome", Value: outcome}, {Key: "finished_at", Value: time.Now().UTC()}}},
		{Key: "$unset", Value: bson.D{{Key: "waiting", Value: ""}, {Key: "mark", Value: ""}, {Key: "body", Value: ""}}},
	})
	if err != nil {
		return fmt.Errorf("store: finish the event %s: %w", id, err)
	}
	return nil
}

// ForgetOutgoing removes the events that were finished before the given time and
// says how many, also beside an error. A waiting one stays, however old it is. Until then a finished
// row is the proof that its event was told, for a repeated delivery of its
// cause: before must be older than the broker keeps an event.
func (s *Store) ForgetOutgoing(ctx context.Context, before time.Time) (int64, error) {
	n, err := deletePortions(ctx, s.outgoing(), bson.D{
		{Key: "finished_at", Value: bson.D{{Key: "$lt", Value: before}}},
		{Key: "waiting", Value: bson.D{{Key: "$ne", Value: true}}},
	})
	if err != nil {
		return n, fmt.Errorf("store: remove the finished events: %w", err)
	}
	return n, nil
}

// deletePortion is how many rows one statement deletes. FerretDB passes each
// row's id to PostgreSQL as a parameter, and a statement takes 65,535 of them.
const deletePortion = 20000

// deletePortions deletes the rows that match due, in the order of their ids, and
// says how many. Each portion is a statement of its own: what an interrupted run
// has reached is gone, and the next run goes on with the rest.
func deletePortions(ctx context.Context, c *mongo.Collection, due bson.D) (n int64, err error) {
	cursor, err := c.Find(ctx, due, options.Find().SetProjection(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return 0, err
	}
	var rows []struct {
		ID string `bson:"_id"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return 0, err
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	slices.Sort(ids)
	for len(ids) > 0 {
		last := min(len(ids), deletePortion) - 1
		reach := bson.D{{Key: "_id", Value: bson.D{{Key: "$gte", Value: ids[0]}, {Key: "$lte", Value: ids[last]}}}}
		ids = ids[last+1:]
		res, err := c.DeleteMany(ctx, bson.D{{Key: "$and", Value: bson.A{due, reach}}})
		if err != nil {
			return n, err
		}
		n += res.DeletedCount
	}
	return n, nil
}
