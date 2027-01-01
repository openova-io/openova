package intake

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/notification/internal/product"
	"github.com/openova-io/openova/core/services/notification/internal/senderdomain"
)

type emptyDNS struct{}

func (emptyDNS) LookupTXT(_ context.Context, name string) ([]string, error) {
	return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

// The published contract names the route of the next key and every field of the
// answer.
func TestTheContractNamesTheSenderDomain(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/contracts/notification-v1.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	contract := string(raw)
	if !strings.Contains(contract, "\n  /v1/sender-domain/next-key:\n    put:\n") {
		t.Error("the route of the next key is missing")
	}
	if !strings.Contains(contract, "            - key-change-waits\n") {
		t.Error("the refusal of a second next key is missing")
	}
	_, schemas, _ := strings.Cut(contract, "\n    SenderDomain:\n      type: object\n")
	schemas, _, _ = strings.Cut(schemas, "\n    Quota:\n")
	record, at := senderdomain.Record{}, time.Now()
	answer, err := json.Marshal(senderdomain.Status{Reserved: true, CheckedAt: &at, Records: []senderdomain.Record{record},
		NextKey: &senderdomain.NextKey{Record: record}, OldKey: &senderdomain.OldKey{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range regexp.MustCompile(`"(\w+)":`).FindAllStringSubmatch(string(answer), -1) {
		if !strings.Contains(schemas, " "+field[1]+":\n") {
			t.Errorf("the contract does not name %s", field[1])
		}
	}
}

func TestSenderDomainRoutes(t *testing.T) {
	f := newFixture(t)
	registry := func(reserved ...string) *senderdomain.Registry {
		return senderdomain.New(f.db, product.NewPostgres(f.db, f.clock), testVault{}, emptyDNS{}, f.clock, reserved)
	}
	f.deps.SenderDomains = registry("cloud.example.org")
	const path, putKey = "/v1/sender-domain", "PUT next-key"
	for _, tc := range []struct {
		what, method, token, body string
		status                    int
		code                      string
	}{
		{"nothing named yet", http.MethodGet, "product-a", "", http.StatusNotFound, "not-found"},
		{"nothing to remove", http.MethodDelete, "product-a", "", http.StatusNotFound, "not-found"},
		{"no key without a domain", putKey, "product-a", "", http.StatusNotFound, "not-found"},
		{"no caller asks for a key", putKey, "nobody", "", http.StatusUnauthorized, ""},
		{"a Sovereign asks for a key", putKey, "child-a", "", http.StatusForbidden, ""},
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
		{"a key at once after the domain", putKey, "product-a", "", http.StatusTooManyRequests, "quota-exceeded"},
		{"the first key", putKey + " later", "product-a", "", http.StatusOK, `"nextKey":{`},
		{"a second key while one waits", putKey, "product-a", "", http.StatusConflict, `"key-change-waits","message":"A key change is under way since 20`},
		{"its own becomes the environment's", "GET reserved", "product-a", "", http.StatusOK, `"state":"taken","reserved":true`},
		{"no key for it", putKey, "product-a", "", http.StatusUnprocessableEntity, "domain is one of the environment's own"},
		{"its own goes", http.MethodDelete, "product-a", "", http.StatusNoContent, ""},
		{"it is gone", http.MethodGet, "product-a", "", http.StatusNotFound, "not-found"},
	} {
		method, route := tc.method, path
		if method == putKey+" later" {
			f.clock.add(senderdomain.KeyPause)
			method = putKey
		}
		if method == "GET reserved" {
			f.deps.SenderDomains, method = registry("cloud.example.org", "example.com"), http.MethodGet
		}
		if method == putKey {
			method, route = http.MethodPut, path+"/next-key"
		}
		got := call(t, f.deps, method, route, tc.token, tc.body)
		if got.status != tc.status || (tc.code != "" && !strings.Contains(got.body, tc.code)) {
			t.Errorf("%s: %d %s", tc.what, got.status, got.body)
		}
		if tc.status == http.StatusTooManyRequests && got.header.Get("Retry-After") != "10" {
			t.Errorf("%s: Retry-After %q", tc.what, got.header.Get("Retry-After"))
		}
		if tc.status == http.StatusOK {
			state := `"state":"pending"`
			if tc.method == "GET reserved" {
				state = tc.code
			}
			for _, part := range []string{`"domain":"mail.example.com"`, state, `"purpose":"dkim"`,
				`"name":"_dmarc.mail.example.com"`, `"value":"v=DKIM1; k=rsa; p=`, `"state":"missing"`} {
				if !strings.Contains(got.body, part) {
					t.Errorf("%s: no %s in %s", tc.what, part, got.body)
				}
			}
		}
	}
}
