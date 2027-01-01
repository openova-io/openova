package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// addFinished stores finished Jobs and their finished events.
func addFinished(t *testing.T, s *Store, from, to int) {
	t.Helper()
	const batch = 2000
	now := time.Now().UTC()
	for ; from < to; from += batch {
		var jobs []Job
		var rows []Outgoing
		for i := from; i < min(from+batch, to); i++ {
			id := fmt.Sprintf("job-%d", i)
			jobs = append(jobs, Job{ID: id, TenantID: "org-z", IdempotencyKey: id, Status: "succeeded", CreatedAt: now, UpdatedAt: now})
			rows = append(rows, Outgoing{ID: "event-" + id, Organization: "org-z", Seq: int64(i), Outcome: OutgoingSent, CreatedAt: now, FinishedAt: now})
		}
		_, jobsErr := s.jobs().InsertMany(context.Background(), jobs)
		_, rowsErr := s.outgoing().InsertMany(context.Background(), rows)
		if err := errors.Join(jobsErr, rowsErr); err != nil {
			t.Fatal(err)
		}
	}
}

// listTime lists what waits in the three ways the service does, and says how
// long that took. One event of org-a waits.
func listTime(t *testing.T, s *Store) time.Duration {
	t.Helper()
	ctx := context.Background()
	start := time.Now()
	everyone, err := s.OrganizationsWaiting(ctx, "")
	answers, causeErr := s.OrganizationsWaiting(ctx, "c")
	rows, rowsErr := s.WaitingOutgoing(ctx, "org-a")
	took := time.Since(start)
	if err := errors.Join(err, causeErr, rowsErr); err != nil {
		t.Fatal(err)
	}
	if want := []string{"org-a"}; !slices.Equal(everyone, want) || !slices.Equal(answers, want) || len(rows) != 1 {
		t.Fatalf("%v and %v wait with %d events, want org-a with one", everyone, answers, len(rows))
	}
	return took
}

