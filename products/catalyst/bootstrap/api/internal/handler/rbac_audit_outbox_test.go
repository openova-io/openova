package handler

import (
	"context"
	"net/http"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit/audittest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natstest"
)

// Each record of a change of rights that this package publishes outlives a
// stopped message system and a restart of the API.
func TestARecordOfAChangeOfRightsIsNeverLost(t *testing.T) {
	scopes := []rbacAssignScopeBody{{Key: "openova.io/application", Value: "wordpress"}}

	// assign makes the change through the route, with the message system
	// stopped. tierBefore "" means that no grant exists yet.
	assign := func(t *testing.T, tierBefore string, want int) func(*audit.Bus, func()) {
		return func(bus *audit.Bus, stop func()) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			var seed []runtime.Object
			if tierBefore != "" {
				seed = append(seed, rbacUserAccessFromAssign("rbac-alice-12345678", "alice", tierBefore, scopes))
			}
			factory, client := fakeUserAccessDynamicFactory(seed...)
			h.dynamicFactory = factory
			dep := installUserAccessDeployment(t, h, "dep-rbac-audit")
			wireAccessSim(t, h, func() dynamic.Interface { return client })
			h.SetAuditBus(bus)

			stop()
			rec := callUserAccess(t, h, http.MethodPost, "/api/v1/sovereigns/"+dep.ID+"/rbac/assign",
				rbacAssignRequest{User: rbacAssignUserBody{KeycloakSubject: "alice"}, Tier: "admin", Scope: scopes},
				registerRBACAssignRoute)
			if rec.Code != want {
				t.Fatalf("status: got %d want %d; body=%s", rec.Code, want, rec.Body.String())
			}
		}
	}
	for _, c := range []struct {
		name, auditType string
		change          func(t *testing.T) func(*audit.Bus, func())
	}{
		{"grant created", audit.AuditTypeRBACGrantCreated, func(t *testing.T) func(*audit.Bus, func()) {
			return assign(t, "", http.StatusCreated)
		}},
		{"grant updated", audit.AuditTypeRBACGrantUpdated, func(t *testing.T) func(*audit.Bus, func()) {
			return assign(t, "viewer", http.StatusOK)
		}},
		{"tier changed", audit.AuditTypeRBACTierChanged, func(t *testing.T) func(*audit.Bus, func()) {
			return assign(t, "viewer", http.StatusOK)
		}},
		{"emit helper", audit.AuditTypeRBACGrantDeleted, func(*testing.T) func(*audit.Bus, func()) {
			return func(bus *audit.Bus, stop func()) {
				h := NewWithPDM(silentLogger(), &fakePDM{})
				h.SetAuditBus(bus)
				stop()
				h.emitRBACAuditEvent(context.Background(), audit.Event{AuditType: audit.AuditTypeRBACGrantDeleted, SovereignID: "dep"})
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			audittest.OutlivesStopAndRestart(t, startNATS(t), c.change(t), func(ev audit.Event) bool { return ev.AuditType == c.auditType })
		})
	}
}

// startNATS starts the message system with the stream of the audit records.
func startNATS(t *testing.T) *natstest.Server {
	t.Helper()
	srv := natstest.StartServer(t)
	if _, err := srv.JetStream(t).CreateStream(context.Background(), natstest.CatalystOrg); err != nil {
		t.Fatal(err)
	}
	return srv
}
