package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/offer"
)

// THE DEFAULT OFFER (DESIGN.md §22.12). The engine ships the package ladder
// a fresh Sovereign publishes (internal/offer/default-offer.json) and writes
// it into the plans book ONCE, on the first start against a database whose
// plans book carries no offer. Before this the offer existed only as rows a
// script or a person typed into one installation's database, so a fresh
// database answered 404 on GET /api/v1/public/packages and the storefront had
// nothing to sell from.
//
// Exactly once, never over a sovereign-admin's entry:
//
//   - the decision is recorded in default_offer (one row): `applied` after
//     the offer was written, `skipped` when the database already carried an
//     offer at the first start. Either is final: no later start, restart or
//     upgrade writes the offer again, whatever the book holds by then and
//     whatever a newer release's file says;
//   - "carries an offer" is any feature at all, or any package cell or
//     package setting on the plans book. A plans book with only its plan
//     items (what the Organization sync creates) carries none, and is filled;
//   - nothing that exists is overwritten: a price item already in the book
//     keeps its price (a plan priced differently from the file is logged), a
//     feature already there keeps its fields;
//   - `started` is recorded before the first write. A start that dies
//     mid-way leaves it, and the next start finishes the same writes — every
//     write is an upsert of the engine's own rows, so finishing is safe;
//   - two replicas start together: a session advisory lock makes the second
//     wait and then read the first one's decision.
//
// Every write goes through the store's own rules (PutPriceItems,
// CreateFeature, PutEntitlement, PutPackageSettings, PutIcon,
// PutFeatureGroupIcon), so the file cannot publish a cell the console could
// not have entered.
//
// THE COMMITTED OFFER comes first. An engine without packages (package_settings
// empty, no decision recorded) on a cluster that already holds a committed
// offer — version N of the commerce-offer ConfigMap, published by an engine
// whose database is gone — adopts that offer instead of the default
// (AdoptCommittedOffer): it writes the committed packages through the same
// writer, its stated prices winning over the book's, removes the plan items
// the committed offer does not sell, and records version N as committed, so
// its next publication is N+1 and never a version the cluster refuses. The
// decision is the same row: `started` with an import detail while it runs,
// `applied` after. EnsureDefaultOffer never finishes an unfinished import
// with the default offer.
//
//   - two replicas import together: the same session advisory lock makes the
//     second wait and then read the first one's decision;
//   - the removal of the unsold plan items and the committed version are one
//     transaction: both land or neither does. The package writes before it
//     are upserts, so an import that died at any point — its writes landed
//     or not — is finished by the next import with the same data;
//   - a plan item is removed only while the engine can see who is on it: a
//     rebuilt database holds no customer until the Organization sync writes
//     them, so with no customer at all nothing is removed and the detail says
//     so; a plan a customer is on stays;
//   - with the adapter on, an engine that finds no committed offer, or
//     cannot read or import it, never stops (NoteOfferNotImported): the
//     detail records `not imported` and why, the default offer stays out
//     (EnsureDefaultOffer answers ErrOfferImportPending), the engine holds
//     no package setting and applies no price of the offer
//     (RefuseWhileWaiting refuses the class A writers: rating, statements,
//     invoices, estimates, the plans book's prices, the close of a period;
//     setup and a customer's money are always written; usage is still
//     taken in), the watch imports the offer when the cluster holds it, and
//     the next run rates the whole period;
//   - a committed offer of version 0 ends that wait: it is the document
//     catalyst-api commits to a Sovereign that has none, so the cluster says
//     that nobody has published, and only this engine's first publication
//     makes it version 1. The engine takes the default offer
//     (TakeDefaultOffer), at start or when the watch sees version 0, under
//     the same lock and with the same decision row. A recorded decision and
//     an import of a published version that has started are never replaced;
//   - with the adapter off no committed offer exists: the default offer is
//     the engine's as before, and a wait an earlier start recorded is
//     released (ReleaseOfferWait).

const defaultOfferMigrationSQL = `
CREATE TABLE IF NOT EXISTS default_offer (
	id SMALLINT PRIMARY KEY DEFAULT 1,
	state TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	CONSTRAINT default_offer_id_check CHECK (id = 1),
	CONSTRAINT default_offer_state_check CHECK (state IN ('started','applied','skipped'))
);
`

