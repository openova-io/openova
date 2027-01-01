package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The document database checks the condition of an update and writes it in two
// steps, so two processes can both fulfil it. What it does decide in one step is
// that an _id is inserted once. So whoever takes a Job, and whoever ends it,
// inserts a claim first, and only the one whose insert was taken writes. The
// write keeps its condition: it stops a caller that comes after the claims of a
// finished change are gone.

// jobClaim is one row of job_claims.
type jobClaim struct {
	ID   string    `bson:"_id"`
	Turn string    `bson:"turn"` // what is claimed: one state of one Job
	At   time.Time `bson:"at"`
	Job  *Job      `bson:"job,omitempty"` // of an end: the Job as it ended
}

const (
	// claimWrite is how long the write after a claim may take.
	claimWrite = 15 * time.Second
	// claimDead is when the owner of a claim that is still there has ended
	// before its write; clocks of two machines included.
	claimDead = 4 * claimWrite
)

func (s *Store) jobClaims() *mongo.Collection { return s.db.Collection("job_claims") }

// ended reports whether the Job has its final state.
func ended(j *Job) bool { return j.Status == "succeeded" || j.Status == "failed" }

func openJobFilter(id string) bson.D {
	return bson.D{
		{Key: "_id", Value: id},
		{Key: "status", Value: bson.D{{Key: "$nin", Value: bson.A{"succeeded", "failed"}}}},
	}
}

// ErrNoJob says that a Job has no record (any more).
var ErrNoJob = errors.New("the job has no record")

// jobIsThere is nil when the Job exists: a write that did not match found it ended.
func (s *Store) jobIsThere(ctx context.Context, id string) error {
	j, err := s.GetJob(ctx, id)
	if err == nil && j == nil {
		err = fmt.Errorf("store: job %s: %w", id, ErrNoJob)
	}
	return err
}

func (s *Store) writeOpenJob(ctx context.Context, id string, j *Job) error {
	j.UpdatedAt = time.Now().UTC()
	res, err := s.jobs().UpdateOne(ctx, openJobFilter(id), bson.D{{Key: "$set", Value: j}})
	if err != nil {
		return fmt.Errorf("store: update job %s: %w", id, err)
	}
	if res.MatchedCount == 0 {
		return s.jobIsThere(ctx, id)
	}
	return nil
}

// endJob writes the first end of a Job. The claim holds that end, so a second
// one that meets it writes the first one too, also when its owner is gone. A Job
// without a record keeps no claim.
func (s *Store) endJob(ctx context.Context, id string, j *Job) error {
	turn := id + "|end"
	_, err := s.jobClaims().InsertOne(ctx, jobClaim{ID: turn, Turn: turn, At: time.Now().UTC(), Job: j})
	if mongo.IsDuplicateKeyError(err) {
		var first jobClaim
		err = s.jobClaims().FindOne(ctx, bson.D{{Key: "_id", Value: turn}}).Decode(&first)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil // the first end is written
		}
		j = first.Job
	}
	if err != nil {
		return fmt.Errorf("store: end job %s: %w", id, err)
	}
	written := s.writeOpenJob(ctx, id, j)
	if written != nil && !errors.Is(written, ErrNoJob) {
		return written
	}
	if err := s.dropClaims(ctx, turn); err != nil {
		return err
	}
	return written
}

// RefusedJobPrefix begins the IdempotencyKey of a Job that says a product was
// refused for good. It is read for as long as its Organization lives
// (handlers.refusedAtSignup).
const RefusedJobPrefix = "order-refused-"

// ForgetJobs removes the Jobs that ended before the given time, and says how
// many, also beside an error. The Jobs named in keep stay, and so does each refusal for good.
func (s *Store) ForgetJobs(ctx context.Context, before time.Time, keep []string) (int64, error) {
	if keep == nil {
		keep = []string{}
	}
	n, err := deletePortions(ctx, s.jobs(), bson.D{
		{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{"succeeded", "failed"}}}},
		{Key: "updated_at", Value: bson.D{{Key: "$lt", Value: before}}},
		{Key: "_id", Value: bson.D{{Key: "$nin", Value: keep}}},
		{Key: "idempotency_key", Value: bson.D{{Key: "$not", Value: bson.Regex{Pattern: "^" + RefusedJobPrefix}}}},
	})
	if err != nil {
		return n, fmt.Errorf("store: remove the finished jobs: %w", err)
	}
	return n, nil
}

