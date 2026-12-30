package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
)

func TestTenantDNSParent(t *testing.T) {
	cases := []struct {
		name       string
		org        orgapi.Organization
		wantParent string
	}{
		{"customer pool", orgapi.Organization{Spec: orgapi.OrganizationSpec{Kind: "customer", SovereignRef: "hw307.omani.works", TenantPublic: orgapi.OrganizationTenantPublic{ParentDomain: "omani.rest"}}}, "omani.rest"},
		{"internal, no pool", orgapi.Organization{Spec: orgapi.OrganizationSpec{Kind: "internal", SovereignRef: "hw307.omani.works"}}, "hw307.omani.works"},
		{"customer, no pool", orgapi.Organization{Spec: orgapi.OrganizationSpec{Kind: "customer", SovereignRef: "hw307.omani.works"}}, ""},
		{"internal, bad sovereign", orgapi.Organization{Spec: orgapi.OrganizationSpec{Kind: "internal", SovereignRef: "localhost"}}, ""},
	}
	for _, c := range cases {
		p, _ := orgdns.Parent(tenantDNSOrg(&c.org))
		if p != c.wantParent {
			t.Errorf("%s: parent=%q want %q", c.name, p, c.wantParent)
		}
	}
}

// zoneServer is a PowerDNS stub that holds the zones in held and records every
// request: a GET of a zone answers 200 with the record sets of its last PATCH
// when held and 404 otherwise (the answer of PowerDNS, measured 2026-11-15 on
// 5.0.3), a PATCH answers 204. The controller looks for no zone: it
// reads the one it writes to or deletes from.
type zoneServer struct {
	held map[string]bool

	mu       sync.Mutex
	gets     []string
	patches  []string
	patchSet map[string][]string // zone -> rrset names of the PATCH
	last     map[string]string   // zone -> body of its last PATCH
}

func (s *zoneServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	s.patchSet, s.last = map[string][]string{}, map[string]string{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zone := strings.TrimPrefix(r.URL.Path, "/api/v1/servers/localhost/zones/")
		s.mu.Lock()
		defer s.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			s.gets = append(s.gets, zone)
			if s.held[zone] {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, cmp.Or(s.last[zone], `{"name":"`+zone+`","rrsets":[]}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Not Found"))
		case http.MethodPatch:
			s.patches = append(s.patches, zone)
			raw, _ := io.ReadAll(r.Body)
			s.last[zone] = string(raw)
			var body struct {
				RRSets []struct {
					Name string `json:"name"`
				} `json:"rrsets"`
			}
			_ = json.Unmarshal(raw, &body)
			for _, rs := range body.RRSets {
				s.patchSet[zone] = append(s.patchSet[zone], rs.Name)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
}

func internalOrg() *orgapi.Organization {
	o := &orgapi.Organization{}
	o.Name = "hw307-omani-works"
	o.Spec.Slug = "hw307-omani-works"
	o.Spec.Kind = "internal"
	o.Spec.SovereignRef = "hw307.omani.works"
	return o
}

// A Sovereign has a zone of its own, which its own PowerDNS serves. The
// Organization's records must go into it: written into the parent, below the
// delegation, they are never served (live hw307 2026-11-15, J1.6). The zone is
// known, so no other is asked for, even where the parent zone is held as well.
func TestReconcileTenantDNS_InternalOrgWritesIntoTheSovereignZone(t *testing.T) {
	s := &zoneServer{held: map[string]bool{"hw307.omani.works.": true, "omani.works.": true}}
	srv := s.start(t)
	defer srv.Close()
	localSwitch(t, srv.URL, "k")
	r := &Reconciler{Log: logr.Discard(), TenantConsoleLBIPv4: "5.37.79.3"}

	if _, err := r.reconcileTenantDNS(context.Background(), internalOrg()); err != nil {
		t.Fatalf("reconcileTenantDNS: %v", err)
	}
	if want := []string{"hw307.omani.works."}; !reflect.DeepEqual(s.patches, want) {
		t.Fatalf("PATCHed zones %v, want %v", s.patches, want)
	}
	if want := []string{"console.hw307-omani-works.hw307.omani.works.", "*.hw307-omani-works.hw307.omani.works.",
		"wordpress.hw307-omani-works.hw307.omani.works.", "openclaw.hw307-omani-works.hw307.omani.works.",
		"mail.hw307-omani-works.hw307.omani.works.", "keycloak.hw307-omani-works.hw307.omani.works."}; !reflect.DeepEqual(s.patchSet["hw307.omani.works."], want) {
		t.Fatalf("rrsets %v, want %v", s.patchSet["hw307.omani.works."], want)
	}

	if _, err := r.teardownTenantDNS(context.Background(), internalOrg()); err != nil {
		t.Fatalf("teardownTenantDNS: %v", err)
	}
	if want := []string{"hw307.omani.works.", "hw307.omani.works."}; !reflect.DeepEqual(s.patches, want) {
		t.Fatalf("teardown PATCHed zones %v, want %v", s.patches, want)
	}
	if want := s.patches; !reflect.DeepEqual(s.gets, want) {
		t.Fatalf("GET zones %v, want the zone written to and no other %v", s.gets, want)
	}
}

// A customer Organization has one zone, its pool parent: no other is read.
func TestReconcileTenantDNS_CustomerOrgAsksNoOtherZone(t *testing.T) {
	s := &zoneServer{held: map[string]bool{"omani.rest.": true}}
	srv := s.start(t)
	defer srv.Close()
	localSwitch(t, srv.URL, "k")
	r := &Reconciler{Log: logr.Discard(), TenantConsoleLBIPv4: "5.37.79.3"}

	if _, err := r.reconcileTenantDNS(context.Background(), orgWithTenantPublic("omani.rest", "acme")); err != nil {
		t.Fatalf("reconcileTenantDNS: %v", err)
	}
	if want := []string{"omani.rest."}; !reflect.DeepEqual(s.gets, want) {
		t.Fatalf("GET zones %v, want %v", s.gets, want)
	}
	if want := []string{"omani.rest."}; !reflect.DeepEqual(s.patches, want) {
		t.Fatalf("PATCHed zones %v, want %v", s.patches, want)
	}
}