// MigrationDefaultOffer is the schema_migrations version of the default-offer
// migration, located by content like the others.
var MigrationDefaultOffer = func() int {
	for i, m := range migrations {
		if m == defaultOfferMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// The recorded states of the default offer.
const (
	DefaultOfferStarted = "started"
	DefaultOfferApplied = "applied"
	DefaultOfferSkipped = "skipped"
)

// defaultOfferLock is the advisory lock key the ensure step holds ("cbdo").
const defaultOfferLock int64 = 0x6362646f

// DefaultOfferResult is what EnsureDefaultOffer decided.
type DefaultOfferResult struct {
	// State is the recorded state after the call: applied or skipped.
	State string
	// Wrote is true when this call wrote the offer.
	Wrote bool
	// Detail says why it was skipped, or what was written.
	Detail string
}

// EnsureDefaultOffer writes o into the plans book once (see the comment at
// the top of this file). actor is the audit actor of the one audit entry the
// write records.
func (s *Store) EnsureDefaultOffer(ctx context.Context, o offer.Offer, actor string) (DefaultOfferResult, error) {
	return s.ensureDefaultOffer(ctx, o, actor, false)
}

// TakeDefaultOffer is EnsureDefaultOffer for an engine whose cluster holds
// version 0 of the committed offer, so no engine has published one: a
// recorded wait (not imported) is no reason to leave the default offer out.
// It is safe to call at every observation: a decision stays, an import of a
// published version that has started still answers ErrOfferImportPending, and
// a default offer half written is finished.
func (s *Store) TakeDefaultOffer(ctx context.Context, o offer.Offer, actor string) (DefaultOfferResult, error) {
	return s.ensureDefaultOffer(ctx, o, actor, true)
}

// ensureDefaultOffer is the one writer of the default offer. unpublished says
// that the cluster holds version 0: a plain wait then counts as no decision.
func (s *Store) ensureDefaultOffer(ctx context.Context, o offer.Offer, actor string, unpublished bool) (DefaultOfferResult, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return DefaultOfferResult{}, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, defaultOfferLock); err != nil {
		return DefaultOfferResult{}, fmt.Errorf("default offer: take the lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, defaultOfferLock)
	}()

	var state, detail string
	err = conn.QueryRowContext(ctx, `SELECT state, detail FROM default_offer WHERE id = 1`).Scan(&state, &detail)
	switch {
	case err == nil && state != DefaultOfferStarted:
		return DefaultOfferResult{State: state, Detail: detail}, nil
	case err == nil && importPending(state, detail) && (!unpublished || importStarted(detail)):
		// An import of the committed offer is pending (it died mid-way, or
		// could not read the offer): only the import settles it, never the
		// default offer over the committed packages.
		return DefaultOfferResult{State: state, Detail: detail}, fmt.Errorf("default offer: %w (%s)", ErrOfferImportPending, detail)
	case err == nil && !importPending(state, detail):
		// A previous start died mid-way: finish its writes.
	case err == nil, errors.Is(err, sql.ErrNoRows):
		// No decision yet, or a wait for an offer nobody has published.
		present, why, err := s.offerPresent(ctx)
		if err != nil {
			return DefaultOfferResult{}, err
		}
		if present {
			if err := setDefaultOffer(ctx, conn, DefaultOfferSkipped, why); err != nil {
				return DefaultOfferResult{}, err
			}
			return DefaultOfferResult{State: DefaultOfferSkipped, Detail: why}, nil
		}
		if err := setDefaultOffer(ctx, conn, DefaultOfferStarted, ""); err != nil {
			return DefaultOfferResult{}, err
		}
	default:
		return DefaultOfferResult{}, mapErr(err)
	}
	written, err := s.writeDefaultOffer(ctx, o, nil)
	if err != nil {
		return DefaultOfferResult{State: DefaultOfferStarted}, fmt.Errorf("default offer: %w", err)
	}
	if err := setDefaultOffer(ctx, conn, DefaultOfferApplied, written); err != nil {
		return DefaultOfferResult{}, err
	}
	if err := s.Audit(ctx, nil, actor, "default_offer.applied", map[string]any{"price_book": PlanBookName, "written": written}); err != nil {
		return DefaultOfferResult{}, err
	}
	return DefaultOfferResult{State: DefaultOfferApplied, Wrote: true, Detail: written}, nil
}

func setDefaultOffer(ctx context.Context, conn *sql.Conn, state, detail string) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO default_offer (id, state, detail) VALUES (1, $1, $2)
		ON CONFLICT (id) DO UPDATE SET state = EXCLUDED.state, detail = EXCLUDED.detail, updated_at = now()`, state, detail)
	return mapErr(err)
}

// offerPresent reports whether the database already carries an offer: any
// feature, or any package cell or package setting on the plans book.
func (s *Store) offerPresent(ctx context.Context) (bool, string, error) {
	var features int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM features`).Scan(&features); err != nil {
		return false, "", mapErr(err)
	}
	if features > 0 {
		return true, fmt.Sprintf("the database already holds %d feature(s)", features), nil
	}
	pb, err := s.GetPriceBookByName(ctx, PlanBookName)
	if errors.Is(err, ErrNotFound) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	var cells, settings int
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM package_entitlements WHERE price_book_id = $1), (SELECT count(*) FROM package_settings WHERE price_book_id = $1)`, pb.ID).Scan(&cells, &settings); err != nil {
		return false, "", mapErr(err)
	}
	if cells+settings > 0 {
		return true, fmt.Sprintf("%s already carries %d package cell(s) and %d package setting(s)", PlanBookName, cells, settings), nil
	}
	return false, "", nil
}

// writeDefaultOffer writes the offer into the plans book, creating the book
// when absent, and says what it wrote. A SKU in overwrite is priced as the
// offer states even where the book prices it already (the committed offer's
// prices); every other price already in the book stays.
func (s *Store) writeDefaultOffer(ctx context.Context, o offer.Offer, overwrite map[string]bool) (string, error) {
	pb, _, err := s.EnsurePlanBook(ctx)
	if err != nil {
		return "", fmt.Errorf("the plans book: %w", err)
	}
	have, err := s.ListPriceItems(ctx, pb.ID)
	if err != nil {
		return "", err
	}
	priced := map[string]PriceItem{}
	for _, it := range have {
		priced[it.SKU] = it
	}
	// 1. The price items the book does not price yet: the add-ons and the
	//    meters, and a plan the book lacks. A price already there stays,
	//    unless the offer states it over the book's (overwrite).
	var missing []PriceItem
	repriced := 0
	for _, it := range o.PriceItems {
		want, err := offerPriceItem(it, pb.AnnualDivisor)
		if err != nil {
			return "", fmt.Errorf("price item %s: %w", it.SKU, err)
		}
		cur, ok := priced[it.SKU]
		if !ok {
			missing = append(missing, want)
			continue
		}
		if cur.AnnualPrice != nil && !sameDecimal(*cur.AnnualPrice, *want.AnnualPrice) {
			if overwrite[it.SKU] {
				missing = append(missing, want)
				repriced++
				continue
			}
			slog.Warn("default offer: the plans book prices an item differently from the offer; its price is left as it is", "sku", it.SKU, "book_annual", string(*cur.AnnualPrice), "offer_annual", string(*want.AnnualPrice))
		}
	}
	if len(missing) > 0 {
		if _, err := s.PutPriceItems(ctx, pb.ID, missing, false); err != nil {
			return "", fmt.Errorf("price the add-ons and meters: %w", err)
		}
	}
	// 2. The icons, then each group's.
	ids := map[string]string{}
	for _, file := range o.IconFiles() {
		b, err := offer.IconBytes(file)
		if err != nil {
			return "", err
		}
		ic, _, err := s.PutIcon(ctx, "image/svg+xml", b)
		if err != nil {
			return "", fmt.Errorf("icon %s: %w", file, err)
		}
		ids[file] = ic.ID
	}
	iconOf := func(ic *offer.Icon) (string, string) {
		if ic == nil {
			return "", ""
		}
		return ids[ic.File], ic.BG
	}
	for _, g := range o.Document.Groups {
		if g.Icon == nil {
			continue
		}
		if _, err := s.PutFeatureGroupIcon(ctx, g.Key, ids[g.Icon.File]); err != nil {
			return "", fmt.Errorf("icon of group %s: %w", g.Key, err)
		}
	}
	// 3. The features in document order: the floor, then the matrix rows.
	//    The sort order is the place, so the document reads back in order.
	order, created := 0, 0
	ensureFeature := func(in FeatureInput) error {
		order++
		in.SortOrder = order
		if _, err := s.GetFeature(ctx, in.Key); err == nil {
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if _, err := s.CreateFeature(ctx, in); err != nil {
			return fmt.Errorf("feature %s: %w", in.Key, err)
		}
		created++
		return nil
	}
	for _, f := range o.Document.Floor {
		id, bg := iconOf(f.Icon)
		if err := ensureFeature(FeatureInput{Key: f.Key, Name: f.Name, Blurb: f.Blurb, Kind: FeatureKindBoolean, Group: FeatureGroupFloor, IconID: id, IconBG: bg}); err != nil {
			return "", err
		}
	}
	for _, f := range o.Document.Features {
		id, bg := iconOf(f.Icon)
		if err := ensureFeature(FeatureInput{Key: f.Key, Name: f.Name, Blurb: f.Blurb, Kind: f.Kind, Group: f.Group, Unit: f.Unit, AddonSKU: f.AddonSKU, Levels: f.Levels, Teaser: f.Teaser, IconID: id, IconBG: bg}); err != nil {
			return "", err
		}
	}
	// 4. Every cell, in package order: the cell as the console would enter
	//    it for what the document publishes.
	cells := 0
	for _, f := range o.Document.Features {
		for _, p := range o.Document.Packages {
			c, ok := f.Cells[p.SKU]
			if !ok {
				continue
			}
			in, err := entitlementOf(f, c)
			if err != nil {
				return "", fmt.Errorf("cell %s × %s: %w", p.SKU, f.Key, err)
			}
			if _, err := s.PutEntitlement(ctx, pb.ID, p.SKU, f.Key, in); err != nil {
				return "", fmt.Errorf("cell %s × %s: %w", p.SKU, f.Key, err)
			}
			cells++
		}
	}
	// 5. Each package's settings, after the cells: grow checks its bandwidth
	//    ceiling against the bandwidth cell.
	for _, p := range o.Document.Packages {
		id, _ := iconOf(p.Icon)
		in := PackageSettingsInput{
			Tagline: p.Tagline, Recommended: p.Recommended, AnnualMonthsFree: p.AnnualMonthsFree,
			VCPU: offerDec(p.Shape.VCPU), MemoryGB: offerDec(p.Shape.MemoryGB), VCPUGuaranteed: offerDec(p.Shape.VCPUGuaranteed),
			MemoryGBGuaranteed: offerDec(p.Shape.MemoryGBGuaranteed), DiskGB: offerDec(p.Shape.DiskGB),
			IconID: id, Accent: p.Accent, Badge: p.Badge,
		}
		if p.Grow != nil && p.Grow.Allowed {
			in.GrowAllowed = true
			in.GrowCeilingVCPU, in.GrowCeilingMemoryGB = offerDec(p.Grow.Ceiling.VCPU), offerDec(p.Grow.Ceiling.MemoryGB)
			in.GrowCeilingDiskGB, in.GrowCeilingBandwidthMbps = offerDec(p.Grow.Ceiling.DiskGB), offerDec(p.Grow.Ceiling.BandwidthMbps)
			for _, r := range p.Grow.OverageRates {
				switch r.Key {
				case "vcpu":
					in.OverageVCPUMonth = offerDec(r.PriceMonth)
				case "memory":
					in.OverageMemGBMonth = offerDec(r.PriceMonth)
				}
			}
		}
		if _, err := s.PutPackageSettings(ctx, pb.ID, p.SKU, in); err != nil {
			return "", fmt.Errorf("settings of %s: %w", p.SKU, err)
		}
	}
	return fmt.Sprintf("%d price item(s) added, %d re-priced, %d feature(s) created, %d cell(s), %d package setting(s), %d icon(s) into %s",
		len(missing)-repriced, repriced, created, cells, len(o.Document.Packages), len(ids), PlanBookName), nil
}

// importDetailPrefix opens the recorded detail of an import of the committed
// offer while it runs (state started).
const importDetailPrefix = "import of the committed offer version "

// notImportedPrefix opens the recorded detail of an engine that waits for the
// committed offer it could not read or import (state started): the outcome
// "not imported" and its reason.
const notImportedPrefix = "not imported: "

// ErrOfferImportPending is EnsureDefaultOffer's answer while an import of the
// committed offer is pending: the engine serves without packages until the
// import runs, and never takes the default offer instead.
var ErrOfferImportPending = errors.New("an import of the committed offer is pending")

// importStarted reports whether the recorded detail is an import that was
// started: its writes may have landed.
func importStarted(detail string) bool { return strings.HasPrefix(detail, importDetailPrefix) }

// importPending reports whether the recorded decision waits for an import:
// one started and not finished, or one that could not run (not imported).
func importPending(state, detail string) bool {
	return state == DefaultOfferStarted && (importStarted(detail) || strings.HasPrefix(detail, notImportedPrefix))
}

// CommittedOffer is the offer the cluster holds (the commerce-offer
// ConfigMap), read back into the form the writer takes (offerpub.OfferOf).
type CommittedOffer struct {
	// Version and Hash are the committed version and content hash.
	Version int64
	Hash    string
	// Document is the committed document as the cluster holds it; it becomes
	// the offer_versions row of Version.
	Document json.RawMessage
	// Offer is the committed offer as price items and the document.
	Offer offer.Offer
	// Stated is the set of SKUs whose price the committed document states:
	// they win over a price the book holds already.
	Stated map[string]bool
}

// OfferImportWanted reports whether this engine should adopt the committed
// offer before anything else writes the plans book: no decision is recorded
// and no package has settings, or an import is pending (started and not
// finished, or not imported).
func (s *Store) OfferImportWanted(ctx context.Context) (bool, error) {
	var state, detail string
	err := s.db.QueryRowContext(ctx, `SELECT state, detail FROM default_offer WHERE id = 1`).Scan(&state, &detail)
	switch {
	case err == nil:
		return importPending(state, detail), nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, mapErr(err)
	}
	var settings int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM package_settings`).Scan(&settings); err != nil {
		return false, mapErr(err)
	}
	return settings == 0, nil
}

