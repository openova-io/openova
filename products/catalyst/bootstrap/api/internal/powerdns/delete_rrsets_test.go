package powerdns_test

// delete_rrsets_test.go — SOV-632: a refused deletion is judged by whether the
// zone exists, never by the text of the refusal.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/powerdns"
)

func TestDeleteRRSetsReadsWhetherTheZoneExistsOnlyAfterARefusal(t *testing.T) {
	for name, c := range map[string]struct {
		patch, get int
		methods    []string
		gone       bool
		reasons    []string // each named by the error; none = no error
	}{
		"the zone is there":                         {204, 200, []string{"PATCH"}, false, nil},
		"there, and refuses":                        {422, 200, []string{"PATCH", "GET"}, false, []string{"status 422"}},
		"there, and its deletion answered 404":      {404, 200, []string{"PATCH", "GET"}, false, []string{"status 404"}},
		"the zone is gone":                          {404, 404, []string{"PATCH", "GET"}, true, []string{"omani.homes."}},
		"the name server does not answer":           {500, 500, []string{"PATCH", "GET"}, false, []string{"patch zone", "could not be read"}},
		"a 404, and then the zone cannot be read":   {404, 500, []string{"PATCH", "GET"}, false, []string{"status 404", "could not be read"}},
		"the key is refused for both, never a gone": {401, 401, []string{"PATCH", "GET"}, false, []string{"status 401", "could not be read"}},
	} {
		methods := []string{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			methods = append(methods, r.Method)
			if r.Method == http.MethodPatch {
				w.WriteHeader(c.patch)
				return
			}
			w.WriteHeader(c.get)
		}))
		err := powerdns.DeleteRRSets(context.Background(), newClient(srv, "k", ""), "omani.homes.",
			[]powerdns.RRSet{{Name: "console.acme.omani.homes.", Type: "A", ChangeType: "DELETE"}})
		srv.Close()
		if !slices.Equal(methods, c.methods) {
			t.Errorf("%s: requests %q, want %q", name, methods, c.methods)
		}
		if (err != nil) != (len(c.reasons) > 0) || errors.Is(err, powerdns.ErrZoneGone) != c.gone {
			t.Errorf("%s: err %v; want an error %v, gone %v", name, err, len(c.reasons) > 0, c.gone)
			continue
		}
		for _, reason := range c.reasons {
			if !strings.Contains(err.Error(), reason) {
				t.Errorf("%s: err %v does not say %q", name, err, reason)
			}
		}
	}
}

func TestDeleteRRSetsOnAnUnreachableNameServerIsNeverGone(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	c := newClient(srv, "k", "")
	srv.Close()
	err := powerdns.DeleteRRSets(context.Background(), c, "omani.homes.",
		[]powerdns.RRSet{{Name: "console.acme.omani.homes.", Type: "A", ChangeType: "DELETE"}})
	if err == nil || errors.Is(err, powerdns.ErrZoneGone) || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("err = %v, want the failure and that the zone could not be read", err)
	}
}
