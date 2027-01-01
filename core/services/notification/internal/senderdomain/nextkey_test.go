package senderdomain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/caller"
	"github.com/openova-io/openova/core/services/notification/internal/product"
)

// signs wants a mail signed with a key whose record is in DNS at this moment,
// below this name.
func (f *fixture) signs(c caller.Caller, name string) {
	f.t.Helper()
	s, err := f.Sender(context.Background(), c.ID, c.Account)
	if err != nil || s == nil {
		f.t.Fatalf("the mail does not leave from the domain: %v", err)
	}
	if got := s.Selector + "._domainkey." + s.Domain; got != name {
		f.t.Errorf("signed with %s, want %s", got, name)
	}
}

func (f *fixture) newKey(c caller.Caller) Status {
	f.t.Helper()
	f.clock.add(KeyPause)
	s, err := f.NewKey(context.Background(), c)
	if err != nil {
		f.t.Fatal(err)
	}
	if s.NextKey == nil {
		f.t.Fatalf("no next key: %+v", s)
	}
	return s
}

// waits wants a second next key refused, with the time of the first.
func (f *fixture) waits(c caller.Caller, since time.Time) {
	f.t.Helper()
	f.clock.add(KeyPause)
	var waits KeyWaitsError
	if _, err := f.NewKey(context.Background(), c); !errors.As(err, &waits) || !waits.Since.Equal(since) {
		f.t.Errorf("a second next key: %v, want the refusal since %s", err, since)
	}
}

// verified returns a fixture whose shop sends from mail.example.com.
func verified(t *testing.T) (*fixture, Status) {
	t.Helper()
	f := newFixture(t)
	f.zone.publish(f.put(shop, "mail.example.com"))
	s := f.later(shop)
	f.want(s, "verified found found")
	return f, s
}

// Only the old key, both, only the new one: a mail leaves from the domain at
// every step, and always with a key that is published.
func TestTheKeyChangesWithoutAGap(t *testing.T) {
	f, first := verified(t)
	old := first.Records[0]

	asked := f.newKey(shop)
	next := asked.NextKey.Record
	if next.Name == old.Name || next.Value == old.Value || asked.Records[0] != old || asked.OldKey != nil {
		t.Fatalf("%+v", asked)
	}
	f.signs(shop, old.Name)
	f.waits(shop, asked.NextKey.RequestedAt)
	if s := f.later(shop); s.NextKey == nil || s.NextKey.Record != (Record{"dkim", "TXT", next.Name, next.Value, Missing}) || s.State != Verified {
		t.Errorf("before the record is there: %+v", s)
	}
	f.signs(shop, old.Name)

	f.zone.set(next.Name, next.Value)
	if s := f.later(shop); s.NextKey == nil || s.NextKey.Record.State != Found {
		t.Errorf("read for the first time: %+v", s)
	}
	f.signs(shop, old.Name) // the other name servers may not have it yet
	f.clock.add(settle)
	s := f.later(shop)
	f.want(s, "verified found found")
	if s.NextKey != nil || s.Records[0] != (Record{"dkim", "TXT", next.Name, next.Value, Found}) {
		t.Errorf("the next key did not take over: %+v", s)
	}
	if s.OldKey == nil || s.OldKey.Name != old.Name || s.OldKey.KeepUntil.Sub(f.clock.Now()) != keepOld {
		t.Errorf("the owner does not learn how long the old record stays: %+v", s.OldKey)
	}
	f.signs(shop, next.Name)

	f.zone.set(old.Name)
	f.clock.add(keepOld)
	s = f.later(shop)
	f.want(s, "verified found found")
	if s.OldKey != nil {
		t.Errorf("the old record is asked for after its time: %+v", s.OldKey)
	}
	f.signs(shop, next.Name)
}

func TestANextKeyThatIsNeverProvenChangesNothing(t *testing.T) {
	f, first := verified(t)
	next := f.newKey(shop).NextKey.Record
	for range 40 {
		f.clock.add(12 * time.Hour)
		f.want(f.later(shop), "verified found found")
		f.signs(shop, first.Records[0].Name)
	}
	// A wrong record, one that comes and goes, and one that DNS does not answer
	// for prove nothing either.
	f.zone.set(next.Name, "v=DKIM1; k=rsa; p=abc")
	f.clock.add(settle)
	f.later(shop)
	f.zone.set(next.Name, next.Value)
	f.later(shop)
	f.zone.set(next.Name)
	f.clock.add(settle)
	f.later(shop)
	f.zone.set(next.Name, next.Value)
	f.later(shop)
	f.signs(shop, first.Records[0].Name)
	f.zone.quiet(true)
	f.clock.add(settle)
	f.later(shop)
	f.signs(shop, first.Records[0].Name)
	// DNS is back: the record was there before and is there now.
	f.zone.quiet(false)
	f.later(shop)
	f.signs(shop, next.Name)
}