// AdoptCommittedOffer writes the committed offer c into the plans book once,
// in place of the default offer (see the comment at the top of this file).
// It does nothing — Wrote false, the reason in Detail — when a decision is
// recorded already, when a package has settings, or when the engine's own
// newest published version is c's or newer; over an engine that waited for
// the import (not imported) that reason is recorded as skipped. actor is the
// audit actor.
func (s *Store) AdoptCommittedOffer(ctx context.Context, c CommittedOffer, actor string) (DefaultOfferResult, error) {
	if c.Version <= 0 || c.Hash == "" || len(c.Document) == 0 {
		return DefaultOfferResult{}, fmt.Errorf("%w: a committed offer needs a version, a content hash and its document", ErrInvalid)
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return DefaultOfferResult{}, err
	}
	defer func() { _ = conn.Close() }()
	// Two replicas import together: the second waits here, then reads the
	// first one's decision.
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1) /* the committed offer */`, defaultOfferLock); err != nil {
		return DefaultOfferResult{}, fmt.Errorf("committed offer: take the lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, defaultOfferLock)
	}()

	var state, detail string
	err = conn.QueryRowContext(ctx, `SELECT state, detail FROM default_offer WHERE id = 1`).Scan(&state, &detail)
	switch {
	case err == nil && !importPending(state, detail):
		return DefaultOfferResult{State: state, Detail: detail}, nil
	case err == nil && importStarted(detail): // an import died mid-way
		// Its writes landed or not: finish it with what the cluster holds
		// now. The package writes are upserts, and the removal and the
		// version one transaction, so finishing writes the same rows.
	case err == nil, errors.Is(err, sql.ErrNoRows):
		// No decision yet, or an engine that waited for the import.
		var settings int
		var newest int64
		if err := conn.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM package_settings), (SELECT coalesce(max(version), 0) FROM offer_versions)`).Scan(&settings, &newest); err != nil {
			return DefaultOfferResult{}, mapErr(err)
		}
		why := ""
		switch {
		case settings > 0:
			why = fmt.Sprintf("%d package setting(s) are written already", settings)
		case newest >= c.Version:
			why = fmt.Sprintf("this engine published version %d already; the cluster holds version %d", newest, c.Version)
		}
		if why != "" && state == "" {
			return DefaultOfferResult{Detail: why}, nil
		}
		if why != "" {
			if err := setDefaultOffer(ctx, conn, DefaultOfferSkipped, why); err != nil {
				return DefaultOfferResult{}, err
			}
			return DefaultOfferResult{State: DefaultOfferSkipped, Detail: why}, nil
		}
	default:
		return DefaultOfferResult{}, mapErr(err)
	}
	if err := setDefaultOffer(ctx, conn, DefaultOfferStarted, importDetailPrefix+strconv.FormatInt(c.Version, 10)); err != nil {
		return DefaultOfferResult{}, err
	}
	written, err := s.writeDefaultOffer(ctx, c.Offer, c.Stated)
	if err != nil {
		return DefaultOfferResult{State: DefaultOfferStarted}, fmt.Errorf("committed offer version %d: %w", c.Version, err)
	}
	pb, err := s.GetPriceBookByName(ctx, PlanBookName)
	if err != nil {
		return DefaultOfferResult{State: DefaultOfferStarted}, fmt.Errorf("committed offer version %d: %w", c.Version, err)
	}
	// The removal of the plan items the offer does not sell and the
	// committed version are one transaction: both land or neither does. The
	// committed version becomes the engine's newest, committed already: the
	// next publication is version+1.
	tx, newest, _, err := s.BeginOffer(ctx)
	if err != nil {
		return DefaultOfferResult{State: DefaultOfferStarted}, err
	}
	defer func() { _ = tx.Rollback() }()
	removed, kept, unknown, err := removeUnsoldPlans(ctx, tx, pb.ID, c.Offer)
	if err != nil {
		return DefaultOfferResult{State: DefaultOfferStarted}, fmt.Errorf("committed offer version %d: %w", c.Version, err)
	}
	if newest < c.Version {
		if err := insertCommittedOfferVersion(ctx, tx, c.Version, c.Hash, c.Document); err != nil {
			return DefaultOfferResult{State: DefaultOfferStarted}, fmt.Errorf("committed offer version %d: %w", c.Version, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return DefaultOfferResult{State: DefaultOfferStarted}, mapErr(err)
	}
	done := fmt.Sprintf("imported the committed offer version %d: %s; ", c.Version, written)
	switch {
	case unknown:
		done += fmt.Sprintf("no plan item removed: the engine holds no customer yet, so whether one is on %s cannot be known; a publication refuses while it stays", strings.Join(kept, ", "))
	case len(kept) > 0:
		done += fmt.Sprintf("%d plan item(s) the offer does not sell removed, %d kept because a customer is on it (%s)", len(removed), len(kept), strings.Join(kept, ", "))
	default:
		done += fmt.Sprintf("%d plan item(s) the offer does not sell removed", len(removed))
	}
	if err := setDefaultOffer(ctx, conn, DefaultOfferApplied, done); err != nil {
		return DefaultOfferResult{}, err
	}
	if err := s.Audit(ctx, nil, actor, "default_offer.imported", map[string]any{"price_book": PlanBookName, "version": c.Version, "content_hash": c.Hash, "written": written, "removed": removed, "kept": kept, "customers_unknown": unknown}); err != nil {
		return DefaultOfferResult{}, err
	}
	return DefaultOfferResult{State: DefaultOfferApplied, Wrote: true, Detail: done}, nil
}

// planWriter is what removeUnsoldPlans reads and deletes through: the
// import's transaction.
type planWriter interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// removeUnsoldPlans deletes, through q (the import's transaction), the plans
// book's plan items the offer has no package for (the built-in ladder's sizes
// a committed offer dropped): a plan item without a package has no shape, and
// the publication refuses an unshaped package. A plan a customer is on stays,
// and is reported in kept. With no customer at all — a rebuilt database
// before the Organization sync wrote them — whether one is on a plan cannot be
// known: nothing is removed, every unsold plan is in kept, and unknown is true.
func removeUnsoldPlans(ctx context.Context, q planWriter, bookID string, o offer.Offer) (removed, kept []string, unknown bool, err error) {
	sold := map[string]bool{}
	for _, p := range o.Document.Packages {
		sold[p.SKU] = true
	}
	rows, err := q.QueryContext(ctx, `SELECT sku FROM price_items WHERE price_book_id = $1 ORDER BY sku`, bookID)
	if err != nil {
		return nil, nil, false, mapErr(err)
	}
	var unsold []string
	for rows.Next() {
		var sku string
		if err := rows.Scan(&sku); err != nil {
			_ = rows.Close()
			return nil, nil, false, mapErr(err)
		}
		if strings.HasPrefix(sku, PlanSKUPrefix) && !sold[sku] {
			unsold = append(unsold, sku)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, false, mapErr(err)
	}
	if len(unsold) == 0 {
		return nil, nil, false, nil
	}
	var customers int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM customers`).Scan(&customers); err != nil {
		return nil, nil, false, mapErr(err)
	}
	if customers == 0 {
		return nil, unsold, true, nil
	}
	for _, sku := range unsold {
		var onIt bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM customers WHERE plan_slug = $1)`, strings.TrimPrefix(sku, PlanSKUPrefix)).Scan(&onIt); err != nil {
			return removed, kept, false, mapErr(err)
		}
		if onIt {
			kept = append(kept, sku)
			continue
		}
		if _, err := q.ExecContext(ctx, `DELETE FROM price_items WHERE price_book_id = $1 AND sku = $2`, bookID, sku); err != nil {
			return removed, kept, false, fmt.Errorf("remove %s: %w", sku, mapErr(err))
		}
		removed = append(removed, sku)
	}
	return removed, kept, false, nil
}

