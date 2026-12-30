// Package recommend turns inventory, rates, usage and source state into
// savings and hygiene recommendations (#6867, DESIGN.md §3.7).
//
// The rules are pure: Evaluate reads an Input the store gathered and returns
// rows; nothing here touches a database, so every rule is unit-tested with
// fixtures. Savings are exact rational money rounded once at the end, like
// every rated amount in this service — a saving is a bill the customer
// would not pay, and it must agree with the rate card to the last digit.
//
// This package holds the rules that are the same for every source kind
// (unpriced SKUs, stale sources, missing price books), the currency
// conversion, the order and the totals. A rule that reads one kind's own
// resources lives with that kind's collector, which answers through
// collector.Recommender; Evaluate reaches it through the collector registry
// and never imports a collector.
package recommend

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Rule types. The first five are emitted by a cloud kind's own rules (its
// collector's Recommend) and are listed here for the API's readers.
const (
	TypeStoppedInstanceBilled = "stopped-instance-billed"
	TypeUnattachedVolume      = "unattached-volume"
	TypeUnboundEIP            = "unbound-eip"
	TypeOversizedBandwidth    = "oversized-bandwidth"
	TypeLowCPU                = "low-cpu-utilisation"
	TypeUnpricedSKU           = "unpriced-sku"
	TypeStaleSource           = "stale-source"
	TypeNoPriceBook           = "no-price-book"
)

// Severities.
const (
	SeverityHigh   = sourcekind.SeverityHigh
	SeverityMedium = sourcekind.SeverityMedium
	SeverityLow    = sourcekind.SeverityLow
)

// Thresholds.
const (
	// StaleAfter is how long a verified source may go without a collection
	// tick before it is reported (the collector runs hourly).
	StaleAfter = 2 * time.Hour
)

// Input is everything the rules read.
type Input = sourcekind.Input

// Recommendation is one row of GET /recommendations (ui/src/api/types.ts).
type Recommendation = sourcekind.Recommendation

// Evaluate runs every rule and returns the rows sorted by monthly saving
// descending, then severity, type and id, so the order is stable.
func Evaluate(in Input) []Recommendation {
	books := map[string]store.CustomerBook{}
	for _, b := range in.Books {
		books[b.CustomerID] = b
	}
	rows := []Recommendation{}
	rows = append(rows, kindRules(in)...)
	rows = append(rows, unpricedSKUs(in, books)...)
	rows = append(rows, staleSources(in)...)
	rows = append(rows, noPriceBook(in)...)
	convertToReporting(in, books, rows)
	sort.SliceStable(rows, func(i, j int) bool {
		if c := ratOf(rows[i].MonthlySaving).Cmp(ratOf(rows[j].MonthlySaving)); c != 0 {
			return c > 0
		}
		if a, b := severityRank(rows[i].Severity), severityRank(rows[j].Severity); a != b {
			return a < b
		}
		if rows[i].Type != rows[j].Type {
			return rows[i].Type < rows[j].Type
		}
		return rows[i].ID < rows[j].ID
	})
	return rows
}

// kindRules asks every registered kind that holds rules of its own
// (collector.Recommender) for its rows, in kind order, the input in the
// context. A kind whose answer cannot be read is logged and left out; the
// rules of every other kind still run.
func kindRules(in Input) []Recommendation {
	ctx := sourcekind.WithInput(context.Background(), in)
	var out []Recommendation
	for _, kind := range collector.Kinds() {
		c, _ := collector.Get(kind)
		rec, ok := c.(collector.Recommender)
		if !ok {
			continue
		}
		b, err := rec.Recommend(ctx, collector.Source{Kind: kind})
		if err != nil {
			slog.Error("recommendations of a source kind", "kind", kind, "error", err)
			continue
		}
		rows, err := sourcekind.DecodeRecommendations(b)
		if err != nil {
			slog.Error("recommendations of a source kind", "kind", kind, "error", err)
			continue
		}
		out = append(out, rows...)
	}
	return out
}

