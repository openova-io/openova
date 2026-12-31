package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// cluster is what provisioning answers about the Organization: its ready
// Applications, or with `answer` something else. asked counts the questions, and
// `meanwhile` runs during each.
type cluster struct {
	ready     []string
	answer    http.HandlerFunc
	meanwhile func()
	asked     int
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.asked++
	if r.Method != http.MethodGet || r.URL.Path != "/provisioning/internal/organizations/acme/ready-applications" ||
		r.Header.Get("Authorization") != "Bearer own-token" {
		http.Error(w, `{"error":"not the question"}`, http.StatusTeapot)
		return
	}
	if c.meanwhile != nil {
		c.meanwhile()
	}
	if c.answer != nil {
		c.answer(w, r)
		return
	}
	_, _ = w.Write([]byte(`{"slug":"acme","applications":["` + strings.Join(c.ready, `","`) + `"]}`))
}

// withReady is a Handler over a stand-in of provisioning. nil: nothing is ready.
func withReady(t *testing.T, p events.BrokerPublisher, c *cluster) *Handler {
	t.Helper()
	if c == nil {
		c = &cluster{}
	}
	if c.ready == nil && c.answer == nil {
		c.answer = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"slug":"acme","applications":[]}`))
		}
	}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("own-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Handler{Producer: p, ProvisioningURL: srv.URL, ProvisioningTokenFile: file}
}

func lookAt(h *Handler, s recordChanger) (int, string) {
	rec := httptest.NewRecorder()
	if now, ok := h.lookAtUnlaunched(rec, httptest.NewRequest(http.MethodGet, "/", nil), s, "t-1"); ok {
		raw, _ := json.Marshal(now)
		return http.StatusOK, string(raw)
	}
	return rec.Code, rec.Body.String()
}

// "failed" is written when a setup does not end in ten minutes. What came up
// after it is used by the customer: the Organization is neither closed nor
// announced as removed, whatever its record says.
func TestCloseUnlaunched_AnOrganizationInUseIsKept(t *testing.T) {
	for _, status := range []string{statusFailed, statusPendingPayment} {
		prod, c := &recordingProducer{}, &cluster{ready: []string{"nextcloud", "wordpress"}}
		h, s := withReady(t, prod, c), parkedOrder()
		s.t.Status = status
		before := s.t
		rec := closeFor(h, s)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"applications":["nextcloud","wordpress"]`) ||
			!strings.Contains(rec.Body.String(), `"status":"`+status+`"`) || c.asked != 1 {
			t.Errorf("%s: %d %s after %d questions; want 409 with the Applications", status, rec.Code, rec.Body, c.asked)
		}
		if s.t.Status != before.Status || s.t.PaidBack || len(prod.published) != 0 {
			t.Errorf("%s: status %q, paid back %v, %d events; want nothing changed", status, s.t.Status, s.t.PaidBack, len(prod.published))
		}
		if code, now := lookAt(h, s); code != http.StatusOK || now != `{"name":"acme","slug":"acme","status":"`+status+`","applications":["nextcloud","wordpress"],"closes":false}` {
			t.Errorf("%s: before the confirmation: %d %s", status, code, now)
		}
	}
}

// Nobody knows whether it is used: it is not closed.
func TestCloseUnlaunched_AnUnreadClusterClosesNothing(t *testing.T) {
	says := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}
	}
	for name, answer := range map[string]http.HandlerFunc{
		"503":                     says(503, `{"error":"the Applications cannot be read"}`),
		"a release without it":    says(404, "404 page not found"),
		"refused":                 says(403, `{"error":"forbidden"}`),
		"an answer without them":  says(200, `{}`),
		"half an answer":          says(200, `{"applications":[`),
		"a refusal with the list": says(500, `{"applications":[]}`),
	} {
		t.Run(name, func(t *testing.T) {
			prod := &recordingProducer{}
			h, s := withReady(t, prod, &cluster{answer: answer}), parkedOrder()
			s.t.Status = statusFailed
			if rec := closeFor(h, s); rec.Code != http.StatusServiceUnavailable || s.t.Status != statusFailed || s.t.PaidBack || len(prod.published) != 0 {
				t.Errorf("%d %s, status %q, %d events; want 503 and nothing changed", rec.Code, rec.Body, s.t.Status, len(prod.published))
			}
			if code, body := lookAt(h, s); code != http.StatusServiceUnavailable {
				t.Errorf("before the confirmation: %d %s, want 503", code, body)
			}
		})
	}
	h, s := withReady(t, &recordingProducer{}, nil), parkedOrder()
	h.ProvisioningTokenFile += "-none"
	if rec := closeFor(h, s); rec.Code != http.StatusServiceUnavailable || s.t.Status != statusPendingPayment {
		t.Errorf("without a token: %d, status %q", rec.Code, s.t.Status)
	}
}

// The record changes while the cluster is read: the answer was about another
// launch, so it closes nothing. One that is deleted by then is deleted.
func TestCloseUnlaunched_TheRecordChangesMeanwhile(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*store.Tenant)
		want   int
	}{
		"launched again":                   {func(t *store.Tenant) { t.Status = statusProvisioning }, http.StatusConflict},
		"it came up":                       {func(t *store.Tenant) { t.Status = statusActive }, http.StatusConflict},
		"launched again, and failed again": {func(t *store.Tenant) { t.LaunchRun = "another" }, http.StatusServiceUnavailable},
		"another status that may close":    {func(t *store.Tenant) { t.Status = statusPendingPayment }, http.StatusServiceUnavailable},
		"deleted":                          {func(t *store.Tenant) { t.Status = statusDeleted }, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			s := parkedOrder()
			s.t.Status = statusFailed
			c := &cluster{meanwhile: func() { tc.change(&s.t) }}
			rec := closeFor(withReady(t, &recordingProducer{}, c), s)
			if rec.Code != tc.want || s.t.PaidBack != (tc.want == http.StatusOK) {
				t.Errorf("%d %s, paid back %v; want %d", rec.Code, rec.Body, s.t.PaidBack, tc.want)
			}
		})
	}
}

