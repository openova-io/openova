package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
)

// catalystAPI is the account that may send a disposition in these tests.
const catalystAPI = "system:serviceaccount:catalyst-system:catalyst-api-cutover-driver"

// reviewer is the reviewer catalyst-api names in by.
const reviewer = "rana@omani.homes"

// modelFinding is a finding of the model; doneFinding has a disposition.
var (
	modelFinding = accessv1.ReviewFinding{ID: "model-9", RuleID: ModelRuleID, Severity: "high", OffsetSeconds: 9, Clock: accessv1.ClockRecording, Evidence: "terminal", Source: "model", Action: "none", Excerpt: "rm -rf"}
	doneFinding  = accessv1.ReviewFinding{ID: "history-wiped-7", RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 7, Clock: accessv1.ClockSession, Evidence: "keys", Source: "rule", Action: "none", Excerpt: "history -c",
		Disposition: &accessv1.FindingDisposition{By: "omar@omani.homes", At: metav1.NewTime(t0.Add(-fiveMinutes)), Decision: "confirmed"}}
)

// fiveMinutes is how long after t0 the reviewer disposes.
const fiveMinutes = 5 * time.Minute

// disposeOn is the internal port on the rig's broker with acme/s-2 holding a
// rule finding, a model finding and a disposed finding; the token api is
// catalyst-api's, other another account's, twin an account of catalyst-api's
// name in another namespace, down an API server that does not answer, and any
// other token is of no audience.
func disposeOn(t *testing.T) (*rig, *Internal) {
	t.Helper()
	g := newRig(t)
	g.put(reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStateReviewed, Verdict: "high", Findings: []accessv1.ReviewFinding{ruleFinding, modelFinding, doneFinding}}))
	h := &Internal{Reader: g.c, Signals: NewSignals(), Broker: g.b, Disposer: catalystAPI, Authenticate: func(_ context.Context, token string) (string, error) {
		switch token {
		case "api":
			return catalystAPI, nil
		case "other":
			return "system:serviceaccount:acme:default", nil
		case "twin":
			return "system:serviceaccount:acme:catalyst-api-cutover-driver", nil
		case "down":
			return "", errors.New("the API server does not answer")
		}
		return "", errUnauthenticated
	}}
	return g, h
}

// disposeDo is one request to the internal port with the bearer token given.
func disposeDo(h *Internal, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// of is the disposition route of the finding id of acme/s-2.
func of(id string) string { return "/internal/v1/sessions/acme/s-2/findings/" + id + "/disposition" }

// same compares findings, a disposition's time as an instant: the fake
// client reads a time back in the local zone.
func same(a, b []accessv1.ReviewFinding) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		dx, dy := x.Disposition, y.Disposition
		x.Disposition, y.Disposition = nil, nil
		if x != y || !sameDisposition(dx, dy) {
			return false
		}
	}
	return true
}

// sameDisposition is same for one disposition.
func sameDisposition(a, b *accessv1.FindingDisposition) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.By == b.By && a.Decision == b.Decision && a.Comment == b.Comment && a.At.Equal(&b.At)
}

