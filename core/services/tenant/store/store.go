package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/openova-io/openova/core/services/shared/events"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Tenant represents an organization on the platform.
type Tenant struct {
	ID       string `bson:"_id" json:"id"`
	Slug     string `bson:"slug" json:"slug"`
	Name     string `bson:"name" json:"name"`
	OrgType  string `bson:"org_type" json:"org_type"`
	Industry string `bson:"industry" json:"industry"`
	OwnerID  string `bson:"owner_id" json:"owner_id"`
	// OwnerEmail is the owner's email captured at CreateOrg from the caller's
	// JWT claim. It is persisted so the DEFERRED-launch path (#4956) can emit
	// the `tenant.created` event — which the provisioning consumer requires an
	// owner_email on to mint the Organization CR — long after the original HTTP
	// request's claims are gone (the launch is triggered server-to-server by
	// billing on settlement, with no user context). Empty on legacy records /
	// callers whose JWT lacked the claim (the immediate path still derives it
	// from claims inline).
	OwnerEmail string   `bson:"owner_email,omitempty" json:"owner_email,omitempty"`
	PlanID     string   `bson:"plan_id" json:"plan_id"`
	Apps       []string `bson:"apps" json:"apps"`
	// Agents holds the coding-agent picks that older storefronts sent with a
	// cart. They were the catalogue of the withdrawn Sandbox product
	// (decision record 0023). No code sets or acts on them any more; the
	// field stays so that a stored record keeps its shape.
	Agents []string `bson:"agents,omitempty" json:"agents,omitempty"`
	// AppStates tracks per-app lifecycle (keyed by app ID). Values:
	// "installing" | "uninstalling" | "failed". Absent means the app is in
	// its steady state (installed when the ID is in Apps; gone otherwise).
	AppStates map[string]string `bson:"app_states,omitempty" json:"app_states,omitempty"`
	// AppRequests is the number of the last install or uninstall per app, also
	// of an app that is gone, AppEnded the number of the last one that has its
	// outcome, and AppUndos what the app was before each one whose events are
	// not taken yet. AppResults are the outcomes that are still to be told
	// (app_requests.go).
	AppRequests map[string]int64     `bson:"app_requests,omitempty" json:"-"`
	AppEnded    map[string]int64     `bson:"app_ended,omitempty" json:"-"`
	AppUndos    map[string][]AppUndo `bson:"app_undos,omitempty" json:"-"`
	AppResults  []AppResult          `bson:"app_results,omitempty" json:"-"`
	// AppConfigs carries per-instance configSchema values chosen by
	// the customer on the marketplace AppDetail surface, keyed by app
	// SLUG (e.g. "postgres" or "wordpress"). The inner map keys are
	// `ConfigField.Key` names (e.g. "replicas", "disk_gb",
	// "backups_enabled") and values are the field-typed primitives
	// (int / string / bool). Empty when no app in the cart shipped a
	// configSchema (Ghost / Nextcloud today) or when the cart predates
	// TBD-V18-D (#2026 follow-up to PR #2038). Down-stream consumers
	// (provisioning, blueprint-controller) read this when rendering
	// HelmRelease values — the actual binding lands behind the
	// TBD-V26 (#2040) Path A/B decision; this field threads the
	// SHAPE end-to-end so the binding lights up without a second
	// upstream change.
	AppConfigs map[string]map[string]any `bson:"app_configs,omitempty" json:"app_configs,omitempty"`
	// AddOns is the cart's ONE add-on list exactly as the storefront sent it
	// (core/marketplace/src/lib/cart.ts): catalog add-on ids, or BSS add-on
	// SKUs such as "addon.backup" when the Sovereign's BSS published the
	// package document (#6971). Billing's settlement launch merges the priced
	// `addon.*` SKUs into it (LaunchTenant). The `tenant.created` emitter
	// filters it through events.BSSAddonSKUs so the Organization CR carries
	// BSS SKUs only.
	AddOns []string `bson:"addons" json:"addons"`
	// Subdomain is the Slug under its other name, for the readers that know
	// the address by it. Nothing sets it but the creation and UnmarshalBSON.
	Subdomain string `bson:"subdomain" json:"subdomain"`

	// Commerce provenance — #6971 item 8. What was bought and where the
	// price came from, so the Organization CR minted from `tenant.created`
	// carries `spec.commerce` and the chargeback adapter can attach the
	// Organization's platform Source to its package + add-on lines.
	//
	// PackageSKU is the BSS package ("plan.m") the storefront sends beside
	// `plan_id` on POST /tenant/orgs; PlanID is the slug of that package (the
	// sku without "plan."), which the provisioning consumer sends as
	// spec.planSlug. PriceSource ("catalog"
	// | "bss:<price_book>@<prices_as_of>") and OrderID (billing `orders.id`)
	// arrive from billing's settlement launch body (#4956 deferred path) and
	// WIN over whatever the create request carried — the order is the source.
	//
	// Migration: FerretDB is schemaless, so the `omitempty` bson tags ARE the
	// migration — a record written before these fields decodes with empty
	// values and the emitter leaves `spec.commerce` absent (legacy behaviour
	// byte-for-byte).
	PackageSKU  string `bson:"package_sku,omitempty" json:"package_sku,omitempty"`
	PriceSource string `bson:"price_source,omitempty" json:"price_source,omitempty"`
	OrderID     string `bson:"order_id,omitempty" json:"order_id,omitempty"`
	// Overage (founder model 2026-10-10). OverageMode is "capped" or "grow";
	// GrowCeiling is the resolved quota ceiling in grow mode; SpendLimitMonth
	// the optional monthly overage spend limit ("25.000"). Billing's
	// settlement launch body is the source and wins over create-time values.
	// omitempty — absent on every record written before them.
	OverageMode     string              `bson:"overage_mode,omitempty" json:"overage_mode,omitempty"`
	GrowCeiling     *events.GrowCeiling `bson:"grow_ceiling,omitempty" json:"grow_ceiling,omitempty"`
	SpendLimitMonth string              `bson:"spend_limit_month,omitempty" json:"spend_limit_month,omitempty"`
	// PrepaidAmount is what the checkout collected for the package and its
	// BSS add-on lines ("5.990"); BSS credits it on the Organization's first
	// statement (#6971). Billing's settlement launch body wins.
	PrepaidAmount string `bson:"prepaid_amount,omitempty" json:"prepaid_amount,omitempty"`
	// OrderedAt is when that order was paid. An order with an earlier time
	// never replaces what the record holds.
	OrderedAt *time.Time `bson:"ordered_at,omitempty" json:"ordered_at,omitempty"`
	// PendingOrder is a paid change that is not in force yet.
	PendingOrder *PendingOrder `bson:"pending_order,omitempty" json:"pending_order,omitempty"`
	// WithdrawnOrders are the changes that were paid back before they were in
	// force: none of them is applied any more, however late it is offered.
	WithdrawnOrders []string `bson:"withdrawn_orders,omitempty" json:"-"`
	// ParentDomain — the org-pool parent apex the customer chose at the
	// /addons step (e.g. "omani.works"). #4176/#4179: the per-Org console
	// lives at `console.<subdomain>.<parent_domain>`. On a Sovereign whose
	// marketplace runs on the Sovereign domain (marketplace.omantel.biz)
	// while Orgs provision on a SEPARATE pool domain (omani.works), this is
	// the ONLY field that carries the chosen pool apex — without it the
	// console host is mis-derived to console.<slug>.omantel.biz (unreachable)
	// so every org-create lands on a dead host. Empty on legacy records
	// (callers fall back to the Sovereign FQDN, preserving back-compat).
	ParentDomain  string   `bson:"parent_domain,omitempty" json:"parent_domain,omitempty"`
	CustomDomains []string `bson:"custom_domains" json:"custom_domains"`
	// Topology is the topology of the paid order ("single-region" or
	// "active-hot-standby"), written by LaunchTenant.
	Topology string `bson:"topology,omitempty" json:"topology,omitempty"`
	Status   string `bson:"status" json:"status"` // pending_payment, provisioning, active, failed, suspended, deleted, deletion_failed
	// StatusMessage says why, in the words the customer reads. It belongs to
	// the status deletion_failed and has no meaning beside another one.
	StatusMessage string `bson:"status_message,omitempty" json:"status_message,omitempty"`
	// FailureReason says why an Organization could not be made. Set with the
	// status failed (EndLaunch) or with LaunchGivenUp, removed by the next
	// launch; an order placed again keeps it (ReplaceUnpaidTenant).
	FailureReason string `bson:"failure_reason,omitempty" json:"failure_reason,omitempty"`
	// LaunchRun is the mark of the launch this record is in: absent for the
	// first one, the time of the press in milliseconds for a launch again. The
	// events of a launch carry it, so the end of an earlier launch does not
	// judge a later one.
	LaunchRun string `bson:"launch_run,omitempty" json:"-"`
	// LaunchRequest is the number of the installs this launch asked for
	// (LaunchAppRequest).
	LaunchRequest int64 `bson:"launch_request,omitempty" json:"-"`
	// AnnounceBy: the launch is written and its announcement is not out yet;
	// it is due at this moment, by the clock of the process that wrote it
	// (launch_announcement.go).
	AnnounceBy *time.Time `bson:"announce_by,omitempty" json:"-"`
	// AnnounceClaim counts who had an announcement of this record; it only grows.
	AnnounceClaim int64 `bson:"announce_claim,omitempty" json:"-"`
	// LaunchGivenUp: the workflow that waited for the launch of this order has
	// ended, so its launch needs a new one (GiveUpLaunch). It says nothing about
	// a payment: only billing knows whether the order is paid. The mark ends
	// when a launch is announced, and with every other end of the order.
	LaunchGivenUp bool `bson:"launch_given_up,omitempty" json:"launch_given_up,omitempty"`
	// PaidBack: the customer has the money of this Organization's order back
	// (or gets it), so it stays deleted: no status but deleted is written.
	PaidBack bool `bson:"paid_back,omitempty" json:"paid_back,omitempty"`
	// Version counts the changes of this record (organization_change.go).
	Version int64 `bson:"version,omitempty" json:"-"`
	// VersionKey is that version as a value the database holds once
	// (closed_version.go).
	VersionKey string    `bson:"version_key,omitempty" json:"-"`
	CreatedAt  time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt  time.Time `bson:"updated_at" json:"updated_at"`

	// lostRequest: the stored record still holds a request that was read as
	// taken back (UnmarshalBSON); the next change stores it so (changedFields).
	lostRequest bool `bson:"-"`
}

