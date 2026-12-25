// The hand-over link holds a token of five minutes; the deployment's event
// history lives as long as the record. These tests hold the rule between the
// two: no reader gets a link out of the history, and the one read that hands
// out a link mints it for that read.
package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverlink"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const (
	handoverLinkFQDN  = "sovereign.example.test"
	handoverLinkOwner = "owner@example.test"
)

// oldHandedOverDeployment loads a record as an earlier release wrote it: the
// fire-time link stands both in the result and in the stored event, and its
// token died six hours ago.
func oldHandedOverDeployment(t *testing.T, h *Handler) (dep *Deployment, deadToken string) {
	t.Helper()
	firedAt := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Second)
	deadToken, err := h.handoverSigner.SignCustomClaims(jwt.MapClaims{
		"email": "owner@example.test",
		"iat":   firedAt.Unix(),
		"exp":   firedAt.Add(handoverjwt.DefaultTTL).Unix(),
	})
	if err != nil {
		t.Fatalf("sign the fire-time token: %v", err)
	}
	deadLink := "https://console." + handoverLinkFQDN + "/auth/handover?token=" + deadToken
	raw, err := json.Marshal(map[string]any{
		"id":         "old-handed-over",
		"status":     "ready",
		"startedAt":  firedAt.Add(-time.Hour),
		"ownerEmail": handoverLinkOwner,
		"request":    map[string]any{"sovereignFQDN": handoverLinkFQDN, "orgEmail": handoverLinkOwner},
		"result": map[string]any{
			"sovereignFQDN":   handoverLinkFQDN,
			"handoverFiredAt": firedAt,
			"handoverURL":     deadLink,
		},
		"events": []map[string]any{{
			"time":  firedAt.Format(time.RFC3339),
			"phase": PhaseHandoverReady,
			"level": "info",
			"message": mustJSON(map[string]string{
				"handoverURL": deadLink,
				"expiresAt":   firedAt.Add(handoverjwt.DefaultTTL).Format(time.RFC3339),
			}),
		}},
	})
	if err != nil {
		t.Fatalf("encode the old record: %v", err)
	}
	var rec store.Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("load the old record: %v", err)
	}
	dep = fromRecord(rec)
	h.deployments.Store(dep.ID, dep)
	return dep, deadToken
}

// readDeployment reads as the signed-in owner of the record.
func readDeployment(t *testing.T, serve http.HandlerFunc, id string) string {
	t.Helper()
	return readDeploymentAs(t, serve, id, &auth.Claims{Email: handoverLinkOwner})
}

