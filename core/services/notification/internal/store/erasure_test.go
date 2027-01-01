package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

// send takes a plain notice and, unless it waits, sends it.
func (f *fixture) send(t *testing.T, to notice.Recipient, hash byte, values string, waits bool) string {
	t.Helper()
	n := f.codeNotice(t, "caller-a")
	n.Credential, n.Sealed = false, nil
	n.Request.To, n.RecipientHash = to, []byte{hash}
	if err := json.Unmarshal([]byte(values), &n.Request.Values); err != nil {
		t.Fatal(err)
	}
	f.accept(t, n)
	if !waits {
		if err := f.Settle(context.Background(), f.claimOne(t, Delivery).Lease, Outcome{State: notice.Sent, Channel: "sms"}); err != nil {
			t.Fatal(err)
		}
	}
	return n.ID
}

func (f *fixture) ids(t *testing.T, where string) (out []string) {
	t.Helper()
	rows, err := f.db.Query(`SELECT id FROM notices WHERE ` + where + ` ORDER BY id`) // #nosec G202 -- the tests' own words
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func sameSet(a, b []string) bool {
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

const plain = `{"code":"none"}`

// A number stands beside the person's address, another is named by the request.
func TestEraseFindsNoticesSentToANumberAlone(t *testing.T) {
	const beside, named, foreign = "+15550100201", "+15550100202", "+15550100203"
	f := newFixture(t)
	ctx := context.Background()
	f.send(t, notice.Recipient{Phone: named}, 2, plain, false)
	f.clock.add(eraseAfter) // only the hash is left of this one
	if _, err := f.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	f.send(t, notice.Recipient{Mail: "owner@example.org", Phone: beside}, 1, plain, false)
	f.send(t, notice.Recipient{Phone: beside}, 3, plain, false)
	f.send(t, notice.Recipient{Phone: named}, 2, plain, false)
	f.send(t, notice.Recipient{Mail: "second@example.org", Phone: named}, 4, plain, false)
	stays := []string{
		f.send(t, notice.Recipient{Mail: "second@example.org"}, 4, plain, false), // the address is not named
		f.send(t, notice.Recipient{Mail: "other@example.org", Phone: beside}, 5, plain, false),
		f.send(t, notice.Recipient{Phone: foreign}, 6, plain, false),
	}
	who := Person{Address: digest(erasure, "owner@example.org"), Phones: []string{digest(erasure, named)}}
	if err := f.Erase(ctx, erasure, who); err != nil {
		t.Fatal(err)
	}
	if got := f.ids(t, `true`); !sameSet(got, stays) {
		t.Errorf("left %v, want %v", got, stays)
	}
	got, _ := f.answers(t)
	if len(got) != 1 || len(got[0].Removed) != 1 || got[0].Removed[0].Count != 5 {
		t.Errorf("answers %+v, want 5 notices removed", got)
	}
}

func TestEraseTakesValuesThatNameThePersonOutOfOtherNotices(t *testing.T) {
	const phone = "+15550100202"
	f := newFixture(t)
	ctx := context.Background()
	to := notice.Recipient{Mail: "admin@example.org"}
	var naming, waiting []string
	for _, values := range []string{
		`{"text":"Dear team, ANN  O'Neil-Smith left."}`,
		`{"list":[{"who":"ann o'neil smith"}]}`,
		`{"link":"https://example.org/?u=Owner@example.org."}`,
		`{"sms":"call +15550100202, please"}`,
	} {
		naming = append(naming, f.send(t, to, 7, values, false))
	}
	other := []string{
		f.send(t, to, 7, `{"text":"Joann O'Neil Smithson and Ann Smith"}`, false),
		f.send(t, to, 7, `{"link":"not.owner@example.org +155501002023"}`, false),
		f.send(t, to, 7, `{"n":12,"b":true,"nothing":null}`, false),
	}
	waiting = append(waiting, f.send(t, to, 7, `{"name":"Ann O’Neil Smith"}`, true))
	f.answers(t) // the events of the notices themselves

	first := Person{Address: digest(erasure, "owner@example.org")}
	if err := f.Erase(ctx, erasure, first); err != nil {
		t.Fatal(err)
	}
	if got := f.ids(t, `plain_values IS NULL`); !sameSet(got, naming[2:3]) {
		t.Errorf("by the address the values of %v went, want %v", got, naming[2:3])
	}
	f.clock.add(time.Minute)
	more := Person{Address: first.Address, Phones: []string{digest(erasure, phone)}, Names: []string{digest(erasure, "ann o neil smith")}}
	for range 2 {
		if err := f.Erase(ctx, erasure, more); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.ids(t, `plain_values IS NULL`); !sameSet(got, naming) {
		t.Errorf("the values of %v went, want %v", got, naming)
	}
	if got := f.ids(t, `plain_values IS NOT NULL`); !sameSet(got, append(other, waiting...)) {
		t.Errorf("the values of %v stay, want %v and %v", got, other, waiting)
	}
	answers, _ := f.answers(t)
	if len(answers) != 3 {
		t.Fatalf("%d answers, want 3", len(answers))
	}
	for i, want := range []int{1, 4, 4} { // the later answers count the first one in
		if a := answers[i]; len(a.Removed) != 1 || a.Removed[0].What != erasedValues || a.Removed[0].Count != want {
			t.Errorf("answer %d = %+v, want %d values", i, a, want)
		}
	}
	// The fixture's notices expire after 10 minutes.
	until := f.clock.Now().Add(9*time.Minute + eraseAfter).Format(time.DateOnly)
	if k := answers[2].Kept; len(answers[0].Kept) != 0 || len(k) != 1 || k[0].Count != 1 || k[0].Until != until || k[0].Reason == "" {
		t.Errorf("kept %+v, want one waiting notice until %s", k, until)
	}

	// The notice that waited is sent; asked with one more name, nothing is kept.
	if err := f.Settle(ctx, f.claimOne(t, Delivery).Lease, Outcome{State: notice.Sent, Channel: "mail"}); err != nil {
		t.Fatal(err)
	}
	f.clock.add(time.Minute)
	more.Names = append(more.Names, digest(erasure, "another"))
	if err := f.Erase(ctx, erasure, more); err != nil {
		t.Fatal(err)
	}
	answers, _ = f.answers(t)
	if len(answers) != 1 || answers[0].Removed[0].Count != 5 || len(answers[0].Kept) != 0 {
		t.Errorf("answers %+v, want 5 values and nothing kept", answers)
	}
}

func TestEraseRefusesWhatIsNoDigest(t *testing.T) {
	f := newFixture(t)
	good := digest(erasure, "x")
	many := make([]string, maxErasureHints+1)
	for i := range many {
		many[i] = digest(erasure, fmt.Sprint(i))
	}
	for name, who := range map[string]Person{
		"a number":        {Address: good, Phones: []string{"+15550100200"}},
		"a name":          {Address: good, Names: []string{"Ann"}},
		"too many":        {Address: good, Names: many},
		"no address":      {Phones: []string{good}},
		"an empty digest": {Address: good, Phones: []string{""}},
	} {
		if err := f.Erase(context.Background(), erasure, who); err != ErrMalformedErasure {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNameWordsAreThoseOfBilling(t *testing.T) {
	// The same table stands in core/services/billing/store/erasure_person_test.go.
	for name, want := range map[string]string{
		" Ann  O'Neil-Smith ": "ann o neil smith",
		"ÉLODIE Müller":       "élodie müller",
		"سارة علي":            "سارة علي",
		"Ann\u00a0Smith, Jr.": "ann smith jr",
	} {
		got := ""
		for i, w := range nameWords(name) {
			if i > 0 {
				got += " "
			}
			got += w
		}
		if got != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
}
