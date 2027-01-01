package openova

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// fakeRepo is an in-memory Repository so the adapter's sync and platform
// collector are provable without Postgres — the huawei collector's
// isolation-test pattern.
type fakeRepo struct {
	mu        sync.Mutex
	seq       int
	customers map[string]*store.Customer   // by id
	bySlug    map[string]string            // slug → id
	closed    map[string]bool              // by customer id
	sources   map[string]*store.CostSource // by id
	creds     map[string]store.Credential  // by id
	credEnc   map[string][]byte
	rotated   map[string]bool
	usage     map[string]store.UsageRecord // source|resource|sku|window_start
	planBook  *store.PriceBook             // the "OpenOva plans" book once ensured
	planCalls int                          // EnsurePlanBook invocations
	paygBook  *store.PriceBook             // the "Organization PAYG" book once ensured
	paygCalls int                          // EnsurePAYGBook invocations
	retired   []string                     // RetireOrganizationCustomer calls
	bindings  []store.RoleBinding          // UpsertRoleBinding grants, deduplicated
	// The entitlement matrix (DESIGN.md §22): the features in matrix order
	// and each cell's state keyed bookID|plan.<slug>|featureKey. A missing
	// cell reads not_offered, exactly as the store reads it.
	features     []store.Feature
	entitlements map[string]string
	addonWrites  int // SetSourceAddons calls that reached the write
	// growPackages are the packages' grow settings and headline, keyed
	// bookID|<slug> (DESIGN.md §22.11); overageWrites counts the
	// SetSourceOverage calls that reached the write.
	growPackages  map[string]store.PackageLimits
	overageWrites int
	prepaidWrites int                      // SetSourcePrepaid calls that reached the write
	payments      map[string]store.Decimal // RecordSourcePayment, by source/order
	// offers are the published offer versions in order (offer_versions);
	// offerErr fails the two offer calls.
	offers   []fakeOffer
	offerErr error
}

// fakeOffer is one row of offer_versions.
type fakeOffer struct {
	version   int64
	hash      string
	createdAt time.Time
	committed bool
}

// MarkOfferCommitted mirrors store.MarkOfferCommitted: the row of this
// version and hash, once.
func (f *fakeRepo) MarkOfferCommitted(_ context.Context, version int64, hash string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offerErr != nil {
		return false, f.offerErr
	}
	for i := range f.offers {
		o := &f.offers[i]
		if o.version == version && o.hash == hash && !o.committed {
			o.committed = true
			return true, nil
		}
	}
	return false, nil
}

// OfferNotCommitted mirrors store.OfferNotCommitted: the newest version,
// open when not committed and at least age old.
func (f *fakeRepo) OfferNotCommitted(_ context.Context, age time.Duration) (int64, time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offerErr != nil {
		return 0, time.Time{}, false, f.offerErr
	}
	if len(f.offers) == 0 {
		return 0, time.Time{}, false, nil
	}
	o := f.offers[len(f.offers)-1]
	return o.version, o.createdAt, !o.committed && time.Since(o.createdAt) >= age, nil
}

// RecordSourcePayment mirrors store.RecordSourcePayment: one row per order.
func (f *fakeRepo) RecordSourcePayment(_ context.Context, sourceID, orderID string, amount store.Decimal, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := sourceID + "/" + orderID
	if _, there := f.payments[key]; there {
		return false, nil
	}
	if f.payments == nil {
		f.payments = map[string]store.Decimal{}
	}
	f.payments[key] = amount
	return true, nil
}

// SetSourcePrepaid mirrors store.SetSourcePrepaid: a positive amount on a
// platform source.
func (f *fakeRepo) SetSourcePrepaid(_ context.Context, sourceID string, amount store.Decimal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok || s.Internal || s.Layer != store.LayerPlatform {
		return store.ErrNotFound
	}
	if r, ok := new(big.Rat).SetString(string(amount)); !ok || r.Sign() <= 0 {
		return fmt.Errorf("%w: a prepaid amount is a positive money string", store.ErrInvalid)
	}
	a := amount
	s.PrepaidAmount = &a
	f.sources[sourceID] = s
	f.prepaidWrites++
	return nil
}

