package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
)

type saidReport store.RehearsalReport

func (r saidReport) Report() store.RehearsalReport { return store.RehearsalReport(r) }

// Only a sovereign-admin reads the report of the rehearsal, and the route reads
// it through the service's own routes.
func TestOnlyASovereignAdminReadsTheRehearsal(t *testing.T) {
	said := saidReport{Result: store.RehearsalWouldFail, StoreInUse: store.StoreDocuments, Findings: []store.MoveFinding{}}
	for name, c := range map[string]struct {
		role string
		h    *Handler
		want int
	}{
		"a sovereign-admin":    {"superadmin", &Handler{Rehearsal: said}, http.StatusOK},
		"a member":             {"member", &Handler{Rehearsal: said}, http.StatusForbidden},
		"no role":              {"", &Handler{Rehearsal: said}, http.StatusForbidden},
		"none is made":         {"superadmin", &Handler{}, http.StatusServiceUnavailable},
		"a member, none there": {"member", &Handler{}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/tenant/admin/move-rehearsal", nil)
			req = req.WithContext(middleware.WithClaims(t.Context(), map[string]any{"sub": "u-1", "role": c.role}))
			rec := httptest.NewRecorder()
			c.h.Routes().ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("answered %d %s, want %d", rec.Code, rec.Body, c.want)
			}
			if c.want != http.StatusOK {
				return
			}
			var got store.RehearsalReport
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Result != said.Result {
				t.Errorf("the report is %s (%v)", rec.Body, err)
			}
		})
	}
}
