package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestErasureDetails_WhatCanBeLookedFor(t *testing.T) {
	eleven := make([]string, maxErasureDetails+1)
	for i := range eleven {
		eleven[i] = "+15550100200"
	}
	for name, tc := range map[string]struct {
		d  ErasureDetails
		ok bool
	}{
		"nothing":        {ErasureDetails{}, true},
		"both":           {ErasureDetails{Phones: []string{" +15550100200 "}, Names: []string{"Ann O'Neil", "李明"}}, true},
		"local number":   {ErasureDetails{Phones: []string{"0555 010 0200"}}, false},
		"one letter":     {ErasureDetails{Names: []string{"A."}}, false},
		"no letter":      {ErasureDetails{Names: []string{" - "}}, false},
		"nine words":     {ErasureDetails{Names: []string{"a b c d e f g h i"}}, false},
		"a long name":    {ErasureDetails{Names: []string{strings.Repeat("a", maxNameLength+1)}}, false},
		"eleven numbers": {ErasureDetails{Phones: eleven}, false},
	} {
		if err := tc.d.Check(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNameWords_AreThoseOfTheNotificationService(t *testing.T) {
	// The same table stands in core/services/notification/internal/store/erasure_test.go.
	for name, want := range map[string]string{
		" Ann  O'Neil-Smith ": "ann o neil smith",
		"ÉLODIE Müller":       "élodie müller",
		"سارة علي":            "سارة علي",
		"Ann\u00a0Smith, Jr.": "ann smith jr",
	} {
		if got := strings.Join(NameWords(name), " "); got != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
}

func TestErasure_ANumberOrANameAddedLaterAsksTheNotificationServiceAnew(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	ask := func(d ErasureDetails) *ErasureReport {
		t.Helper()
		rep, err := s.RequestErasure(ctx, "user-c1", "admin", d)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	id := ask(ErasureDetails{Phones: []string{"+15550100200"}}).ID
	answer := func(service string, count int64) {
		t.Helper()
		if err := s.RecordErasureAnswer(ctx, ErasureAnswer{ErasureID: id, Service: service,
			Removed: []ErasureRemoved{{What: "rows", Count: count}}, Kept: []ErasureKept{}}); err != nil {
			t.Fatal(err)
		}
	}
	answer("notification", 1)
	answer("chargeback", 1)
	if got := ask(ErasureDetails{Phones: []string{"+15550100200"}}); resultOf(t, got, "notification").Result != ErasureResultAnswered {
		t.Error("the same request again took the answer back")
	}
	rep := ask(ErasureDetails{Names: []string{"Ann  Smith"}})
	if line := resultOf(t, rep, "notification"); line.Result != ErasureResultMissing || line.Removed[0].Count != 1 {
		t.Errorf("notification = %+v, want it missing with its older answer readable", line)
	}
	if resultOf(t, rep, "chargeback").Result != ErasureResultAnswered {
		t.Error("a service that reads neither owes its answer anew")
	}
	answer("notification", 4)
	answer("chargeback", 0)
	rep = ask(ErasureDetails{})
	if resultOf(t, rep, "notification").Removed[0].Count != 4 || resultOf(t, rep, "chargeback").Removed[0].Count != 1 {
		t.Errorf("report = %+v", rep.Services)
	}

	full := ErasureDetails{Phones: make([]string, maxErasureDigests)}
	for i := range full.Phones {
		full.Phones[i] = fmt.Sprintf("+15550101%03d", i)
	}
	if _, err := s.RequestErasure(ctx, "user-c1", "admin", full); !errors.Is(err, ErrErasureTooMany) {
		t.Errorf("more numbers than one request can carry: %v, want ErrErasureTooMany", err)
	}

	sent := erasureRequests(t, db)
	for _, text := range sent {
		if strings.Contains(text, "5550100200") || strings.Contains(strings.ToLower(text), "smith") {
			t.Fatalf("the request carries the number or the name: %s", text)
		}
	}
	var last ErasureRequested
	if err := json.Unmarshal([]byte(sent[len(sent)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(last.PhoneDigests, []string{ErasurePhoneDigest(id, "+15550100200")}) ||
		!slices.Equal(last.NameDigests, []string{ErasureNameDigest(id, "ann smith")}) {
		t.Errorf("the last request has %v and %v, want everything named so far", last.PhoneDigests, last.NameDigests)
	}

	for _, service := range []string{"auth", "billing", "organization"} {
		answer(service, 0)
	}
	var left int
	if err := db.QueryRow(`SELECT cardinality(phone_digests) + cardinality(name_digests) + length(address_digest) FROM customer_erasures`).Scan(&left); err != nil || left != 0 {
		t.Errorf("a digest stays after the last answer: %d, %v", left, err)
	}
	if _, err := db.Exec(`UPDATE customers SET email = ''`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{Names: []string{"Ann"}}); !errors.Is(err, ErrErasureFinished) {
		t.Errorf("a name for a finished erasure: %v, want ErrErasureFinished", err)
	}
}

func TestErasure_WhoOwesAnAnswerFollowsWhatIsInstalled(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	ask := func(absent ...string) (*ErasureReport, []string) {
		t.Helper()
		rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{NotInstalled: absent})
		if err != nil {
			t.Fatal(err)
		}
		var owing []string
		for _, line := range rep.Services {
			owing = append(owing, line.Service)
		}
		return rep, owing
	}
	if _, got := ask("chargeback", "notification"); !slices.Equal(got, []string{"auth", "billing", "organization"}) {
		t.Fatalf("awaited: %v", got)
	}
	rep, got := ask("notification") // chargeback was installed since
	if !slices.Equal(got, []string{"auth", "billing", "chargeback", "organization"}) {
		t.Fatalf("awaited after an installation: %v", got)
	}
	for _, service := range []string{"auth", "billing", "organization"} {
		if err := s.RecordErasureAnswer(ctx, ErasureAnswer{ErasureID: rep.ID, Service: service}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.GetErasure(ctx, rep.ID); err != nil || got.Complete {
		t.Fatalf("complete without chargeback: %+v, %v", got, err)
	}
	before := len(erasureRequests(t, db))
	rep, got = ask("chargeback", "notification") // and was removed again
	if !rep.Complete || !slices.Equal(got, []string{"auth", "billing", "organization"}) {
		t.Errorf("complete %t with %v; the only service missing is not installed", rep.Complete, got)
	}
	if n := len(erasureRequests(t, db)); n != before {
		t.Error("a finished erasure was asked again")
	}
}
