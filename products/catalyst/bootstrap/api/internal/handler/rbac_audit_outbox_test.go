package handler

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit/audittest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/natstest"
)

// rightsChange is one change of rights through its route.
type rightsChange struct {
	name       string
	seed       runtime.Object // the grant that exists before; nil for a create
	method     string
	path       string // below /api/v1, %s is the deployment
	body       any
	want       int
	auditTypes []string
}

func rightsChanges() []rightsChange {
	scopes := []rbacAssignScopeBody{{Key: "openova.io/application", Value: "wordpress"}}
	assign := rbacAssignRequest{User: rbacAssignUserBody{KeycloakSubject: "alice"}, Tier: "admin", Scope: scopes}
	seed := newUserAccessUnstructured("alice-access", "omantel", "alice", "wordpress", "viewer", "apps")
	grant := userAccessRequest{Name: "alice-access", Spec: userAccessSpecBody{
		User: userAccessUserBody{KeycloakSubject: "alice"}, SovereignRef: "omantel",
		Applications: []userAccessAppGrantBody{{App: "wordpress", Role: "admin", Namespaces: []string{"apps"}}},
	}}
	const users = "/deployments/%s/admin/user-access"
	return []rightsChange{
		{"assign creates", nil, http.MethodPost, "/sovereigns/%s/rbac/assign", assign, http.StatusCreated,
			[]string{audit.AuditTypeRBACGrantCreated}},
		{"assign changes the tier", rbacUserAccessFromAssign("rbac-alice-12345678", "alice", "viewer", scopes),
			http.MethodPost, "/sovereigns/%s/rbac/assign", assign, http.StatusOK,
			[]string{audit.AuditTypeRBACGrantUpdated, audit.AuditTypeRBACTierChanged}},
		{"user access creates", nil, http.MethodPost, users, grant, http.StatusCreated,
			[]string{audit.AuditTypeRBACGrantCreated}},
		{"user access changes", seed, http.MethodPut, users + "/alice-access", grant, http.StatusOK,
			[]string{audit.AuditTypeRBACGrantUpdated}},
		{"user access deletes", seed, http.MethodDelete, users + "/alice-access", nil, http.StatusNoContent,
			[]string{audit.AuditTypeRBACGrantDeleted}},
	}
}

// rightsRig is the API with the cluster and the Git server of one change;
// send makes the change and returns the status.
func rightsRig(t *testing.T, c rightsChange, bus *audit.Bus) (sim *accessSim, send func() int) {
	t.Helper()
	h := NewWithPDM(silentLogger(), &fakePDM{})
	var seed []runtime.Object
	if c.seed != nil {
		seed = append(seed, c.seed.DeepCopyObject())
	}
	factory, client := fakeUserAccessDynamicFactory(seed...)
	h.dynamicFactory = factory
	dep := installUserAccessDeployment(t, h, "dep-rbac-audit")
	sim = wireAccessSim(t, h, func() dynamic.Interface { return client })
	h.SetAuditBus(bus)
	return sim, func() int {
		return callUserAccess(t, h, c.method, "/api/v1"+fmt.Sprintf(c.path, dep.ID), c.body, func(r chi.Router, h *Handler) {
			registerUserAccessRoutes(r, h)
			registerRBACAssignRoute(r, h)
		}).Code
	}
}

// Each record of a change of rights that this package publishes outlives a
// stopped message system and a restart of the API.
func TestARecordOfAChangeOfRightsIsNeverLost(t *testing.T) {
	for _, c := range rightsChanges() {
		for _, auditType := range c.auditTypes {
			t.Run(c.name+" "+auditType, func(t *testing.T) {
				audittest.OutlivesStopAndRestart(t, startNATS(t), func(bus *audit.Bus, stop func()) {
					_, send := rightsRig(t, c, bus)
					stop()
					if got := send(); got != c.want {
						t.Fatalf("status %d, want %d", got, c.want)
					}
				}, func(ev audit.Event) bool { return ev.AuditType == auditType })
			})
		}
	}
}

// The record of a change of rights exists before the route waits for the
// cluster: a process that ends during that wait has stored it. The change
// that the cluster has not applied (202) keeps its one record.
func TestARecordOfAChangeOfRightsIsMadeBeforeTheWaitForTheCluster(t *testing.T) {
	for _, c := range rightsChanges() {
		t.Run(c.name, func(t *testing.T) {
			bus := audit.NewBus(audit.BusConfig{OutboxDir: t.TempDir()})
			sim, send := rightsRig(t, c, bus)
			if _, err := sim.deps(context.Background()); err != nil { // adopts the seeded grant
				t.Fatal(err)
			}
			sim.off = true
			atWait := -1
			sim.watched = func() {
				if atWait < 0 {
					atWait = len(bus.List("", nil, 100))
				}
			}
			if got := send(); got != http.StatusAccepted {
				t.Fatalf("status %d, want 202", got)
			}
			if atWait != len(c.auditTypes) {
				t.Errorf("%d records when the wait began, want %d", atWait, len(c.auditTypes))
			}
			got := map[string]int{}
			for _, ev := range bus.List("", nil, 100) {
				got[ev.AuditType]++
				if ev.TargetUser != "alice" || ev.UserAccessRef == "" || ev.TargetApplication != "wordpress" || ev.Tier == "" || ev.SovereignID != "dep-rbac-audit" {
					t.Errorf("record %+v", ev)
				}
			}
			want := map[string]int{}
			for _, a := range c.auditTypes {
				want[a] = 1
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("records %v, want %v", got, want)
			}
		})
	}
}

// A refused change and a change that changes nothing make no record.
func TestARefusedChangeOfRightsAndANoOpMakeNoRecord(t *testing.T) {
	c := rightsChanges()[2] // user access creates
	bus := audit.NewBus(audit.BusConfig{OutboxDir: t.TempDir()})
	_, send := rightsRig(t, c, bus)
	if got := send(); got != http.StatusCreated {
		t.Fatalf("create: %d", got)
	}
	if got := send(); got != http.StatusConflict {
		t.Fatalf("create of a name that exists: %d, want 409", got)
	}
	if got := len(bus.List("", nil, 100)); got != 1 {
		t.Errorf("%d records after a create and its refused repeat, want 1", got)
	}

	c = rightsChanges()[0] // assign creates
	bus = audit.NewBus(audit.BusConfig{OutboxDir: t.TempDir()})
	_, send = rightsRig(t, c, bus)
	if first, second := send(), send(); first != http.StatusCreated || second != http.StatusOK {
		t.Fatalf("assign twice: %d, %d; want 201, 200", first, second)
	}
	if got := len(bus.List("", nil, 100)); got != 1 {
		t.Errorf("%d records after an assign and its no-op repeat, want 1", got)
	}
}

// startNATS starts the message system with the stream of the audit records.
func startNATS(t *testing.T) *natstest.Server {
	t.Helper()
	srv := natstest.Start(t, t.TempDir())
	if _, err := srv.JetStream(t).CreateStream(context.Background(), natstest.CatalystOrg); err != nil {
		t.Fatal(err)
	}
	return srv
}
