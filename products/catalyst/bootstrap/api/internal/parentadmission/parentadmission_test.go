package parentadmission

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestDecide(t *testing.T) {
	token := func(brought string, parentHas bool) Need {
		return Need{Field: "ghcrPullToken", Brought: brought, ParentHas: parentHas}
	}
	serverOnly := Need{Field: "credentials.access_key", ParentHas: true, ServerOnly: true}
	for _, c := range []struct {
		name    string
		in      Input
		missing []string // nil = admitted
		says    []string
	}{
		{"a sovereign-admin leaves everything to the parent", Input{SovereignAdmin: true, Needs: []Need{token("", true), serverOnly}, PoolDomain: true}, nil, nil},
		{"nothing is needed", Input{}, nil, nil},
		{"a visitor brings it", Input{Needs: []Need{token("own", true)}}, nil, nil},
		{"the parent has none", Input{Needs: []Need{token("", false)}}, nil, nil},
		{"a visitor leaves it out", Input{Needs: []Need{token("", true)}}, []string{"ghcrPullToken"}, []string{"send your own ghcrPullToken"}},
		{"blanks are nothing", Input{Needs: []Need{token("  ", true)}}, []string{"ghcrPullToken"}, nil},
		{"a redacted value is nothing", Input{Needs: []Need{token(provisioner.RedactedMarker, true)}}, []string{"ghcrPullToken"}, nil},
		{"the parent's own value is not brought", Input{Needs: []Need{{Field: "ghcrPullToken", Brought: "parents", ParentHas: true, Held: " parents\n"}}}, []string{"ghcrPullToken"}, nil},
		{"another value than the parent's is brought", Input{Needs: []Need{{Field: "ghcrPullToken", Brought: "own", ParentHas: true, Held: "parents"}}}, nil, nil},
		{"no request may carry it", Input{Needs: []Need{serverOnly}}, []string{"credentials.access_key"}, []string{"credentials.access_key cannot be sent in a request"}},
		{"a pool domain, everything else brought", Input{Needs: []Need{token("own", true)}, PoolDomain: true}, []string{PoolDomainField}, []string{"Organization pool domain"}},
		{"all three", Input{Needs: []Need{token("", true), serverOnly}, PoolDomain: true}, []string{"ghcrPullToken", "credentials.access_key", PoolDomainField}, []string{"send your own", "cannot be sent", "pool domain"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ref := Decide(c.in)
			if c.missing == nil {
				if ref != nil {
					t.Fatalf("refused: %v", ref.Body)
				}
				return
			}
			if ref == nil || ref.Status != http.StatusForbidden || !slices.Equal(ref.Missing, c.missing) {
				t.Fatalf("got %+v; want 403 naming %v", ref, c.missing)
			}
			msg, _ := ref.Body["message"].(string)
			for _, s := range c.says {
				if !strings.Contains(msg, s) {
					t.Errorf("%q is not in the message: %s", s, msg)
				}
			}
		})
	}
}

func TestIsAdminEmail(t *testing.T) {
	t.Setenv(AdminEmailsEnv, "other@example.com, Admin@Example.com ,")
	for _, c := range []struct {
		email       string
		onSovereign bool
		want        bool
	}{
		{"admin@example.com", false, true},
		{" ADMIN@example.com ", false, true},
		{"stranger@example.com", false, false},
		{"", false, false},
		{"admin@example.com", true, false},
	} {
		if got := IsAdminEmail(c.email, c.onSovereign); got != c.want {
			t.Errorf("IsAdminEmail(%q, %v) = %v, want %v", c.email, c.onSovereign, got, c.want)
		}
	}
	t.Setenv(AdminEmailsEnv, "")
	if IsAdminEmail("admin@example.com", false) {
		t.Error("an empty list named an administrator")
	}
}
