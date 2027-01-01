package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// memProvisions keeps the provision records in memory with the store's rules:
// one running row per tenant, one row per launch key, and a row ends once.
type memProvisions struct {
	mu   sync.Mutex
	rows []store.Provision
}

func newMemProvisions() *memProvisions { return &memProvisions{} }

func (m *memProvisions) add(p *store.Provision) {
	p.ID = fmt.Sprintf("p-%d", len(m.rows)+1)
	row := *p // the store keeps its own row: the caller's record does not change with it
	row.Steps = append([]store.ProvisionStep(nil), p.Steps...)
	m.rows = append(m.rows, row)
}

// find returns the running row that matches, with the lock held.
func (m *memProvisions) find(match func(*store.Provision) bool) *store.Provision {
	for i := range m.rows {
		if inFlight(&m.rows[i]) && match(&m.rows[i]) {
			return &m.rows[i]
		}
	}
	return nil
}

func (m *memProvisions) CreateProvision(_ context.Context, p *store.Provision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(p)
	return nil
}

func (m *memProvisions) CreateProvisionIfAbsent(_ context.Context, p *store.Provision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.find(func(r *store.Provision) bool { return r.TenantID == p.TenantID }) != nil {
		return store.ErrProvisionExists
	}
	p.LaunchKey = store.LaunchKeyOf(p)
	for i := range m.rows {
		if p.LaunchKey != "" && m.rows[i].LaunchKey == p.LaunchKey {
			return store.ErrProvisionExists
		}
	}
	m.add(p)
	return nil
}

func (m *memProvisions) GetInFlightProvisionByTenant(_ context.Context, tenantID string) (*store.Provision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.find(func(r *store.Provision) bool { return r.TenantID == tenantID }); r != nil {
		p := *r
		return &p, nil
	}
	return nil, nil
}

func (m *memProvisions) ReapStaleInFlightProvision(context.Context, string, time.Duration) (int, error) {
	return 0, nil
}

func (m *memProvisions) GetProvision(_ context.Context, id string) (*store.Provision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.rows {
		if p.ID == id {
			p.Steps = append([]store.ProvisionStep(nil), p.Steps...)
			return &p, nil
		}
	}
	return nil, nil
}

// GetProvisionByTenant is the newest row of a tenant, as the store's.
func (m *memProvisions) GetProvisionByTenant(_ context.Context, tenantID string) (*store.Provision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var newest *store.Provision
	for _, p := range m.rows {
		if p.TenantID == tenantID && (newest == nil || p.CreatedAt.After(newest.CreatedAt)) {
			row := p
			row.Steps = append([]store.ProvisionStep(nil), p.Steps...)
			newest = &row
		}
	}
	return newest, nil
}

func (m *memProvisions) ListProvisionsByTenant(_ context.Context, tenantID string) ([]store.Provision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Provision
	for _, p := range m.rows {
		if p.TenantID == tenantID {
			p.Steps = append([]store.ProvisionStep(nil), p.Steps...)
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *memProvisions) EndProvision(_ context.Context, id string, p *store.Provision) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.find(func(r *store.Provision) bool { return r.ID == id })
	if r == nil {
		return false, nil
	}
	r.Status, r.Refused, r.Progress, r.EndedBy = p.Status, p.Refused, p.Progress, p.EndedBy
	r.Steps = append([]store.ProvisionStep(nil), p.Steps...)
	return true, nil
}

func (m *memProvisions) SetProgress(_ context.Context, id string, progress int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.find(func(r *store.Provision) bool { return r.ID == id }); r != nil {
		r.Progress = progress
	}
	return nil
}

func (m *memProvisions) UpdateStep(_ context.Context, id string, i int, step store.ProvisionStep) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.find(func(r *store.Provision) bool { return r.ID == id }); r != nil && i < len(r.Steps) {
		r.Steps[i] = step
	}
	return nil
}

// running puts the row of a workflow that still runs into the store. No
// goroutine belongs to it, so a test ends it when it wants to.
func running(t *testing.T, h *Handler, run string) string {
	t.Helper()
	p := &store.Provision{TenantID: orderPayload.ID, OrderID: orderPayload.OrderID, Status: "provisioning",
		Steps: buildProvisionSteps(nil, nil, nil), LaunchRun: run}
	if err := h.Provisions.CreateProvision(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func countType(pub *recordingPublisher, eventType string) int {
	n := 0
	for _, e := range pub.events() {
		if e.Type == eventType {
			n++
		}
	}
	return n
}

func eventField(t *testing.T, e *events.Event, key string) string {
	t.Helper()
	if e == nil {
		t.Fatal("the event was not published")
	}
	data := map[string]string{}
	if err := json.Unmarshal(e.Data, &data); err != nil {
		t.Fatal(err)
	}
	return data[key]
}

func launchedAgain(run string) tenantCreatedPayload {
	p := orderPayload
	p.LaunchRun = run
	return p
}

func deliver(t *testing.T, h *Handler, p tenantCreatedPayload) {
	t.Helper()
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, p)); err != nil {
		t.Fatal(err)
	}
}

const run1, run2 = "1766700000001", "1766700000002"