// convertToReporting rewrites each row's saving into in.ReportingCurrency
// (no-op when it is empty). A zero saving is zero in any currency and is
// simply relabelled; a non-zero saving needs the book's rate, and without
// one the row keeps its currency and is marked unconverted.
func convertToReporting(in Input, books map[string]store.CustomerBook, rows []Recommendation) {
	if in.ReportingCurrency == "" {
		return
	}
	for i := range rows {
		r := &rows[i]
		if r.Currency == "" || r.Currency == in.ReportingCurrency || ratOf(r.MonthlySaving).Sign() == 0 {
			r.Currency = in.ReportingCurrency
			continue
		}
		if v, ok := store.ToBase(r.MonthlySaving, books[r.CustomerID].RateToBase); ok {
			r.MonthlySaving, r.Currency = v, in.ReportingCurrency
			continue
		}
		if r.Evidence == nil {
			r.Evidence = map[string]any{}
		}
		r.Evidence["unconverted"] = true
	}
}

// Total sums the monthly savings exactly, whatever currency each row is in
// — meaningful only when every row shares one. Callers that converted
// (Input.ReportingCurrency) use TotalIn.
func Total(rows []Recommendation) store.Decimal {
	t := new(big.Rat)
	for _, r := range rows {
		t.Add(t, ratOf(r.MonthlySaving))
	}
	return money(t)
}

// TotalIn sums the savings of the rows in one currency, exactly; rows in
// any other currency (unconverted) are left out.
func TotalIn(rows []Recommendation, currency string) store.Decimal {
	t := new(big.Rat)
	for _, r := range rows {
		if r.Currency == currency {
			t.Add(t, ratOf(r.MonthlySaving))
		}
	}
	return money(t)
}

// UnconvertedSavings lists, per currency other than the reporting one, the
// rows whose saving could not be converted and what they sum to in that
// currency — the recommendations' twin of the explorer's unconverted list.
func UnconvertedSavings(rows []Recommendation, reporting string) []store.UnconvertedCurrency {
	sums := map[string]*store.UnconvertedCurrency{}
	var order []string
	for _, r := range rows {
		if r.Currency == "" || r.Currency == reporting {
			continue
		}
		u, ok := sums[r.Currency]
		if !ok {
			u = &store.UnconvertedCurrency{Currency: r.Currency, Cost: "0.000000"}
			sums[r.Currency] = u
			order = append(order, r.Currency)
		}
		u.Records++
		u.Cost = money(new(big.Rat).Add(ratOf(u.Cost), ratOf(r.MonthlySaving)))
	}
	sort.Strings(order)
	out := []store.UnconvertedCurrency{}
	for _, c := range order {
		out = append(out, *sums[c])
	}
	return out
}