// TestInternal_DispositionRefused: who may dispose, of what, with what body.
// A refusal sends no event and writes nothing.
func TestInternal_DispositionRefused(t *testing.T) {
	ok := `{"by": "` + reviewer + `", "decision": "confirmed", "comment": "seen in the recording"}`
	for _, c := range []struct {
		name, method, path, token, body string
		status                          int
		code                            string
	}{
		{"GET", "GET", of(ruleFinding.ID), "api", ok, 405, "method-not-allowed"},
		{"no bearer token", "POST", of(ruleFinding.ID), "", ok, 401, "unauthenticated"},
		{"a token of no audience", "POST", of(ruleFinding.ID), "stranger", ok, 401, "unauthenticated"},
		{"another account", "POST", of(ruleFinding.ID), "other", ok, 403, "not-disposer"},
		{"catalyst-api's account name in another namespace", "POST", of(ruleFinding.ID), "twin", ok, 403, "not-disposer"},
		{"an API server that does not answer", "POST", of(ruleFinding.ID), "down", ok, 503, "unavailable"},
		{"an unknown field", "POST", of(ruleFinding.ID), "api", `{"by": "` + reviewer + `", "decision": "confirmed", "at": "now"}`, 400, "bad-body"},
		{"another decision", "POST", of(ruleFinding.ID), "api", `{"by": "` + reviewer + `", "decision": "approved"}`, 400, "bad-body"},
		{"no reviewer", "POST", of(ruleFinding.ID), "api", `{"by": "", "decision": "dismissed"}`, 400, "bad-body"},
		{"a reviewer name too long", "POST", of(ruleFinding.ID), "api", `{"by": "` + strings.Repeat("r", 255) + `", "decision": "dismissed"}`, 400, "bad-body"},
		{"a comment of 301 characters", "POST", of(ruleFinding.ID), "api", `{"by": "` + reviewer + `", "decision": "dismissed", "comment": "` + strings.Repeat("é", 301) + `"}`, 400, "bad-body"},
		{"no body", "POST", of(ruleFinding.ID), "api", ``, 400, "bad-body"},
		{"no such session", "POST", "/internal/v1/sessions/acme/s-9/findings/" + ruleFinding.ID + "/disposition", "api", ok, 404, "not-found"},
		{"a session of another namespace", "POST", "/internal/v1/sessions/beta/s-2/findings/" + ruleFinding.ID + "/disposition", "api", ok, 404, "not-found"},
		{"no such finding", "POST", of("history-wiped-99"), "api", ok, 404, "not-found"},
		{"an id of no finding's form", "POST", of("a/b"), "api", ok, 404, "not-found"},
		{"the subject of the session", "POST", of(ruleFinding.ID), "api", `{"by": "JANE.ROE@example.org", "decision": "dismissed"}`, 403, "own-session"},
		{"a finding disposed already", "POST", of(doneFinding.ID), "api", ok, 409, "disposed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, h := disposeOn(t)
			w := disposeDo(h, c.method, c.path, c.token, c.body)
			if code := failOf(t, w, c.status); code != c.code {
				t.Fatalf("%s, want %s: %s", code, c.code, w.Body.String())
			}
			if c.status == 401 && !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), `Bearer realm="access-disposition"`) {
				t.Fatalf("no challenge: %q", w.Header().Get("WWW-Authenticate"))
			}
			if sent := g.ev.data(events.SubjectFindingDisposed); len(sent) != 0 {
				t.Fatalf("an event was sent: %v", sent)
			}
			if st := reviewOf(t, g, "s-2"); !same(st.Findings, []accessv1.ReviewFinding{ruleFinding, modelFinding, doneFinding}) {
				t.Fatalf("the findings changed: %+v", st.Findings)
			}
		})
	}
}

// TestInternal_DispositionNotServed: no broker yet, or no account named,
// and no one disposes.
func TestInternal_DispositionNotServed(t *testing.T) {
	ok := `{"by": "` + reviewer + `", "decision": "confirmed"}`
	_, h := disposeOn(t)
	h.Disposer = ""
	if code := failOf(t, disposeDo(h, "POST", of(ruleFinding.ID), "api", ok), 403); code != "not-disposer" {
		t.Fatalf("no account named: %s", code)
	}
	h.Disposer, h.Broker = catalystAPI, nil
	if code := failOf(t, disposeDo(h, "POST", of(ruleFinding.ID), "api", ok), 503); code != "unavailable" {
		t.Fatalf("no broker: %s", code)
	}
}

// TestInternal_DispositionTokenReview: without Authenticate the API server
// reviews the token for the audience access-disposition, and a token of
// another audience or one it does not authenticate is refused with 401.
func TestInternal_DispositionTokenReview(t *testing.T) {
	g, h := disposeOn(t)
	h.Authenticate = nil
	var asked [][]string
	g.b.Client = interceptor.NewClient(g.c, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
		tr, ok := o.(*authenticationv1.TokenReview)
		if !ok {
			return c.Create(ctx, o, opts...)
		}
		asked = append(asked, tr.Spec.Audiences)
		switch tr.Spec.Token {
		case "api":
			// The API server answers with the audiences asked for.
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: tr.Spec.Audiences, User: authenticationv1.UserInfo{Username: catalystAPI}}
		case "wrongaud":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"https://kubernetes.default.svc"}, User: authenticationv1.UserInfo{Username: catalystAPI}}
		case "unauthenticated":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: false, Audiences: []string{DispositionAudience}, User: authenticationv1.UserInfo{Username: catalystAPI}}
		}
		return nil
	}})
	ok := `{"by": "` + reviewer + `", "decision": "confirmed"}`
	for _, token := range []string{"wrongaud", "unauthenticated"} {
		w := disposeDo(h, "POST", of(ruleFinding.ID), token, ok)
		if code := failOf(t, w, 401); code != "unauthenticated" {
			t.Fatalf("%s: %s", token, code)
		}
	}
	if sent := g.ev.data(events.SubjectFindingDisposed); len(sent) != 0 {
		t.Fatalf("an event was sent for a refused token: %v", sent)
	}
	if w := disposeDo(h, "POST", of(ruleFinding.ID), "api", ok); w.Code != http.StatusNoContent {
		t.Fatalf("catalyst-api's token: %d %s", w.Code, w.Body.String())
	}
	if want := [][]string{{DispositionAudience}, {DispositionAudience}, {DispositionAudience}}; !reflect.DeepEqual(asked, want) {
		t.Fatalf("the reviews asked for %v, want %v", asked, want)
	}
}

