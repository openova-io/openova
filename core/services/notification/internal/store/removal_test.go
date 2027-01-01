package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	erasure       = "0b9f8a52-6a0e-4c43-9d53-0f6c2f4e7a10"
	answerSchema  = "../../../../../docs/contracts/C3-erasure-answered-v1.schema.json"
	aboutNoNotice = `SELECT count(*) FROM outbox WHERE notice_id IS NULL`
)

func digest(id, address string) string {
	sum := sha256.Sum256([]byte(id + ":" + address))
	return hex.EncodeToString(sum[:])
}

func (f *fixture) removeNotices(t *testing.T, ids ...string) {
	t.Helper()
	if err := f.inTx(context.Background(), func(tx *sql.Tx) error {
		return DeleteNotices(context.Background(), tx, ids)
	}); err != nil {
		t.Fatal(err)
	}
}

// answers claims and publishes the waiting answers.
func (f *fixture) answers(t *testing.T) (out []erasureAnswer, ids []string) {
	t.Helper()
	work, err := f.Claim(context.Background(), Event, 100, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range work {
		if err := f.Published(context.Background(), w.Lease); err != nil {
			t.Fatal(err)
		}
		if w.Subject != subjectErased {
			continue
		}
		var e struct{ Data erasureAnswer }
		if err := json.Unmarshal(w.Payload, &e); err != nil {
			t.Fatal(err)
		}
		out, ids = append(out, e.Data), append(ids, w.EventID)
	}
	return out, ids
}

func TestADeletedNoticeStillReportsItsUse(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	n := f.codeNotice(t, "caller-a")
	f.accept(t, n)
	delivery := f.claimOne(t, Delivery) // an attempt is running
	f.removeNotices(t, n.ID)
	if got := f.count(t, `SELECT (SELECT count(*) FROM notices) + (SELECT count(*) FROM idempotency_keys)`); got != 0 {
		t.Errorf("%d rows are left", got)
	}
	if err := f.Settle(ctx, delivery.Lease, Outcome{State: notice.Sent}); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the attempt ends with %v", err)
	}
	w := f.claimOne(t, Event)
	if w.NoticeID != "" || w.Subject != subjectAccepted {
		t.Errorf("event %+v", w)
	}
	if err := f.Published(ctx, w.Lease); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{7*24*time.Hour - time.Second, 1}, {time.Second, 0}} {
		f.clock.add(step.after)
		if _, err := f.Purge(ctx); err != nil {
			t.Fatal(err)
		}
		if got := f.count(t, aboutNoNotice); got != step.want {
			t.Errorf("%d published events are kept, want %d", got, step.want)
		}
	}
}

func TestErase(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	send := func(address string, hash byte, channel string) {
		t.Helper()
		n := f.codeNotice(t, "caller-a")
		n.Request.To.Mail, n.RecipientHash = address, []byte{hash}
		f.accept(t, n)
		if err := f.Settle(ctx, f.claimOne(t, Delivery).Lease, Outcome{State: notice.Sent, Channel: channel}); err != nil {
			t.Fatal(err)
		}
	}
	send("Owner@example.org", 1, "mail")
	f.clock.add(eraseAfter) // this one holds only the hash from now on
	if _, err := f.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	send("owner@Example.org ", 1, "parent")
	send("other@example.org", 2, "parent")
	f.answers(t) // the events of the notices themselves

	for range 2 {
		if err := f.Erase(ctx, erasure, Person{Address: digest(erasure, "owner@example.org")}); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.count(t, `SELECT count(*) FROM notices WHERE recipient_hash = '\x01'`); got != 0 {
		t.Errorf("%d notices to the person are left", got)
	}
	if got := f.count(t, `SELECT count(*) FROM notices`); got != 1 {
		t.Errorf("%d notices to another person, want 1", got)
	}
	got, ids := f.answers(t)
	if len(got) != 2 || ids[0] == ids[1] {
		t.Fatalf("%d answers with the ids %v, want one for each request", len(got), ids)
	}
	until := f.clock.Now().Add(deleteAfter).Format(time.DateOnly)
	for _, a := range got {
		if a.ErasureID != erasure || a.Service != "notification" || len(a.Removed) != 1 || a.Removed[0].Count != 2 ||
			len(a.Kept) != 1 || a.Kept[0].Count != 1 || a.Kept[0].Until != until {
			t.Errorf("answer %+v", a)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM erasures e, outbox o WHERE e.answer::text || o.payload::text ILIKE '%example.org%'`); n != 0 {
		t.Error("the answer names the person")
	}
}

func TestEraseOfAnUnknownPersonIsAnswered(t *testing.T) {
	f := newFixture(t)
	if err := f.Erase(context.Background(), erasure, Person{Address: digest(erasure, "nobody@example.org")}); err != nil {
		t.Fatal(err)
	}
	// The contract asks for two lists, also where nothing was held.
	if n := f.count(t, `SELECT count(*) FROM outbox WHERE payload->'data'->'removed' = '[]' AND payload->'data'->'kept' = '[]'`); n != 1 {
		t.Error("the answer has no empty lists")
	}
	for _, bad := range [][2]string{{"", digest("", "a")}, {erasure, "owner@example.org"}, {"not-an-id", digest("x", "a")}} {
		if err := f.Erase(context.Background(), bad[0], Person{Address: bad[1]}); !errors.Is(err, ErrMalformedErasure) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// The answer is what contract C3 says.
func TestTheAnswerKeepsTheContract(t *testing.T) {
	raw, err := os.ReadFile(answerSchema)
	if err != nil {
		t.Fatal(err)
	}
	type object struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Enum  []string `json:"enum"`
			Items struct {
				Required []string `json:"required"`
			} `json:"items"`
		} `json:"properties"`
	}
	var schema object
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(schema.Properties["service"].Enum, erasureService) {
		t.Errorf("the contract does not know the service %s", erasureService)
	}
	names := func(v any) (out []string) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		for name := range fields {
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}
	for what, pair := range map[string]struct{ have, want []string }{
		"answer":  {names(erasureAnswer{}), schema.Required},
		"removed": {names(erasedItems{}), schema.Properties["removed"].Items.Required},
		"kept":    {names(keptItems{}), schema.Properties["kept"].Items.Required},
	} {
		slices.Sort(pair.want)
		if len(pair.want) == 0 || !slices.Equal(pair.have, pair.want) {
			t.Errorf("%s has the fields %v, the contract %v", what, pair.have, pair.want)
		}
	}
}
