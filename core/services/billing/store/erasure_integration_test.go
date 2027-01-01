package store

// The erasure of a customer against a real PostgreSQL (BSS-623). Same gate as
// voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// erasureRequests returns the payloads of the erasure requests in the outbox.
func erasureRequests(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT payload::text FROM event_outbox WHERE subject = $1 ORDER BY id`, ErasureRequestedSubject)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	return out
}

func resultOf(t *testing.T, r *ErasureReport, service string) ErasureServiceResult {
	t.Helper()
	for _, s := range r.Services {
		if s.Service == service {
			return s
		}
	}
	t.Fatalf("the report does not name %s: %+v", service, r.Services)
	return ErasureServiceResult{}
}

func TestErasure_KeepingTimeIsRecordedPerSovereignAndHasNoDefault(t *testing.T) {
	s, _, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")

	if got, err := s.PurchaseRecordsKeepMonths(ctx); err != nil || got != nil {
		t.Fatalf("keeping time before it is recorded = %v, %v; want none", got, err)
	}
	if _, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{}); !errors.Is(err, ErrErasureKeepingTimeUnset) {
		t.Fatalf("erasure without a keeping time: %v, want ErrErasureKeepingTimeUnset", err)
	}
	for _, months := range []int{MinPurchaseRecordsKeepMonths - 1, MaxPurchaseRecordsKeepMonths + 1} {
		if err := s.SetPurchaseRecordsKeepMonths(ctx, months); err == nil {
			t.Fatalf("a keeping time of %d months was recorded", months)
		}
	}
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 84); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PurchaseRecordsKeepMonths(ctx); err != nil || got == nil || *got != 84 {
		t.Fatalf("keeping time = %v, %v; want 84", got, err)
	}
}

func TestErasure_RequestCarriesTheUserAndNeverTheAddress(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 84); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestErasure(ctx, "user-nobody", "admin", ErasureDetails{}); !errors.Is(err, ErrErasureNoCustomer) {
		t.Fatalf("unknown customer: %v, want ErrErasureNoCustomer", err)
	}
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Complete || len(rep.Services) != len(ErasureServices) {
		t.Fatalf("a new report = %+v; want every service and not complete", rep)
	}
	for _, line := range rep.Services {
		if line.Result != ErasureResultMissing || line.AnsweredAt != nil {
			t.Errorf("%s stands as %q before it answered", line.Service, line.Result)
		}
	}

	sent := erasureRequests(t, db)
	if len(sent) != 1 {
		t.Fatalf("%d requests in the outbox, want 1", len(sent))
	}
	if strings.Contains(sent[0], "@") {
		t.Fatalf("the request carries the mail address: %s", sent[0])
	}
	var req ErasureRequested
	if err := json.Unmarshal([]byte(sent[0]), &req); err != nil {
		t.Fatal(err)
	}
	want := ErasureRequested{ErasureID: rep.ID, UserID: "user-c1", KeepMonths: 84,
		AddressDigest: ErasureAddressDigest(rep.ID, " C1@Example.com ")}
	if !reflect.DeepEqual(req, want) {
		t.Fatalf("request = %+v, want %+v", req, want)
	}
}

func TestErasure_RepeatedWhileOpenSendsTheSameRequestAgain(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 84); err != nil {
		t.Fatal(err)
	}
	first, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	second, err := s.RequestErasure(ctx, "user-c1", "other", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.RequestedBy != "admin" || second.KeepMonths != 84 {
		t.Fatalf("the repeat made another erasure: %+v", second)
	}
	sent := erasureRequests(t, db)
	if len(sent) != 2 || sent[0] != sent[1] {
		t.Fatalf("requests = %v, want the same one twice", sent)
	}
}

func TestErasure_LateAnswerCompletesTheReportAndTheFirstAnswerStays(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 84); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	until := "2033-12-31"
	answer := func(service string, removed int64) {
		t.Helper()
		if err := s.RecordErasureAnswer(ctx, ErasureAnswer{ErasureID: rep.ID, Service: service,
			Removed: []ErasureRemoved{{What: "addresses", Count: removed}},
			Kept: []ErasureKept{{What: "invoices", Count: 2, Reason: "law on invoices", Until: &until},
				{What: "roles", Count: 1, Reason: "still in use"}}}); err != nil {
			t.Fatal(err)
		}
	}
	late := ErasureServices[0]
	for _, service := range ErasureServices[1:] {
		answer(service, 3)
	}
	got, err := s.GetErasure(ctx, rep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Complete || resultOf(t, got, late).Result != ErasureResultMissing {
		t.Fatalf("with %s silent the report = %+v; want it missing and not complete", late, got)
	}

	// A repeated answer finds nothing left: it must not hide the first.
	answer(ErasureServices[1], 0)
	answer(late, 1)
	got, err = s.GetErasure(ctx, rep.ID)
	if err != nil {
		t.Fatal(err)
	}
	line := resultOf(t, got, ErasureServices[1])
	if !got.Complete || got.CompletedAt == nil || line.Result != ErasureResultAnswered || line.Removed[0].Count != 3 {
		t.Fatalf("report after the last answer = %+v", got)
	}
	if k := line.Kept; len(k) != 2 || k[0].Until == nil || *k[0].Until != until || k[1].Until != nil || k[1].Reason == "" {
		t.Fatalf("kept = %+v; want what, why and until when", k)
	}
	var digest string
	if err := db.QueryRow(`SELECT address_digest FROM customer_erasures WHERE id = $1`, rep.ID).Scan(&digest); err != nil || digest != "" {
		t.Fatalf("the digest stays after completion: %q, %v", digest, err)
	}

	// The address is gone: a repeat returns the finished report, sends nothing.
	if _, err := db.Exec(`UPDATE customers SET email = '' WHERE user_id = 'user-c1'`); err != nil {
		t.Fatal(err)
	}
	again, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil || again.ID != rep.ID || !again.Complete || len(erasureRequests(t, db)) != 1 {
		t.Fatalf("repeat after completion = %+v, %v", again, err)
	}
	// An address that came back is new data and a new erasure.
	if _, err := db.Exec(`UPDATE customers SET email = 'c1@example.com' WHERE user_id = 'user-c1'`); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil || fresh.ID == rep.ID || fresh.Complete {
		t.Fatalf("erasure of an address that came back = %+v, %v", fresh, err)
	}
}

func TestErasure_UnknownIDIsNoReportAndNoAnswer(t *testing.T) {
	s, _, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := s.GetErasure(ctx, "none"); !errors.Is(err, ErrErasureUnknown) {
		t.Fatalf("report: %v, want ErrErasureUnknown", err)
	}
	if err := s.RecordErasureAnswer(ctx, ErasureAnswer{ErasureID: "none", Service: "auth"}); !errors.Is(err, ErrErasureUnknown) {
		t.Fatalf("answer: %v, want ErrErasureUnknown", err)
	}
}
