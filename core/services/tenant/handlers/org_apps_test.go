package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgapps"
	"github.com/openova-io/openova/core/services/tenant/catalog"
)

// fullCatalog holds as many applications as one list may name, "app-0" with the
// id "id-0" and so on.
func fullCatalog(t *testing.T) (c *catalog.Client, slugs []string) {
	t.Helper()
	var list []catalog.App
	for i := range orgapps.Max {
		slugs = append(slugs, fmt.Sprintf("app-%d", i))
		list = append(list, catalog.App{ID: fmt.Sprintf("id-%d", i), Slug: slugs[i]})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(list)
	}))
	t.Cleanup(srv.Close)
	return catalog.New(srv.URL), slugs
}

type appsCase struct {
	catalog *catalog.Client
	apps    []string
	want    int
	message string
}

func appsCases(t *testing.T) map[string]appsCase {
	c, slugs := fullCatalog(t)
	return map[string]appsCase{
		"as many as the limit":        {c, slugs, http.StatusOK, ""},
		"one more":                    {c, append(slices.Clone(slugs), "app-0"), http.StatusUnprocessableEntity, orgapps.TooMany()},
		"one more, without catalog":   {nil, append(slices.Clone(slugs), "app-0"), http.StatusUnprocessableEntity, orgapps.TooMany()},
		"an id":                       {c, []string{"id-7"}, http.StatusOK, ""},
		"an invented one":             {c, []string{"app-1", "invented"}, http.StatusUnprocessableEntity, `The application "invented" is not in the catalog.`},
		"the catalog does not answer": {catalog.New("http://127.0.0.1:1"), []string{"app-1"}, http.StatusBadGateway, "cannot be checked right now"},
		"none, and it does not":       {catalog.New("http://127.0.0.1:1"), nil, http.StatusOK, ""},
	}
}

func said(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	msg, _ := decode(t, rec)["error"].(string)
	return msg
}

// A list of applications is judged where it is taken: nothing is stored of a
// refused one.
func TestCreateOrg_JudgesTheApplications(t *testing.T) {
	for name, tc := range appsCases(t) {
		t.Run(name, func(t *testing.T) {
			provisioning := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"taken":false}`)
			}))
			defer provisioning.Close()
			s, inserts := emptyStore(t)
			body, _ := json.Marshal(createOrgRequest{Slug: "acme", Name: "Acme", PlanID: "s", Apps: tc.apps})
			req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(string(body)))
			req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1"}))
			req.Header.Set("Authorization", "Bearer the-caller")
			rec := httptest.NewRecorder()
			(&Handler{Pool: testPool, Store: s, Catalog: tc.catalog, ProvisioningURL: provisioning.URL, Offer: soldOffer(t)}).CreateOrg(rec, req)
			if tc.want == http.StatusOK {
				if inserts.Load() == 0 {
					t.Errorf("refused: %d %s", rec.Code, rec.Body)
				}
				return
			}
			if rec.Code != tc.want || !strings.Contains(said(t, rec), tc.message) || inserts.Load() != 0 {
				t.Errorf("answer %d %s, %d inserts; want %d with %q and none", rec.Code, rec.Body, inserts.Load(), tc.want, tc.message)
			}
		})
	}
}

func TestUpdateOrganization_JudgesTheApplications(t *testing.T) {
	update := func(tc appsCase, held []string) (*httptest.ResponseRecorder, *oneTenantStore) {
		s := parkedOrder()
		s.t.Apps = held
		rec := httptest.NewRecorder()
		body := orgUpdate{Apps: tc.apps, catalog: (&Handler{Catalog: tc.catalog}).readCatalogNames(context.Background(), tc.apps)}
		updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", body, nil)
		return rec, s
	}
	cases := appsCases(t)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			held := []string{"wordpress"}
			if tc.want == http.StatusOK && tc.apps != nil {
				held = tc.apps // another list is no request for an install
			}
			rec, s := update(tc, held)
			if rec.Code != tc.want || tc.message != "" && !strings.Contains(said(t, rec), tc.message) {
				t.Errorf("answer %d %s, want %d with %q", rec.Code, rec.Body, tc.want, tc.message)
			}
			if tc.want != http.StatusOK && !slices.Equal(s.t.Apps, held) {
				t.Errorf("a refused list was stored: %d applications", len(s.t.Apps))
			}
		})
	}
	t.Run("one it has that the catalog no longer holds", func(t *testing.T) {
		tc := cases["an id"]
		tc.apps = []string{"retired", "app-1"}
		if rec, s := update(tc, tc.apps); rec.Code != http.StatusOK || !slices.Equal(s.t.Apps, tc.apps) {
			t.Errorf("answer %d %s, holds %v; want it kept", rec.Code, rec.Body, s.t.Apps)
		}
		if rec, s := update(tc, []string{"retired"}); rec.Code != http.StatusBadRequest || len(s.t.Apps) != 1 {
			t.Errorf("answer %d %s, holds %v; want an install asked for as an install", rec.Code, rec.Body, s.t.Apps)
		}
	})
}

// What billing asks before a payment names the applications of the order.
func TestAnswerAddress_JudgesTheApplicationsOfTheOrder(t *testing.T) {
	for name, tc := range appsCases(t) {
		t.Run(name, func(t *testing.T) {
			s := parkedOrder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			q := req.URL.Query()
			q["app"] = tc.apps
			req.URL.RawQuery = q.Encode()
			rec := httptest.NewRecorder()
			(&Handler{Catalog: tc.catalog}).answerAddress(rec, req, &s.t)
			if tc.want == http.StatusBadGateway {
				if rec.Code != tc.want {
					t.Errorf("answer %d %s, want 502", rec.Code, rec.Body)
				}
				return
			}
			got, _ := decode(t, rec)["apps_refusal"].(string)
			if rec.Code != http.StatusOK || (tc.message == "") != (got == "") || !strings.Contains(got, tc.message) {
				t.Errorf("answer %d with %q, want %q", rec.Code, got, tc.message)
			}
		})
	}
}

// Billing hears when a launch that failed was announced: the Organization is
// being made, whatever the later answers say.
func TestLaunchPaid_SaysThatItWasAnnounced(t *testing.T) {
	for name, tc := range map[string]struct {
		h    *Handler
		want bool
	}{
		"an install did not go out": {&Handler{Producer: &noInstallProducer{}}, true},
		"nothing went out":          {&Handler{Producer: deadProducer{}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.h.launchPaid(rec, httptest.NewRequest(http.MethodPost, "/", nil), parkedOrder(), "t-1", launchRequest{OrderID: "o-1"})
			if got := decode(t, rec)["announced"]; rec.Code != http.StatusServiceUnavailable || got != tc.want {
				t.Errorf("answer %d, announced %v; want 503 and %v", rec.Code, got, tc.want)
			}
		})
	}
}