// SetSourceOverage mirrors store.SetSourceOverage's contract: a platform
// source; capped refuses a ceiling or a spend limit and clears both; grow
// needs the source on a book, its customer on a billable plan whose package
// allows grow, and a ceiling the package admits (store.ResolveGrowCeiling,
// the store's own rule). All-or-nothing.
func (f *fakeRepo) SetSourceOverage(_ context.Context, sourceID string, in store.OverageInput) (store.CostSource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.CostSource{}, store.ErrNotFound
	}
	if s.Internal || s.Layer != store.LayerPlatform {
		return store.CostSource{}, fmt.Errorf("%w: the overage mode belongs to a platform source on a package", store.ErrInvalid)
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = store.OverageModeCapped
	}
	switch mode {
	case store.OverageModeCapped:
		if in.Ceiling != nil || in.SpendLimitMonth != nil {
			return store.CostSource{}, fmt.Errorf("%w: a grow ceiling and a spend limit apply in grow mode", store.ErrInvalid)
		}
		s.OverageMode, s.GrowCeiling, s.SpendLimitMonth = mode, nil, nil
	case store.OverageModeGrow:
		if s.PriceBookID == nil {
			return store.CostSource{}, fmt.Errorf("%w: %s has no price book", store.ErrInvalid, s.Label())
		}
		c, ok := f.customers[s.CustomerID]
		if !ok {
			return store.CostSource{}, store.ErrNotFound
		}
		plan := store.NormalizePlanSlug(c.PlanSlug)
		lim, ok := f.growPackages[*s.PriceBookID+"|"+plan]
		if !ok || !lim.GrowAllowed {
			return store.CostSource{}, fmt.Errorf("%w: the %s package does not offer grow mode", store.ErrInvalid, store.PlanName(plan))
		}
		ceil, err := store.ResolveGrowCeiling(lim, in.Ceiling)
		if err != nil {
			return store.CostSource{}, err
		}
		s.OverageMode, s.GrowCeiling, s.SpendLimitMonth = mode, &ceil, in.SpendLimitMonth
	default:
		return store.CostSource{}, fmt.Errorf("%w: the overage mode is capped or grow", store.ErrInvalid)
	}
	f.overageWrites++
	return *s, nil
}

// addFeature registers a feature of the matrix with its add-on SKU ("" for
// one that can only be included or not offered).
func (f *fakeRepo) addFeature(key, addonSKU string) store.Feature {
	f.mu.Lock()
	defer f.mu.Unlock()
	ft := store.Feature{ID: f.nextID("feat"), Key: key, Name: strings.ToUpper(key[:1]) + key[1:], Kind: store.FeatureKindBoolean, AddonSKU: addonSKU, SortOrder: len(f.features)}
	f.features = append(f.features, ft)
	return ft
}

// entitle writes one cell of a book's matrix.
func (f *fakeRepo) entitle(bookID, planSlug, featureKey, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.entitlements == nil {
		f.entitlements = map[string]string{}
	}
	f.entitlements[bookID+"|"+store.PlanSKU(planSlug)+"|"+featureKey] = state
}

func (f *fakeRepo) ListFeatures(_ context.Context) ([]store.Feature, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.Feature, len(f.features))
	copy(out, f.features)
	return out, nil
}

