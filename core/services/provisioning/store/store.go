package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ProvisionStep tracks the status of a single provisioning step.
type ProvisionStep struct {
	Name      string    `bson:"name" json:"name"`
	Status    string    `bson:"status" json:"status"` // pending, running, completed, failed
	Message   string    `bson:"message" json:"message"`
	StartedAt time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
	DoneAt    time.Time `bson:"done_at,omitempty" json:"done_at,omitempty"`
}

// Provision represents a tenant environment provisioning record.
type Provision struct {
	ID        string          `bson:"_id" json:"id"`
	TenantID  string          `bson:"tenant_id" json:"tenant_id"`
	OrderID   string          `bson:"order_id" json:"order_id"`
	PlanID    string          `bson:"plan_id" json:"plan_id"`
	Apps      []string        `bson:"apps" json:"apps"`
	Subdomain string          `bson:"subdomain" json:"subdomain"`
	Status    string          `bson:"status" json:"status"` // pending, provisioning, completed, failed
	Steps     []ProvisionStep `bson:"steps" json:"steps"`
	Progress  int             `bson:"progress" json:"progress"` // 0-100
	// LaunchRun is the mark of the launch this row watches, as the tenant
	// service gave it in tenant.created. Empty for the first launch of an
	// order; a launch again carries a mark that sorts after every earlier one.
	LaunchRun string `bson:"launch_run,omitempty" json:"launch_run,omitempty"`
	// LaunchKey names the launch whose workflow this row stands for (LaunchKeyOf).
	// No two rows carry the same one, which the database holds, so a launch has
	// one workflow however often it is asked for. The row keeps its key after its
	// end. Only a row whose workflow was abandoned gives it back
	// (ReapStaleInFlightProvision), and a refusal's own row never had one.
	LaunchKey string `bson:"launch_key,omitempty" json:"-"`
	// Refused is set when the Organization of this launch was refused, so
	// nothing is left to watch for it.
	Refused bool `bson:"refused,omitempty" json:"refused,omitempty"`
	// EndedBy is the id of the event that tells this end (outbox.go). Empty for
	// an end that is nobody's news.
	EndedBy   string    `bson:"ended_by,omitempty" json:"-"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// Store provides CRUD operations against a FerretDB (MongoDB wire protocol) database.
type Store struct {
	db *mongo.Database
}

// New creates a Store backed by the given database.
func New(client *mongo.Client, dbName string) *Store {
	return &Store{db: client.Database(dbName)}
}

func (s *Store) provisions() *mongo.Collection { return s.db.Collection("provisions") }

// CreateProvision inserts a new provision record. If ID is empty, a UUID is generated.
func (s *Store) CreateProvision(ctx context.Context, p *Provision) error {
	if p.ID == "" {
		p.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	_, err := s.provisions().InsertOne(ctx, p)
	if err != nil {
		return fmt.Errorf("store: create provision: %w", err)
	}
	return nil
}

// LaunchKeyOf names the launch that p stands for: one order of one Organization,
// and the mark when it was launched again. It is empty when the caller knew
// neither, because then nothing tells one launch from the next.
func LaunchKeyOf(p *Provision) string {
	if p.OrderID == "" && p.LaunchRun == "" {
		return ""
	}
	return p.TenantID + "|" + p.OrderID + "|" + p.LaunchRun
}

// inFlightProvisionStatuses are the provision states that count as "a provision
// is already running for this tenant". Another launch of the tenant may start
// once the prior one has ended (completed / failed), so the in-flight check of
// CreateProvisionIfAbsent only collides on these.
var inFlightProvisionStatuses = []string{"pending", "provisioning", "running"}

// EnsureProvisionIndexes creates the two indexes of the provision records. Safe
// to call at every start: index creation is idempotent.
//
// uniq_launch_key is what makes a launch start once. An order arrives more than
// once: the marketplace checkout asks through the order.placed event and through
// POST /provisioning/start, both on purpose (#3744), and an event is delivered at
// least once. The store refuses the second insert of one key whether the two
// arrive together or a day apart. The index is sparse: a row without a key (a
// refusal, an abandoned workflow, a row older than this index) is not in it.
//
// tenant_status_lookup only makes the in-flight lookups cheap. "One running
// provision per tenant" is a uniqueness with a condition, which needs a partial
// index; the document store this service runs on does not implement one and
// refuses to create it, so that rule is a check in CreateProvisionIfAbsent.
func (s *Store) EnsureProvisionIndexes(ctx context.Context) error {
	models := []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "launch_key", Value: 1}},
			Options: options.Index().SetName("uniq_launch_key").SetUnique(true).SetSparse(true),
		},
		{
			Keys:    bson.D{{Key: "tenant_id", Value: 1}, {Key: "status", Value: 1}},
			Options: options.Index().SetName("tenant_status_lookup"),
		},
	}
	for _, model := range models {
		if _, err := s.provisions().Indexes().CreateOne(ctx, model); err != nil {
			return fmt.Errorf("store: ensure provision indexes: %w", err)
		}
	}
	return nil
}

// ErrProvisionExists is returned by CreateProvisionIfAbsent when the launch
// already has its row, running or ended, or when another provision of the tenant
// is in flight. The caller starts no workflow. See #3744.
var ErrProvisionExists = errors.New("store: the launch has its provision already, or another one is in flight for the tenant")

// CreateProvisionIfAbsent inserts the row of a launch and gives it its key. It
// answers ErrProvisionExists when it did not insert, and then the caller starts
// no workflow (#3744). Two rules refuse the insert:
//
//   - The launch has a row already. The unique index holds this one, so of two
//     inserts in the same moment one wins, and one that comes after the end of
//     the launch is refused too.
//   - Another provision of the tenant is in flight. This is a check before the
//     insert (EnsureProvisionIndexes says why): two DIFFERENT launches of one
//     tenant in the same moment can both pass it.
func (s *Store) CreateProvisionIfAbsent(ctx context.Context, p *Provision) error {
	if p.TenantID == "" {
		return fmt.Errorf("store: CreateProvisionIfAbsent requires TenantID")
	}
	existing := s.provisions().FindOne(ctx, bson.D{
		{Key: "tenant_id", Value: p.TenantID},
		{Key: "status", Value: bson.D{{Key: "$in", Value: inFlightProvisionStatuses}}},
	})
	if err := existing.Err(); err == nil {
		return ErrProvisionExists
	} else if err != mongo.ErrNoDocuments {
		return fmt.Errorf("store: create provision if absent (in-flight check): %w", err)
	}
	p.LaunchKey = LaunchKeyOf(p)
	if p.ID == "" {
		p.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	_, err := s.provisions().InsertOne(ctx, p)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return ErrProvisionExists
		}
		return fmt.Errorf("store: create provision if absent: %w", err)
	}
	return nil
}

// GetInFlightProvisionByTenant returns the most-recent in-flight provision for
// a tenant, or (nil, nil) if none exists. Used by the dedup path to surface the
// already-running provision to the loser of a CreateProvisionIfAbsent collision.
func (s *Store) GetInFlightProvisionByTenant(ctx context.Context, tenantID string) (*Provision, error) {
	var p Provision
	filter := bson.D{
		{Key: "tenant_id", Value: tenantID},
		{Key: "status", Value: bson.D{{Key: "$in", Value: inFlightProvisionStatuses}}},
	}
	opts := options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}})
	err := s.provisions().FindOne(ctx, filter, opts).Decode(&p)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get in-flight provision by tenant %s: %w", tenantID, err)
	}
	return &p, nil
}

// ReapStaleInFlightProvision (#3898) marks any in-flight provision for a tenant
// whose updated_at is older than staleAfter as failed, returning the number of
// rows reaped.
//
// Why this exists: startProvisioning inserts the provision row at status
// "provisioning" then runs the actual work in a DETACHED goroutine
// (runProvisioningWorkflow). The workflow refreshes updated_at on every step.
// But if the provisioning Pod crashes or is rolled mid-workflow — a routine
// event, since a deploy roll abandons the in-flight goroutine — the row is left
// at "provisioning" forever; nothing ever transitions it to a terminal state.
// From then on CreateProvisionIfAbsent makes every later provision collide and
// short-circuit on the DEAD row, permanently wedging that tenant out of the
// #3376 funnel with no operator-free recovery.
//
// The reaper closes that hole: a live workflow keeps updated_at fresh
// (UpdateStep / SetProgress both stamp it), so only a genuinely abandoned
// row — no progress for staleAfter — is reaped. Marking it "failed" drops it
// out of inFlightProvisionStatuses, and taking its launch key away says that the
// launch never came to an end, so a re-issued CreateProvisionIfAbsent of the same
// launch succeeds.
//
// Called from the CreateProvisionIfAbsent collision path before surfacing the
// existing provision, so the cost is paid only on the rare double-trigger /
// retry — never on the happy path.
func (s *Store) ReapStaleInFlightProvision(ctx context.Context, tenantID string, staleAfter time.Duration) (int, error) {
	if tenantID == "" {
		// An unscoped reap would UpdateMany across EVERY tenant's stale
		// provisions; the caller always has a concrete tenant here (the one
		// whose re-provision collided), so a blank value is a programmer
		// error, not a license to reap the whole collection.
		return 0, fmt.Errorf("store: ReapStaleInFlightProvision requires tenantID")
	}
	cutoff := time.Now().UTC().Add(-staleAfter)
	filter := bson.D{
		{Key: "tenant_id", Value: tenantID},
		{Key: "status", Value: bson.D{{Key: "$in", Value: inFlightProvisionStatuses}}},
		{Key: "updated_at", Value: bson.D{{Key: "$lt", Value: cutoff}}},
	}
	update := bson.D{
		{Key: "$set", Value: bson.D{
			{Key: "status", Value: "failed"},
			{Key: "updated_at", Value: time.Now().UTC()},
		}},
		{Key: "$unset", Value: bson.D{{Key: "launch_key", Value: ""}}},
	}
	res, err := s.provisions().UpdateMany(ctx, filter, update)
	if err != nil {
		return 0, fmt.Errorf("store: reap stale in-flight provision for tenant %s: %w", tenantID, err)
	}
	return int(res.ModifiedCount), nil
}

// provisionIsStale is the pure predicate the ReapStaleInFlightProvision Mongo
// `updated_at < now-staleAfter` filter mirrors. Keeping it as a standalone,
// directly-testable function pins down the boundary semantics — a row exactly
// at the cutoff is NOT stale (strictly-older only), so a workflow that just
// refreshed updated_at is never reaped — without requiring a live database.
func provisionIsStale(updatedAt, now time.Time, staleAfter time.Duration) bool {
	return updatedAt.Before(now.Add(-staleAfter))
}

// GetProvision returns a provision by ID.
func (s *Store) GetProvision(ctx context.Context, id string) (*Provision, error) {
	var p Provision
	err := s.provisions().FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&p)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get provision %s: %w", id, err)
	}
	return &p, nil
}

// GetProvisionByTenant returns the newest provision record of a tenant: after a
// launch again a tenant has one row per launch, and the page shows the last.
func (s *Store) GetProvisionByTenant(ctx context.Context, tenantID string) (*Provision, error) {
	var p Provision
	err := s.provisions().FindOne(ctx, bson.D{{Key: "tenant_id", Value: tenantID}},
		options.FindOne().SetSort(bson.D{{Key: "created_at", Value: -1}})).Decode(&p)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get provision by tenant %s: %w", tenantID, err)
	}
	return &p, nil
}

// ListProvisionsByTenant returns every provision row of a tenant, newest first.
func (s *Store) ListProvisionsByTenant(ctx context.Context, tenantID string) ([]Provision, error) {
	cursor, err := s.provisions().Find(ctx, bson.D{{Key: "tenant_id", Value: tenantID}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}))
	if err != nil {
		return nil, fmt.Errorf("store: list provisions of tenant %s: %w", tenantID, err)
	}
	var rows []Provision
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, fmt.Errorf("store: decode provisions of tenant %s: %w", tenantID, err)
	}
	return rows, nil
}

// EndProvision writes the end of a provision, and only while it still runs. It
// answers false when the row has already ended: its launch was refused or a
// newer launch took its place, and then this end is nobody's news.
//
// The status is a condition of the call, not a lock: the deployed document
// database reads and filters the row first and then writes the whole row back
// by its id. A second writer in the same moment can therefore put its older
// copy over this end, and both callers are answered true. What must not be
// lost that way stands on a row of its own.
func (s *Store) EndProvision(ctx context.Context, id string, p *Provision) (bool, error) {
	p.UpdatedAt = time.Now().UTC()
	res, err := s.provisions().UpdateOne(ctx, inFlightProvisionFilter(id), bson.D{{Key: "$set", Value: p}})
	if err != nil {
		return false, fmt.Errorf("store: end provision %s: %w", id, err)
	}
	return res.MatchedCount > 0, nil
}

// inFlightProvisionFilter names one provision while it still runs.
func inFlightProvisionFilter(id string) bson.D {
	return bson.D{
		{Key: "_id", Value: id},
		{Key: "status", Value: bson.D{{Key: "$in", Value: inFlightProvisionStatuses}}},
	}
}

// SetProgress writes the progress of a provision that still runs. A row that has
// ended when the call begins stays as it ended; for an end in the same moment
// see EndProvision.
func (s *Store) SetProgress(ctx context.Context, id string, progress int) error {
	update := bson.D{{Key: "$set", Value: bson.D{
		{Key: "progress", Value: progress},
		{Key: "updated_at", Value: time.Now().UTC()},
	}}}
	if _, err := s.provisions().UpdateOne(ctx, inFlightProvisionFilter(id), update); err != nil {
		return fmt.Errorf("store: set progress of provision %s: %w", id, err)
	}
	return nil
}

// UpdateStep updates a single step within a provision record by index, and only
// while the provision still runs: the steps of an ended row stay as they ended
// (for an end in the same moment see EndProvision).
func (s *Store) UpdateStep(ctx context.Context, provisionID string, stepIndex int, step ProvisionStep) error {
	stepKey := fmt.Sprintf("steps.%d", stepIndex)
	update := bson.D{
		{Key: "$set", Value: bson.D{
			{Key: stepKey, Value: step},
			{Key: "updated_at", Value: time.Now().UTC()},
		}},
	}
	res, err := s.provisions().UpdateOne(ctx, inFlightProvisionFilter(provisionID), update)
	if err != nil {
		return fmt.Errorf("store: update step %d for provision %s: %w", stepIndex, provisionID, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store: provision %s not found or already ended", provisionID)
	}
	return nil
}

// ListProvisions returns provisions with pagination, sorted by created_at descending.
func (s *Store) ListProvisions(ctx context.Context, offset, limit int) ([]Provision, error) {
	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(int64(offset)).
		SetLimit(int64(limit))
	cursor, err := s.provisions().Find(ctx, bson.D{}, opts)
	if err != nil {
		return nil, fmt.Errorf("store: list provisions: %w", err)
	}
	var provisions []Provision
	if err := cursor.All(ctx, &provisions); err != nil {
		return nil, fmt.Errorf("store: decode provisions: %w", err)
	}
	if provisions == nil {
		provisions = []Provision{}
	}
	return provisions, nil
}

// ---------------------------------------------------------------------------
// Day-2 jobs — install / uninstall records the Jobs page consumes. Mirrors
// the Provision shape so the UI can render both with the same component.
// ---------------------------------------------------------------------------

// JobStep tracks a single stage of a day-2 Job. Same shape as ProvisionStep.
type JobStep struct {
	Name      string    `bson:"name" json:"name"`
	Status    string    `bson:"status" json:"status"` // pending, running, completed, failed
	Message   string    `bson:"message" json:"message"`
	StartedAt time.Time `bson:"started_at,omitempty" json:"started_at,omitempty"`
	DoneAt    time.Time `bson:"done_at,omitempty" json:"done_at,omitempty"`
}

// Job is a day-2 install or uninstall record. Purged services lists the
// backing-service slugs whose data was dropped (for uninstall jobs only).
// RetainedServices is the inverse — shared with another installed app.
//
// IdempotencyKey is the opaque string the tenant service generates per user
// click. It's indexed UNIQUE so the first writer wins and the second writer
// (whichever transport arrives second — HTTP vs event bus) gets a duplicate
// key error from Mongo. CreateJobIfAbsent translates that into a
// "job already exists" signal so callers can skip. See issue #71.
type Job struct {
	ID               string    `bson:"_id" json:"id"`
	TenantID         string    `bson:"tenant_id" json:"tenant_id"`
	TenantSlug       string    `bson:"tenant_slug" json:"tenant_slug"`
	Kind             string    `bson:"kind" json:"kind"` // "install" | "uninstall"
	AppSlug          string    `bson:"app_slug" json:"app_slug"`
	AppID            string    `bson:"app_id" json:"app_id"`
	AppName          string    `bson:"app_name" json:"app_name"`
	IdempotencyKey   string    `bson:"idempotency_key,omitempty" json:"idempotency_key,omitempty"`
	Status           string    `bson:"status" json:"status"` // pending, running, succeeded, failed
	Steps            []JobStep `bson:"steps" json:"steps"`
	Progress         int       `bson:"progress" json:"progress"`
	PurgedServices   []string  `bson:"purged_services,omitempty" json:"purged_services,omitempty"`
	RetainedServices []string  `bson:"retained_services,omitempty" json:"retained_services,omitempty"`
	// What the wait of the change needs, for the process that takes it over
	// (TakeAbandonedJob). AppRequest is the tenant service's number of the
	// request.
	DeployIDs   []string `bson:"deploy_ids,omitempty" json:"-"`
	DeploySlugs []string `bson:"deploy_slugs,omitempty" json:"-"`
	AppRequest  int64    `bson:"app_request,omitempty" json:"-"`

	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

func (s *Store) jobs() *mongo.Collection { return s.db.Collection("jobs") }

// EnsureJobIndexes creates the unique index on IdempotencyKey that backs the
// dedup guarantee in CreateJobIfAbsent. Safe to call at startup every time —
// index creation is idempotent. Partial index so historical rows (written
// before the fix) without a key don't trip the unique constraint.
func (s *Store) EnsureJobIndexes(ctx context.Context) error {
	model := mongo.IndexModel{
		Keys:    bson.D{{Key: "idempotency_key", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("uniq_idempotency_key").SetSparse(true),
	}
	_, err := s.jobs().Indexes().CreateOne(ctx, model)
	if err != nil {
		return fmt.Errorf("store: ensure job indexes: %w", err)
	}
	return nil
}

// CreateJob inserts a new day-2 Job record.
func (s *Store) CreateJob(ctx context.Context, j *Job) error {
	if j.ID == "" {
		j.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	j.CreatedAt = now
	j.UpdatedAt = now
	if j.Steps == nil {
		j.Steps = []JobStep{}
	}
	_, err := s.jobs().InsertOne(ctx, j)
	if err != nil {
		return fmt.Errorf("store: create job: %w", err)
	}
	return nil
}

// ErrJobExists is returned by CreateJobIfAbsent when a Job with the given
// IdempotencyKey already exists. Callers should treat this as "work is
// already in flight (or complete) — skip this duplicate dispatch". See #71.
var ErrJobExists = fmt.Errorf("store: job already exists")

// CreateJobIfAbsent inserts a Job iff no row with the same IdempotencyKey
// exists. Returns ErrJobExists when a duplicate key is detected (the first
// writer wins). Empty IdempotencyKey is rejected — callers must supply one;
// otherwise the whole dedup guarantee collapses.
//
// Implementation notes: we rely on the unique sparse index created by
// EnsureJobIndexes. Mongo surfaces E11000 for duplicate-key violations; we
// check with mongo.IsDuplicateKeyError to stay driver-version-independent.
func (s *Store) CreateJobIfAbsent(ctx context.Context, j *Job) error {
	if j.IdempotencyKey == "" {
		return fmt.Errorf("store: CreateJobIfAbsent requires IdempotencyKey")
	}
	if j.ID == "" {
		j.ID = uuid.New().String()
	}
	now := time.Now().UTC()
	j.CreatedAt = now
	j.UpdatedAt = now
	if j.Steps == nil {
		j.Steps = []JobStep{}
	}
	_, err := s.jobs().InsertOne(ctx, j)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return ErrJobExists
		}
		return fmt.Errorf("store: create job if absent: %w", err)
	}
	return nil
}

// GetJobByIdempotencyKey returns the existing Job for the given key, or
// (nil, nil) if none exists. Used by the dedup path to surface the already-
// in-flight job to callers after a CreateJobIfAbsent collision.
func (s *Store) GetJobByIdempotencyKey(ctx context.Context, key string) (*Job, error) {
	if key == "" {
		return nil, nil
	}
	var j Job
	err := s.jobs().FindOne(ctx, bson.D{{Key: "idempotency_key", Value: key}}).Decode(&j)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get job by idempotency key: %w", err)
	}
	return &j, nil
}

// GetJob returns a Job by ID.
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	var j Job
	err := s.jobs().FindOne(ctx, bson.D{{Key: "_id", Value: id}}).Decode(&j)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get job %s: %w", id, err)
	}
	return &j, nil
}

// UpdateJob replaces the Job document by ID.
func (s *Store) UpdateJob(ctx context.Context, id string, j *Job) error {
	j.UpdatedAt = time.Now().UTC()
	res, err := s.jobs().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: j}},
	)
	if err != nil {
		return fmt.Errorf("store: update job %s: %w", id, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store: job %s not found", id)
	}
	return nil
}

// UpdateJobStep updates a single step within a Job record by index.
func (s *Store) UpdateJobStep(ctx context.Context, jobID string, stepIndex int, step JobStep) error {
	stepKey := fmt.Sprintf("steps.%d", stepIndex)
	res, err := s.jobs().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: jobID}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: stepKey, Value: step},
			{Key: "updated_at", Value: time.Now().UTC()},
		}}},
	)
	if err != nil {
		return fmt.Errorf("store: update job step %d for %s: %w", stepIndex, jobID, err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("store: job %s not found", jobID)
	}
	return nil
}

// ClaimJob takes an open Job for one attempt: it moves updated_at to now and
// sets its first step running, in one write, only when updated_at is still
// seen, the value the caller read. true: this caller holds the attempt;
// false: another delivery moved the Job first.
func (s *Store) ClaimJob(ctx context.Context, id string, seen time.Time) (bool, error) {
	now := time.Now().UTC()
	res, err := s.jobs().UpdateOne(ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "updated_at", Value: seen}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "updated_at", Value: now},
			{Key: "status", Value: "running"},
			{Key: "steps.0.status", Value: "running"},
			{Key: "steps.0.started_at", Value: now},
		}}},
	)
	if err != nil {
		return false, fmt.Errorf("store: claim job %s: %w", id, err)
	}
	return res.ModifiedCount == 1, nil
}

// TakeAbandonedJob gives one Job whose change is committed and whose wait did
// not move since before to the caller, and moves its updated_at to now, so the
// next caller does not get it. nil: there is none. Callers in the same moment
// can get the same Job: the document database checks the condition and writes
// in two steps. That is harmless only while a caller does nothing but wait and
// announce: a take-over that also carried out the change (step 0) could let two
// workers run one install, and would first need a claim that one write decides
// and a number that catalyst-api checks. A Job without a request number is left
// out: its outcome could undo a later change.
func (s *Store) TakeAbandonedJob(ctx context.Context, before time.Time) (*Job, error) {
	var j Job
	err := s.jobs().FindOneAndUpdate(ctx,
		bson.D{
			{Key: "status", Value: "running"},
			{Key: "steps.0.status", Value: "completed"},
			{Key: "app_request", Value: bson.D{{Key: "$gt", Value: 0}}},
			{Key: "updated_at", Value: bson.D{{Key: "$lt", Value: before}}},
		},
		bson.D{{Key: "$set", Value: bson.D{{Key: "updated_at", Value: time.Now().UTC()}}}},
	).Decode(&j)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: take an abandoned job: %w", err)
	}
	return &j, nil
}

// JobsBesideAppRequest returns the Jobs of the Organization that the request
// has to know of before it changes anything: all later ones, and the earlier
// ones whose first step runs.
func (s *Store) JobsBesideAppRequest(ctx context.Context, tenantID string, request int64) ([]Job, error) {
	cursor, err := s.jobs().Find(ctx, bson.D{
		{Key: "tenant_id", Value: tenantID},
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "app_request", Value: bson.D{{Key: "$gt", Value: request}}}},
			bson.D{
				{Key: "app_request", Value: bson.D{{Key: "$gt", Value: 0}, {Key: "$lt", Value: request}}},
				{Key: "steps.0.status", Value: "running"},
			},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("store: jobs beside an app request: %w", err)
	}
	var jobs []Job
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode jobs beside an app request: %w", err)
	}
	return jobs, nil
}

// ListJobsByTenant returns Jobs for a tenant, newest first. limit defaults to 50.
func (s *Store) ListJobsByTenant(ctx context.Context, tenantID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 50
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetLimit(int64(limit))
	cursor, err := s.jobs().Find(ctx, bson.D{{Key: "tenant_id", Value: tenantID}}, opts)
	if err != nil {
		return nil, fmt.Errorf("store: list jobs by tenant: %w", err)
	}
	var jobs []Job
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode jobs: %w", err)
	}
	if jobs == nil {
		jobs = []Job{}
	}
	return jobs, nil
}