// NoteOfferNotImported records why the committed offer was not imported (the
// outcome "not imported" and its reason) and reports whether the engine now
// waits for the import. It is called only with the adapter on: the cluster
// holds no committed offer, or the engine cannot read or import it. A
// waiting engine holds no package setting and applies no price of the offer (RefuseWhileWaiting),
// the default offer stays out, and the watch imports the offer when the
// cluster holds it. An import that was started keeps waiting and says so: its
// writes may have landed. An engine that already holds package settings
// without a decision is never put to wait: its offer is the one it serves.
func (s *Store) NoteOfferNotImported(ctx context.Context, reason string) (waits bool, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1) /* not imported */`, defaultOfferLock); err != nil {
		return false, fmt.Errorf("committed offer: take the lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, defaultOfferLock)
	}()
	var state, detail string
	err = conn.QueryRowContext(ctx, `SELECT state, detail FROM default_offer WHERE id = 1`).Scan(&state, &detail)
	switch {
	case err == nil && !importPending(state, detail):
		return false, nil
	case err == nil && importStarted(detail):
		head, _, _ := strings.Cut(detail, " did not finish")
		return true, setDefaultOffer(ctx, conn, DefaultOfferStarted, head+" did not finish; "+notImportedPrefix+reason)
	case err == nil:
		return true, setDefaultOffer(ctx, conn, DefaultOfferStarted, notImportedPrefix+reason)
	case !errors.Is(err, sql.ErrNoRows):
		return false, mapErr(err)
	}
	var settings int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM package_settings`).Scan(&settings); err != nil {
		return false, mapErr(err)
	}
	if settings > 0 {
		return false, nil
	}
	return true, setDefaultOffer(ctx, conn, DefaultOfferStarted, notImportedPrefix+reason)
}