// TestInternal_Disposition: the disposition is announced, then written, once.
func TestInternal_Disposition(t *testing.T) {
	g, h := disposeOn(t)
	g.clk.Advance(fiveMinutes)
	comment := strings.Repeat("é", 300)
	body := `{"by": "` + reviewer + `", "decision": "dismissed", "comment": "` + comment + `"}`
	if w := disposeDo(h, "POST", of(modelFinding.ID), "api", body); w.Code != http.StatusNoContent {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	want := modelFinding
	want.Disposition = &accessv1.FindingDisposition{By: reviewer, At: metav1.NewTime(t0.Add(fiveMinutes)), Decision: "dismissed", Comment: comment}
	st := reviewOf(t, g, "s-2")
	if !same(st.Findings, []accessv1.ReviewFinding{ruleFinding, want, doneFinding}) {
		t.Fatalf("the findings: %+v", st.Findings)
	}
	if !reflect.DeepEqual(g.log, []string{"send " + events.SubjectFindingDisposed}) {
		t.Fatalf("the log: %q", g.log)
	}
	b, _ := json.Marshal(g.ev.data(events.SubjectFindingDisposed))
	var sent []struct {
		ID string `json:"@id"`
		events.FindingDisposed
	}
	wantEv := events.FindingDisposed{SessionUID: "uid-s-2", Namespace: "acme", Session: "s-2", FindingID: "model-9", By: reviewer, Decision: "dismissed"}
	if json.Unmarshal(b, &sent) != nil || len(sent) != 1 || sent[0].ID != "uid-s-2/disposition/model-9" || sent[0].FindingDisposed != wantEv || strings.Contains(string(b), "é") {
		t.Fatalf("the events: %s", b)
	}
	if code := failOf(t, disposeDo(h, "POST", of(modelFinding.ID), "api", body), 409); code != "disposed" {
		t.Fatalf("the same again: %s", code)
	}
	if n := len(g.ev.data(events.SubjectFindingDisposed)); n != 1 {
		t.Fatalf("%d events, want 1", n)
	}
}

// TestInternal_DispositionNotWritten: an announce that fails writes nothing,
// and what changes between the read and the write is not overwritten.
func TestInternal_DispositionNotWritten(t *testing.T) {
	body := `{"by": "` + reviewer + `", "decision": "confirmed"}`
	t.Run("the announce fails", func(t *testing.T) {
		g, h := disposeOn(t)
		g.ev.fail[events.SubjectFindingDisposed] = errors.New("no stream")
		if code := failOf(t, disposeDo(h, "POST", of(ruleFinding.ID), "api", body), 503); code != "unavailable" {
			t.Fatalf("%s", code)
		}
		if st := reviewOf(t, g, "s-2"); st.Findings[0].Disposition != nil {
			t.Fatalf("written although not announced: %+v", st.Findings[0])
		}
	})
	for _, c := range []struct {
		name   string
		change func(g *rig)
		status int
		code   string
		want   *accessv1.FindingDisposition
	}{
		{"the session is replaced by one of the same name", func(g *rig) {
			s := reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStateReviewed, Findings: []accessv1.ReviewFinding{ruleFinding}})
			s.UID = types.UID("uid-s-2-again")
			g.put(s)
		}, 404, "not-found", nil},
		{"another reviewer disposes first", func(g *rig) {
			s := reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStateReviewed, Findings: []accessv1.ReviewFinding{ruleFinding}})
			s.Status.Review.Findings[0].Disposition = &accessv1.FindingDisposition{By: "omar@omani.homes", At: metav1.NewTime(t0), Decision: "dismissed"}
			g.put(s)
		}, 409, "disposed", &accessv1.FindingDisposition{By: "omar@omani.homes", At: metav1.NewTime(t0), Decision: "dismissed"}},
		{"the finding is gone", func(g *rig) {
			g.put(reviewing("s-2", &accessv1.ReviewStatus{State: accessv1.ReviewStateReviewed, Findings: []accessv1.ReviewFinding{modelFinding}}))
		}, 404, "not-found", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, h := disposeOn(t)
			g.b.Events = &sendThen{sender: g.ev, then: func() { c.change(g) }, n: 1}
			if code := failOf(t, disposeDo(h, "POST", of(ruleFinding.ID), "api", body), c.status); code != c.code {
				t.Fatalf("%s", code)
			}
			st := reviewOf(t, g, "s-2")
			if f := findingOf(&accessv1.AccessSession{Status: accessv1.AccessSessionStatus{Review: st}}, ruleFinding.ID); f != nil && !sameDisposition(f.Disposition, c.want) {
				t.Fatalf("the disposition: %+v", f.Disposition)
			}
		})
	}
}
