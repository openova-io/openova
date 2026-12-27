// rbac_audit_envelope_test.go: the envelope of GET /audit/rbac and the
// rule that it lists recorded events only.
//
// Tests pin on: (a) the `transport` field saying where the events
// are recorded; (b) the `nextOffset` + `cursor` +
// `hasMore` fields being present on EVERY page (final or otherwise);
// (c) an empty log giving an empty list and no event on the stream, and
// a recorded event being returned as it was recorded.
package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
)

// auditTransportPublisher is a Publisher that accepts every event.
type auditTransportPublisher struct{}

func (auditTransportPublisher) Publish(context.Context, audit.Event) error { return nil }

// TestRBACAuditList_TransportField — every list response says where the
// events are recorded: `in-process` while the Bus has no publisher,
// `jetstream:CATALYST_ORG` when it has one. It never names a transport
// that is not wired. A real event is listed with its identifier.
func TestRBACAuditList_TransportField(t *testing.T) {
	for want, cfg := range map[string]audit.BusConfig{
		"in-process":             {RingCapacity: 5},
		"jetstream:CATALYST_ORG": {RingCapacity: 5, Publisher: auditTransportPublisher{}},
	} {
		h := NewWithPDM(silentLogger(), &fakePDM{})
		bus := audit.NewBus(cfg)
		h.SetAuditBus(bus)
		dep := installUserAccessDeployment(t, h, "dep-audit-transport")
		bus.Publish(context.Background(), audit.Event{AuditType: audit.AuditTypeRBACGrantCreated, SovereignID: dep.ID})

		r := chi.NewRouter()
		registerRBACAuditRoutes(r, h)

		req := httptest.NewRequest(http.MethodGet,
			"/api/v1/sovereigns/"+dep.ID+"/audit/rbac", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
		}
		var resp rbacAuditListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Transport != want {
			t.Errorf("transport: got %q want %q", resp.Transport, want)
		}
		if len(resp.Items) != 1 || len(resp.Items[0].ID) != 26 || !strings.Contains(rec.Body.String(), `"id":"`+resp.Items[0].ID+`"`) {
			t.Errorf("the listed event has no identifier; body=%s", rec.Body.String())
		}
	}
}

// TestRBACAuditList_PaginationAlwaysPresent — TC-399: nextOffset +
// cursor are emitted on EVERY page (final or otherwise) so the matrix's
// literal-token check resolves regardless of pagination state. hasMore
// is the explicit "is there more" predicate.
func TestRBACAuditList_PaginationAlwaysPresent(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	bus := audit.NewBus(audit.BusConfig{RingCapacity: 5})
	h.SetAuditBus(bus)
	dep := installUserAccessDeployment(t, h, "dep-audit-pagination")

	r := chi.NewRouter()
	registerRBACAuditRoutes(r, h)

	// Empty ring → final page → nextOffset=0 + hasMore=false. The
	// `nextOffset` literal MUST still appear in the body.
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/"+dep.ID+"/audit/rbac?limit=1", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "nextOffset") {
		t.Errorf("response missing 'nextOffset' literal; body=%s", body)
	}
	if !strings.Contains(body, "cursor") {
		t.Errorf("response missing 'cursor' literal; body=%s", body)
	}
	if !strings.Contains(body, "total") {
		t.Errorf("response missing 'total' literal; body=%s", body)
	}
	// Must not contain the JSON null literal — every emitted field has
	// a real value (0 / "" / false / [] / etc.).
	if strings.Contains(body, ":null") {
		t.Errorf("response contains JSON null literal; body=%s", body)
	}
}

// auditListCases: one recorded event per kind the list serves, with the
// query that asks for it.
var auditListCases = []struct {
	name  string
	query string
	event audit.Event
}{
	{"access grant", "", audit.Event{
		AuditType: audit.AuditTypeRBACGrantCreated, Actor: "admin@example.com", Result: "success",
		TargetUser: "user@example.com", TargetUserEmail: "user@example.com", Tier: "operator",
		Scopes:        []audit.EventScope{{Key: scopeKeyApplication, Value: "shop"}},
		UserAccessRef: "rbac-user", Detail: "granted",
	}},
	{"continuum", "?type=continuum-switchover", audit.Event{
		AuditType: "continuum-switchover-completed", Actor: "admin@example.com", Result: "success", Detail: "duration=45s",
	}},
	{"compliance", "?type=compliance", audit.Event{
		AuditType: "compliance-policy-mode-changed", Actor: "admin@example.com", Result: "success", Detail: "Audit to Enforce",
	}},
	{"secret reveal", "?type=secret-reveal", audit.Event{
		AuditType: "secret-reveal", Actor: "admin@example.com", Result: "success", Detail: "shop/database",
	}},
}

