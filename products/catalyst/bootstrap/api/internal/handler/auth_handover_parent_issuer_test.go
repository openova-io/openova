// auth_handover_parent_issuer_test.go — the parent member of the accepted
// handover issuer set comes from the variables document (ORIGIN_PARENT_FQDN,
// read by handoverjwt.ParentIssuer), not from a compiled mothership origin.
package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
)

// The seams as the built program sets them, taken before TestMain points
// them at a cluster without a variables document.
var builtParentIssuer, builtChartBase, builtImageRegistryOf = parentIssuer, chartBase, imageRegistryOf

// TestSeamsAreTheVariablesReaders: the seams the tests replace are, in the
// built program, the readers of the variables document.
func TestSeamsAreTheVariablesReaders(t *testing.T) {
	for _, tc := range []struct {
		name      string
		seam, src any
	}{
		{"parentIssuer", builtParentIssuer, handoverjwt.ParentIssuer},
		{"chartBase", builtChartBase, sovvars.ChartBase},
		{"imageRegistryOf", builtImageRegistryOf, sovvars.ImageRegistry},
	} {
		if reflect.ValueOf(tc.seam).Pointer() != reflect.ValueOf(tc.src).Pointer() {
			t.Errorf("%s is not wired to its reader of the variables document", tc.name)
		}
	}
}

const (
	issuerOwn        = "https://console.hw292.omani.works"
	issuerMothership = "https://console.openova.io"
	issuerAlpha      = "https://console.alpha.example.org"
)

// useParentIssuer makes parentIssuer answer issuer until the test ends.
func useParentIssuer(t *testing.T, issuer string) {
	t.Helper()
	prev := parentIssuer
	parentIssuer = func() string { return issuer }
	t.Cleanup(func() { parentIssuer = prev })
}

// setHandoverIssuerEnv sets CATALYST_HANDOVER_JWT_ISSUER to v, or makes it
// absent when absent is true. t.Setenv restores it when the test ends.
func setHandoverIssuerEnv(t *testing.T, absent bool, v string) {
	t.Helper()
	t.Setenv("CATALYST_HANDOVER_JWT_ISSUER", v)
	if absent {
		if err := os.Unsetenv("CATALYST_HANDOVER_JWT_ISSUER"); err != nil {
			t.Fatalf("unset CATALYST_HANDOVER_JWT_ISSUER: %v", err)
		}
	}
}

// TestAcceptedHandoverIssuers_ParentFromVariables crosses the configured
// issuer (absent, empty, own, equal to the parent) with the parent the
// variables document names (the mothership, another parent, none, blank).
func TestAcceptedHandoverIssuers_ParentFromVariables(t *testing.T) {
	cases := []struct {
		name   string
		absent bool
		env    string
		parent string
		want   []string
	}{
		{"absent env, child of the mothership", true, "", issuerMothership, []string{issuerMothership}},
		{"absent env, root", true, "", "", []string{issuerMothership}},
		{"absent env, child of alpha", true, "", issuerAlpha, []string{issuerMothership, issuerAlpha}},
		{"empty env, root", false, "", "", []string{issuerMothership}},
		{"own issuer, child of the mothership", false, issuerOwn, issuerMothership, []string{issuerOwn, issuerMothership}},
		{"own issuer, child of alpha", false, issuerOwn, issuerAlpha, []string{issuerOwn, issuerAlpha}},
		{"own issuer, root", false, issuerOwn, "", []string{issuerOwn}},
		{"own issuer, blank parent", false, issuerOwn, "   ", []string{issuerOwn}},
		{"issuer equal to the parent, child of the mothership", false, issuerMothership, issuerMothership, []string{issuerMothership}},
		{"issuer equal to the parent, child of alpha", false, issuerAlpha, issuerAlpha, []string{issuerAlpha}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setHandoverIssuerEnv(t, tc.absent, tc.env)
			useParentIssuer(t, tc.parent)
			got := acceptedHandoverIssuers()
			if !slices.Equal(got, tc.want) {
				t.Errorf("accepted issuers = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAuthHandover_ParentIssuerFromVariables redeems tokens on a cut-over
// Sovereign whose parent is not the mothership, and on a root Sovereign.
func TestAuthHandover_ParentIssuerFromVariables(t *testing.T) {
	cases := []struct {
		name       string
		parent     string
		tokenIss   string
		wantAccept bool
	}{
		{"child of alpha redeems alpha's handover", issuerAlpha, issuerAlpha, true},
		{"child of alpha refuses the mothership's handover", issuerAlpha, issuerMothership, false},
		{"child of alpha redeems its own handover", issuerAlpha, issuerOwn, true},
		{"root refuses the mothership's handover", "", issuerMothership, false},
		{"root redeems its own handover", "", issuerOwn, true},
		{"root refuses a token without an issuer", "", "", false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setHandoverIssuerEnv(t, false, issuerOwn)
			useParentIssuer(t, tc.parent)
			h, privKey, _ := testHandoverSetup(t)

			c := validClaims("sov.test")
			c.Issuer = tc.tokenIss
			c.ID = fmt.Sprintf("jti-parent-issuer-%d", i)
			req := httptest.NewRequest(http.MethodGet, "/auth/handover?token="+signClaims(t, privKey, c), nil)
			w := httptest.NewRecorder()
			h.AuthHandover(w, req)

			if tc.wantAccept {
				if w.Code != http.StatusFound {
					t.Fatalf("token.iss=%q parent=%q: got %d %q, want 302", tc.tokenIss, tc.parent, w.Code, w.Body.String())
				}
				return
			}
			if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "invalid issuer") {
				t.Fatalf("token.iss=%q parent=%q: got %d %q, want 401 invalid issuer", tc.tokenIss, tc.parent, w.Code, w.Body.String())
			}
		})
	}
}