// UnmarshalBSON reads a stored record. An Organization's address is set once, at
// its creation: a record that holds another subdomain than its slug is read with
// its slug, and its next change stores it so. A request whose worker is gone is
// read as taken back (app_requests.go), so every reader and every change sees
// the record without its mark.
func (t *Tenant) UnmarshalBSON(data []byte) error {
	type stored Tenant
	if err := bson.Unmarshal(data, (*stored)(t)); err != nil {
		return err
	}
	t.Subdomain = t.Slug
	t.lostRequest = t.endLostAppRequests(time.Now())
	return nil
}

// Member represents a user's membership in a tenant.
type Member struct {
	ID       string    `bson:"_id" json:"id"`
	TenantID string    `bson:"tenant_id" json:"tenant_id"`
	UserID   string    `bson:"user_id" json:"user_id"`
	Email    string    `bson:"email" json:"email"`
	Role     string    `bson:"role" json:"role"` // owner, admin, member, viewer
	JoinedAt time.Time `bson:"joined_at" json:"joined_at"`
}

// Store provides CRUD operations against a FerretDB (MongoDB wire protocol) database.
type Store struct {
	db          *mongo.Database
	locks       organizationLocks
	seen        seenClaims
	unannounced seenAnnouncements
	clock       func() time.Time // nil: the machine's
}

// New creates a Store backed by the given database.
func New(client *mongo.Client, dbName string) *Store {
	return &Store{db: client.Database(dbName)}
}

// SetClock gives the store another clock than the machine's, before its first
// use: the tests run two processes whose clocks disagree.
func (s *Store) SetClock(now func() time.Time) { s.clock = now }

// now is the time by which this process waits for others and marks its launches.
func (s *Store) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func (s *Store) tenants() *mongo.Collection { return s.db.Collection("tenants") }
func (s *Store) members() *mongo.Collection { return s.db.Collection("members") }

// ---------------------------------------------------------------------------
// Tenants
// ---------------------------------------------------------------------------

