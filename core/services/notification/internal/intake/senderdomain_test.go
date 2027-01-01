package intake

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/senderdomain"
)

type emptyDNS struct{}

func (emptyDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func TestSenderDomainRoutes(t *testing.T) {
	f := newFixture(t)
	f.deps.SenderDomains = senderdomain.New(f.db, product.NewPostgres(f.db, f.clock), testVault{}, emptyDNS{}, f.clock, []string{"cloud.example.org"})
	const path = "/v1/sender-domain"
	for _, tc := range []struct {
		what, method, token, body string
		status                    int
		code                      string
	}{
		{"nothing named yet", http.MethodGet, "product-a", "", http.StatusNotFound, "not-found"},
		{"nothing to remove", http.MethodDelete, "product-a", "", http.StatusNotFound, "not-found"},
		{"no caller", http.MethodPut, "nobody", `{"domain":"mail.example.com"}`, http.StatusUnauthorized, ""},
		{"a Sovereign names one", http.MethodPut, "child-a", `{"domain":"mail.example.com"}`, http.StatusForbidden, ""},
		{"a Sovereign reads one", http.MethodGet, "child-a", "", http.StatusForbidden, ""},
		{"a Sovereign removes one", http.MethodDelete, "child-a", "", http.StatusForbidden, ""},
		{"the environment's own", http.MethodPut, "product-a", `{"domain":"x.cloud.example.org"}`, http.StatusUnprocessableEntity, "invalid-registration"},
		{"no domain", http.MethodPut, "product-a", `{"domain":"x"}`, http.StatusUnprocessableEntity, "invalid-registration"},
		{"a domain", http.MethodPut, "product-a", `{"domain":"mail.example.com"}`, http.StatusOK, ""},
		{"another one at once", http.MethodPut, "product-b", `{"domain":"news.example.com"}`, http.StatusTooManyRequests, "quota-exceeded"},
		{"another product reads nothing", http.MethodGet, "product-b", "", http.StatusNotFound, "not-found"},
		{"another product removes nothing", http.MethodDelete, "product-b", "", http.StatusNotFound, "not-found"},
		{"its own", http.MethodGet, "product-a", "", http.StatusOK, ""},
		{"its own goes", http.MethodDelete, "product-a", "", http.StatusNoContent, ""},
		{"it is gone", http.MethodGet, "product-a", "", http.StatusNotFound, "not-found"},
	} {
		got := call(t, f.deps, tc.method, path, tc.token, tc.body)
		if got.status != tc.status || (tc.code != "" && !strings.Contains(got.body, tc.code)) {
			t.Errorf("%s: %d %s", tc.what, got.status, got.body)
		}
		if tc.status == http.StatusTooManyRequests && got.header.Get("Retry-After") != "10" {
			t.Errorf("%s: Retry-After %q", tc.what, got.header.Get("Retry-After"))
		}
		if tc.status == http.StatusOK {
			for _, part := range []string{`"domain":"mail.example.com"`, `"state":"pending"`, `"purpose":"dkim"`,
				`"name":"_dmarc.mail.example.com"`, `"value":"v=DKIM1; k=rsa; p=`, `"state":"missing"`} {
				if !strings.Contains(got.body, part) {
					t.Errorf("%s: no %s in %s", tc.what, part, got.body)
				}
			}
		}
	}
}
