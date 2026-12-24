package offerpub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Subject is the event of a published offer (contract C3); its one consumer,
// catalyst-api, commits the offer to the fleet repository.
const Subject = "catalyst.offer.published.v1"

// IncompleteGauge is 1 while Complete refuses the plans book's document.
const IncompleteGauge = "chargeback_offer_incomplete"

// AddonSKUPattern is the pattern of a feature's addon_sku in the offer
// contract (docs/contracts/commerce-offer.schema.json, the reAddonSKU of
// offer.Parse in core/controllers/pkg/offer); TestAddonSKUPattern_IsTheContracts
// reads it from the schema.
const AddonSKUPattern = `^addon\.[a-z0-9][a-z0-9_.-]*$`

var addonSKU = regexp.MustCompile(AddonSKUPattern)

// Event is the data of Subject.
type Event struct {
	Version     int64           `json:"version"`
	ContentHash string          `json:"contentHash"`
	Document    json.RawMessage `json:"document"`
}

// Result is the version PublishIfChanged wrote (0: none) and its refusal.
type Result struct {
	Version int64
	Refused string
}

// Publisher publishes the offer of the plans book (store.PlanBookName).
type Publisher struct {
	Store   *store.Store
	Seller  string            // the Sovereign's FQDN (SellerOf)
	Metrics *metrics.Registry // nil: metrics.Default
	Now     func() time.Time  // nil: time.Now
	// gate lets one call at a time take a pooled connection (16, store.OpenDB)
	// to wait on the advisory lock, whose holder needs another one to read the
	// document. The engine has one Publisher (startOffer).
	once sync.Once
	gate chan struct{}
}

// PublishIfChanged builds the document of the plans book and, when it is
// complete (Complete) and its content hash differs from the newest stored
// version, writes the next version and one event_outbox row of Subject in
// one transaction. The comparison is with what is stored, never with
// memory: a call after a restart, a retry or a second replica publishes
// nothing twice, and a change that no call published is published by the
// next one.
func (p *Publisher) PublishIfChanged(ctx context.Context) (Result, error) {
	p.once.Do(func() { p.gate = make(chan struct{}, 1) })
	select {
	case p.gate <- struct{}{}:
		defer func() { <-p.gate }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	tx, newest, newestHash, err := p.Store.BeginOffer(ctx)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	doc, refused, err := p.document(ctx)
	if err != nil {
		return Result{}, err
	}
	reg := p.Metrics
	if reg == nil {
		reg = metrics.Default
	}
	incomplete := 0.0
	if refused != "" {
		incomplete = 1
		slog.Warn("offer: not published", "reason", refused)
	}
	reg.Set(IncompleteGauge, "1 while the offer of the plans book is incomplete and not published", nil, incomplete)
	if refused != "" || doc.ContentHash == newestHash {
		return Result{Refused: refused}, nil
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	version := newest + 1
	doc.Version, doc.PublishedAt = &version, now().UTC().Format(time.RFC3339)
	body, err := json.Marshal(doc)
	if err != nil {
		return Result{}, err
	}
	data, err := json.Marshal(Event{Version: version, ContentHash: doc.ContentHash, Document: body})
	if err != nil {
		return Result{}, err
	}
	if err := store.InsertOfferVersion(ctx, tx, version, doc.ContentHash, body); err != nil {
		return Result{}, err
	}
	if _, err := store.EnqueueEvent(ctx, tx, Subject, "", data); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	slog.Info("offer: published", "version", version, "content_hash", doc.ContentHash)
	return Result{Version: version}, nil
}

// document is the plans book's document and Complete's refusal. While the
// default or the committed offer is being written, or is waited for, the plans
// book is not an offer yet and is never published half written: the decision
// row says so (store.DefaultOfferStarted), recorded before the first write.
func (p *Publisher) document(ctx context.Context) (Document, string, error) {
	state, detail, err := p.Store.DefaultOfferOutcome(ctx)
	if err != nil {
		return Document{}, "", err
	}
	if state == store.DefaultOfferStarted {
		if detail == "" {
			detail = "the default offer is being written"
		}
		return Document{}, "the offer of the plans book is not settled: " + detail, nil
	}
	pb, err := p.Store.GetPriceBookByName(ctx, store.PlanBookName)
	if errors.Is(err, store.ErrNotFound) {
		return Document{}, "there is no price book named " + store.PlanBookName, nil
	}
	if err != nil {
		return Document{}, "", err
	}
	if pb.Items, err = p.Store.ListPriceItems(ctx, pb.ID); err != nil {
		return Document{}, "", err
	}
	doc, err := Load(ctx, p.Store, pb, p.Seller)
	if err != nil {
		return Document{}, "", err
	}
	return doc, Complete(doc), nil
}

// Complete is the completeness rule: "" when the document may be published,
// else the sentence that says why not, for the first rule it breaks in this
// order. (1) The document has a package. (2) Every package, in the order of
// the document, has vcpu, memory_gb and disk_gb greater than zero (rule 7 of
// the offer contract: the organization-controller renders them as quota).
// (3) Every feature, in the order of the document, names no add-on or an
// add-on sku the offer contract accepts (AddonSKUPattern: offer.Parse refuses
// the whole document on any other). (4) It names its seller.
func Complete(doc Document) string {
	if len(doc.Packages) == 0 {
		return "the offer has no package"
	}
	for _, pk := range doc.Packages {
		var lacks []string
		for _, dim := range []struct {
			name string
			v    *store.Decimal
		}{{"vcpu", pk.Shape.VCPU}, {"memory_gb", pk.Shape.MemoryGB}, {"disk_gb", pk.Shape.DiskGB}} {
			if dim.v == nil || ratOf(*dim.v).Sign() <= 0 {
				lacks = append(lacks, dim.name)
			}
		}
		if len(lacks) > 0 {
			return fmt.Sprintf("package %s has no %s greater than zero", pk.SKU, strings.Join(lacks, ", "))
		}
	}
	for _, f := range doc.Features {
		if f.AddonSKU != "" && !addonSKU.MatchString(f.AddonSKU) {
			return fmt.Sprintf("feature %s names the add-on sku %q, which the offer contract refuses: an add-on sku matches %s", f.Key, f.AddonSKU, AddonSKUPattern)
		}
	}
	if doc.Seller == "" {
		return "the offer names no seller: EVENT_SOURCE is not chargeback/<sovereign-fqdn>"
	}
	return ""
}