// CreateTenant inserts a new tenant. If ID is empty, a UUID is generated.
func (s *Store) CreateTenant(ctx context.Context, t *Tenant) error {
	if t.ID == "" {
		t.ID = uuid.New().String()
	}
	o, err := s.LockOrganization(ctx, t.ID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.CreateTenant(ctx, t)
}

// CreateTenant is Store.CreateTenant under the held lock.
func (o *LockedOrganization) CreateTenant(ctx context.Context, t *Tenant) error {
	if err := o.holds(t.ID); err != nil {
		return err
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	t.fillEmptyLists()
	ctx, cancel := detached(ctx)
	defer cancel()
	_, err := o.store.tenants().InsertOne(ctx, t)
	if err != nil {
		return fmt.Errorf("store: create tenant: %w", err)
	}
	return nil
}

// ReplaceUnpaidTenant replaces the record t.ID with t, but only while it still
// has the status `unpaid` and the same owner. It returns false when the record
// is no longer in that state: the settlement of the order won.
func (s *Store) ReplaceUnpaidTenant(ctx context.Context, t *Tenant, unpaid string) (bool, error) {
	o, err := s.LockOrganization(ctx, t.ID)
	if err != nil {
		return false, err
	}
	defer o.Release()
	return o.ReplaceUnpaidTenant(ctx, t, unpaid)
}

// ReplaceUnpaidTenant is Store.ReplaceUnpaidTenant under the held lock.
func (o *LockedOrganization) ReplaceUnpaidTenant(ctx context.Context, t *Tenant, unpaid string) (bool, error) {
	if err := o.holds(t.ID); err != nil {
		return false, err
	}
	t.UpdatedAt = time.Now().UTC()
	t.fillEmptyLists()
	done, err := o.change(ctx, unpaidFilter(t, unpaid), func(ctx context.Context, c fencedChange) (bool, error) {
		t.Version, t.VersionKey, t.AnnounceClaim = c.version, c.key(), c.current.AnnounceClaim
		// The marks of a launch stay, whatever is ordered now: its workflow stays
		// gone, and the order stays one that was paid (LaunchedOnce).
		t.LaunchGivenUp, t.LaunchRun = c.current.LaunchGivenUp, c.current.LaunchRun
		t.FailureReason = c.current.FailureReason
		res, err := o.store.tenants().ReplaceOne(ctx, c.filter, t)
		if err != nil {
			return false, err
		}
		return res.MatchedCount > 0, nil
	})
	if err != nil {
		return false, fmt.Errorf("store: replace unpaid tenant %s: %w", t.ID, err)
	}
	return done, nil
}

func unpaidFilter(t *Tenant, unpaid string) bson.D {
	return bson.D{
		{Key: "_id", Value: t.ID},
		{Key: "owner_id", Value: t.OwnerID},
		{Key: "status", Value: unpaid},
	}
}

// fillEmptyLists stores an absent list as an empty one, never as null.
func (t *Tenant) fillEmptyLists() {
	if t.Apps == nil {
		t.Apps = []string{}
	}
	if t.AddOns == nil {
		t.AddOns = []string{}
	}
	if t.CustomDomains == nil {
		t.CustomDomains = []string{}
	}
}

// GetTenant returns a single tenant by ID.
func (s *Store) GetTenant(ctx context.Context, id string) (*Tenant, error) {
	t, err := findOne[Tenant](ctx, s.tenants(), bson.D{{Key: "_id", Value: id}})
	if err != nil {
		return nil, fmt.Errorf("store: get tenant %s: %w", id, err)
	}
	return t, nil
}

// FailDeletion records that an ordered deletion was not carried out: the record
// leaves the status "deleted" for "deletion_failed", so its owner sees the
// Organization again, with the sentence that says why. Any other status is left
// alone (the event is delivered at least once and may come late); the result
// says whether the record changed.
func (s *Store) FailDeletion(ctx context.Context, id, sentence string) (bool, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return false, err
	}
	defer o.Release()
	return o.FailDeletion(ctx, id, sentence)
}

// FailDeletion is Store.FailDeletion under the held lock.
func (o *LockedOrganization) FailDeletion(ctx context.Context, id, sentence string) (bool, error) {
	if err := o.holds(id); err != nil {
		return false, err
	}
	failed, err := o.update(ctx, statusFilter(id, "deleted"), func(*Tenant) bson.D {
		return deletionFailedUpdate(sentence, time.Now().UTC())
	})
	if err != nil {
		return false, fmt.Errorf("store: fail deletion of tenant %s: %w", id, err)
	}
	return failed, nil
}

// Commerce is the purchase billing hands this service at settlement
// (#6971 item 8): the fields LaunchTenant writes onto a Tenant record.
//
// With a Cart it is the WHOLE paid order: the cart replaces the record's, and
// a field the order does not have is removed from the record. An unpaid order
// can be taken up again with another cart while the first one is being paid,
// so what the record holds at that moment is no statement of what was paid.
// Without a Cart (a billing service of an earlier release) empty scalars leave
// the record's value alone and Addons are added to its list.
type Commerce struct {
	Cart *Cart
	// PlanID is the slug of the paid plan; an empty one is never written.
	PlanID      string
	PackageSKU  string
	PriceSource string
	OrderID     string
	Addons      []string
	// OverageMode / GrowCeiling / SpendLimitMonth are $set when non-empty.
	// ClearGrow $unsets the grow_ceiling and spend_limit_month the order does
	// not carry: a create-time grow ceiling or spend limit no longer holds.
	OverageMode     string
	GrowCeiling     *events.GrowCeiling
	SpendLimitMonth string
	ClearGrow       bool
	// PrepaidAmount is $set when non-empty.
	PrepaidAmount string
	// OrderedAt is when the order was placed, $set when non-nil.
	OrderedAt *time.Time
}

// Cart is what the paid order bought beside its plan. Apps nil leaves the
// record's list alone; an empty list empties it.
type Cart struct {
	Apps     []string
	AddOns   []string
	Topology string
}

// topologyStandby is the one topology that keeps a standby in a second region.
const topologyStandby = "active-hot-standby"

// launchUpdate is the update of a launch: the new status together with the
// purchase, in one call. Every value comes from the order, none from an earlier read of the
// record. Pure, so its shape is unit-tested without a database.
func launchUpdate(c Commerce, to string, now time.Time) bson.D {
	set := bson.D{{Key: "status", Value: to}, {Key: "updated_at", Value: now}}
	unset := bson.D{{Key: "failure_reason", Value: ""}}
	field := func(key string, value any, present, drop bool) {
		switch {
		case present:
			set = append(set, bson.E{Key: key, Value: value})
		case drop:
			unset = append(unset, bson.E{Key: key, Value: ""})
		}
	}
	whole := c.Cart != nil
	field("plan_id", c.PlanID, c.PlanID != "", false)
	field("package_sku", c.PackageSKU, c.PackageSKU != "", whole)
	field("price_source", c.PriceSource, c.PriceSource != "", whole)
	field("order_id", c.OrderID, c.OrderID != "", whole)
	field("overage_mode", c.OverageMode, c.OverageMode != "", whole)
	hasCeiling := c.GrowCeiling != nil && !c.GrowCeiling.IsZero()
	field("grow_ceiling", c.GrowCeiling, hasCeiling, whole || c.ClearGrow)
	field("spend_limit_month", c.SpendLimitMonth, c.SpendLimitMonth != "", whole || c.ClearGrow)
	field("prepaid_amount", c.PrepaidAmount, c.PrepaidAmount != "", whole)
	field("ordered_at", c.OrderedAt, c.OrderedAt != nil, whole)
	if whole {
		field("apps", c.Cart.Apps, c.Cart.Apps != nil, false)
		field("addons", append([]string{}, c.Cart.AddOns...), true, false)
		field("topology", c.Cart.Topology, c.Cart.Topology != "", true)
		if c.Cart.Topology != topologyStandby {
			// The storefront keeps the choice of a standby in this app config
			// too; the order that was paid has none.
			unset = append(unset, bson.E{Key: "app_configs.postgres.active_hot_standby", Value: ""})
		}
	}
	update := bson.D{{Key: "$set", Value: set}, {Key: "$unset", Value: unset}}
	if !whole && len(c.Addons) > 0 {
		update = append(update, bson.E{Key: "$addToSet", Value: bson.D{
			{Key: "addons", Value: bson.D{{Key: "$each", Value: c.Addons}}},
		}})
	}
	return update
}

// ApplyPurchase writes what a settled order bought onto the record of an
// Organization that runs: the plan, the whole list of add-ons, the overage terms
// and the price. Its applications and its regions are not part of it.
func (t *Tenant) ApplyPurchase(c Commerce) {
	if c.PlanID != "" {
		t.PlanID = c.PlanID
	}
	t.PackageSKU, t.PriceSource, t.OrderID = c.PackageSKU, c.PriceSource, c.OrderID
	t.PrepaidAmount, t.OrderedAt = c.PrepaidAmount, c.OrderedAt
	t.OverageMode, t.GrowCeiling, t.SpendLimitMonth = c.OverageMode, c.GrowCeiling, c.SpendLimitMonth
	addons := c.Addons
	if c.Cart != nil {
		addons = c.Cart.AddOns
	}
	t.AddOns = append([]string{}, addons...)
}

// LaunchTenant moves a tenant from the status `from` to `to` and stamps the
// purchase and the mark of this launch onto it in one conditional call, and
// returns the record as it is after it. nil: the tenant does not have the
// status `from` (or does not exist, or was launched again meanwhile) and
// nothing was written. A settlement repeated after this call therefore
// launches nothing (#4956), and status and contents are written together.
//
// Of two calls in the same moment one gets the record and the other nil, also
// from two processes (organization_change.go).
//
// The record says from this write on that the launch is to be announced
// (launch_announcement.go). An error does not say that nothing was written:
// whoever gets one asks again. The launch of an order that provisioning gave up
// earlier gets a mark also when `run` is "" (GiveUpLaunch): the caller takes the
// mark from the record.
func (s *Store) LaunchTenant(ctx context.Context, id, from, to, run string, c Commerce) (*Tenant, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	defer o.Release()
	return o.LaunchTenant(ctx, id, from, to, run, c)
}

// LaunchTenant is Store.LaunchTenant under the held lock.
func (o *LockedOrganization) LaunchTenant(ctx context.Context, id, from, to, run string, c Commerce) (*Tenant, error) {
	if err := o.holds(id); err != nil {
		return nil, err
	}
	t, err := o.updateAndRead(ctx, launchFilter(id, from, run), func(cur *Tenant) bson.D {
		now, mark := o.store.now().UTC(), run
		if mark == "" && cur.LaunchGivenUp {
			mark = NewLaunchRun(now)
		}
		return launchedUpdate(cur, to, mark, c, now)
	})
	if err != nil {
		return nil, fmt.Errorf("store: launch tenant %s (%s to %s): %w", id, from, to, err)
	}
	return t, nil
}

// NewLaunchRun is the mark of a launch that starts now.
func NewLaunchRun(now time.Time) string { return strconv.FormatInt(now.UnixMilli(), 10) }

// EndLaunch ends the launch `run` of a tenant that has the status `from`: the
// tenant gets the status `to` and the reason it did not succeed ("" when it
// did). false: the tenant has another status (it runs, has failed already or
// was deleted) or is in another launch, and keeps what it says. The same call
// a second time therefore changes nothing.
func (s *Store) EndLaunch(ctx context.Context, id, from, run, to, reason string) (bool, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return false, err
	}
	defer o.Release()
	return o.EndLaunch(ctx, id, from, run, to, reason)
}

