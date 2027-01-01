package openova

import (
	"context"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Repository is the persistence the adapter needs; *store.Store implements
// it, and tests substitute an in-memory fake (the huawei collector's
// Repository pattern).
type Repository interface {
	GetCustomerBySlug(ctx context.Context, slug string) (store.Customer, error)
	CreateCustomer(ctx context.Context, in store.CustomerInput) (store.Customer, error)
	UpdateCustomer(ctx context.Context, id string, p store.CustomerPatch) (store.Customer, error)
	SetCustomerStatus(ctx context.Context, id, status string) error
	CloseCustomer(ctx context.Context, id string) error
	ReopenCustomer(ctx context.Context, id string) error
	UpsertSource(ctx context.Context, customerID, kind, region, projectID string) (store.CostSource, bool, error)
	ListSources(ctx context.Context, scope store.Scope, customerID string) ([]store.CostSource, error)
	CreateCredential(ctx context.Context, customerID, accessKey string, secretEnc []byte) (store.Credential, error)
	MarkCredentialRotated(ctx context.Context, id string) error
	SetSourceCredential(ctx context.Context, sourceID, credentialID string) error
	SetSourceVerified(ctx context.Context, sourceID string, domainID string) error
	SetSourceFailed(ctx context.Context, sourceID, lastError string) error
	SetSourceCollected(ctx context.Context, sourceID string, at time.Time) error
	UpsertUsage(ctx context.Context, recs []store.UsageRecord) (int, error)
	// EnsurePlanBook returns the "OpenOva plans" rate card, creating it when
	// absent (DESIGN.md §2.8 "Plan revenue"); created reports a fresh book.
	// It prices the plan.<slug> line a sized Organization pays.
	EnsurePlanBook(ctx context.Context) (pb store.PriceBook, created bool, err error)
	// EnsurePAYGBook returns the "Organization PAYG" rate card, creating it
	// when absent (DESIGN.md §2.9a "Pay per use"); created reports a fresh
	// book. It prices the k8s.* meters a flexi Organization pays, which the
	// plans book deliberately leaves unpriced.
	EnsurePAYGBook(ctx context.Context) (pb store.PriceBook, created bool, err error)
	// SetSourcePriceBook assigns a book to a source (DESIGN.md §2: the book
	// is a property of the source, scope-checked against its layer).
	SetSourcePriceBook(ctx context.Context, sourceID, bookID string) error
	// EnsureInternalSource returns the Sovereign's own internal platform
	// source for the internal Organization's slug, creating it when absent.
	// It has no customer; the platform collector writes the overhead
	// records to it and only Allocation reads them.
	EnsureInternalSource(ctx context.Context, projectID string) (src store.CostSource, created bool, err error)
	// RetireOrganizationCustomer converts the customer an earlier version
	// synced the Sovereign's own Organization as into a plain external
	// customer and its openova-org source into the internal source.
	RetireOrganizationCustomer(ctx context.Context, customerID string) error
	// The Organization's identity on its billing record (DESIGN.md §4.2):
	// Adopt writes it, MarkOrganizationUndecided asks the sovereign-admin
	// whose record it is, MarkOrganizationDeleted suspends the record of that
	// Organization and no other, CloseOrganizationCustomer ends the record of
	// an earlier one and frees the name.
	AdoptOrganizationIdentity(ctx context.Context, c store.Customer, l store.OrganizationIdentity) error
	MarkOrganizationUndecided(ctx context.Context, c store.Customer, l store.OrganizationIdentity) error
	MarkOrganizationDeleted(ctx context.Context, c store.Customer, l store.OrganizationIdentity) (bool, error)
	CloseOrganizationCustomer(ctx context.Context, customerID string) error
	// UpsertRoleBinding grants a role at a scope, idempotently (DESIGN.md
	// §10). The sync uses it to make the Organization's owner the
	// customer-owner of its customer; it never revokes anything.
	UpsertRoleBinding(ctx context.Context, b store.RoleBinding) (store.RoleBinding, error)
	// ListFeatures is the entitlement matrix's feature list in matrix order
	// (DESIGN.md §22). The sync resolves an order's add-on SKUs
	// (spec.commerce.addons[]) to feature keys through Feature.AddonSKU.
	ListFeatures(ctx context.Context) ([]store.Feature, error)
	// SetSourceAddons replaces the add-ons a platform Source has taken, by
	// feature key (DESIGN.md §22.9). It refuses a feature the package
	// includes already, one it does not offer, and a key no feature carries;
	// the write is all-or-nothing.
	SetSourceAddons(ctx context.Context, sourceID string, keys []string) (store.CostSource, error)
	// SetSourceOverage writes a platform Source's overage mode, grow ceiling
	// and spend limit (DESIGN.md §22.11), refusing grow on a package that
	// does not offer it and a ceiling outside the package's range.
	SetSourceOverage(ctx context.Context, sourceID string, in store.OverageInput) (store.CostSource, error)
	// SetSourcePrepaid records what the checkout collected for the Source's
	// package (spec.commerce.prepaidAmount), credited on its first
	// statement (DESIGN.md §22.11).
	SetSourcePrepaid(ctx context.Context, sourceID string, amount store.Decimal) error
	// RecordSourcePayment records, once per order, what the checkout of a
	// later order collected, credited on the statement of that period.
	RecordSourcePayment(ctx context.Context, sourceID, orderID string, amount store.Decimal, at time.Time) (recorded bool, err error)
	// MarkOfferCommitted records that the cluster holds the published offer
	// of this version and content hash (committed_at); marked reports whether
	// this call set it.
	MarkOfferCommitted(ctx context.Context, version int64, hash string) (marked bool, err error)
	// OfferNotCommitted returns the newest published version when the
	// cluster has not received it and it is at least age old: the
	// publication whose outcome is still open.
	OfferNotCommitted(ctx context.Context, age time.Duration) (version int64, createdAt time.Time, ok bool, err error)
}

var _ Repository = (*store.Store)(nil)