// ReleaseOfferWait frees an engine that waits for the committed offer when
// the configuration says there is none (the adapter is off): the default
// offer is the engine's again, as before the committed offer was read. A
// recorded decision stays.
func (s *Store) ReleaseOfferWait(ctx context.Context) error {
	return s.releaseOfferWait(ctx, false)
}

// ReleaseUnpublishedWait frees an engine that waits for the committed offer
// and takes no default offer (DEFAULT_OFFER=false) when the cluster holds
// version 0: nobody has published, so the plans book is the
// sovereign-admin's to fill. A decision, and an import of a published
// version that has started, stay.
func (s *Store) ReleaseUnpublishedWait(ctx context.Context) error {
	return s.releaseOfferWait(ctx, true)
}

func (s *Store) releaseOfferWait(ctx context.Context, keepStarted bool) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1) /* release */`, defaultOfferLock); err != nil {
		return fmt.Errorf("committed offer: take the lock: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, defaultOfferLock)
	}()
	var state, detail string
	err = conn.QueryRowContext(ctx, `SELECT state, detail FROM default_offer WHERE id = 1`).Scan(&state, &detail)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return mapErr(err)
	case !importPending(state, detail):
		return nil
	}
	if importStarted(detail) {
		if keepStarted {
			return nil
		}
		// Its writes may have landed: the default offer finishes them, as it
		// finishes any start that died.
		return setDefaultOffer(ctx, conn, DefaultOfferStarted, "")
	}
	_, err = conn.ExecContext(ctx, `DELETE FROM default_offer WHERE id = 1`)
	return mapErr(err)
}

// offerAwaited is the one answer to "is the engine waiting for the committed
// offer": the outcome is started and its detail says "not imported", at its
// head (nothing was imported) or after the head of an import that died
// ("<import head> did not finish; not imported: <reason>"), so the test is
// Contains, never HasPrefix. The import itself is not a wait. The string is
// the outcome's sentence.
func (s *Store) offerAwaited(ctx context.Context) (bool, string, error) {
	state, detail, err := s.DefaultOfferOutcome(ctx)
	if err != nil {
		return false, "", err
	}
	return state == DefaultOfferStarted && strings.Contains(detail, notImportedPrefix), detail, nil
}

// RefuseWhileWaiting is the one gate of the writers that apply the offer's
// prices or close a billing period (class A). While the publication outcome
// is "not imported" each of them calls it first and writes nothing: rating,
// a statement (draft, issue, delete), an invoice (issue, send, cancel,
// external issue, invoice update), an estimate, the prices of the managed
// platform books, the close and the reopening of a period and the saving of
// a reconciliation; the answer is ErrConflict with the outcome's sentence.
// A database error refuses too: an outcome that cannot be read is never an
// open gate. Setup (class B: price books, contracts, discounts, partner
// rules, currency rates, tax rules, spend stops) writes no amount to a
// customer until a class A writer runs, and a customer's money (class C:
// payment intents, settlement, payments, credits, credit notes, account
// entries) is always booked whole: neither calls the gate, so no step of a
// payment refuses after an earlier step moved money. Usage is still taken
// in and reads go on; after the import the next rating run rates the whole
// period at the committed prices.
func (s *Store) RefuseWhileWaiting(ctx context.Context) error {
	waits, detail, err := s.offerAwaited(ctx)
	if err != nil {
		return err
	}
	if waits {
		return fmt.Errorf("%w: %s: the engine applies no price and closes no period until the committed offer is imported", ErrConflict, detail)
	}
	return nil
}

// DefaultOfferOutcome is the recorded decision, its state and detail, both
// empty while none is recorded. State started with a detail that says
// "not imported" is an engine that waits for the committed offer.
func (s *Store) DefaultOfferOutcome(ctx context.Context) (state, detail string, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT state, detail FROM default_offer WHERE id = 1`).Scan(&state, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return state, detail, mapErr(err)
}