// readDeploymentAs reads the way RequireSession passes a session on; nil
// claims are a request without one.
func readDeploymentAs(t *testing.T, serve http.HandlerFunc, id string, claims *auth.Claims) string {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/"+id, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	ctx := context.WithValue(r.Context(), chi.RouteCtxKey, rctx)
	if claims != nil {
		r.Header.Set("X-User-Email", claims.Email)
		ctx = context.WithValue(ctx, auth.ClaimsKey, claims)
	}
	serve(w, r.WithContext(ctx))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// assertLiveHandoverLink checks the link the way the Sovereign does: signed by
// this parent and not expired.
func assertLiveHandoverLink(t *testing.T, h *Handler, link string) {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil || u.Host != "console."+handoverLinkFQDN || u.Path != "/auth/handover" {
		t.Fatalf("unexpected hand-over address (parse error %v)", err)
	}
	key, err := h.handoverSigner.PublicRSAKey()
	if err != nil {
		t.Fatalf("PublicRSAKey: %v", err)
	}
	if _, err := jwt.Parse(u.Query().Get("token"), func(*jwt.Token) (any, error) { return key, nil }); err != nil {
		t.Errorf("the link's token would be refused: %v", err)
	}
}

// TestHandoverLink_NeverLeavesTheHistory replays a stored fire-time event long
// after its life. The stream, its done frame and the events read all say that
// the hand-over fired, and when; none of them hands out a link.
func TestHandoverLink_NeverLeavesTheHistory(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetHandoverSigner(loadTestSigner(t))
	dep, deadToken := oldHandedOverDeployment(t, h)
	firedAt := dep.Result.HandoverFiredAt.Format(time.RFC3339)

	for name, serve := range map[string]http.HandlerFunc{
		"stream": h.StreamLogs,
		"events": h.GetDeploymentEvents,
	} {
		t.Run(name, func(t *testing.T) {
			body := readDeployment(t, serve, dep.ID)
			if strings.Contains(body, deadToken) || strings.Contains(body, "token=") {
				t.Errorf("the %s read hands out a stored hand-over link", name)
			}
			if !strings.Contains(body, PhaseHandoverReady) || !strings.Contains(body, firedAt) {
				t.Errorf("the %s read lost the fact that the hand-over fired at %s", name, firedAt)
			}
		})
	}
	stream := readDeployment(t, h.StreamLogs, dep.ID)
	if want := "event: handover-ready\ndata: {\"handoverFiredAt\":\"" + firedAt + "\"}\n"; !strings.Contains(stream, want) {
		t.Errorf("the stream does not carry %q", want)
	}
}

// TestHandoverLink_RecordReadMintsPerRead proves that the owner of an old
// record gets a link the Sovereign accepts, and no link when none can be fresh.
func TestHandoverLink_RecordReadMintsPerRead(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetHandoverSigner(loadTestSigner(t))
	dep, deadToken := oldHandedOverDeployment(t, h)

	body := readDeployment(t, h.GetDeployment, dep.ID)
	if strings.Contains(body, deadToken) {
		t.Errorf("the record read still holds the stored link")
	}
	var got struct {
		HandoverURL string `json:"handoverURL"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertLiveHandoverLink(t, h, got.HandoverURL)
	if persisted, err := json.Marshal(dep.toRecord().Result); err != nil || strings.Contains(string(persisted), "token=") {
		t.Errorf("a hand-over link is part of the record's result (err=%v)", err)
	}

	h.handoverSigner = nil
	if body := readDeployment(t, h.GetDeployment, dep.ID); strings.Contains(body, "handoverURL") {
		t.Errorf("a parent that cannot sign still serves a hand-over link")
	}
}

// TestHandoverLink_OnlyForTheOwner holds the rule that the right to read a
// record is not the right to its link: each reader here gets the record, and
// only the owner, on the parent, gets a link with it. A parent may be a
// Sovereign itself; what gives no link is a Sovereign's record of itself.
func TestHandoverLink_OnlyForTheOwner(t *testing.T) {
	const plain, parentSovereign, itself = "", "parent.example.test", handoverLinkFQDN
	owner := &auth.Claims{Email: "Owner@Example.test"}
	member := &auth.Claims{Email: "member@example.test"}
	admin := &auth.Claims{Email: "admin@example.test", Tier: "owner"}
	for _, c := range []struct {
		name        string
		ownFQDN     string
		recordOwner string
		reader      *auth.Claims
		want        bool
	}{
		{"parent, the owner", plain, handoverLinkOwner, owner, true},
		{"parent, no session", plain, handoverLinkOwner, nil, false},
		{"parent, record without an owner, admin", plain, "", admin, false},
		{"parent that is a Sovereign, the owner", parentSovereign, handoverLinkOwner, owner, true},
		{"parent that is a Sovereign, owned record, admin", parentSovereign, handoverLinkOwner, admin, false},
		{"parent that is a Sovereign, record without an owner, admin", parentSovereign, "", admin, false},
		{"parent that is a Sovereign, record without an owner, member", parentSovereign, "", member, false},
		{"Sovereign, record without an owner, member", itself, "", member, false},
		{"Sovereign, record without an owner, no address", itself, "", &auth.Claims{}, false},
		{"Sovereign, owned record, admin", itself, handoverLinkOwner, admin, false},
		{"Sovereign, the owner", itself, handoverLinkOwner, owner, false},
		{"Sovereign, name in capitals, the owner", strings.ToUpper(itself), handoverLinkOwner, owner, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", c.ownFQDN)
			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.SetHandoverSigner(loadTestSigner(t))
			dep, _ := oldHandedOverDeployment(t, h)
			dep.OwnerEmail = c.recordOwner

			record := readDeploymentAs(t, h.GetDeployment, dep.ID, c.reader)
			if got := strings.Contains(record, "token="); got != c.want {
				t.Errorf("the record read holds a link: %v, want %v", got, c.want)
			}

			dep.eventsCh, dep.done = make(chan provisioner.Event, 1), make(chan struct{})
			dep.eventsCh <- provisioner.Event{Phase: PhaseHandoverReady, Message: handoverlink.FiredPayload("")}
			close(dep.eventsCh)
			tail := readDeploymentAs(t, h.StreamLogs, dep.ID, c.reader)
			if got := strings.Contains(tail, "token="); got != c.want {
				t.Errorf("the live tail holds a link: %v, want %v", got, c.want)
			}
		})
	}
}

// TestHandoverLink_LiveTailMintsAtWriteTime proves that a page that is open
// while the hand-over fires still gets a working link, also when the event
// waited in the channel, and that the history does not keep it.
func TestHandoverLink_LiveTailMintsAtWriteTime(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.SetHandoverSigner(loadTestSigner(t))
	firedAt := time.Now().UTC().Add(-time.Hour)
	dep := &Deployment{
		ID:         "live-hand-over",
		Status:     "ready",
		StartedAt:  time.Now(),
		OwnerEmail: handoverLinkOwner,
		eventsCh:   make(chan provisioner.Event, 1),
		done:       make(chan struct{}),
		Request:    provisioner.Request{SovereignFQDN: handoverLinkFQDN},
		Result:     &provisioner.Result{SovereignFQDN: handoverLinkFQDN, HandoverFiredAt: &firedAt},
	}
	h.deployments.Store(dep.ID, dep)
	dep.eventsCh <- provisioner.Event{
		Time:    firedAt.Format(time.RFC3339),
		Phase:   PhaseHandoverReady,
		Level:   "info",
		Message: handoverlink.FiredPayload(firedAt.Format(time.RFC3339)),
	}
	close(dep.eventsCh)

	body := readDeployment(t, h.StreamLogs, dep.ID)
	_, rest, found := strings.Cut(body, "event: handover-ready\ndata: ")
	if !found {
		t.Fatalf("no handover-ready event on the live tail")
	}
	data, _, _ := strings.Cut(rest, "\n")
	var payload map[string]string
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		t.Fatalf("decode the live payload: %v", err)
	}
	assertLiveHandoverLink(t, h, payload["handoverURL"])
	expiresAt, err := time.Parse(time.RFC3339, payload["expiresAt"])
	if err != nil || !expiresAt.After(time.Now()) {
		t.Errorf("expiresAt = %q, want a time to come (err=%v)", payload["expiresAt"], err)
	}
}
