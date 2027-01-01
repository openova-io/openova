package outbox

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// TestEventsArriveInOrderOnceTheMessageSystemIsBack: a service changes its
// records while the message system is away. Every change stands, its event
// waits, and the running relay sends all of them once the message system is
// back: each once, in the order of the changes. A change that was taken back
// leaves no event.
func TestEventsArriveInOrderOnceTheMessageSystemIsBack(t *testing.T) {
	db, open := database(t)
	if _, err := db.Exec(`CREATE TABLE record (step INT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	change := func(tx *sql.Tx, step int, subject string) (string, error) {
		if _, err := tx.Exec(`INSERT INTO record (step) VALUES ($1)`, step); err != nil {
			return "", err
		}
		return InsertForOrganizationTx(context.Background(), tx, subject, "org-1", []byte(`{}`))
	}
	commit := func(step int, subject string) string {
		return inTx(t, db, func(tx *sql.Tx) (string, error) { return change(tx, step, subject) })
	}

	var away atomic.Bool
	b := &broker{before: func(context.Context, string) error {
		if away.Load() {
			return errors.New("no responders")
		}
		return nil
	}}

	want := []string{commit(1, tenantCreated)}
	away.Store(true)

	// The relay's own loop, with its waits handed to the test: a pass has
	// ended when the relay asks to wait.
	ctx, stop := context.WithCancel(context.Background())
	waits, next, ended := make(chan time.Duration), make(chan struct{}), make(chan struct{})
	relay := &Relay{Store: NewTable(open()), Publisher: b, Wait: func(ctx context.Context, d time.Duration) bool {
		select {
		case waits <- d:
		case <-ctx.Done():
			return false
		}
		select {
		case <-next:
			return true
		case <-ctx.Done():
			return false
		}
	}}
	go func() {
		defer close(ended)
		relay.Run(ctx)
	}()
	defer func() {
		stop()
		<-ended
	}()
	passEnded := func() time.Duration {
		select {
		case d := <-waits:
			return d
		case <-time.After(30 * time.Second):
			t.Fatal("the relay ended no pass")
			return 0
		}
	}

	// Away: changes go on, and each pass fails and waits longer.
	if got := passEnded(); got != Backoff(1) {
		t.Errorf("wait after the first failed pass: %s, want %s", got, Backoff(1))
	}
	want = append(want, commit(2, "catalyst.tenant.app_install_requested"))
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := change(tx, 3, "catalyst.tenant.app_uninstall_requested"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	want = append(want, commit(4, tenantDeleted))
	next <- struct{}{}
	if got := passEnded(); got != Backoff(2) {
		t.Errorf("wait after the second failed pass: %s, want %s", got, Backoff(2))
	}
	if got := b.sent(); len(got) != 0 {
		t.Fatalf("%v left while the message system was away", got)
	}
	var records int
	if err := db.QueryRow(`SELECT count(*) FROM record`).Scan(&records); err != nil {
		t.Fatal(err)
	}
	if records != 3 || due(t, db) != 3 {
		t.Fatalf("%d changes and %d waiting events, want 3 of each", records, due(t, db))
	}

	// Back: the next pass sends all, and the one after it repeats none.
	away.Store(false)
	for range 2 {
		next <- struct{}{}
		if got := passEnded(); got != DefaultInterval {
			t.Errorf("wait after a pass that succeeded: %s, want %s", got, DefaultInterval)
		}
	}
	if got := b.sent(); !slices.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
	if n := due(t, db); n != 0 {
		t.Errorf("%d events still wait", n)
	}
}