// Listing the events that wait takes the same short time among few finished jobs
// and among many. The two are measured in turn, so that a busy machine slows
// both, and the fastest list of each counts.
func TestOutgoing_TheListIsAsFastAmongManyFinishedJobs(t *testing.T) {
	ctx := context.Background()
	filled := func(finished int) *Store {
		s, _ := newDocuments(t)
		if err := s.AddOutgoing(ctx, &Outgoing{ID: "waits", Organization: "org-a", Cause: "c"}); err != nil {
			t.Fatal(err)
		}
		addFinished(t, s, 0, finished)
		// The database counts its rows, as it does by itself a minute later. Until
		// then it guesses, and may start helpers that take longer than the list.
		if err := s.db.RunCommand(ctx, bson.D{{Key: "compact", Value: "outgoing_events"}}).Err(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	few, many := filled(200), filled(40000)
	amongFew, amongMany := time.Hour, time.Hour
	for range 40 {
		amongFew = min(amongFew, listTime(t, few))
		amongMany = min(amongMany, listTime(t, many))
	}
	t.Logf("the lists take %v among 200 finished jobs and %v among 40000", amongFew, amongMany)
	if amongMany > 2*amongFew+2*time.Millisecond {
		t.Error("the lists grow with the finished jobs")
	}
}

// A row that an earlier version left waiting has no mark. The start finds it.
func TestOutgoing_ARowOfAnEarlierVersionIsFound(t *testing.T) {
	s, _ := newDocuments(t)
	ctx := context.Background()
	body, err := bson.Marshal(OutgoingBody{Event: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.outgoing().InsertOne(ctx, bson.D{{Key: "_id", Value: "old"}, {Key: "organization", Value: "org-a"},
		{Key: "seq", Value: int64(1)}, {Key: "waiting", Value: true}, {Key: "body", Value: body}, {Key: "created_at", Value: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureOutboxIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.WaitingOutgoing(ctx, "org-a"); err != nil || len(rows) != 1 {
		t.Fatalf("%d rows wait (%v), want the old one", len(rows), err)
	}
	if err := s.FinishOutgoing(ctx, "old", OutgoingSent); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkWaiting(ctx); err != nil {
		t.Fatal(err)
	}
	if left, err := s.OrganizationsWaiting(ctx, ""); err != nil || len(left) != 0 {
		t.Errorf("%v wait (%v) after the event was sent", left, err)
	}
}

// An earlier version runs beside this one while it is replaced. A row it sends
// keeps its mark, and waits no more.
func TestOutgoing_ARowThatAnEarlierVersionSentDoesNotWait(t *testing.T) {
	s, _ := newDocuments(t)
	ctx := context.Background()
	if err := s.AddOutgoing(ctx, &Outgoing{ID: "e", Organization: "org-a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.outgoing().UpdateOne(ctx, bson.D{{Key: "_id", Value: "e"}}, bson.D{
		{Key: "$set", Value: bson.D{{Key: "outcome", Value: OutgoingSent}, {Key: "finished_at", Value: time.Now().UTC()}}},
		{Key: "$unset", Value: bson.D{{Key: "waiting", Value: ""}, {Key: "body", Value: ""}}},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.WaitingOutgoing(ctx, "org-a")
	organizations, listErr := s.OrganizationsWaiting(ctx, "")
	if err := errors.Join(err, listErr); err != nil || len(rows) != 0 || len(organizations) != 0 {
		t.Errorf("%d rows of %v wait (%v), want none", len(rows), organizations, err)
	}
}

func count(t *testing.T, c *mongo.Collection) int64 {
	t.Helper()
	n, err := c.CountDocuments(context.Background(), bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// More rows are due than one statement of the database takes parameters
// (65,535). One run removes them all.
func TestForget_ALargeBacklogGoesInOneRun(t *testing.T) {
	const due = 70000
	s, _ := newDocuments(t)
	ctx, later := context.Background(), time.Now().Add(time.Hour)
	addFinished(t, s, 0, due)
	if err := s.AddOutgoing(ctx, &Outgoing{ID: "waits", Organization: "org-a"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	jobs, err := s.ForgetJobs(ctx, later, []string{"job-7"})
	if err != nil || jobs != due-1 || count(t, s.jobs()) != 1 {
		t.Errorf("%d jobs removed (%v), want all but the one to keep", jobs, err)
	}
	if kept, err := s.GetJob(ctx, "job-7"); err != nil || kept == nil {
		t.Errorf("the job to keep is gone (%v)", err)
	}
	events, err := s.ForgetOutgoing(ctx, later)
	if err != nil || events != due || count(t, s.outgoing()) != 1 {
		t.Errorf("%d events removed (%v), want all but the one that waits", events, err)
	}
	t.Logf("removed in %v", time.Since(start))
}

// A run is cut off after its first portion. That portion is gone, and the next
// run removes the rest.
func TestForget_ARunThatIsCutOffIsContinued(t *testing.T) {
	const rest = 1000
	s, database := newDocuments(t)
	addFinished(t, s, 0, deletePortion+rest)
	later := time.Now().Add(time.Hour)
	for name, forget := range map[string]func(context.Context, *Store) (int64, error){
		"jobs":   func(ctx context.Context, s *Store) (int64, error) { return s.ForgetJobs(ctx, later, nil) },
		"events": func(ctx context.Context, s *Store) (int64, error) { return s.ForgetOutgoing(ctx, later) },
	} {
		ctx, cut := context.WithCancel(context.Background())
		defer cut()
		cutOff := documents(t, database, options.Client().SetMonitor(&event.CommandMonitor{
			Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
				if e.CommandName == "delete" {
					cut()
				}
			},
		}))
		if n, err := forget(ctx, cutOff); err == nil || n != deletePortion {
			t.Errorf("%s: the run that was cut off removed %d (%v), want %d and an error", name, n, err, deletePortion)
		}
		if n, err := forget(context.Background(), s); err != nil || n != rest {
			t.Errorf("%s: the next run removed %d (%v), want %d", name, n, err, rest)
		}
	}
}

// The end of a Job without a record says so each time and leaves no claim.
func TestUpdateJob_WithoutARecord(t *testing.T) {
	s, _ := newDocuments(t)
	ctx := context.Background()
	for range 2 {
		if err := s.UpdateJob(ctx, "gone", &Job{ID: "gone", Status: "failed"}); !errors.Is(err, ErrNoJob) {
			t.Errorf("the end of a job without a record: %v, want ErrNoJob", err)
		}
	}
	if n, err := s.jobClaims().CountDocuments(ctx, bson.D{}); err != nil || n != 0 {
		t.Errorf("%d claims stay (%v), want none", n, err)
	}
}
