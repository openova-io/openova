package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func keys(d bson.D) []string {
	names := make([]string, 0, len(d))
	for _, e := range d {
		names = append(names, e.Key)
	}
	slices.Sort(names)
	return names
}

func part(update bson.D, name string) []string {
	for _, e := range update {
		if e.Key == name {
			return keys(e.Value.(bson.D))
		}
	}
	return nil
}

// A change writes the fields it changed and no other, and a field it emptied
// is gone afterwards. The subdomain goes along always: a stored one that is not
// the slug is read as the slug and is corrected so.
func TestAChangeWritesOnlyItsFields(t *testing.T) {
	before := &Tenant{
		ID: "t-1", Name: "Acme", Status: "active", PlanID: "m", Apps: []string{"a", "b"},
		AppStates: map[string]string{"a": "installing"}, FailureReason: "no room", Version: 4,
	}
	after, err := copyOf(before)
	if err != nil {
		t.Fatal(err)
	}
	after.Version = 5
	if got := part(changedFields(before, after), "$set"); !slices.Equal(got, []string{"subdomain", "updated_at", "version"}) {
		t.Errorf("nothing changed, and it sets %v", got)
	}

	after.Name = "Acme Two"
	after.Apps[0] = "c"
	delete(after.AppStates, "a")
	after.FailureReason = ""
	if before.Apps[0] != "a" || len(before.AppStates) != 1 {
		t.Fatal("the copy shares a list or a map with its record")
	}
	update := changedFields(before, after)
	if got := part(update, "$set"); !slices.Equal(got, []string{"apps", "name", "subdomain", "updated_at", "version"}) {
		t.Errorf("$set %v", got)
	}
	if got := part(update, "$unset"); !slices.Equal(got, []string{"app_states", "failure_reason"}) {
		t.Errorf("$unset %v", got)
	}
}

// changedFields leaves out a field without a name in the store.
func TestEveryFieldOfTheRecordHasItsName(t *testing.T) {
	for f := range reflect.TypeFor[Tenant]().Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("bson"), ","); name == "" {
			t.Errorf("the field %s has no name in the store: a change would lose it", f.Name)
		}
	}
}

// The events of a change go out for the record as it was written, also when
// the caller has hung up: nobody else knows of them.
func TestAWrittenChangeHandsOverItsEvents(t *testing.T) {
	ctx, hangUp := context.WithCancel(context.Background())
	hangUp()
	written := &Tenant{ID: "t-1"}
	broker := &taken{}
	c := Change{Announce: func(ctx context.Context, out Events, w *Tenant) error {
		if err := ctx.Err(); err != nil {
			t.Errorf("the hand-over ends with its caller: %v", err)
		}
		if due, ok := ctx.Deadline(); !ok || time.Until(due) > HandOverLimit {
			t.Error("the hand-over has no limit")
		}
		if w != written || out != Events(broker) {
			t.Error("the hand-over has another record or another way out")
		}
		return nil
	}}
	if got, err := handOver(ctx, broker, c, written, nil); err != nil || got != written {
		t.Errorf("hand-over = %v, %v", got, err)
	}
	if got, err := handOver(ctx, broker, Change{}, written, nil); err != nil || got != written {
		t.Errorf("a change without events = %v, %v", got, err)
	}
}

// When the broker does not take the events, a change that can be taken back is
// taken back and its caller is told; any other stands.
func TestAChangeWhoseEventsAreNotTaken(t *testing.T) {
	down := errors.New("the broker is down")
	written := &Tenant{ID: "t-1"}
	refused := func(context.Context, Events, *Tenant) error { return down }

	got, err := handOver(context.Background(), &taken{}, Change{Announce: refused}, written, func(context.Context, func(*Tenant)) error {
		t.Error("a change without TakeBack was taken back")
		return nil
	})
	if err != nil || got != written {
		t.Errorf("the change that stands = %v, %v", got, err)
	}

	ctx, hangUp := context.WithCancel(context.Background())
	hangUp()
	for _, undone := range []error{nil, errors.New("the store is down")} {
		undos := 0
		got, err = handOver(ctx, &taken{}, Change{Announce: refused, TakeBack: func(*Tenant) {}}, written, func(ctx context.Context, _ func(*Tenant)) error {
			undos++
			if err := ctx.Err(); err != nil {
				t.Errorf("the taking back ends with its caller: %v", err)
			}
			return undone
		})
		if got != nil || !errors.Is(err, ErrNotAnnounced) || !errors.Is(err, down) || undos != 1 {
			t.Errorf("the change taken back = %v, %v after %d undos", got, err, undos)
		}
	}
}

// The record says that the events were taken, or that they were not, also when
// the hand-over breaks off in a panic, and never both.
func TestTheRecordSaysWhatBecameOfTheHandOver(t *testing.T) {
	for name, c := range map[string]struct {
		announce func() error
		want     string
	}{
		"taken":     {func() error { return nil }, "taken"},
		"not taken": {func() error { return errors.New("the broker is down") }, "back"},
		"broke off": {func() error { panic("the hand-over breaks off") }, "back"},
	} {
		t.Run(name, func(t *testing.T) {
			got := ""
			ctx, hangUp := context.WithCancel(context.Background())
			hangUp()
			func() {
				defer func() { _ = recover() }()
				_, _ = handOver(ctx, &taken{}, Change{
					Announce: func(context.Context, Events, *Tenant) error { return c.announce() },
					Taken:    func(*Tenant) { got += "taken" },
					TakeBack: func(*Tenant) { got += "back" },
				}, &Tenant{ID: "t-1"}, func(ctx context.Context, edit func(*Tenant)) error {
					if ctx.Err() != nil {
						t.Error("the write ends with the caller")
					}
					edit(nil)
					return nil
				})
			}()
			if got != c.want {
				t.Errorf("the record says %q, want %q", got, c.want)
			}
		})
	}
}