// EndLaunch is Store.EndLaunch under the held lock.
func (o *LockedOrganization) EndLaunch(ctx context.Context, id, from, run, to, reason string) (bool, error) {
	if err := o.holds(id); err != nil {
		return false, err
	}
	ended, err := o.update(ctx, endLaunchFilter(id, from, run), func(cur *Tenant) bson.D {
		return endedUpdate(cur, to, reason, time.Now().UTC())
	})
	if err != nil {
		return false, fmt.Errorf("store: end the launch of tenant %s (%s to %s): %w", id, from, to, err)
	}
	return ended, nil
}

// launchFilter: a launch again must be newer than the one the record is in, so
// of two administrators who press one after the other the second is refused.
func launchFilter(id, from, run string) bson.D {
	filter := statusFilter(id, from)
	if run != "" {
		filter = append(filter, bson.E{Key: "$or", Value: bson.A{
			bson.D{{Key: "launch_run", Value: bson.D{{Key: "$exists", Value: false}}}},
			bson.D{{Key: "launch_run", Value: bson.D{{Key: "$lt", Value: run}}}},
		}})
	}
	return filter
}

// withLaunchRun adds the mark to the update of a launch; the first launch has
// none.
func withLaunchRun(update bson.D, run string) bson.D {
	if run == "" {
		return withField(update, "$unset", "launch_run", "")
	}
	return withField(update, "$set", "launch_run", run)
}