// A refused launch has one reason. The workflow that watches it times out
// minutes later and must not tell the owner a second, wrong one.
func TestRefusedLaunch_ItsWorkflowEndsWithoutAWord(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusBadRequest, `{"error":"no-quota"}`)
	id := running(t, h, "")

	deliver(t, h, orderPayload)
	h.failProvision(context.Background(), id, orderPayload.ID, 0, "timed out")
	h.completeProvision(context.Background(), id, orderPayload.ID, "acme")

	if n := countType(pub, "provision.org_create_failed"); n != 1 {
		t.Errorf("%d refusals published, want 1", n)
	}
	if n := countType(pub, "provision.failed") + countType(pub, "provision.completed"); n != 0 {
		t.Errorf("the refused launch was judged %d more times", n)
	}
	if p, _ := h.Provisions.GetProvision(context.Background(), id); p.Status != "failed" || !p.Refused {
		t.Errorf("the row is %q, refused %v", p.Status, p.Refused)
	}
}

// The two events of one settlement have no order between them: an order.placed
// that arrives after the refusal starts nothing.
func TestRefusedLaunch_ALateOrderStartsNothing(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusBadRequest, `{"error":"no-quota"}`)
	deliver(t, h, orderPayload)
	p, err := h.startProvisioning(context.Background(), orderPayload.ID, orderPayload.OrderID, "m", nil, "acme", "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Refused || countType(pub, "provision.started") != 0 {
		t.Errorf("a workflow started for a refused launch (row %+v)", p)
	}
}

// A workflow that nobody refused still tells its failure, once.
func TestFailProvision_IsToldOnce(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	id := running(t, h, run1)
	for range 2 {
		h.failProvision(context.Background(), id, orderPayload.ID, 0, "timed out")
	}
	if n := countType(pub, "provision.failed"); n != 1 {
		t.Fatalf("%d failures published, want 1", n)
	}
	if got := eventField(t, pub.byType("provision.failed"), "launch_run"); got != run1 {
		t.Errorf("launch_run = %q, want %q", got, run1)
	}
}

// A launch again has no order.placed, so tenant.created starts its workflow,
// once for all deliveries, and the end carries the mark of the launch.
func TestLaunchedAgain_StartsItsWorkflowOnce(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	deliver(t, h, launchedAgain(run1))
	deliver(t, h, launchedAgain(run1))
	if n := countType(pub, "provision.started"); n != 1 {
		t.Fatalf("%d workflows started, want 1", n)
	}
}

// A delivery repeated after the workflow ended starts no second one.
func TestLaunchedAgain_ALateRepeatStartsNothing(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	h.completeProvision(context.Background(), running(t, h, run1), orderPayload.ID, "acme")
	deliver(t, h, launchedAgain(run1))
	if n := countType(pub, "provision.started"); n != 0 {
		t.Errorf("%d workflows started, want 0", n)
	}
}

func TestLaunchedAgain_EndsReadyWithItsMark(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	h.completeProvision(context.Background(), running(t, h, run1), orderPayload.ID, "acme")
	if got := eventField(t, pub.byType("provision.completed"), "launch_run"); got != run1 {
		t.Errorf("launch_run = %q, want %q", got, run1)
	}
}

// The first launch gets its workflow from order.placed alone.
func TestFirstLaunch_TenantCreatedStartsNoWorkflow(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	deliver(t, h, orderPayload)
	if n := countType(pub, "provision.started"); n != 0 {
		t.Errorf("%d workflows started, want 0", n)
	}
}

// Launch again pressed while the old workflow still runs: the new launch gets
// its own workflow and the old one no longer says anything.
func TestLaunchedAgain_TheOldWorkflowDoesNotJudgeIt(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
	old := running(t, h, "")
	deliver(t, h, launchedAgain(run1))
	if n := countType(pub, "provision.started"); n != 1 {
		t.Fatalf("%d workflows started, want 1", n)
	}
	h.failProvision(context.Background(), old, orderPayload.ID, 0, "timed out")
	h.completeProvision(context.Background(), old, orderPayload.ID, "acme")
	for _, e := range pub.events() {
		if (e.Type == "provision.failed" || e.Type == "provision.completed") && eventField(t, e, "provision_id") == old {
			t.Errorf("the old workflow judged the new launch: %s %s", e.Type, e.Data)
		}
	}
}

// An event of an earlier launch that is delivered late does nothing, whether
// it asks for the Organization or for the workflow.
func TestLaunchedAgain_EarlierEventsAreStale(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusCreated, `{}`)
	current := running(t, h, run2)
	deliver(t, h, orderPayload)
	deliver(t, h, launchedAgain(run1))
	if _, err := h.startProvisioning(context.Background(), orderPayload.ID, orderPayload.OrderID, "m", nil, "acme", ""); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls()) + len(pub.events()); n != 0 {
		t.Errorf("a stale event caused %d calls and events", n)
	}
	if p, _ := h.Provisions.GetProvision(context.Background(), current); !inFlight(p) {
		t.Errorf("a stale event ended the current launch")
	}
}

// A refused launch again is refused under its own mark, and a third one starts.
func TestLaunchedAgain_RefusedAndLaunchedOnceMore(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusBadRequest, `{"error":"no-quota"}`)
	deliver(t, h, launchedAgain(run1))
	if got := eventField(t, pub.byType("provision.org_create_failed"), "launch_run"); got != run1 {
		t.Errorf("launch_run = %q, want %q", got, run1)
	}
	api.mu.Lock()
	api.status = http.StatusCreated
	api.mu.Unlock()
	deliver(t, h, launchedAgain(run2))
	if n := countType(pub, "provision.started"); n != 1 {
		t.Errorf("%d workflows started, want 1", n)
	}
}