// Currency is the currency the totals are in: the first row that carries
// one, else the first customer book in scope, else empty.
func Currency(rows []Recommendation, books []store.CustomerBook) string {
	for _, r := range rows {
		if r.Currency != "" {
			return r.Currency
		}
	}
	for _, b := range books {
		if b.HasBook && b.Currency != "" {
			return b.Currency
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// unpriced-sku
// ---------------------------------------------------------------------------

func unpricedSKUs(in Input, books map[string]store.CustomerBook) []Recommendation {
	var out []Recommendation
	for _, u := range in.Unpriced {
		book, ok := books[u.CustomerID]
		// A sampled measurement is a metric, not a meter: telling the
		// operator to put a price on a gigabyte figure the cloud never
		// charged for would be wrong advice. The store's aggregates leave
		// them out for the same reason; this is the belt to that braces.
		if !ok || !book.HasBook || store.IsMetricSKU(u.SKU) {
			continue
		}
		if _, priced := rateOf(book, u.SKU); priced {
			continue
		}
		out = append(out, Recommendation{
			ID: TypeUnpricedSKU + ":" + u.CustomerID + ":" + u.SKU, Type: TypeUnpricedSKU, Severity: SeverityHigh,
			CustomerID: u.CustomerID, CustomerName: u.CustomerName,
			Title:         "Unpriced SKU " + u.SKU,
			Detail:        fmt.Sprintf("%s %s of %s across %d resources in the last 30 days has no rate in price book %s: it rates to zero on every statement.", trimDec(u.Quantity), u.Unit, u.SKU, u.Resources, book.BookName),
			MonthlySaving: "0.000000", Currency: book.Currency,
			Evidence: map[string]any{"sku": u.SKU, "quantity_30d": u.Quantity, "unit": u.Unit, "resources": u.Resources, "price_book": book.BookName},
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// stale-source
// ---------------------------------------------------------------------------

func staleSources(in Input) []Recommendation {
	var out []Recommendation
	for _, s := range in.Sources {
		var reason, title string
		switch {
		case s.Status == "failed":
			reason, title = "failed", "Source failed"
		case s.Status != "verified" || s.CustomerStatus != "active":
			// Pending sources were never collected; sources of inactive
			// customers are skipped by the collector by design.
			continue
		case s.LastError != "":
			reason, title = "error", "Source reporting errors"
		case s.LastCollectedAt == nil:
			reason, title = "never-collected", "Source never collected"
		case in.Now.Sub(*s.LastCollectedAt) > StaleAfter:
			reason, title = "stale", "Source not collecting"
		default:
			continue
		}
		name := s.Kind
		if s.Region != "" || s.ProjectID != "" {
			name = strings.TrimPrefix(s.Region+"/"+s.ProjectID, "/")
		}
		ev := map[string]any{"source_id": s.SourceID, "status": s.Status, "reason": reason, "stale_after_minutes": int(StaleAfter.Minutes())}
		detail := fmt.Sprintf("Source %s of %s ", name, s.CustomerName)
		switch reason {
		case "failed":
			detail += "failed verification"
		case "error":
			detail += "is reporting collection errors"
		case "never-collected":
			detail += "has never completed a collection"
		case "stale":
			age := in.Now.Sub(*s.LastCollectedAt).Round(time.Minute)
			ev["age_minutes"] = int(age.Minutes())
			detail += fmt.Sprintf("last collected %s ago", age)
		}
		if s.LastCollectedAt != nil {
			ev["last_collected_at"] = s.LastCollectedAt.UTC().Format(time.RFC3339)
		}
		if s.LastError != "" {
			ev["last_error"] = s.LastError
			detail += ": " + s.LastError
		}
		detail += ". Usage is not being recorded, so its statements under-bill."
		out = append(out, Recommendation{
			ID: TypeStaleSource + ":" + s.SourceID, Type: TypeStaleSource, Severity: SeverityMedium,
			CustomerID: s.CustomerID, CustomerName: s.CustomerName,
			Title: title, Detail: detail, MonthlySaving: "0.000000", Evidence: ev,
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// no-price-book
// ---------------------------------------------------------------------------

// noPriceBook flags a customer none of whose sources has a book, and — since
// a book is assigned per source (DESIGN.md §2) — each individual source that
// has none while the customer's others do.
func noPriceBook(in Input) []Recommendation {
	var out []Recommendation
	for _, b := range in.Books {
		if !b.HasBook {
			out = append(out, Recommendation{
				ID: TypeNoPriceBook + ":" + b.CustomerID, Type: TypeNoPriceBook, Severity: SeverityHigh,
				CustomerID: b.CustomerID, CustomerName: b.CustomerName,
				Title:         "No price book",
				Detail:        fmt.Sprintf("%s has no price book on any of its sources: every SKU is unpriced and its statements rate to zero. Assign a rate card to each source.", b.CustomerName),
				MonthlySaving: "0.000000", Evidence: map[string]any{"customer_status": b.Status},
			})
			continue
		}
		for _, src := range b.UnbookedSources {
			out = append(out, Recommendation{
				ID: TypeNoPriceBook + ":" + b.CustomerID + ":" + src, Type: TypeNoPriceBook, Severity: SeverityHigh,
				CustomerID: b.CustomerID, CustomerName: b.CustomerName,
				Title:         "Source without a price book: " + src,
				Detail:        fmt.Sprintf("Source %s of %s has no price book: its usage is unpriced and rates to zero on every statement. Assign a rate card of the source's layer.", src, b.CustomerName),
				MonthlySaving: "0.000000", Evidence: map[string]any{"customer_status": b.Status, "source": src},
			})
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func severityRank(s string) int {
	switch s {
	case SeverityHigh:
		return 0
	case SeverityMedium:
		return 1
	}
	return 2
}

func trimDec(d store.Decimal) string {
	s := string(d)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

func ratOf(d store.Decimal) *big.Rat { return sourcekind.RatOf(d) }

func rateOf(book store.CustomerBook, sku string) (*big.Rat, bool) {
	return sourcekind.RateOf(book, sku)
}

// money renders a rational at the 6-decimal scale of every money column.
func money(r *big.Rat) store.Decimal { return sourcekind.Money(r) }