func endLaunchFilter(id, status, run string) bson.D {
	return append(statusFilter(id, status), runCondition(run))
}

// runCondition: the record is in the launch `run`; "" is the first one.
func runCondition(run string) bson.E {
	if run == "" {
		return bson.E{Key: "launch_run", Value: bson.D{{Key: "$exists", Value: false}}}
	}
	return bson.E{Key: "launch_run", Value: run}
}

func statusFilter(id, status string) bson.D {
	return bson.D{{Key: "_id", Value: id}, {Key: "status", Value: status}}
}

func endLaunchUpdate(to, reason string, now time.Time) bson.D {
	if reason == "" {
		return bson.D{
			{Key: "$set", Value: bson.D{{Key: "status", Value: to}, {Key: "updated_at", Value: now}}},
			{Key: "$unset", Value: bson.D{{Key: "failure_reason", Value: ""}}},
		}
	}
	return bson.D{{Key: "$set", Value: bson.D{
		{Key: "status", Value: to},
		{Key: "failure_reason", Value: reason},
		{Key: "updated_at", Value: now},
	}}}
}

// SetAppState sets AppStates[appID] = state on the given tenant.
func (s *Store) SetAppState(ctx context.Context, tenantID, appID, state string) error {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.SetAppState(ctx, tenantID, appID, state)
}

// SetAppState is Store.SetAppState under the held lock.
func (o *LockedOrganization) SetAppState(ctx context.Context, tenantID, appID, state string) error {
	if err := o.holds(tenantID); err != nil {
		return err
	}
	if tenantID == "" || appID == "" {
		return nil
	}
	update := bson.D{{Key: "$set", Value: bson.D{
		{Key: "app_states." + appID, Value: state},
		{Key: "updated_at", Value: time.Now().UTC()},
	}}}
	if _, err := o.updateRecord(ctx, update); err != nil {
		return fmt.Errorf("store: set app state %s/%s: %w", tenantID, appID, err)
	}
	return nil
}

// ClearAppState removes AppStates[appID] from the given tenant.
func (s *Store) ClearAppState(ctx context.Context, tenantID, appID string) error {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.ClearAppState(ctx, tenantID, appID)
}

// ClearAppState is Store.ClearAppState under the held lock.
func (o *LockedOrganization) ClearAppState(ctx context.Context, tenantID, appID string) error {
	if err := o.holds(tenantID); err != nil {
		return err
	}
	if tenantID == "" || appID == "" {
		return nil
	}
	update := bson.D{
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}}},
		{Key: "$set", Value: bson.D{{Key: "updated_at", Value: time.Now().UTC()}}},
	}
	if _, err := o.updateRecord(ctx, update); err != nil {
		return fmt.Errorf("store: clear app state %s/%s: %w", tenantID, appID, err)
	}
	return nil
}

// RemoveAppFromTenant pulls appID from the apps array and clears its AppStates entry.
func (s *Store) RemoveAppFromTenant(ctx context.Context, tenantID, appID string) error {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.RemoveAppFromTenant(ctx, tenantID, appID)
}

// RemoveAppFromTenant is Store.RemoveAppFromTenant under the held lock.
func (o *LockedOrganization) RemoveAppFromTenant(ctx context.Context, tenantID, appID string) error {
	if err := o.holds(tenantID); err != nil {
		return err
	}
	if tenantID == "" || appID == "" {
		return nil
	}
	update := bson.D{
		{Key: "$pull", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$unset", Value: bson.D{{Key: "app_states." + appID, Value: ""}}},
		{Key: "$set", Value: bson.D{{Key: "updated_at", Value: time.Now().UTC()}}},
	}
	if _, err := o.updateRecord(ctx, update); err != nil {
		return fmt.Errorf("store: remove app %s/%s: %w", tenantID, appID, err)
	}
	return nil
}

// ErrTenantNotFound says that there is no record of the Organization.
var ErrTenantNotFound = errors.New("store: tenant not found")

// UpdateTenant changes the record of an Organization with edit and returns it
// as it was written.
//
// edit gets the record as it is at the moment of the write, never an older
// copy: a caller that read the record before cannot undo what others wrote
// meanwhile. It decides on that record, and refuses with an error, which comes
// back as it is; nothing is written then. When another process is first, edit
// runs again on the record that process left, so it changes nothing but its
// argument.
func (s *Store) UpdateTenant(ctx context.Context, id string, edit func(*Tenant) error) (*Tenant, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return nil, err
	}
	defer o.Release()
	return o.UpdateTenant(ctx, id, edit)
}