// SetSourceAddons mirrors store.SetSourceAddons' contract: a platform source
// (never the internal one) on a book, its customer on a billable plan, every
// key a feature the package offers as OPTIONAL — an included one is refused
// as redundant, a missing or not_offered cell as not offered, an unknown key
// as no feature. All-or-nothing: a refusal writes nothing.
func (f *fakeRepo) SetSourceAddons(_ context.Context, sourceID string, keys []string) (store.CostSource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.CostSource{}, store.ErrNotFound
	}
	if s.Internal {
		return store.CostSource{}, fmt.Errorf("%w: the internal platform source is never billed and takes no add-ons", store.ErrInvalid)
	}
	if s.Layer != store.LayerPlatform {
		return store.CostSource{}, fmt.Errorf("%w: add-ons belong to a platform source on a package; %s is a %s source", store.ErrInvalid, s.Label(), s.Layer)
	}
	clean := []string{}
	seen := map[string]bool{}
	for _, k := range keys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		clean = append(clean, k)
	}
	resolved := []string{}
	if len(clean) > 0 {
		if s.PriceBookID == nil {
			return store.CostSource{}, fmt.Errorf("%w: %s has no price book, so no package offers it an add-on; assign the plans book first", store.ErrInvalid, s.Label())
		}
		c, ok := f.customers[s.CustomerID]
		if !ok {
			return store.CostSource{}, store.ErrNotFound
		}
		plan := store.NormalizePlanSlug(c.PlanSlug)
		if !store.PlanBillable(plan) {
			return store.CostSource{}, fmt.Errorf("%w: %s is not on a sized package (plan %q); add-ons are offered per package", store.ErrInvalid, s.Label(), plan)
		}
		for _, key := range clean {
			var ft *store.Feature
			for i := range f.features {
				if f.features[i].Key == key || f.features[i].ID == key {
					ft = &f.features[i]
					break
				}
			}
			if ft == nil {
				return store.CostSource{}, fmt.Errorf("%w: there is no feature %q", store.ErrInvalid, key)
			}
			state, ok := f.entitlements[*s.PriceBookID+"|"+store.PlanSKU(plan)+"|"+ft.Key]
			if !ok {
				state = store.EntitlementNotOffered
			}
			switch state {
			case store.EntitlementOptional:
				resolved = append(resolved, ft.Key)
			case store.EntitlementIncluded:
				return store.CostSource{}, fmt.Errorf("%w: %s is included in the %s package; there is nothing to add", store.ErrInvalid, ft.Name, store.PlanName(plan))
			default:
				return store.CostSource{}, fmt.Errorf("%w: %s is not offered on the %s package", store.ErrInvalid, ft.Name, store.PlanName(plan))
			}
		}
	}
	// Matrix order, as the store lists a Source's add-ons.
	ordered := []string{}
	for _, ft := range f.features {
		for _, k := range resolved {
			if k == ft.Key {
				ordered = append(ordered, k)
			}
		}
	}
	s.Addons = ordered
	f.addonWrites++
	return *s, nil
}

// internalSource returns the internal platform source for a slug, if ensured.
func (f *fakeRepo) internalSource(projectID string) (store.CostSource, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sources {
		if s.Internal && s.ProjectID == projectID {
			return *s, true
		}
	}
	return store.CostSource{}, false
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		customers: map[string]*store.Customer{}, bySlug: map[string]string{}, closed: map[string]bool{},
		sources: map[string]*store.CostSource{}, creds: map[string]store.Credential{},
		credEnc: map[string][]byte{}, rotated: map[string]bool{}, usage: map[string]store.UsageRecord{},
	}
}

func (f *fakeRepo) nextID(prefix string) string {
	f.seq++
	return fmt.Sprintf("%s-%d", prefix, f.seq)
}

func (f *fakeRepo) GetCustomerBySlug(_ context.Context, slug string) (store.Customer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.bySlug[strings.ToLower(strings.TrimSpace(slug))]
	if !ok {
		return store.Customer{}, store.ErrNotFound
	}
	return *f.customers[id], nil
}