// entitlementOf is the cell a sovereign-admin would enter for what the
// document publishes: a teaser is a not-offered cell of a teaser feature, a
// level cell with a purchasable next level is optional, one whose next level
// comes with grow mode is optional and grow-only, any other level cell is
// included at its level.
func entitlementOf(f offer.Feature, c offer.Cell) (EntitlementInput, error) {
	in := EntitlementInput{State: c.State, Note: c.Note, GrowOnly: c.GrowOnly}
	if c.State == "teaser" {
		in.State = EntitlementNotOffered
	}
	switch f.Kind {
	case FeatureKindQuantity:
		if in.State == EntitlementIncluded {
			in.IncludedQuantity = offerDec(c.Quantity)
			in.Overage = c.Overage
		}
	case FeatureKindLevel:
		if c.Level != nil {
			l := *c.Level
			in.Level = &l
			switch {
			case c.GrowOnly:
				in.State = EntitlementOptional
			case c.NextLevelAddon != nil:
				in.State = EntitlementOptional
			default:
				in.State = EntitlementIncluded
			}
		}
	}
	if !ValidEntitlementState(in.State) {
		return in, fmt.Errorf("%w: state %q", ErrInvalid, c.State)
	}
	return in, nil
}

// offerDec is a number of the offer as a Decimal, nil when absent.
func offerDec[T ~string](n T) *Decimal {
	v := strings.TrimSpace(string(n))
	if v == "" {
		return nil
	}
	d := Decimal(v)
	return &d
}

// sameDecimal compares two decimals as numbers.
func sameDecimal(a, b Decimal) bool {
	return ratOf(a).Cmp(ratOf(b)) == 0
}