// UpdateTenant is Store.UpdateTenant under the held lock.
func (o *LockedOrganization) UpdateTenant(ctx context.Context, id string, edit func(*Tenant) error) (*Tenant, error) {
	if err := o.holds(id); err != nil {
		return nil, err
	}
	var written *Tenant
	var refused error
	_, err := o.change(ctx, bson.D{{Key: "_id", Value: id}}, func(ctx context.Context, c fencedChange) (bool, error) {
		t := c.current
		before, err := copyOf(t)
		if err != nil {
			return false, err
		}
		if refused = edit(t); refused != nil {
			return false, errNothingToWrite
		}
		t.UpdatedAt, t.Version, t.VersionKey = time.Now().UTC(), c.version, c.key()
		if t.Status == "deleted" { // waits for no launch any more
			t.LaunchGivenUp = false
		}
		res, err := o.store.tenants().UpdateOne(ctx, c.filter, changedFields(before, t))
		if err != nil || res.MatchedCount == 0 {
			return false, err
		}
		written = t
		return true, nil
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("store: update tenant %s: %w", id, err)
	case refused != nil:
		return nil, refused
	case written == nil:
		return nil, fmt.Errorf("%w: %s", ErrTenantNotFound, id)
	}
	return written, nil
}

// AtomicAppendApps adds newAppIDs to tenant.apps and merges their app_states
// entries. It writes only what it adds, so that a caller with an older copy of
// the record cannot take another app away; that two of these changes do not
// overwrite each other is the work of the lock and of the claim, not of the
// operators (see organization_lock.go and organization_change.go). An id that
// is already there is not added twice.
func (s *Store) AtomicAppendApps(ctx context.Context, id string, newAppIDs []string, appStates map[string]string) error {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.AtomicAppendApps(ctx, id, newAppIDs, appStates)
}

// AtomicAppendApps is Store.AtomicAppendApps under the held lock.
func (o *LockedOrganization) AtomicAppendApps(ctx context.Context, id string, newAppIDs []string, appStates map[string]string) error {
	if err := o.holds(id); err != nil {
		return err
	}
	setFields := bson.D{{Key: "updated_at", Value: time.Now().UTC()}}
	for k, v := range appStates {
		setFields = append(setFields, bson.E{Key: "app_states." + k, Value: v})
	}
	update := bson.D{
		{Key: "$addToSet", Value: bson.D{
			{Key: "apps", Value: bson.D{{Key: "$each", Value: newAppIDs}}},
		}},
		{Key: "$set", Value: setFields},
	}
	found, err := o.updateRecord(ctx, update)
	if err != nil {
		return fmt.Errorf("store: atomic append apps %s: %w", id, err)
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrTenantNotFound, id)
	}
	return nil
}

// AtomicRemoveApp is the uninstall counterpart: $pull removes the app id from
// tenant.apps (idempotent — noop if already removed) and $set writes the
// target app's app_states entry. Mirrors AtomicAppendApps for day-2 uninstall.
func (s *Store) AtomicRemoveApp(ctx context.Context, id, appID, appState string) error {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.AtomicRemoveApp(ctx, id, appID, appState)
}

// AtomicRemoveApp is Store.AtomicRemoveApp under the held lock.
func (o *LockedOrganization) AtomicRemoveApp(ctx context.Context, id, appID, appState string) error {
	if err := o.holds(id); err != nil {
		return err
	}
	update := bson.D{
		{Key: "$pull", Value: bson.D{{Key: "apps", Value: appID}}},
		{Key: "$set", Value: bson.D{
			{Key: "updated_at", Value: time.Now().UTC()},
			{Key: "app_states." + appID, Value: appState},
		}},
	}
	found, err := o.updateRecord(ctx, update)
	if err != nil {
		return fmt.Errorf("store: atomic remove app %s/%s: %w", id, appID, err)
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrTenantNotFound, id)
	}
	return nil
}

// ownedOrganizationsFilter matches the Organizations the user owns and that
// are not deleted. An Organization of any other state counts: one that is
// being provisioned or is suspended still has an owner.
func ownedOrganizationsFilter(userID string) bson.D {
	return bson.D{
		{Key: "owner_id", Value: userID},
		{Key: "status", Value: bson.D{{Key: "$ne", Value: "deleted"}}},
	}
}

// ListOwnedOrganizations returns the Organizations whose owner is the user.
// ListTenantsByOwner lists by membership instead.
func (s *Store) ListOwnedOrganizations(ctx context.Context, userID string) ([]Tenant, error) {
	owned, err := findAll[Tenant](ctx, s.tenants(), ownedOrganizationsFilter(userID))
	if err != nil {
		return nil, fmt.Errorf("store: list Organizations owned by %s: %w", userID, err)
	}
	return owned, nil
}

// ListTenantsByOwner returns all tenants where the given user is a member.
func (s *Store) ListTenantsByOwner(ctx context.Context, ownerID string) ([]Tenant, error) {
	// First, find all tenant IDs where this user is a member.
	memberships, err := findAll[Member](ctx, s.members(), bson.D{{Key: "user_id", Value: ownerID}})
	if err != nil {
		return nil, fmt.Errorf("store: list memberships for %s: %w", ownerID, err)
	}

	if len(memberships) == 0 {
		return []Tenant{}, nil
	}

	tenantIDs := make([]string, len(memberships))
	for i, m := range memberships {
		tenantIDs[i] = m.TenantID
	}

	// Fetch tenants by IDs, excluding deleted.
	filter := bson.D{
		{Key: "_id", Value: bson.D{{Key: "$in", Value: tenantIDs}}},
		{Key: "status", Value: bson.D{{Key: "$ne", Value: "deleted"}}},
	}
	opts := options.Find().SetSort(bson.D{{Key: "name", Value: 1}, {Key: "_id", Value: 1}})
	tenants, err := findAll[Tenant](ctx, s.tenants(), filter, opts)
	if err != nil {
		return nil, fmt.Errorf("store: list tenants by owner: %w", err)
	}
	return tenants, nil
}

// DeleteTenant removes a tenant by _id AND every member row attached to it
// (hard delete, cascade). Before issue #96 this only removed the tenant
// document — the members collection kept rows pointing at a tenant that no
// longer existed, which (a) let stale membership checks drift if a slug were
// reused and (b) left operator tooling showing ghost members.
//
// Semantics:
//   - Members are deleted first so an error midway can't leave the tenant
//     gone but members still orphaned.
//   - "Tenant not found" is still returned (and the member delete is a
//     no-op) so callers that relied on the sentinel behavior keep working.
//   - Redeliveries of `provision.tenant_removed` hit this path after a
//     prior successful run: tenant absent → we now treat that as success so
//     the consumer commits the offset. DeleteMany on an empty set is a
//     no-op, which is the entire cascade — idempotent by construction.
//
// Only a record with the status deleted is removed: whoever deletes an
// Organization writes that status before the removal starts, so any other one
// says that an administrator restored it. It then keeps its record and members,
// and the answer is false. The status is read and acted on in one change, and
// the record is read again under the claim before the first member goes, so a
// restore in the same moment, also one through another process, comes before it
// or finds no record.
func (s *Store) DeleteTenant(ctx context.Context, id string) (bool, error) {
	o, err := s.LockOrganization(ctx, id)
	if err != nil {
		return false, err
	}
	defer o.Release()
	return o.DeleteTenant(ctx, id)
}

