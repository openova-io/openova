package sourcekind_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The byte form a Recommender answers with must give back every row as it
// was, the Go type of each evidence value included: an int that came back
// as a float64 would print "168" as "168" in JSON but compare unequal in
// every caller that reads it, and a JSON round trip does exactly that.
func TestRecommendationsKeepTheirValuesAndTypes(t *testing.T) {
	rows := []sourcekind.Recommendation{
		{
			ID: "r1", Type: "stopped-instance", Severity: sourcekind.SeverityHigh,
			CustomerID: "c1", CustomerName: "Acme", ResourceID: "vm-1", ResourceName: "web",
			Kind: "ecs", Title: "t", Detail: "d", MonthlySaving: "219.000000", Currency: "OMR",
			Evidence: map[string]any{"hours": 168, "peak_hour_mbps": 2.67, "status": "SHUTOFF", "unpriced": true, "skus": []string{"a", "b"}},
		},
		{ID: "r2", Type: "unpriced-sku", Severity: sourcekind.SeverityLow, MonthlySaving: "0.000000"},
	}
	b, err := sourcekind.EncodeRecommendations(rows)
	if err != nil {
		t.Fatal(err)
	}
	got, err := sourcekind.DecodeRecommendations(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, rows) {
		t.Fatalf("decoded\n%#v\nwant\n%#v", got, rows)
	}
	types := map[string]string{"hours": "int", "peak_hour_mbps": "float64", "status": "string", "unpriced": "bool", "skus": "[]string"}
	for k, want := range types {
		if gotType := fmt.Sprintf("%T", got[0].Evidence[k]); gotType != want {
			t.Errorf("evidence %s came back as %s, want %s", k, gotType, want)
		}
	}
	if _, err := sourcekind.DecodeRecommendations([]byte("not gob")); err == nil {
		t.Fatal("decoding bytes that are not the encoded form succeeded")
	}
}

func TestTheContextCarriesTheInputAndThePurge(t *testing.T) {
	ctx := context.Background()
	if _, err := sourcekind.InputFrom(ctx); !errors.Is(err, sourcekind.ErrNoInput) {
		t.Fatalf("InputFrom without input: %v, want ErrNoInput", err)
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	in, err := sourcekind.InputFrom(sourcekind.WithInput(ctx, sourcekind.Input{Now: now, ReportingCurrency: "OMR"}))
	if err != nil || !in.Now.Equal(now) || in.ReportingCurrency != "OMR" {
		t.Fatalf("InputFrom = %+v %v; want the input stored", in, err)
	}

	if _, err := sourcekind.PurgeFrom(ctx); !errors.Is(err, sourcekind.ErrNoPurge) {
		t.Fatalf("PurgeFrom without a purge: %v, want ErrNoPurge", err)
	}
	if _, err := sourcekind.PurgeFrom(sourcekind.WithPurge(ctx, nil)); !errors.Is(err, sourcekind.ErrNoPurge) {
		t.Fatalf("PurgeFrom of a nil purge: %v, want ErrNoPurge", err)
	}
	p := &sourcekind.Purge{ScopeToken: "9a1f230f"}
	got, err := sourcekind.PurgeFrom(sourcekind.WithPurge(ctx, p))
	if err != nil || got != p {
		t.Fatalf("PurgeFrom = %p %v; want the request %p itself, so the Purger's answer reaches the caller", got, err, p)
	}
}

func TestVerifyErrorText(t *testing.T) {
	cases := []struct {
		err  sourcekind.VerifyError
		want string
	}{
		{sourcekind.VerifyError{Code: "APIGW.0301", Message: "verify aksk signature fail", Unauthorized: true}, "APIGW.0301: verify aksk signature fail"},
		{sourcekind.VerifyError{Message: "dial tcp: timeout"}, "dial tcp: timeout"},
	}
	for _, tc := range cases {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("Error() = %q, want %q", got, tc.want)
		}
	}
}

func TestMoneyHelpers(t *testing.T) {
	cases := []struct {
		in   store.Decimal
		want *big.Rat
	}{
		{"", new(big.Rat)},
		{"  ", new(big.Rat)},
		{"abc", new(big.Rat)},
		{" 1.5 ", big.NewRat(3, 2)},
		{"0.000001", big.NewRat(1, 1000000)},
		{"-2", big.NewRat(-2, 1)},
	}
	for _, tc := range cases {
		if got := sourcekind.RatOf(tc.in); got.Cmp(tc.want) != 0 {
			t.Errorf("RatOf(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	book := store.CustomerBook{Rates: map[string]store.Decimal{"ecs.s6": "0.125000"}}
	if r, ok := sourcekind.RateOf(book, "ecs.s6"); !ok || r.Cmp(big.NewRat(1, 8)) != 0 {
		t.Errorf("RateOf(ecs.s6) = %v %v; want 1/8, true", r, ok)
	}
	if r, ok := sourcekind.RateOf(book, "ecs.c7"); ok || r != nil {
		t.Errorf("RateOf(ecs.c7) = %v %v; want nil, false", r, ok)
	}
	if got := sourcekind.Money(big.NewRat(1, 3)); got != "0.333333" {
		t.Errorf("Money(1/3) = %q, want 0.333333", got)
	}
	if got := sourcekind.Money(big.NewRat(73, 1)); got != "73.000000" {
		t.Errorf("Money(73) = %q, want 73.000000", got)
	}
}