// The owner took the old record away too early: the next one is there.
func TestTheNextKeyTakesOverAtOnceWhenTheOldRecordIsGone(t *testing.T) {
	f, first := verified(t)
	next := f.newKey(shop).NextKey.Record
	f.zone.set(next.Name, next.Value)
	f.zone.set(first.Records[0].Name)
	f.want(f.later(shop), "verified found found")
	f.signs(shop, next.Name)
}

func TestANextKeyHealsADomainWhoseKeyDoesNotOpen(t *testing.T) {
	f, _ := verified(t)
	f.key("k2", "2")
	f.current("k2")
	if err := os.Remove(filepath.Join(f.keys, "k1")); err != nil {
		t.Fatal(err)
	}
	f.want(f.later(shop), "unusable found found")
	next := f.newKey(shop).NextKey.Record
	f.zone.set(next.Name, next.Value)
	f.want(f.later(shop), "verified found found")
	f.signs(shop, next.Name)

	// A key that waits and never opens does not take over. Its owner gives the
	// domain back and names it again.
	lost := f.newKey(shop).NextKey
	if _, err := f.db.Exec(`UPDATE sender_domains SET next_sealed_key = sealed_key`); err != nil {
		t.Fatal(err)
	}
	f.zone.set(lost.Record.Name, lost.Record.Value)
	f.later(shop)
	f.clock.add(settle)
	f.later(shop)
	f.signs(shop, next.Name)
	f.waits(shop, lost.RequestedAt)
	if err := f.Remove(context.Background(), shop); err != nil {
		t.Fatal(err)
	}
	f.zone.publish(f.put(shop, "mail.example.com"))
	f.want(f.later(shop), "verified found found")
}

// A new vault key is mounted on one replica and not yet on the other. Asked
// there, the key that waits stays: its record may be published already.
func TestAReplicaWithoutTheVaultKeyReplacesNoKeyThatWaits(t *testing.T) {
	f, _ := verified(t)
	next := f.newKey(shop).NextKey
	f.key("k2", "2")
	f.current("k2")
	f.zone.set(next.Record.Name, next.Record.Value)
	f.later(shop) // sealed with k2 from here on
	away := filepath.Join(f.keys, "k2")
	if err := os.Rename(away, filepath.Join(t.TempDir(), "k2")); err != nil {
		t.Fatal(err)
	}
	f.current("k1")
	f.waits(shop, next.RequestedAt)
	f.key("k2", "2")
	f.clock.add(settle)
	f.want(f.later(shop), "verified found found")
	f.signs(shop, next.Record.Name)
}

// A vault that cannot seal at this moment leaves the domain as it is.
func TestAVaultThatCannotSealEndsNothing(t *testing.T) {
	f, first := verified(t)
	f.newKey(shop)
	f.current("k2") // named, and not there yet
	f.clock.add(checkPause)
	if _, err := f.Get(context.Background(), shop); err == nil {
		t.Fatal("the vault sealed with a key that is not there")
	}
	f.signs(shop, first.Records[0].Name)
}

// Both keys follow the vault's.
func TestTheNextKeyFollowsTheVault(t *testing.T) {
	f, _ := verified(t)
	next := f.newKey(shop).NextKey.Record
	f.key("k2", "2")
	f.current("k2")
	f.later(shop)
	if err := os.Remove(filepath.Join(f.keys, "k1")); err != nil {
		t.Fatal(err)
	}
	f.zone.set(next.Name, next.Value)
	f.later(shop)
	f.clock.add(settle)
	f.want(f.later(shop), "verified found found")
	f.signs(shop, next.Name)
}

