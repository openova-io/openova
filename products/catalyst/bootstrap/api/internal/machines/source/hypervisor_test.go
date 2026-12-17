package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHypervisorEnumerate(t *testing.T) {
	var path, auth, limit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth, limit = r.URL.EscapedPath(), r.Header.Get("Authorization"), r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"machines":[{"id":"vm-9","name":"db","poweredOn":false,"guestFamily":"windows"},{"id":"vm-1","name":"web","poweredOn":true,"guestFamily":"linux","diskBytes":10,"nics":2}]}`))
	}))
	defer srv.Close()
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := &Hypervisor{Namespace: "org-acme", Provider: "vcenter-a", BaseURL: srv.URL, TokenFile: tokenFile(t), Now: func() time.Time { return t0 }}
	e, err := h.Enumerate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if path != "/internal/v1/providers/vcenter-a/machines" || auth != "Bearer tok" || limit != "500" {
		t.Errorf("call %q %q limit %q", path, auth, limit)
	}
	if !e.Complete || len(e.Scopes) != 1 || e.Scopes[0] != (ScopeResult{Name: "vcenter-a", Readable: true, Count: 2}) || !e.StartedAt.Equal(t0) {
		t.Errorf("enumeration %+v", e)
	}
	// The guestFamily is the hypervisor's guess, not the os-release: the source
	// reports no OS, so the facts run stays the one writer of status.os.
	want := []Sighting{
		{ExternalID: "vm-1", DisplayName: "web", Class: ClassVirtualMachine, PowerState: PowerRunning, Parent: "vcenter-a"},
		{ExternalID: "vm-9", DisplayName: "db", Class: ClassVirtualMachine, PowerState: PowerStopped, Parent: "vcenter-a"},
	}
	if len(e.Sightings) != len(want) {
		t.Fatalf("sightings %+v", e.Sightings)
	}
	for i, w := range want {
		g := e.Sightings[i]
		if g.ExternalID != w.ExternalID || g.DisplayName != w.DisplayName || g.Class != w.Class || g.PowerState != w.PowerState || g.Parent != w.Parent ||
			g.OSFamily != "" || g.OSVersion != "" || g.Arch != "" || g.Kernel != "" {
			t.Errorf("sighting %d %+v, want %+v and no OS", i, g, w)
		}
	}
}

// A source without a provider is an error before any call.
func TestHypervisorWithoutProviderCallsNothing(t *testing.T) {
	called := false
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"machines":[]}`)), Request: r}, nil
	})}
	e, err := (&Hypervisor{Namespace: "n", TokenFile: tokenFile(t), Client: c}).Enumerate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no provider named") || called || e.Complete || len(e.Scopes) != 0 {
		t.Errorf("enumeration %+v, error %v, called %v: want an error and no call", e, err, called)
	}
}