// ClaimJob takes an open Job for one attempt: it moves updated_at to now and
// sets its first step running, only when updated_at is still seen, the value
// the caller read. true: this caller holds the attempt, and nobody else does;
// false: another delivery moved the Job first.
func (s *Store) ClaimJob(ctx context.Context, id string, seen time.Time) (bool, error) {
	return s.takeJob(ctx, id, seen, func(now time.Time) bson.D {
		return bson.D{
			{Key: "status", Value: "running"},
			{Key: "steps.0.status", Value: "running"},
			{Key: "steps.0.started_at", Value: now},
		}
	})
}

// TakeAbandonedJob gives one Job whose change is committed and whose wait did
// not move since before to the caller, and moves its updated_at to now. Of
// callers in the same moment one gets the Job. nil: there is none. A Job
// without a request number is left out: its outcome could undo a later change.
func (s *Store) TakeAbandonedJob(ctx context.Context, before time.Time) (*Job, error) {
	cursor, err := s.jobs().Find(ctx, bson.D{
		{Key: "status", Value: "running"},
		{Key: "steps.0.status", Value: "completed"},
		{Key: "app_request", Value: bson.D{{Key: "$gt", Value: 0}}},
		{Key: "updated_at", Value: bson.D{{Key: "$lt", Value: before}}},
	})
	if err != nil {
		return nil, fmt.Errorf("store: find an abandoned job: %w", err)
	}
	var abandoned []Job
	if err := cursor.All(ctx, &abandoned); err != nil {
		return nil, fmt.Errorf("store: decode the abandoned jobs: %w", err)
	}
	for i := range abandoned {
		j := &abandoned[i]
		taken, err := s.takeJob(ctx, j.ID, j.UpdatedAt, func(time.Time) bson.D { return nil })
		if err != nil {
			return nil, err
		}
		if taken {
			return j, nil
		}
	}
	return nil, nil
}

// takeJob moves the updated_at of a Job from seen to now, with the fields of
// set, for one caller.
func (s *Store) takeJob(ctx context.Context, id string, seen time.Time, set func(now time.Time) bson.D) (bool, error) {
	turn := fmt.Sprintf("%s|%d", id, seen.UnixMilli())
	if mine, err := s.claimTurn(ctx, turn); err != nil || !mine {
		return false, err
	}
	writeCtx, cancel := context.WithTimeout(ctx, claimWrite)
	defer cancel()
	now := time.Now().UTC()
	if first := seen.Add(time.Millisecond); now.Before(first) {
		now = first // the turn of the new updated_at is another one
	}
	res, err := s.jobs().UpdateOne(writeCtx,
		append(openJobFilter(id), bson.E{Key: "updated_at", Value: seen}),
		bson.D{{Key: "$set", Value: append(set(now), bson.E{Key: "updated_at", Value: now})}},
	)
	if err != nil { // the claim stays: the write may have been carried out
		return false, fmt.Errorf("store: take job %s: %w", id, err)
	}
	// Written or not, the Job is past seen now.
	if err := s.dropClaims(writeCtx, turn); err != nil && res.ModifiedCount == 0 {
		return false, err
	}
	return res.ModifiedCount == 1, nil
}

// claimTurn reports whether this caller has the turn. A claim whose owner ended
// before its write gives way to the next number.
func (s *Store) claimTurn(ctx context.Context, turn string) (bool, error) {
	for n := 0; ; n++ {
		id, now := fmt.Sprintf("%s|%d", turn, n), time.Now().UTC()
		_, err := s.jobClaims().InsertOne(ctx, jobClaim{ID: id, Turn: turn, At: now})
		if err == nil {
			return true, nil
		}
		if !mongo.IsDuplicateKeyError(err) {
			return false, fmt.Errorf("store: claim %s: %w", turn, err)
		}
		var held jobClaim
		err = s.jobClaims().FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&held)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return false, nil // its owner is done
		}
		if err != nil {
			return false, fmt.Errorf("store: read the claim %s: %w", turn, err)
		}
		if now.Sub(held.At) < claimDead {
			return false, nil
		}
	}
}

func (s *Store) dropClaims(ctx context.Context, turn string) error {
	if _, err := s.jobClaims().DeleteMany(ctx, bson.D{{Key: "turn", Value: turn}}); err != nil {
		return fmt.Errorf("store: drop the claims of %s: %w", turn, err)
	}
	return nil
}
