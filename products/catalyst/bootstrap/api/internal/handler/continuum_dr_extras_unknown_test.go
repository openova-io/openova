// continuum_dr_extras_unknown_test.go — CTL-617: each case takes the source of
// a disaster-recovery answer away and expects "not known" or the error, never a
// fixed name, a default figure or a fresh time stamp.
package handler

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
)

func getDR(t *testing.T, h *Handler, path string) (int, string) {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/continuum/{name}/settings", h.HandleContinuumSettingsGet)
	r.Get("/api/v1/sovereigns/{id}/continuum/{name}/switchover/history", h.HandleContinuumSwitchoverHistory)
	r.Get("/api/v1/sovereigns/{id}/continuum/{name}/replication-status", h.HandleContinuumReplicationStatus)
	r.Get("/api/v1/sovereigns/{id}/dr/quorum/status", h.HandleDRQuorumStatus)
	r.Get("/api/v1/sovereigns/{id}/dr/replication-status", h.HandleDRReplicationStatus)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/"+path, nil))
	return rec.Code, rec.Body.String()
}

func wantAbsent(t *testing.T, body string, tokens ...string) {
	t.Helper()
	for _, tok := range tokens {
		if strings.Contains(body, tok) {
			t.Errorf("answer carries %s although nothing provides it: %s", tok, body)
		}
	}
}

func TestContinuumSettings_WithoutTheObjectThereAreNoFigures(t *testing.T) {
	invented := []string{"rpoSeconds", "rtoSeconds", "updatedAt", "hotStandbyRegions", "namespace"}
	t.Run("cluster client unavailable", func(t *testing.T) {
		h := NewWithPDM(silentLogger(), &fakePDM{})
		h.dynamicFactory = errDynamicFactory()
		dep := installUserAccessDeployment(t, h, "dep-settings-client")
		code, body := getDR(t, h, dep.ID+"/continuum/dr-app/settings")
		if code != http.StatusServiceUnavailable {
			t.Errorf("status: got %d want 503", code)
		}
		wantAbsent(t, body, invented...)
	})
	t.Run("no such continuum", func(t *testing.T) {
		h := NewWithPDM(silentLogger(), &fakePDM{})
		h.dynamicFactory, _ = fakeContinuumDynamicFactory()
		dep := installUserAccessDeployment(t, h, "dep-settings-missing")
		code, body := getDR(t, h, dep.ID+"/continuum/dr-app/settings")
		if code != http.StatusNotFound {
			t.Errorf("status: got %d want 404", code)
		}
		wantAbsent(t, body, invented...)
	})
	t.Run("a read does not know the time of the last change", func(t *testing.T) {
		h := NewWithPDM(silentLogger(), &fakePDM{})
		h.dynamicFactory, _ = fakeContinuumDynamicFactory(newContinuumUnstructured("dr-app", "ns-a", "app", "region-a", []string{"region-b"}))
		dep := installUserAccessDeployment(t, h, "dep-settings-live")
		code, body := getDR(t, h, dep.ID+"/continuum/dr-app/settings")
		if code != http.StatusOK || !strings.Contains(body, `"namespace":"ns-a"`) {
			t.Errorf("got %d %s, want the settings of the object", code, body)
		}
		wantAbsent(t, body, "updatedAt")
	})
}

func TestContinuumDR_ARefusedReadIsAnError(t *testing.T) {
	for resource, path := range map[string]string{
		"pdms":       "/dr/quorum/status",
		"continuums": "/dr/replication-status",
	} {
		t.Run(resource, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			factory, client := fakeContinuumDynamicFactory()
			client.PrependReactor("list", resource, func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("refused"))
			})
			h.dynamicFactory = factory
			dep := installUserAccessDeployment(t, h, "dep-refused-"+resource)
			code, body := getDR(t, h, dep.ID+path)
			if code != http.StatusInternalServerError || !strings.Contains(body, resource[:4]) {
				t.Errorf("got %d %s, want 500 naming the refused read", code, body)
			}
		})
	}
}

func TestContinuumDR_PendingCarriesNoTimeAndNoObservedRegion(t *testing.T) {
	t.Setenv("SOVEREIGN_PRIMARY_REGION", "region-a")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.dynamicFactory = errDynamicFactory()
	dep := installUserAccessDeployment(t, h, "dep-dr-pending")
	for _, path := range []string{"/dr/quorum/status", "/dr/replication-status", "/continuum/dr-app/replication-status"} {
		code, body := getDR(t, h, dep.ID+path)
		if code != http.StatusOK || !strings.Contains(body, `"source":"pending"`) {
			t.Errorf("%s: got %d %s, want a pending answer", path, code, body)
		}
		wantAbsent(t, body, "observedAt", `"currentPrimary":"region-a"`, "_continuum-quorum")
	}
}

func TestContinuumReplication_ConfiguredPrimaryIsNotTheObservedOne(t *testing.T) {
	cr := newContinuumUnstructured("dr-app", "ns-a", "app", "region-a", []string{"region-b"})
	delete(cr.Object, "status")
	out := enrichReplicationStatus(cr)
	if out.PrimaryRegion != "region-a" || out.CurrentPrimary != "" {
		t.Errorf("primaryRegion=%q currentPrimary=%q, want the configured region and nothing observed", out.PrimaryRegion, out.CurrentPrimary)
	}
}

func TestSwitchoverHistory_OnlyWhatTheEventSays(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	bus := audit.NewBus(audit.BusConfig{})
	h.SetAuditBus(bus)
	dep := installUserAccessDeployment(t, h, "dep-history")
	h.auditBus.Publish(t.Context(), audit.Event{
		AuditType: "continuum-switchover-started", Timestamp: time.Unix(1, 0),
		SovereignID: dep.ID, Detail: "another object",
	})
	code, body := getDR(t, h, dep.ID+"/continuum/dr-app/switchover/history")
	if code != http.StatusOK || !strings.Contains(body, `"total":1`) {
		t.Fatalf("got %d %s, want the one event", code, body)
	}
	wantAbsent(t, body, `"completed"`, `"durationSeconds":`, `"rpoObservedSeconds":`, `"rtoObservedSeconds":`,
		`"fromRegion":`, `"toRegion":`, `"dr-app"`)
}