// DeleteTenant is Store.DeleteTenant under the held lock.
func (o *LockedOrganization) DeleteTenant(ctx context.Context, id string) (bool, error) {
	if err := o.holds(id); err != nil {
		return false, err
	}
	removed, err := o.change(ctx, statusFilter(id, "deleted"), func(ctx context.Context, c fencedChange) (bool, error) {
		if same, err := o.asRead(ctx, c); err != nil || !same {
			return false, err
		}
		if _, err := o.store.members().DeleteMany(ctx, bson.D{{Key: "tenant_id", Value: id}}); err != nil {
			return false, err
		}
		res, err := o.store.tenants().DeleteOne(ctx, c.filter)
		if err != nil {
			return false, err
		}
		return res.DeletedCount > 0, nil
	})
	if err != nil {
		return false, fmt.Errorf("store: delete tenant %s: %w", id, err)
	}
	if !removed {
		// Idempotent: a redelivered provision.tenant_removed event finds no record
		// and no members any more. That is success, so that the consumer commits
		// the offset instead of queuing the event for ever.
		if _, gone, err := o.deleteMembersWithoutTenant(ctx, id); err != nil || !gone {
			return false, err
		}
	}
	// A late write finds no record any more, so its version need not stay closed.
	// An Organization that keeps its record keeps its closed versions too.
	if _, err := o.store.tenants().DeleteMany(ctx, bson.D{{Key: "closed_for", Value: id}}); err != nil {
		return false, fmt.Errorf("store: delete the closed versions of tenant %s: %w", id, err)
	}
	return true, nil
}

// ListAllTenants returns a paginated list of all tenants and the total count (admin).
func (s *Store) ListAllTenants(ctx context.Context, offset, limit int) ([]Tenant, int64, error) {
	total, err := count(ctx, s.tenants(), organizationsOnly)
	if err != nil {
		return nil, 0, fmt.Errorf("store: count tenants: %w", err)
	}

	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(int64(offset)).
		SetLimit(int64(limit))
	tenants, err := findAll[Tenant](ctx, s.tenants(), organizationsOnly, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list all tenants: %w", err)
	}
	return tenants, total, nil
}