func TestWhoMayAskForANextKey(t *testing.T) {
	f, _ := verified(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		c    caller.Caller
		want error
	}{
		"a Sovereign":            {caller.Caller{ID: "child-a", Kind: caller.Sovereign}, caller.ErrForbidden},
		"no domain":              {stall, ErrNotFound},
		"the later Organization": {nextShop, ErrNotFound},
		"at once after the last": {shop, ErrTooSoon},
	} {
		if name == "at once after the last" {
			f.clock.add(KeyPause)
			f.put(of("acme", "second"), "news.example.com")
		}
		if _, err := f.NewKey(ctx, tc.c); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Requests and checks at the same moment leave one key that waits and no check
// that takes it away again.
func TestOneOfManyNextKeysWins(t *testing.T) {
	f, first := verified(t)
	// Each registry is a replica: its own pause between two keys.
	replicas := []*Registry{f.registry(), f.registry(), f.registry(), f.registry()}
	f.clock.add(checkPause)
	claimed := f.now()
	if _, err := f.db.Exec(`UPDATE sender_domains SET claimed_at = $1`, claimed); err != nil {
		t.Fatal(err)
	}
	slow, err := f.of(context.Background(), shop.ID, shop.Account)
	if err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	told := make(chan Record, len(replicas))
	for _, r := range replicas {
		all.Add(1)
		go func() {
			defer all.Done()
			s, err := r.NewKey(context.Background(), shop)
			var refused KeyWaitsError
			if err == nil && s.NextKey != nil {
				told <- s.NextKey.Record
			} else if !errors.As(err, &refused) {
				t.Errorf("%+v, %v", s, err)
			}
		}()
	}
	all.Wait()
	if len(told) != 1 {
		t.Fatalf("%d owners were told a key, want one", len(told))
	}
	waits := <-told
	// A check that read the row before the key was asked for ends now.
	if _, err := f.db.Exec(`UPDATE sender_domains SET claimed_at = $1`, claimed); err != nil {
		t.Fatal(err)
	}
	if err := f.check(context.Background(), slow, claimed); err != nil {
		t.Fatal(err)
	}
	if s := f.later(shop); s.NextKey == nil || s.NextKey.Record.Name != waits.Name {
		t.Errorf("the key that waited is gone: %+v", s.NextKey)
	}
	f.signs(shop, first.Records[0].Name)
}

// The service reads a next key by itself, also below a domain it reads hourly.
func TestANextKeyIsReadWithoutAProductThatAsks(t *testing.T) {
	f, _ := verified(t)
	next := f.newKey(shop).NextKey.Record
	f.zone.set(next.Name, next.Value)
	for range 12 {
		f.clock.add(time.Minute)
		if _, err := f.checkDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	f.signs(shop, next.Name)
}

// DNS that is silent for a short and for a long time, that refuses, that gives
// another answer, and that is back.
func TestHowLongTheLastGoodAnswerHolds(t *testing.T) {
	f, s := verified(t)
	name := s.Records[0].Name
	f.zone.quiet(true)
	for range 23 {
		f.clock.add(time.Hour - checkPause)
		f.want(f.later(shop), "verified unread unread")
		f.signs(shop, name)
	}
	f.clock.add(time.Hour - checkPause)
	f.later(shop)
	f.signs(shop, name) // 24 hours to the second
	f.clock.add(time.Second)
	f.sends(shop, "")
	f.want(f.later(shop), "pending unread unread")
	f.clock.add(48 * time.Hour)
	f.want(f.later(shop), "pending unread unread")
	f.sends(shop, "")

	f.zone.quiet(false)
	f.want(f.later(shop), "verified found found")
	f.signs(shop, name)

	// An answer without the record is no silence.
	f.zone.set(name, "v=DKIM1; k=rsa; p=abc")
	f.want(f.later(shop), "pending different found")
	f.sends(shop, "")
	// And silence after it does not bring the domain back.
	f.zone.quiet(true)
	f.want(f.later(shop), "pending unread unread")
	f.sends(shop, "")
}

// nextShop is the same service account of a later Organization with the name of
// the first: only its identity differs.
var nextShop = func() caller.Caller { c := shop; c.Account = "later"; return c }()

// The counters are away, so the removal of the Organization cannot end, and a
// new one takes its name: the domain of the first is gone already.
func TestTheDomainGoesBeforeTheCounters(t *testing.T) {
	f, _ := verified(t)
	ctx := context.Background()
	products := product.NewPostgres(f.db, f.clock)
	if err := products.Put(ctx, shop, "welcome", []byte(`{"defaultLanguage":"en","texts":{"en":{"subject":"Welcome","text":"Hello"}}}`)); err != nil {
		t.Fatal(err)
	}
	f.newKey(shop) // a new key does not make the registration younger
	if _, err := f.db.Exec(`INSERT INTO notices (id, caller_id, caller_kind, caller_name, notice, credential, language, recipient,
			recipient_hash, state, created_at, updated_at, delete_at)
		VALUES ('n', $1, 'organization', 'x', 'welcome', false, 'en', '{}', '\x00', 'sent', $2, $2, $2)`, shop.ID, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.clock.add(time.Minute)
	deleted := f.clock.Now()
	away := errors.New("away")
	if err := products.DeleteOrganization(ctx, "acme", deleted, func(context.Context, []string) error { return away }); !errors.Is(err, away) {
		t.Fatalf("the removal ended: %v", err)
	}
	var keys int
	if err := f.db.QueryRow(`SELECT count(*) FROM sender_domains`).Scan(&keys); err != nil || keys != 0 {
		t.Errorf("%d domains are left, %v", keys, err)
	}
	f.clock.add(time.Hour)
	f.sends(nextShop, "")
	f.zone.publish(f.put(nextShop, "next.example.com"))
	f.later(nextShop)
	// The counters are back, and the event comes again.
	if err := products.DeleteOrganization(ctx, "acme", deleted, func(context.Context, []string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	f.sends(nextShop, "next.example.com")
}

// The later Organization comes before the deletion of the first is told: it
// reads, removes and signs with nothing of it.
func TestALaterOrganizationOfTheSameNameIsAnotherCaller(t *testing.T) {
	f, first := verified(t)
	ctx := context.Background()
	f.sends(nextShop, "")
	if _, err := f.Get(ctx, nextShop); !errors.Is(err, ErrNotFound) {
		t.Errorf("it reads the domain of the first: %v", err)
	}
	if err := f.Remove(ctx, nextShop); !errors.Is(err, ErrNotFound) {
		t.Errorf("it removes the domain of the first: %v", err)
	}
	f.sends(shop, "mail.example.com")
	unknown := shop
	unknown.Account = ""
	f.sends(unknown, "")
	if _, err := f.Put(ctx, unknown, "mail.example.com"); !errors.Is(err, caller.ErrForbidden) {
		t.Errorf("a caller without an identity names a domain: %v", err)
	}

	f.clock.add(KeyPause)
	s := f.put(nextShop, "mail.example.com")
	if s.Records[0].Name == first.Records[0].Name {
		t.Error("the same domain under the same name is not proven again")
	}
	f.want(f.later(nextShop), "pending missing found")
	f.sends(nextShop, "")
	f.sends(shop, "") // a notice of the first that still waits
}

// account reads whose row it is, past the registry.
func (f *fixture) account() (account string) {
	f.t.Helper()
	if err := f.db.QueryRow(`SELECT account FROM sender_domains`).Scan(&account); err != nil {
		f.t.Fatal(err)
	}
	return account
}

// A row without an account is given to nobody, whoever comes and whatever he
// asks. Named again, the domain gets a new key and its owner.
func TestADomainWithoutAnAccountIsNobodys(t *testing.T) {
	f, first := verified(t)
	ctx := context.Background()
	if _, err := f.db.Exec(`UPDATE sender_domains SET account = ''`); err != nil {
		t.Fatal(err)
	}
	unknown := shop
	unknown.Account = ""
	for _, c := range []caller.Caller{shop, nextShop, unknown} {
		f.sends(c, "")
		if _, err := f.Get(ctx, c); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q reads it: %v", c.Account, err)
		}
		if err := f.Remove(ctx, c); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q removes it: %v", c.Account, err)
		}
		if _, err := f.NewKey(ctx, c); err == nil {
			t.Errorf("%q changes its key", c.Account)
		}
	}
	if account := f.account(); account != "" {
		t.Errorf("the row went to %q", account)
	}
	f.clock.add(KeyPause)
	s := f.put(shop, "mail.example.com")
	if s.Records[0].Name == first.Records[0].Name {
		t.Error("the domain is not proven again")
	}
	f.sends(shop, "")
	f.zone.publish(s)
	f.want(f.later(shop), "verified found found")
	f.signs(shop, s.Records[0].Name)
}

// The Organization was made again and its deletion still waits. The first thing
// the later one does is an ordinary notice: the domain of the former one does
// not sign it, and the row stays as it is, with an account and without.
func TestAnOrdinaryNoticeTakesNoDomain(t *testing.T) {
	for _, account := range []string{shop.Account, ""} {
		f, _ := verified(t)
		if _, err := f.db.Exec(`UPDATE sender_domains SET account = $1`, account); err != nil {
			t.Fatal(err)
		}
		f.sends(nextShop, "")
		f.sends(nextShop, "")
		if got := f.account(); got != account {
			t.Errorf("the row of %q went to %q", account, got)
		}
	}
}