// What is shown before the confirmation is the record and the cluster of that
// moment, and showing it changes nothing.
func TestLookAtUnlaunched(t *testing.T) {
	for status, want := range map[string]struct {
		asked  int
		closes string
	}{
		statusPendingPayment: {1, "true"}, statusFailed: {1, "true"}, statusDeleted: {0, "true"},
		statusProvisioning: {0, "false"}, statusActive: {0, "false"}, "suspended": {0, "false"},
	} {
		prod, c := &recordingProducer{}, &cluster{}
		s := parkedOrder()
		s.t.Status, s.t.Name = status, "Acme GmbH"
		code, now := lookAt(withReady(t, prod, c), s)
		if code != http.StatusOK || c.asked != want.asked ||
			now != `{"name":"Acme GmbH","slug":"acme","status":"`+status+`","applications":[],"closes":`+want.closes+`}` {
			t.Errorf("%s: %d %s after %d questions", status, code, now, c.asked)
		}
		if s.t.Status != status || s.t.PaidBack || len(prod.published) != 0 {
			t.Errorf("%s: looking changed it to %q", status, s.t.Status)
		}
	}
}

func closeFor(h *Handler, s recordChanger) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.closeUnlaunched(rec, httptest.NewRequest(http.MethodPost, "/", nil), s, "t-1")
	return rec
}

// An Organization that nobody can use is closed, and what a launch left of it is
// removed; one that runs or is being set up is kept as it is.
func TestCloseUnlaunched_OnlyWhatDoesNotRun(t *testing.T) {
	for from, closes := range map[string]bool{
		statusPendingPayment: true, statusFailed: true, statusDeleted: true,
		statusProvisioning: false, statusActive: false, "suspended": false,
	} {
		t.Run(from, func(t *testing.T) {
			prod := &recordingProducer{}
			s := parkedOrder()
			s.t.Status = from
			rec := closeFor(withReady(t, prod, nil), s)
			removed := len(eventsByType(prod.published, "tenant.deleted"))
			if closes && (rec.Code != http.StatusOK || s.t.Status != statusDeleted || !s.t.PaidBack || removed != 1) {
				t.Errorf("%d %s, status %q, paid back %v, %d removals; want it closed", rec.Code, rec.Body, s.t.Status, s.t.PaidBack, removed)
			}
			if !closes && (rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"status":"`+from+`"`) ||
				s.t.Status != from || s.t.PaidBack || removed != 0) {
				t.Errorf("%d %s, status %q, paid back %v, %d removals; want a refusal with the status", rec.Code, rec.Body, s.t.Status, s.t.PaidBack, removed)
			}
		})
	}
}

// Billing takes 200 for "nothing of it is left running", so it does not get one
// before the removal is announced; the repeat announces it.
func TestCloseUnlaunched_TheRemovalIsAnnouncedBeforeTheAnswer(t *testing.T) {
	s := parkedOrder()
	if rec := closeFor(withReady(t, deadProducer{}, nil), s); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without a broker: %d %s, want 503", rec.Code, rec.Body)
	}
	prod := &recordingProducer{}
	if rec := closeFor(withReady(t, prod, nil), s); rec.Code != http.StatusOK || len(eventsByType(prod.published, "tenant.deleted")) != 1 {
		t.Errorf("the repeat: %d %s, %d removals", rec.Code, rec.Body, len(eventsByType(prod.published, "tenant.deleted")))
	}
}

// After the closure nothing brings the Organization back: not billing's offer,
// not an administrator, not the late end of the launch.
func TestCloseUnlaunched_NothingBringsItBack(t *testing.T) {
	prod := &recordingProducer{}
	h := withReady(t, prod, nil)
	s := refusedLaunch(t, h)
	if rec := closeFor(h, s); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	created := len(eventsByType(prod.published, "tenant.created"))
	if _, launched := offer(t, h, s); launched {
		t.Error("billing's offer launched it")
	}
	for _, status := range []string{statusProvisioning, statusActive, "suspended", statusPendingPayment, statusFailed} {
		if code := setTo(h, s, status); code != http.StatusConflict {
			t.Errorf("set to %s: %d, want 409", status, code)
		}
	}
	if err := (&ConsumerHandler{}).onProvisionCompleted(context.Background(), s, ended("provision.completed", `{}`)); err != nil {
		t.Fatal(err)
	}
	if s.t.Status != statusDeleted || len(eventsByType(prod.published, "tenant.created")) != created {
		t.Errorf("status %q, %d launches; want deleted and %d", s.t.Status, len(eventsByType(prod.published, "tenant.created")), created)
	}
	if code := setTo(h, s, statusDeleted); code != http.StatusOK {
		t.Errorf("deleted again: %d, want 200", code)
	}
}

// The launch that is written first wins: billing is told, and keeps the money.
func TestCloseUnlaunched_AfterALaunchAgain(t *testing.T) {
	h := withReady(t, &recordingProducer{}, nil)
	s := refusedLaunch(t, h)
	if again, err := h.launchFrom(context.Background(), s, "t-1", statusFailed, store.Commerce{}); err != nil || again == nil {
		t.Fatal(again, err)
	}
	if rec := closeFor(h, s); rec.Code != http.StatusConflict || s.t.Status != statusProvisioning {
		t.Errorf("%d %s, status %q; want 409 and the launch kept", rec.Code, rec.Body, s.t.Status)
	}
}
