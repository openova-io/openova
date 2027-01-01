package quota

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/valkey-io/valkey-go"

	"github.com/openova-io/openova/core/services/shared/db"
)

type fixed struct{ now time.Time }

func (f *fixed) Now() time.Time { return f.now }

// slow gives buckets that do not fill again during a test.
func slow() Limits {
	return Limits{
		Notices:     Rate{Burst: 3, Every: time.Hour},
		Credentials: Rate{Burst: 2, Every: time.Hour},
		Recipient:   Rate{Burst: 100, Every: time.Hour},
		Local:       Rate{Burst: 2, Every: time.Minute},
	}
}

// replica is one limiter with its own client on the test's Valkey.
func replica(t *testing.T, limits Limits) *Buckets {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set: run under with-valkey")
	}
	v := NewValkey(func() (valkey.Client, error) { return db.ConnectValkey(addr) })
	t.Cleanup(v.Close)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, err := v.get()
		if err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("no connection: %v", err)
		}
	}
	return New(v, limits, &fixed{})
}

// fresh is a caller id that no other run has used.
func fresh(t *testing.T) string {
	return t.Name() + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

func take(t *testing.T, b *Buckets, a Ask) Decision {
	t.Helper()
	d, err := b.Take(context.Background(), a)
	if err != nil {
		t.Fatalf("Take: %v", err)
	}
	if d.Allowed == (d.RetryAfter > 0) {
		t.Fatalf("a refusal needs a time to wait, a pass has none: %+v", d)
	}
	return d
}

func TestBucketAcrossReplicas(t *testing.T) {
	one, two := replica(t, slow()), replica(t, slow())
	ask := Ask{CallerID: fresh(t), Channel: "mail"}
	for i, b := range []*Buckets{one, two, one} {
		if !take(t, b, ask).Allowed {
			t.Fatalf("notice %d of a burst of 3 refused", i+1)
		}
	}
	d := take(t, two, ask)
	if d.Allowed {
		t.Fatal("the fourth notice passed: the replicas do not share the bucket")
	}
	if d.RetryAfter > time.Hour || d.RetryAfter < 59*time.Minute {
		t.Errorf("RetryAfter = %v, want about one hour", d.RetryAfter)
	}
	if one.local.down || two.local.down {
		t.Error("a replica decided alone although Valkey answered")
	}

	sign := ask
	sign.Credential = true
	if !take(t, one, sign).Allowed {
		t.Error("used-up notices shut the sign-in notice out")
	}
	other := ask
	other.CallerID += "-other"
	if !take(t, one, other).Allowed {
		t.Error("one caller used up the bucket of another")
	}
}

// One caller sends the codes of two sign-in pages. A crowd at the one must not
// shut the other out, in Valkey or while it is away.
func TestAnAllowanceHasItsOwnBucket(t *testing.T) {
	for name, b := range map[string]*Buckets{
		"valkey": replica(t, slow()),
		"local":  New(failing{}, slow(), &fixed{now: time.Unix(1_800_000_000, 0)}),
	} {
		t.Run(name, func(t *testing.T) {
			console := Ask{CallerID: fresh(t), Channel: "mail", Credential: true}
			shop := console
			shop.Allowance = "storefront"
			for i := range 2 {
				if !take(t, b, shop).Allowed {
					t.Fatalf("storefront code %d of a burst of 2 refused", i+1)
				}
			}
			if take(t, b, shop).Allowed {
				t.Fatal("the storefront has no limit")
			}
			for i := range 2 {
				if !take(t, b, console).Allowed {
					t.Fatalf("console code %d of a burst of 2 refused: the storefront used up its limit", i+1)
				}
			}
			if take(t, b, console).Allowed {
				t.Fatal("the console has no limit")
			}
		})
	}
}

func TestBucketFillsAgain(t *testing.T) {
	limits := slow()
	limits.Notices = Rate{Burst: 1, Every: 300 * time.Millisecond}
	b := replica(t, limits)
	ask := Ask{CallerID: fresh(t), Channel: "mail"}
	if !take(t, b, ask).Allowed {
		t.Fatal("first notice refused")
	}
	d := take(t, b, ask)
	if d.Allowed {
		t.Fatal("second notice passed at once")
	}
	time.Sleep(d.RetryAfter + 20*time.Millisecond)
	if !take(t, b, ask).Allowed {
		t.Error("refused after the time the answer named")
	}
}

// A refusal by one bucket takes nothing from the other.
func TestRecipientBucketTakesAllOrNone(t *testing.T) {
	limits := slow()
	limits.Recipient = Rate{Burst: 1, Every: time.Hour}
	b := replica(t, limits)
	id := fresh(t)
	ask := Ask{CallerID: id, Channel: "mail", RecipientHash: []byte(id)}
	if !take(t, b, ask).Allowed {
		t.Fatal("first notice to the recipient refused")
	}
	for range 5 {
		if take(t, b, ask).Allowed {
			t.Fatal("the recipient got more than its bucket")
		}
	}
	other := ask
	other.CallerID += "-other"
	if take(t, b, other).Allowed {
		t.Error("a second caller flooded the same recipient")
	}
	for i := range 2 { // the caller's burst is 3 and one is used
		if !take(t, b, Ask{CallerID: id, Channel: "mail", RecipientHash: []byte(id + strconv.Itoa(i))}).Allowed {
			t.Fatal("the refused notices used up the caller's bucket")
		}
	}
}

func TestValkeyDown(t *testing.T) {
	// A port that was free a moment ago: nothing answers there.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	v := NewValkey(func() (valkey.Client, error) { return db.ConnectValkey(addr) })
	defer v.Close()
	c := &fixed{now: time.Unix(1_800_000_000, 0)}
	downCheck(t, New(v, slow(), c), c)
}

// A connection that is lost later has the same effect as none at the start.
func TestValkeyLost(t *testing.T) {
	b := replica(t, slow())
	c := &fixed{now: time.Unix(1_800_000_000, 0)}
	b.clock = c
	if !take(t, b, Ask{CallerID: fresh(t), Channel: "mail"}).Allowed || b.local.down {
		t.Fatal("Valkey did not answer at the start")
	}
	b.store.(*Valkey).client.Close()
	downCheck(t, b, c)
}

func downCheck(t *testing.T, b *Buckets, c *fixed) {
	t.Helper()
	ask := Ask{CallerID: "a", Channel: "mail"}
	for i := range 2 {
		if !take(t, b, ask).Allowed {
			t.Fatalf("notice %d refused while Valkey is away", i+1)
		}
	}
	d := take(t, b, ask)
	if d.Allowed || d.RetryAfter != time.Minute {
		t.Fatalf("third notice: %+v, want a refusal for one minute", d)
	}
	if !b.local.down {
		t.Error("the change to local limits was not noticed")
	}
	if !take(t, b, Ask{CallerID: "a", Channel: "mail", Credential: true}).Allowed {
		t.Error("used-up notices shut the sign-in notice out")
	}
	if !take(t, b, Ask{CallerID: "b", Channel: "mail"}).Allowed {
		t.Error("one caller used up the bucket of another")
	}
	c.now = c.now.Add(time.Minute)
	if !take(t, b, ask).Allowed {
		t.Error("the local bucket did not fill again")
	}
}

type failing struct{}

func (failing) Eval(context.Context, string, []string, []string) ([]int64, error) {
	return nil, errors.New("away")
}

func TestLocalBucketsAreRemoved(t *testing.T) {
	c := &fixed{now: time.Unix(1_800_000_000, 0)}
	b := New(failing{}, slow(), c)
	for i := range maxLocal {
		take(t, b, Ask{CallerID: strconv.Itoa(i), Channel: "mail"})
	}
	c.now = c.now.Add(time.Hour)
	take(t, b, Ask{CallerID: "last", Channel: "mail"})
	if n := len(b.local.full); n != 1 {
		t.Errorf("%d local buckets left, want 1", n)
	}
}

func TestTakeRefusesToRunWithoutALimit(t *testing.T) {
	limits := slow()
	limits.Credentials = Rate{}
	b := New(failing{}, limits, &fixed{})
	if _, err := b.Take(context.Background(), Ask{CallerID: "a", Credential: true}); err == nil {
		t.Error("a caller without a limit was served")
	}
}

func TestCallerThatLeftIsNoOutage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := New(failing{}, slow(), &fixed{})
	if _, err := b.Take(ctx, Ask{CallerID: "a", Channel: "mail"}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if b.local.down {
		t.Error("counted as an outage of Valkey")
	}
}

func TestUseTellsWhatIsLeftAndCostsNothing(t *testing.T) {
	for name, b := range map[string]*Buckets{
		"Valkey away": New(failing{}, slow(), &fixed{now: time.Unix(1_800_000_000, 0)}),
		"Valkey":      replica(t, slow()),
	} {
		id := fresh(t)
		use := func(callerID string, credential bool) Use {
			t.Helper()
			u, err := b.Use(context.Background(), callerID, "mail", credential)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return u
		}
		full := use(id, false)
		if full.Remaining != full.Burst || full.Burst == 0 {
			t.Errorf("%s: an unused bucket holds %+v", name, full)
		}
		take(t, b, Ask{CallerID: id, Channel: "mail"})
		for range 3 {
			if u := use(id, false); u.Remaining != full.Burst-1 {
				t.Errorf("%s: %d left after one notice, want %d", name, u.Remaining, full.Burst-1)
			}
		}
		if u := use(id, true); u.Remaining != u.Burst {
			t.Errorf("%s: a notice costs %d of the sign-in bucket", name, u.Burst-u.Remaining)
		}
		if u := use(id+"-other", false); u.Remaining != u.Burst {
			t.Errorf("%s: a notice costs another caller", name)
		}
	}
}
