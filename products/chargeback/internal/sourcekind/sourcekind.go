// Package sourcekind holds what a source kind's plug-in and the engine code
// that reaches it through the collector registry both need: the input and
// the rows of the recommendation rules, the purge request and the
// verification error. It imports neither side, so a plug-in and the code
// calling it never import each other.
package sourcekind

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Recommendation severities, in the order the engine ranks them.
const (
	SeverityHigh   = "high"
	SeverityMedium = "medium"
	SeverityLow    = "low"
)

// Input is everything the recommendation rules read.
type Input struct {
	Now       time.Time
	Books     []store.CustomerBook
	Resources []store.LiveResource
	Sources   []store.SourceHealth
	Unpriced  []store.CustomerUnpricedSKU // last 30 days
	CPUUtil   []store.CPUUtilMean         // last 7 days
	// EIPTraffic is the observed outbound traffic per address or shared
	// pipe over the same window, which is what the oversized-reservation
	// rule compares a reservation against.
	EIPTraffic []store.EIPTrafficWindow
	// ReportingCurrency, when set, has Evaluate report every saving in it:
	// a saving computed from a book in another currency is divided by that
	// book's RateToBase (store.ToBase). A row whose book currency has no
	// rate keeps its book currency and carries evidence.unconverted = true,
	// so TotalIn can leave it out rather than add USD to OMR. Empty = no
	// conversion (savings in each book's own currency, as before).
	ReportingCurrency string
}

// Recommendation is one row of GET /recommendations (ui/src/api/types.ts).
type Recommendation struct {
	ID            string         `json:"id"`
	Type          string         `json:"type"`
	Severity      string         `json:"severity"`
	CustomerID    string         `json:"customer_id"`
	CustomerName  string         `json:"customer_name"`
	ResourceID    string         `json:"resource_id,omitempty"`
	ResourceName  string         `json:"resource_name,omitempty"`
	Kind          string         `json:"kind,omitempty"`
	Title         string         `json:"title"`
	Detail        string         `json:"detail"`
	MonthlySaving store.Decimal  `json:"monthly_saving"`
	Currency      string         `json:"currency"`
	Evidence      map[string]any `json:"evidence,omitempty"`
}

type inputKey struct{}

// WithInput hands the rules' input to a kind's Recommender.
func WithInput(ctx context.Context, in Input) context.Context {
	return context.WithValue(ctx, inputKey{}, in)
}

// ErrNoInput is what a Recommender answers when the context carries no input.
var ErrNoInput = errors.New("sourcekind: no recommendation input in the context")

// InputFrom reads the input WithInput stored.
func InputFrom(ctx context.Context) (Input, error) {
	in, ok := ctx.Value(inputKey{}).(Input)
	if !ok {
		return Input{}, ErrNoInput
	}
	return in, nil
}

// EncodeRecommendations is the byte form a Recommender answers with. It
// keeps the Go type of every evidence value (an int stays an int), which a
// JSON round trip would not.
func EncodeRecommendations(rows []Recommendation) ([]byte, error) {
	var b bytes.Buffer
	if err := gob.NewEncoder(&b).Encode(rows); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// DecodeRecommendations reads what EncodeRecommendations wrote.
func DecodeRecommendations(b []byte) ([]Recommendation, error) {
	var rows []Recommendation
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// RatOf reads a money column exactly; empty or unreadable is zero.
func RatOf(d store.Decimal) *big.Rat {
	s := strings.TrimSpace(string(d))
	if s == "" {
		return new(big.Rat)
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return new(big.Rat)
	}
	return r
}

// RateOf is the book's rate of a SKU; ok is false when the book has none.
func RateOf(book store.CustomerBook, sku string) (*big.Rat, bool) {
	d, ok := book.Rates[sku]
	if !ok {
		return nil, false
	}
	return RatOf(d), true
}

// Money renders a rational at the 6-decimal scale of every money column.
func Money(r *big.Rat) store.Decimal {
	return store.Decimal(r.FloatString(6))
}

// Purge is the request the purge route hands a kind's Purger in the
// context, and the answer it reads back.
type Purge struct {
	// ScopeToken is the source's scope token, as stored.
	ScopeToken string
	// Inventory is every resource the source has listed.
	Inventory []store.InventoryItem
	// Excluded is set by the Purger: the ids of the inventory resources the
	// scope leaves out, in inventory order.
	Excluded []string
}

type purgeKey struct{}

// ErrNoScope is what a Purger answers for a source without a scope token.
var ErrNoScope = errors.New("the source has no scope token; nothing is excluded")

// ErrNoPurge is what a Purger answers when the context carries no Purge.
var ErrNoPurge = errors.New("sourcekind: no purge request in the context")

// WithPurge hands a purge request to a kind's Purger.
func WithPurge(ctx context.Context, p *Purge) context.Context {
	return context.WithValue(ctx, purgeKey{}, p)
}

// PurgeFrom reads the request WithPurge stored.
func PurgeFrom(ctx context.Context) (*Purge, error) {
	p, ok := ctx.Value(purgeKey{}).(*Purge)
	if !ok || p == nil {
		return nil, ErrNoPurge
	}
	return p, nil
}

// VerifyError classifies a failed credential check. Message never carries
// the secret; Code is the gateway/service error code when one was returned.
type VerifyError struct {
	Code         string
	Message      string
	Unauthorized bool
	NotPublished bool
}

func (e *VerifyError) Error() string {
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}
