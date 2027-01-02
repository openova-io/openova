package hetzner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

func TestMatchAccount(t *testing.T) {
	resource := func(kind string, id any) providers.MadeResource {
		return providers.MadeResource{Type: kind, Attributes: map[string]any{"id": id}}
	}
	objects := []providers.MadeResource{resource("random_id", "77"), resource("hcloud_server", "7"), resource("hcloud_network", "8")}
	kept := map[string]string{"hcloud_token": "GIVEN-VALUE"}
	for _, tc := range []struct {
		name   string
		answer map[string]int // path -> status; any other path is 404
		made   providers.Made
		want   string
	}{
		{"one object is seen", map[string]int{"/networks/8": 200}, providers.Made{Resources: objects}, "fits"},
		{"none is seen with another token", nil, providers.Made{Resources: objects, Access: map[string]string{"hcloud_token": "KEPT-VALUE"}}, "refused"},
		{"none is seen and no token was kept", nil, providers.Made{Resources: objects}, "untold"},
		{"none is seen with the kept token", nil, providers.Made{Resources: objects, Access: kept}, "fits"},
		{"nothing to ask for, another token", nil, providers.Made{}, "untold"},
		{"a token the cloud refuses", map[string]int{"/servers/7": 401}, providers.Made{Resources: objects, Access: kept}, "refused"},
		{"5xx, also with the kept token", map[string]int{"/servers/7": 503}, providers.Made{Resources: objects, Access: kept}, "unknown"},
		{"an id that is no id", map[string]int{"/servers/../7": 200}, providers.Made{Resources: []providers.MadeResource{resource("hcloud_server", "../7")}}, "untold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer GIVEN-VALUE" {
					t.Errorf("the check sent %s %s", r.Method, r.URL)
				}
				status, ok := tc.answer[r.URL.Path]
				if !ok {
					status = http.StatusNotFound
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			was := accountURL
			accountURL = srv.URL + "/"
			defer func() { accountURL = was }()
			err := (&Provider{}).MatchAccount(context.Background(), providers.ProviderCreds{Raw: map[string]string{"hcloud_token": "GIVEN-VALUE"}}, tc.made)
			var fe *providers.FieldError
			got := "fits"
			if errors.Is(err, providers.ErrAccountNotRecorded) {
				got = "untold"
			} else if errors.As(err, &fe) {
				got = "refused"
			} else if err != nil {
				got = "unknown"
			}
			if got != tc.want {
				t.Fatalf("%s (%v), want %s", got, err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "-VALUE") {
				t.Errorf("the answer carries a value: %v", err)
			}
		})
	}
}
