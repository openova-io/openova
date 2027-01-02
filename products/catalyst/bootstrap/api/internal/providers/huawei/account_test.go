package huawei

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
	kept := func(project string) providers.Made {
		return providers.Made{Access: map[string]string{"project_id": project, "access_key": "AKPROBE"}}
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		made   providers.Made
		field  string // "" fits, "unknown" the cloud or the records did not tell
	}{
		{"the own project and an accepted key", 200, `{"vpcs":[]}`, kept("proj-1"), ""},
		{"another project, whatever the key", 200, `{"vpcs":[]}`, kept("proj-2"), "project_id"},
		{"a key of another account", 401, `{"error_code":"APIGW.0301"}`, kept("proj-1"), "access_key"},
		{"5xx", 503, "", kept("proj-1"), "unknown"},
		{"no project kept", 200, `{"vpcs":[]}`, providers.Made{}, "untold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			orig := endpointFor
			endpointFor = func(string, string, string) string { return srv.URL }
			defer func() { endpointFor = orig }()
			err := New().MatchAccount(context.Background(), probeCreds(), tc.made)
			got := ""
			var fe *providers.FieldError
			if errors.Is(err, providers.ErrAccountNotRecorded) {
				got = "untold"
			} else if errors.As(err, &fe) {
				got = fe.Field
			} else if err != nil {
				got = "unknown"
			}
			if got != tc.field {
				t.Fatalf("%q (%v), want %q", got, err, tc.field)
			}
			if fe != nil && (strings.Contains(fe.Message, "proj-") || strings.Contains(fe.Message, "AKPROBE")) {
				t.Errorf("the answer carries a value: %v", fe)
			}
		})
	}
}