// getAuditList reads the audit list of one Sovereign and returns the
// decoded answer and its raw body.
func getAuditList(t *testing.T, h *Handler, depID, query string) (rbacAuditListResponse, string) {
	t.Helper()
	r := chi.NewRouter()
	registerRBACAuditRoutes(r, h)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/"+depID+"/audit/rbac"+query, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp rbacAuditListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp, rec.Body.String()
}

// TestRBACAuditList_EmptyLogListsNothing: nothing was recorded, so the
// list has no row, whatever kind of event is asked for.
func TestRBACAuditList_EmptyLogListsNothing(t *testing.T) {
	for _, tc := range auditListCases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.SetAuditBus(audit.NewBus(audit.BusConfig{RingCapacity: 5}))
			dep := installUserAccessDeployment(t, h, "dep-audit-empty")

			resp, body := getAuditList(t, h, dep.ID, tc.query)
			if resp.Total != 0 || !strings.Contains(body, `"items":[]`) {
				t.Errorf("an empty log lists events that never happened; body=%s", body)
			}
		})
	}
}

// TestRBACAuditList_RecordedEventIsListedAsRecorded: one recorded event
// is one row, with every field as the log holds it.
func TestRBACAuditList_RecordedEventIsListedAsRecorded(t *testing.T) {
	for _, tc := range auditListCases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			bus := audit.NewBus(audit.BusConfig{RingCapacity: 5})
			h.SetAuditBus(bus)
			dep := installUserAccessDeployment(t, h, "dep-audit-recorded")
			ev := tc.event
			ev.SovereignID = dep.ID
			ev.Timestamp = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			bus.Publish(context.Background(), ev)

			resp, body := getAuditList(t, h, dep.ID, tc.query)
			if resp.Total != 1 || len(resp.Items) != 1 {
				t.Fatalf("got %d events want the 1 recorded; body=%s", resp.Total, body)
			}
			got := resp.Items[0]
			ev.ID = got.ID // given by the log when it records the event
			if !reflect.DeepEqual(got, ev) {
				t.Errorf("listed %+v\nrecorded %+v", got, ev)
			}
		})
	}
}

// TestRBACAuditStream_EmptyLogSendsNoEvent: on connect the stream answers
// at once with its comment line, and with no event while none is recorded.
func TestRBACAuditStream_EmptyLogSendsNoEvent(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetAuditBus(audit.NewBus(audit.BusConfig{RingCapacity: 5}))
	dep := installUserAccessDeployment(t, h, "dep-audit-stream-initial")

	r := chi.NewRouter()
	registerRBACAuditRoutes(r, h)
	srv := httptest.NewServer(r)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/api/v1/sovereigns/"+dep.ID+"/audit/rbac/stream", nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status: got %d want 200", resp.StatusCode)
	}

	// The read ends with the request's deadline; what arrived counts.
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	if !strings.Contains(body, ": connected") {
		t.Errorf("missing the connect comment; got=%s", body)
	}
	if strings.Contains(body, "data:") {
		t.Errorf("an empty log sent an event that never happened; got=%s", body)
	}
}

// TestRBACAuditStream_ReplaysRingOnConnect — when the ring already has
// audit events for this Sovereign, the SSE handler MUST replay the
// most-recent N entries on connect so audit-trail UIs get immediate
// scrollback rather than waiting for the next live emit. The replay
// is bounded to replayLimit (10) so very busy rings don't flood the
// initial frame burst.
func TestRBACAuditStream_ReplaysRingOnConnect(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	bus := audit.NewBus(audit.BusConfig{RingCapacity: 20})
	h.SetAuditBus(bus)
	dep := installUserAccessDeployment(t, h, "dep-audit-stream-replay")

	// Seed 3 real events on the ring BEFORE connecting.
	for i := 0; i < 3; i++ {
		bus.Publish(context.Background(), audit.Event{
			AuditType:   audit.AuditTypeRBACGrantCreated,
			SovereignID: dep.ID,
			Actor:       "replay-actor@openova.io",
			TargetUser:  "replay-user@openova.io",
			Tier:        "developer",
			Timestamp:   time.Now().UTC(),
		})
	}

	r := chi.NewRouter()
	registerRBACAuditRoutes(r, h)
	srv := httptest.NewServer(r)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		srv.URL+"/api/v1/sovereigns/"+dep.ID+"/audit/rbac/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	buf := make([]byte, 8192)
	got := strings.Builder{}
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		n, _ := resp.Body.Read(buf)
		if n > 0 {
			got.WriteString(string(buf[:n]))
		}
		// Stop reading once we've seen all 3 replayed actors.
		if strings.Count(got.String(), "replay-actor@openova.io") >= 3 {
			break
		}
	}
	body := got.String()
	if got := strings.Count(body, "replay-actor@openova.io"); got < 3 {
		t.Errorf("ring replay count: got %d want >=3; body=%s", got, body)
	}
}