func (f *fakeRepo) CreateCustomer(_ context.Context, in store.CustomerInput) (store.Customer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	slug := strings.ToLower(strings.TrimSpace(in.Slug))
	if _, exists := f.bySlug[slug]; exists {
		return store.Customer{}, store.ErrConflict
	}
	id := f.nextID("cust")
	c := &store.Customer{ID: id, Slug: slug, Name: in.Name, AdminEmail: strings.ToLower(in.AdminEmail), Kind: in.Kind, BillingMode: in.BillingMode, Status: "pending", PlanSlug: store.NormalizePlanSlug(in.PlanSlug)}
	if in.OrgSlug != "" {
		v := in.OrgSlug
		c.OrgSlug = &v
	}
	c.OrgTenantID, c.OrgUID = in.Organization.TenantID, in.Organization.UID
	for _, old := range f.customers {
		if old.OrgFormerSlug == slug && !in.Organization.CreatedAt.IsZero() {
			since := in.Organization.CreatedAt
			c.OrgSince = &since
		}
	}
	f.customers[id] = c
	f.bySlug[slug] = id
	return *c, nil
}

func (f *fakeRepo) AdoptOrganizationIdentity(_ context.Context, c store.Customer, l store.OrganizationIdentity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.customers[c.ID]
	if l.TenantID != "" {
		x.OrgTenantID = l.TenantID
	}
	if l.UID != "" {
		x.OrgUID = l.UID
	}
	x.OrgDeletedAt, x.OrgCandidateTenantID, x.OrgCandidateUID, x.OrgCandidateSince = nil, "", "", nil
	return nil
}

func (f *fakeRepo) MarkOrganizationUndecided(_ context.Context, c store.Customer, l store.OrganizationIdentity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.customers[c.ID]
	x.OrgCandidateTenantID, x.OrgCandidateUID, x.OrgCandidateSince = l.TenantID, l.UID, &l.CreatedAt
	return nil
}

func (f *fakeRepo) MarkOrganizationDeleted(_ context.Context, c store.Customer, l store.OrganizationIdentity) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.CompareOrganization(l) != store.IdentitySame {
		return false, nil
	}
	x := f.customers[c.ID]
	now := time.Now().UTC()
	x.Status, x.OrgDeletedAt = "suspended", &now
	return true, nil
}

func (f *fakeRepo) CloseOrganizationCustomer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.customers[id]
	if !ok || c.OrgClosedAt != nil {
		return store.ErrNotFound
	}
	now := time.Now().UTC()
	delete(f.bySlug, c.Slug)
	c.OrgFormerSlug, c.Slug, c.Kind, c.OrgSlug, c.Status, c.OrgClosedAt = c.Slug, c.Slug+"-closed-"+id, "external", nil, "suspended", &now
	f.bySlug[c.Slug] = id
	for _, s := range f.sources {
		if s.CustomerID == id {
			s.Status = store.StatusDisabled
		}
	}
	return nil
}

func (f *fakeRepo) UpdateCustomer(_ context.Context, id string, p store.CustomerPatch) (store.Customer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.customers[id]
	if !ok {
		return store.Customer{}, store.ErrNotFound
	}
	if p.Name != nil {
		c.Name = *p.Name
	}
	if p.AdminEmail != nil {
		c.AdminEmail = strings.ToLower(*p.AdminEmail)
	}
	if p.BillingMode != nil {
		c.BillingMode = *p.BillingMode
	}
	if p.Status != nil {
		c.Status = *p.Status
	}
	if p.OrgSlug != nil {
		v := *p.OrgSlug
		c.OrgSlug = &v
	}
	if p.PlanSlug != nil {
		c.PlanSlug = store.NormalizePlanSlug(*p.PlanSlug)
	}
	return *c, nil
}

func (f *fakeRepo) SetCustomerStatus(ctx context.Context, id, status string) error {
	_, err := f.UpdateCustomer(ctx, id, store.CustomerPatch{Status: &status})
	return err
}

func (f *fakeRepo) CloseCustomer(ctx context.Context, id string) error {
	f.mu.Lock()
	f.closed[id] = true
	f.mu.Unlock()
	return f.SetCustomerStatus(ctx, id, "suspended")
}

func (f *fakeRepo) ReopenCustomer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.closed, id)
	return nil
}