// The body is read up to 8 MiB: a longer answer is cut there and fails to
// decode, never read whole into memory.
func TestHypervisorBodyOverTheCapIsAnError(t *testing.T) {
	pad := strings.Repeat(" ", 8<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"machines":[` + pad + `]}`))
	}))
	defer srv.Close()
	e, err := (&Hypervisor{Namespace: "n", Provider: "p", BaseURL: srv.URL, TokenFile: tokenFile(t)}).Enumerate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "decode") || e.Complete {
		t.Errorf("enumeration complete %v, error %v: want a decode error", e.Complete, err)
	}
}

// One machine fewer than a page is a whole listing.
func TestHypervisorPageLessOneIsComplete(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"machines":[`)
	for i := 0; i < HypervisorPageSize-1; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":"vm-%d"}`, i)
	}
	b.WriteString(`]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()
	e, err := (&Hypervisor{Namespace: "n", Provider: "p", BaseURL: srv.URL, TokenFile: tokenFile(t)}).Enumerate(context.Background())
	if err != nil || !e.Complete || len(e.Sightings) != HypervisorPageSize-1 {
		t.Errorf("complete %v with %d sightings, err %v: want a complete listing of %d", e.Complete, len(e.Sightings), err, HypervisorPageSize-1)
	}
}

// The controller asked is the one of the source's own namespace, and the
// provider is one escaped path segment: no text of the spec reaches another
// namespace's controller or another route.
func TestHypervisorAddressesItsOwnNamespace(t *testing.T) {
	var got string
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		got = r.URL.Host + r.URL.EscapedPath()
		return nil, errors.New("stop")
	})}
	h := &Hypervisor{Namespace: "org-acme", Provider: "other/../x", TokenFile: tokenFile(t), Client: c}
	if _, err := h.Enumerate(context.Background()); err == nil {
		t.Fatal("a transport failure gave no error")
	}
	if got != "vm-migration-controller.org-acme.svc:8080/internal/v1/providers/other%2F..%2Fx/machines" {
		t.Errorf("called %q", got)
	}
	called := false
	ok := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"machines":[]}`)), Request: r}, nil
	})}
	if _, err := (&Hypervisor{Provider: "p", TokenFile: tokenFile(t), Client: ok}).Enumerate(context.Background()); err == nil || !strings.Contains(err.Error(), "no namespace") || called {
		t.Errorf("a source without a namespace: error %v, called %v", err, called)
	}
}

// Every failure is an error and never an empty listing.
func TestHypervisorFailuresAreErrors(t *testing.T) {
	for _, c := range []struct {
		name, body, want string
		code             int
		noToken          bool
	}{
		{name: "refused", code: http.StatusUnauthorized, body: `{"error":"unauthenticated","message":"no"}`, want: "401 unauthenticated"},
		{name: "not ready", code: http.StatusConflict, body: `{"error":"provider-not-ready","message":"wait"}`, want: "409 provider-not-ready"},
		{name: "unreachable", code: http.StatusServiceUnavailable, body: `{"error":"source-unreachable"}`, want: "503 source-unreachable"},
		{name: "no machines field", code: http.StatusOK, body: `{}`, want: "no machines field"},
		{name: "not json", code: http.StatusOK, body: `<html>`, want: "decode"},
		{name: "no id", code: http.StatusOK, body: `{"machines":[{"name":"x"}]}`, want: "without an id"},
		{name: "no token", code: http.StatusOK, body: `{"machines":[]}`, want: "read token", noToken: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.code)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			tok := tokenFile(t)
			if c.noToken {
				tok = filepath.Join(t.TempDir(), "absent")
			}
			e, err := (&Hypervisor{Namespace: "n", Provider: "p", BaseURL: srv.URL, TokenFile: tok}).Enumerate(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
			if e.Complete || len(e.Scopes) != 0 || len(e.Sightings) != 0 {
				t.Errorf("enumeration %+v on a failure, want none", e)
			}
		})
	}
}

func TestHypervisorEmptyListingIsComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"machines":[]}`))
	}))
	defer srv.Close()
	e, err := (&Hypervisor{Namespace: "n", Provider: "p", BaseURL: srv.URL, TokenFile: tokenFile(t)}).Enumerate(context.Background())
	if err != nil || !e.Complete || len(e.Sightings) != 0 || len(e.Scopes) != 1 || !e.Scopes[0].Readable {
		t.Errorf("enumeration %+v %v, want a complete empty listing", e, err)
	}
}

func TestHypervisorFullPageIsIncomplete(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"machines":[`)
	for i := 0; i < HypervisorPageSize; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":"vm-%d"}`, i)
	}
	b.WriteString(`]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()
	e, err := (&Hypervisor{Namespace: "n", Provider: "p", BaseURL: srv.URL, TokenFile: tokenFile(t)}).Enumerate(context.Background())
	if err != nil || e.Complete || len(e.Sightings) != HypervisorPageSize {
		t.Errorf("complete %v with %d sightings, err %v: want an incomplete full page", e.Complete, len(e.Sightings), err)
	}
}
