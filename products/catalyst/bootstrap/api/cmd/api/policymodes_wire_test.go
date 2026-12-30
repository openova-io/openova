package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
)

// host is the handler with a stub posture target, recording the view R6 is
// given.
type host struct {
	*handler.Handler
	target func(*http.Request) (compliance.Target, bool)
	view   func(*http.Request, []string) map[string]compliance.ModeView
}

func (h *host) CompliancePosture() compliance.Deps { return compliance.Deps{Target: h.target} }

func (h *host) SetPolicyModes(f func(*http.Request, []string) map[string]compliance.ModeView) {
	h.view = f
}

// Route R7 is gated by the approver rule of the compliance plane
// (decisions.Approver), reads the target of the posture routes and gives R6
// its view; without the commit library a switch answers 503 (CMP-072). The
// target and the view are judged by what they answer for a stub posture
// target: its cluster, and the mode its engine carries in R6's row.
func TestPolicyModesWiring(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &host{Handler: handler.NewWithJobsStore(log, nil), target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: compliance.NewReadModel(nil, nil), ModesIn: func(string) map[string]string {
			return map[string]string{"topology-spread": compliance.ModeEnforce}
		}}, true
	}}
	m := newPolicyModes(log, h, func(string) string { return "" })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance/policies", nil)
	var target compliance.Target
	held := false
	if m.Target != nil {
		target, held = m.Target(req)
	}
	var rows []compliance.ModeRegion
	if h.view != nil {
		rows = h.view(req, []string{"topology-spread"})["topology-spread"].Regions
	}
	switch {
	case m.May == nil || !held || target.Cluster != "c1" || m.Git != nil:
		t.Fatalf("modes: May %v, Target answers %q (%v), Git %v; want the approver rule, the posture target (c1), no commit library", m.May != nil, target.Cluster, held, m.Git)
	case len(rows) != 1 || rows[0].Region != "c1" || rows[0].Mode == nil || *rows[0].Mode != compliance.ModeEnforce:
		t.Fatalf("R6's view gives the rows %+v; want the one row of region c1 whose engine carries %s", rows, compliance.ModeEnforce)
	case m.May(&auth.Claims{Email: "v@x", Tier: "viewer"}) || m.May(&auth.Claims{Email: "o@x", Tier: auth.OrgScopedTier}):
		t.Error("a viewer or an Organization-scoped session may switch")
	case !m.May(&auth.Claims{Email: "a@x", Tier: "admin"}) || !m.May(&auth.Claims{Email: "o@x", Tier: "owner"}):
		t.Error("a sovereign-admin of tier admin or owner may not switch")
	}
}