func (f *fakeRepo) UpsertSource(_ context.Context, customerID, kind, region, projectID string) (store.CostSource, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sources {
		if s.CustomerID == customerID && s.Kind == kind && s.Region == region && s.ProjectID == projectID {
			return *s, false, nil
		}
	}
	id := f.nextID("src")
	s := &store.CostSource{ID: id, CustomerID: customerID, Kind: kind, Layer: store.LayerOfKind(kind), Region: region, ProjectID: projectID, Status: "pending", Addons: []string{}}
	f.sources[id] = s
	return *s, true, nil
}

func (f *fakeRepo) EnsureInternalSource(_ context.Context, projectID string) (store.CostSource, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sources {
		if s.Internal && s.Kind == store.SourceKindPlatform && s.ProjectID == projectID {
			return *s, false, nil
		}
	}
	id := f.nextID("src")
	s := &store.CostSource{ID: id, Kind: store.SourceKindPlatform, Layer: store.LayerPlatform, Internal: true, ProjectID: projectID, Status: "verified"}
	f.sources[id] = s
	return *s, true, nil
}

func (f *fakeRepo) SetSourcePriceBook(_ context.Context, sourceID, bookID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.ErrNotFound
	}
	if s.Internal {
		return fmt.Errorf("%w: internal source takes no book", store.ErrInvalid)
	}
	if bookID == "" {
		s.PriceBookID, s.PriceBookName = nil, ""
		return nil
	}
	// The fake knows the two platform books the Organization sync owns — the
	// plans book and the pay-per-use book — plus any id a test assigns by
	// hand. Both are platform-scoped like the real ones, so assigning either
	// to a cloud source is refused exactly as the store refuses it.
	name := ""
	for _, b := range []*store.PriceBook{f.planBook, f.paygBook} {
		if b != nil && bookID == b.ID {
			if s.Layer != store.LayerPlatform {
				return fmt.Errorf("%w: price book scope platform does not match source layer %s", store.ErrInvalid, s.Layer)
			}
			name = b.Name
		}
	}
	v := bookID
	s.PriceBookID = &v
	if name != "" {
		s.PriceBookName = name
	} else {
		s.PriceBookName = bookID
	}
	return nil
}

func (f *fakeRepo) RetireOrganizationCustomer(_ context.Context, customerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.customers[customerID]
	if !ok {
		return store.ErrNotFound
	}
	c.Kind, c.OrgSlug, c.PlanSlug = "external", nil, ""
	for _, s := range f.sources {
		if s.CustomerID == customerID && s.Kind == store.SourceKindOrg {
			s.Kind, s.Layer, s.Internal, s.CustomerID, s.PriceBookID, s.PriceBookName, s.Status = store.SourceKindPlatform, store.LayerPlatform, true, "", nil, "", "verified"
			for k, r := range f.usage {
				if r.SourceID == s.ID {
					r.CustomerID = ""
					f.usage[k] = r
				}
			}
		}
	}
	f.retired = append(f.retired, customerID)
	return nil
}

func (f *fakeRepo) ListSources(_ context.Context, scope store.Scope, customerID string) ([]store.CostSource, error) {
	if !scope.Allows(customerID) {
		return nil, store.ErrNotFound
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.CostSource
	for _, s := range f.sources {
		if s.CustomerID == customerID {
			out = append(out, *s)
		}
	}
	return out, nil
}

func (f *fakeRepo) CreateCredential(_ context.Context, customerID, accessKey string, secretEnc []byte) (store.Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.nextID("cred")
	c := store.Credential{ID: id, CustomerID: customerID, Kind: "aksk", AccessKey: accessKey}
	f.creds[id] = c
	f.credEnc[id] = secretEnc
	return c, nil
}

func (f *fakeRepo) MarkCredentialRotated(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rotated[id] = true
	return nil
}

func (f *fakeRepo) SetSourceCredential(_ context.Context, sourceID, credentialID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.ErrNotFound
	}
	cid := credentialID
	s.CredentialID = &cid
	s.Status = "pending"
	s.AccessKey = f.creds[credentialID].AccessKey
	return nil
}

