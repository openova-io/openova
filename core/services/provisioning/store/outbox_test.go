package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// documents opens the named database of the document store that
// PROVISIONING_TEST_MONGO_URI names.
func documents(t *testing.T, name string, more ...*options.ClientOptions) *Store {
	t.Helper()
	uri := os.Getenv("PROVISIONING_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("PROVISIONING_TEST_MONGO_URI names no document store")
	}
	client, err := mongo.Connect(append(more, options.Client().ApplyURI(uri))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return New(client, name)
}

// The document store keeps a row and gives it back. The check round asks this
// again and again until it is true, and begins the tests then.
func TestDocuments_Answer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := documents(t, fmt.Sprintf("test_%d", time.Now().UnixNano()))
	if err := s.AddOutgoing(ctx, &Outgoing{ID: "e", Organization: "org-a"}); err != nil {
		t.Fatal(err)
	}
	if there, err := s.HasOutgoing(ctx, "e"); err != nil || !there {
		t.Fatalf("the row is there: %v (%v)", there, err)
	}
}

// newDocuments is documents on a database of its own, with its indexes.
func newDocuments(t *testing.T) (*Store, string) {
	t.Helper()
	name := fmt.Sprintf("test_%d", time.Now().UnixNano())
	s := documents(t, name)
	if err := errors.Join(s.EnsureJobIndexes(context.Background()), s.EnsureOutboxIndexes(context.Background())); err != nil {
		t.Fatal(err)
	}
	return s, name
}

// rowsOf reads every row of the outbox.
func rowsOf(t *testing.T, s *Store) []Outgoing {
	t.Helper()
	cursor, err := s.outgoing().Find(context.Background(), bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	var rows []Outgoing
	if err := cursor.All(context.Background(), &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// Names of the variables that make this test binary the second process of
// TestOutgoing_TwoProcessesNeverTakeTheSameNumber.
const (
	secondProcessDatabase = "PROVISIONING_TEST_SECOND_DATABASE"
	secondProcessNumber   = "PROVISIONING_TEST_SECOND_NUMBER"
)

// Two processes propose the same numbers for the same Organization at the same
// time: both begin at one number that is ahead of the clock. Each event is kept
// and no number is given twice.
func TestOutgoing_TwoProcessesNeverTakeTheSameNumber(t *testing.T) {
	const each, writers = 200, 4
	record := func(s *Store, process string) error {
		var all sync.WaitGroup
		errs := make([]error, writers)
		for w := range writers {
			all.Add(1)
			go func() {
				defer all.Done()
				for i := w; i < each && errs[w] == nil; i += writers {
					errs[w] = s.AddOutgoing(context.Background(), &Outgoing{ID: fmt.Sprintf("%s-%d", process, i), Organization: "org-a"})
				}
			}()
		}
		all.Wait()
		return errors.Join(errs...)
	}
	if database := os.Getenv(secondProcessDatabase); database != "" {
		first, err := strconv.ParseInt(os.Getenv(secondProcessNumber), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		lastSeq.Store(first)
		if err := record(documents(t, database), "second"); err != nil {
			t.Fatal(err)
		}
		return
	}

	s, database := newDocuments(t)
	before, first := lastSeq.Load(), time.Now().Add(time.Hour).UnixNano()
	t.Cleanup(func() { lastSeq.Store(before) })
	lastSeq.Store(first)
	second := exec.Command(os.Args[0], "-test.run=^TestOutgoing_TwoProcessesNeverTakeTheSameNumber$") // #nosec G204 -- this test binary itself
	second.Env = append(os.Environ(), secondProcessDatabase+"="+database, secondProcessNumber+"="+strconv.FormatInt(first, 10))
	said := make(chan error, 1)
	go func() {
		out, err := second.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("the second process: %w\n%s", err, out)
		}
		said <- err
	}()
	if err := errors.Join(record(s, "first"), <-said); err != nil {
		t.Fatal(err)
	}

	rows, numbers := rowsOf(t, s), map[int64]int{}
	for _, r := range rows {
		numbers[r.Seq]++
	}
	if len(rows) != 2*each {
		t.Errorf("%d events are kept, want %d", len(rows), 2*each)
	}
	if len(numbers) != len(rows) {
		t.Errorf("%d events share %d numbers, want one for each", len(rows), len(numbers))
	}
}

// An event that is recorded twice stays one row with its first number.
func TestOutgoing_TheSameEventTwiceIsOneRow(t *testing.T) {
	s, _ := newDocuments(t)
	for range 2 {
		if err := s.AddOutgoing(context.Background(), &Outgoing{ID: "e", Organization: "org-a"}); err != nil {
			t.Fatal(err)
		}
	}
	if rows := rowsOf(t, s); len(rows) != 1 {
		t.Errorf("%d rows, want 1", len(rows))
	}
}

// An earlier version could give a number twice. The start of this one separates
// them, keeps the order, and can be repeated.
func TestOutgoing_NumbersOfAnEarlierVersionAreSeparated(t *testing.T) {
	s, ctx := documents(t, fmt.Sprintf("test_%d", time.Now().UnixNano())), context.Background()
	number := time.Now().UnixNano()
	for _, r := range []Outgoing{
		{ID: "a1", Organization: "org-a", Seq: number},
		{ID: "a2", Organization: "org-a", Seq: number},
		{ID: "a3", Organization: "org-a", Seq: number + 1},
		{ID: "b1", Organization: "org-b", Seq: number},
	} {
		if _, err := s.outgoing().InsertOne(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.EnsureOutboxIndexes(ctx); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int64{"a1": number, "a2": number + 1, "a3": number + 2, "b1": number}
	for _, r := range rowsOf(t, s) {
		if r.Seq != want[r.ID] {
			t.Errorf("%s has number +%d, want +%d", r.ID, r.Seq-number, want[r.ID]-number)
		}
	}
	if _, err := s.outgoing().InsertOne(ctx, Outgoing{ID: "a4", Organization: "org-a", Seq: number}); !mongo.IsDuplicateKeyError(err) {
		t.Errorf("a number that is taken: %v, want it refused", err)
	}
}