// SearchTenants searches tenants by name or slug (admin).
func (s *Store) SearchTenants(ctx context.Context, query string) ([]Tenant, error) {
	q := strings.ToLower(query)
	// FerretDB does not support $text indexes; use $or with $regex.
	filter := bson.D{{Key: "$or", Value: bson.A{
		bson.D{{Key: "name", Value: bson.D{{Key: "$regex", Value: q}, {Key: "$options", Value: "i"}}}},
		bson.D{{Key: "slug", Value: bson.D{{Key: "$regex", Value: q}, {Key: "$options", Value: "i"}}}},
	}}}
	opts := options.Find().SetSort(bson.D{{Key: "name", Value: 1}})
	tenants, err := findAll[Tenant](ctx, s.tenants(), filter, opts)
	if err != nil {
		return nil, fmt.Errorf("store: search tenants: %w", err)
	}
	return tenants, nil
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

// AddMember inserts a new member. If ID is empty, a UUID is generated.
func (s *Store) AddMember(ctx context.Context, m *Member) error {
	o, err := s.LockOrganization(ctx, m.TenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.AddMember(ctx, m)
}

// AddMember is Store.AddMember under the held lock.
func (o *LockedOrganization) AddMember(ctx context.Context, m *Member) error {
	if err := o.holds(m.TenantID); err != nil {
		return err
	}
	if m.ID == "" {
		m.ID = uuid.New().String()
	}
	if m.JoinedAt.IsZero() {
		m.JoinedAt = time.Now().UTC()
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	_, err := o.store.members().InsertOne(ctx, m)
	if err != nil {
		return fmt.Errorf("store: add member: %w", err)
	}
	return nil
}

// oldestFirst is the order of member rows. Without it the document database
// answers in the order of its disk, which changes when the space of a deleted
// row is used again.
func oldestFirst() *options.FindOptionsBuilder {
	return options.Find().SetSort(bson.D{{Key: "joined_at", Value: 1}, {Key: "_id", Value: 1}})
}

// newestFirst is oldestFirst from its other end.
func newestFirst() *options.FindOptionsBuilder {
	return options.Find().SetSort(bson.D{{Key: "joined_at", Value: -1}, {Key: "_id", Value: -1}})
}

// ListMembers returns all members for a tenant, the oldest first.
func (s *Store) ListMembers(ctx context.Context, tenantID string) ([]Member, error) {
	members, err := findAll[Member](ctx, s.members(), bson.D{{Key: "tenant_id", Value: tenantID}}, oldestFirst())
	if err != nil {
		return nil, fmt.Errorf("store: list members for %s: %w", tenantID, err)
	}
	return members, nil
}

// SetMemberRole gives the row its role and the address in the form the
// Organization's record has.
func (s *Store) SetMemberRole(ctx context.Context, tenantID, memberID, email, role string) error {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.SetMemberRole(ctx, tenantID, memberID, email, role)
}

// SetMemberRole is Store.SetMemberRole under the held lock.
func (o *LockedOrganization) SetMemberRole(ctx context.Context, tenantID, memberID, email, role string) error {
	if err := o.holds(tenantID); err != nil {
		return err
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	res, err := o.store.members().UpdateOne(ctx, memberFilter(tenantID, memberID), memberRoleUpdate(email, role))
	if err != nil {
		return fmt.Errorf("store: set role of member %s: %w", memberID, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store: member %s not found", memberID)
	}
	return nil
}

func memberFilter(tenantID, memberID string) bson.D {
	return bson.D{{Key: "_id", Value: memberID}, {Key: "tenant_id", Value: tenantID}}
}

func memberRoleUpdate(email, role string) bson.D {
	return bson.D{{Key: "$set", Value: bson.D{{Key: "email", Value: email}, {Key: "role", Value: role}}}}
}

// RemoveMemberByID removes one row of a tenant. A row that is gone is no error.
func (s *Store) RemoveMemberByID(ctx context.Context, tenantID, memberID string) error {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.RemoveMemberByID(ctx, tenantID, memberID)
}

// RemoveMemberByID is Store.RemoveMemberByID under the held lock.
func (o *LockedOrganization) RemoveMemberByID(ctx context.Context, tenantID, memberID string) error {
	if err := o.holds(tenantID); err != nil {
		return err
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	if _, err := o.store.members().DeleteOne(ctx, memberFilter(tenantID, memberID)); err != nil {
		return fmt.Errorf("store: remove member %s from %s: %w", memberID, tenantID, err)
	}
	return nil
}

// InvitationsOf returns the rows written for an address whose person has not
// signed in yet, the newest first. The address is compared as it stands. An
// earlier release wrote a row for each invitation, so an Organization can have
// several for one address: the person gets the role of the first, which is the
// last one an administrator gave.
func (s *Store) InvitationsOf(ctx context.Context, email string) ([]Member, error) {
	if email == "" {
		return nil, nil
	}
	members, err := findAll[Member](ctx, s.members(), invitationsFilter(email), newestFirst())
	if err != nil {
		return nil, fmt.Errorf("store: list invitations: %w", err)
	}
	return members, nil
}

// MembershipsAndInvitations is Organizations.MembershipsAndInvitations.
func (s *Store) MembershipsAndInvitations(ctx context.Context, userID string) ([]Member, error) {
	members, err := findAll[Member](ctx, s.members(), bson.D{{Key: "user_id", Value: bson.D{{Key: "$in", Value: bson.A{"", userID}}}}})
	if err != nil {
		return nil, fmt.Errorf("store: list the rows of a person and the invitations: %w", err)
	}
	return members, nil
}

func invitationsFilter(email string) bson.D {
	return bson.D{{Key: "email", Value: email}, {Key: "user_id", Value: ""}}
}

// BindInvitation gives an invitation of a tenant to the person who signed in
// with its address. One that is already bound stays with its person, and one
// that was withdrawn is not written again. A person who is in the Organization
// already keeps that row: the tables take a person once, and the move would
// have to choose between the two (move_copy.go).
func (s *Store) BindInvitation(ctx context.Context, tenantID, memberID, userID string) error {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return err
	}
	defer o.Release()
	return o.BindInvitation(ctx, tenantID, memberID, userID)
}

// BindInvitation is Store.BindInvitation under the held lock.
func (o *LockedOrganization) BindInvitation(ctx context.Context, tenantID, memberID, userID string) error {
	if err := o.holds(tenantID); err != nil {
		return err
	}
	role, err := o.GetMemberRole(ctx, tenantID, userID)
	if err != nil || role != "" {
		return err
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	update := bson.D{{Key: "$set", Value: bson.D{{Key: "user_id", Value: userID}}}}
	if _, err := o.store.members().UpdateOne(ctx, bindFilter(tenantID, memberID), update); err != nil {
		return fmt.Errorf("store: bind invitation %s: %w", memberID, err)
	}
	return nil
}

func bindFilter(tenantID, memberID string) bson.D {
	return append(memberFilter(tenantID, memberID), bson.E{Key: "user_id", Value: ""})
}

// DeleteMembersByTenant removes every member row whose tenant_id matches.
// Used by the members-cleanup consumer (issue #96) to purge membership
// state as soon as a tenant is soft-deleted, so authz checks run against a
// pre-cleaned members collection for the rest of the teardown window.
//
// Idempotent: an already-empty match set returns (0, true, nil).
//
// Like DeleteTenant it returns false, and deletes nothing, when the
// Organization was restored.
func (s *Store) DeleteMembersByTenant(ctx context.Context, tenantID string) (int64, bool, error) {
	o, err := s.LockOrganization(ctx, tenantID)
	if err != nil {
		return 0, false, err
	}
	defer o.Release()
	return o.DeleteMembersByTenant(ctx, tenantID)
}

// DeleteMembersByTenant is Store.DeleteMembersByTenant under the held lock.
func (o *LockedOrganization) DeleteMembersByTenant(ctx context.Context, tenantID string) (int64, bool, error) {
	if err := o.holds(tenantID); err != nil {
		return 0, false, err
	}
	if tenantID == "" {
		return 0, false, nil
	}
	var n int64
	// The record itself stays as it is: the change only keeps others off it
	// until the members are gone.
	applied, err := o.change(ctx, statusFilter(tenantID, "deleted"), func(ctx context.Context, c fencedChange) (bool, error) {
		if same, err := o.asRead(ctx, c); err != nil || !same {
			return false, err
		}
		res, err := o.store.members().DeleteMany(ctx, bson.D{{Key: "tenant_id", Value: tenantID}})
		if err != nil {
			return false, err
		}
		n = res.DeletedCount
		// The record keeps its version. A claim that was passed over therefore
		// stays: without it the next change would claim a closed version.
		return false, errNothingToWrite
	})
	if err != nil {
		return 0, false, fmt.Errorf("store: delete members for tenant %s: %w", tenantID, err)
	}
	if applied {
		return n, true, nil
	}
	return o.deleteMembersWithoutTenant(ctx, tenantID)
}

// deleteMembersWithoutTenant deletes the member rows of an Organization that
// has no record any more. false: it has one, and nothing was deleted.
func (o *LockedOrganization) deleteMembersWithoutTenant(ctx context.Context, tenantID string) (int64, bool, error) {
	if err := o.holds(tenantID); err != nil {
		return 0, false, err
	}
	t, err := o.read(ctx, bson.D{{Key: "_id", Value: tenantID}})
	if err != nil || t != nil {
		return 0, false, err
	}
	ctx, cancel := detached(ctx)
	defer cancel()
	res, err := o.store.members().DeleteMany(ctx, bson.D{{Key: "tenant_id", Value: tenantID}})
	if err != nil {
		return 0, false, fmt.Errorf("store: delete members for tenant %s: %w", tenantID, err)
	}
	return res.DeletedCount, true, nil
}

// GetMemberRole returns the role for a user in a tenant, or empty string if not
// a member. An older record can have two rows of one person: the answer is the
// role of the row that the move keeps.
func (s *Store) GetMemberRole(ctx context.Context, tenantID, userID string) (string, error) {
	filter := bson.D{
		{Key: "tenant_id", Value: tenantID},
		{Key: "user_id", Value: userID},
	}
	rows, err := findAll[Member](ctx, s.members(), filter)
	if err != nil {
		return "", fmt.Errorf("store: get member role: %w", err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return slices.MinFunc(rows, keptFirst).Role, nil
}