func (f *fakeRepo) SetSourceVerified(_ context.Context, sourceID string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.ErrNotFound
	}
	s.Status = "verified"
	s.LastError = nil
	return nil
}

func (f *fakeRepo) SetSourceFailed(_ context.Context, sourceID, lastError string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.ErrNotFound
	}
	s.Status = "failed"
	msg := lastError
	s.LastError = &msg
	return nil
}

func (f *fakeRepo) SetSourceCollected(_ context.Context, sourceID string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sources[sourceID]
	if !ok {
		return store.ErrNotFound
	}
	t := at
	s.LastCollectedAt = &t
	return nil
}

func (f *fakeRepo) UpsertUsage(_ context.Context, recs []store.UsageRecord) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range recs {
		f.usage[r.SourceID+"|"+r.ResourceID+"|"+r.SKU+"|"+r.WindowStart.UTC().Format(time.RFC3339)] = r
	}
	return len(recs), nil
}

func (f *fakeRepo) EnsurePlanBook(_ context.Context) (store.PriceBook, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.planCalls++
	if f.planBook != nil {
		return *f.planBook, false, nil
	}
	pb := &store.PriceBook{ID: f.nextID("book"), Name: store.PlanBookName, Scope: store.LayerPlatform, Currency: "OMR", AnnualDivisor: store.PlanBookDivisor, BillStopped: "compute", Description: store.PlanBookDescription, Items: store.PlanBookItems()}
	f.planBook = pb
	return *pb, true, nil
}

func (f *fakeRepo) EnsurePAYGBook(_ context.Context) (store.PriceBook, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paygCalls++
	if f.paygBook != nil {
		return *f.paygBook, false, nil
	}
	pb := &store.PriceBook{ID: f.nextID("book"), Name: store.PAYGBookName, Scope: store.LayerPlatform, Currency: "OMR", AnnualDivisor: store.PAYGBookDivisor, BillStopped: "compute", Description: store.PAYGBookDescription, Items: store.PAYGBookItems()}
	f.paygBook = pb
	return *pb, true, nil
}

// ---- test-side accessors ------------------------------------------------

func (f *fakeRepo) customerBySlug(slug string) (store.Customer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.bySlug[slug]
	if !ok {
		return store.Customer{}, false
	}
	return *f.customers[id], true
}

func (f *fakeRepo) sourcesOf(customerID string) []store.CostSource {
	out, _ := f.ListSources(context.Background(), store.OperatorScope, customerID)
	return out
}

func (f *fakeRepo) usageRecords(sourceID string) []store.UsageRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.UsageRecord
	for _, r := range f.usage {
		if r.SourceID == sourceID {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeRepo) addActiveCustomer(slug string) store.Customer {
	c, _ := f.CreateCustomer(context.Background(), store.CustomerInput{Slug: slug, Name: slug, Kind: "organization", OrgSlug: slug, BillingMode: "chargeback"})
	_ = f.SetCustomerStatus(context.Background(), c.ID, "active")
	got, _ := f.customerBySlug(slug)
	return got
}

// addPlanCustomer is an active Organization customer on a plan, first synced
// at createdAt — the instant its plan line starts.
func (f *fakeRepo) addPlanCustomer(slug, plan string, createdAt time.Time) store.Customer {
	c, _ := f.CreateCustomer(context.Background(), store.CustomerInput{Slug: slug, Name: slug, Kind: "organization", OrgSlug: slug, BillingMode: "chargeback", PlanSlug: plan})
	_ = f.SetCustomerStatus(context.Background(), c.ID, "active")
	f.mu.Lock()
	f.customers[c.ID].CreatedAt = createdAt
	f.mu.Unlock()
	got, _ := f.customerBySlug(slug)
	return got
}
