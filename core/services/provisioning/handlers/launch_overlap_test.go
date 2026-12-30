package handlers

// launch_overlap_test.go: what holds when two writers of one row meet in the
// same moment, and when the database fails between the row and its workflow.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// staleWriter writes a step as the deployed database does: it reads the row,
// and later writes its whole copy back, over whatever came between.
type staleWriter struct {
	*memProvisions
	between func()
}

func (s *staleWriter) UpdateStep(ctx context.Context, id string, _ int, _ store.ProvisionStep) error {
	old, err := s.GetProvision(ctx, id)
	if err != nil {
		return err
	}
	s.between()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		if s.rows[i].ID == id {
			s.rows[i] = *old
		}
	}
	return nil
}

// overwritten delivers p while the workflow of the first launch writes a step,
// and returns the id of the row that runs again because of it.
func overwritten(t *testing.T, h *Handler, p tenantCreatedPayload) string {
	t.Helper()
	id := running(t, h, "")
	st := &staleWriter{memProvisions: h.Provisions.(*memProvisions), between: func() { deliver(t, h, p) }}
	if err := st.UpdateStep(context.Background(), id, 0, store.ProvisionStep{}); err != nil {
		t.Fatal(err)
	}
	if row, _ := h.Provisions.GetProvision(context.Background(), id); !inFlight(row) {
		t.Fatalf("the row is %q: the overlap did not happen", row.Status)
	}
	return id
}

func endings() map[string]func(h *Handler, id string) {
	return map[string]func(h *Handler, id string){
		"failed": func(h *Handler, id string) {
			h.failProvision(context.Background(), id, orderPayload.ID, 0, "timed out")
		},
		"completed": func(h *Handler, id string) {
			h.completeProvision(context.Background(), id, orderPayload.ID, "acme")
		},
	}
}

// assertSilent fails when the workflow of the row id published an end.
func assertSilent(t *testing.T, pub *recordingPublisher, id string) {
	t.Helper()
	for _, e := range pub.events() {
		if (e.Type == "provision.failed" || e.Type == "provision.completed") && eventField(t, e, "provision_id") == id {
			t.Errorf("the overruled workflow published %s %s", e.Type, e.Data)
		}
	}
}

func TestOverlap_AStepOverTheRefusalBringsNoSecondWord(t *testing.T) {
	for name, end := range endings() {
		t.Run(name, func(t *testing.T) {
			h, _, pub := apiHarness(t, http.StatusBadRequest, `{"error":"no-quota"}`)
			id := overwritten(t, h, orderPayload)
			end(h, id)
			if n := countType(pub, "provision.org_create_failed"); n != 1 {
				t.Errorf("%d refusals published, want 1", n)
			}
			assertSilent(t, pub, id)
		})
	}
}

func TestOverlap_AStepOverTheReplacementBringsNoSecondWord(t *testing.T) {
	for name, end := range endings() {
		t.Run(name, func(t *testing.T) {
			h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
			id := overwritten(t, h, launchedAgain(run1))
			end(h, id)
			assertSilent(t, pub, id)
		})
	}
}

// A refusal that is delivered again keeps one row of its own.
func TestRefusedLaunch_IsRecordedOnce(t *testing.T) {
	h, _, _ := apiHarness(t, http.StatusBadRequest, `{"error":"no-quota"}`)
	deliver(t, h, orderPayload)
	deliver(t, h, orderPayload)
	rows, err := h.Provisions.ListProvisionsByTenant(context.Background(), orderPayload.ID)
	if err != nil || len(rows) != 1 {
		t.Errorf("%d rows, error %v; want 1 row", len(rows), err)
	}
}

// failsAfterInsert answers an error to the first look at the rows that follows
// the insert of a running row.
type failsAfterInsert struct {
	*memProvisions
	armed, failed bool
}

func (s *failsAfterInsert) CreateProvisionIfAbsent(ctx context.Context, p *store.Provision) error {
	err := s.memProvisions.CreateProvisionIfAbsent(ctx, p)
	s.armed = err == nil && !s.failed
	return err
}

func (s *failsAfterInsert) ListProvisionsByTenant(ctx context.Context, tenantID string) ([]store.Provision, error) {
	if s.armed {
		s.armed, s.failed = false, true
		return nil, errors.New("the database does not answer")
	}
	return s.memProvisions.ListProvisionsByTenant(ctx, tenantID)
}

// The database fails between the row and its workflow: the event comes again,
// and that delivery starts the workflow. A third one starts none.
func TestUnstartedLaunch_TheNextDeliveryStartsItsWorkflow(t *testing.T) {
	ctx := context.Background()
	for name, send := range map[string]func(*testing.T, *Handler) error{
		"launch again": func(t *testing.T, h *Handler) error {
			return h.handleTenantCreated(ctx, tenantCreatedEvent(t, launchedAgain(run1)))
		},
		"first launch": func(_ *testing.T, h *Handler) error {
			_, err := h.startProvisioning(ctx, orderPayload.ID, orderPayload.OrderID, "m", nil, "acme", "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, pub := apiHarness(t, http.StatusCreated, `{}`)
			h.Provisions = &failsAfterInsert{memProvisions: newMemProvisions()}
			if err := send(t, h); err == nil {
				t.Fatal("the event was acknowledged although no workflow started")
			}
			if n := countType(pub, "provision.started"); n != 0 {
				t.Fatalf("%d workflows started before the look, want 0", n)
			}
			for range 2 {
				if err := send(t, h); err != nil {
					t.Fatal(err)
				}
				if n := countType(pub, "provision.started"); n != 1 {
					t.Fatalf("%d workflows started, want 1", n)
				}
			}
		})
	}
}
