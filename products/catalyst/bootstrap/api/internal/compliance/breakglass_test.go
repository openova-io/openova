package compliance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// The break-glass uses of route R18 (CMP-152): each region's own count, the
// uses whose region is not known beside the regions, and not known with its
// reason (never 0) whatever the region's cache.

// useSource is a read model of the uses.
type useSource struct {
	uses    map[string]int
	since   time.Time
	unknown string
}

func (s useSource) Uses() (map[string]int, time.Time) { return s.uses, s.since }
func (s useSource) Unknown() string                   { return s.unknown }

// withUses is the rig's routes with the uses of src.
func withUses(g rig, src compliance.BreakGlassSource) rig {
	r := chi.NewRouter()
	compliance.Register(r, compliance.Deps{Target: func(*http.Request) (compliance.Target, bool) {
		return compliance.Target{Cluster: "c1", Model: g.model, Stream: g.stream, Clusters: func() []string { return []string{"c1", "c2"} }, BreakGlass: src}, true
	}})
	g.router = r
	return g
}

// useAnswer reads an answer of the uses: the number, or not known with the reason.
func useAnswer(t *testing.T, v any) string {
	t.Helper()
	m, _ := v.(map[string]any)
	switch uses, reason := m["uses"], m["reason"]; {
	case m == nil:
		return "absent"
	case uses == nil && reason != "":
		return fmt.Sprint("not known: ", reason)
	case uses != nil && reason == "":
		return fmt.Sprint(uses)
	default:
		return fmt.Sprintf("a number %v and a reason %q", uses, reason)
	}
}

func TestR18CountsEachRegionsOwnBreakGlassUses(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	since := time.Date(2026, 11, 22, 13, 0, 0, 0, time.FixedZone("+04", 4*3600))
	notKnown := "not known: "
	sources := []struct {
		name                          string
		src                           compliance.BreakGlassSource
		c1, c2, regionNotKnown, since string
	}{
		{"the API reads no NATS", nil, "not known: " + compliance.ReasonBreakGlassNotRead, "not known: " + compliance.ReasonBreakGlassNotRead, "not known: " + compliance.ReasonBreakGlassNotRead, "<nil>"},
		{"not read yet", useSource{unknown: "The audit events have not been read from the stream yet"}, notKnown + "The audit events have not been read from the stream yet", notKnown + "The audit events have not been read from the stream yet", notKnown + "The audit events have not been read from the stream yet", "<nil>"},
		{"behind, with the last count", useSource{uses: map[string]int{"c1": 2}, since: since, unknown: "The reading has not reached the last 3 audit events of the stream yet"}, notKnown + "The reading has not reached the last 3 audit events of the stream yet", notKnown + "The reading has not reached the last 3 audit events of the stream yet", notKnown + "The reading has not reached the last 3 audit events of the stream yet", "<nil>"},
		{"no reading complete and no reason", useSource{}, notKnown + compliance.ReasonBreakGlassNoReading, notKnown + compliance.ReasonBreakGlassNoReading, notKnown + compliance.ReasonBreakGlassNoReading, "<nil>"},
		{"known, none", useSource{uses: map[string]int{}, since: since}, "0", "0", "0", "2026-11-22T09:00:00Z"},
		{"known, in each region and none known", useSource{uses: map[string]int{"c1": 2, "c2": 1, "": 1, "other": 4}, since: since}, "2", "1", "1", "2026-11-22T09:00:00Z"},
		{"known, only in the other region", useSource{uses: map[string]int{"c2": 3}, since: since}, "0", "3", "0", "2026-11-22T09:00:00Z"},
	}
	for _, c := range []cell{
		{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh", own: true},
		{held: false, reports: "not-listed"},
		{held: true, modelListed: false, workload: "absent", reports: "old"},
	} {
		g := newRig(t, c, now)
		for _, s := range sources {
			code, body := withUses(g, s.src).get(t, "/clusters")
			r1, r2 := row(body["items"], "cluster", "c1"), row(body["items"], "cluster", "c2")
			total, _ := body["breakGlass"].(map[string]any)
			if code != http.StatusOK || r1 == nil || r2 == nil || total == nil {
				t.Fatalf("%s, %s: R18 HTTP %d %v", c, s.name, code, body)
			}
			got := [4]string{useAnswer(t, r1["breakGlass"]), useAnswer(t, r2["breakGlass"]), useAnswer(t, total["regionNotKnown"]), fmt.Sprint(total["since"])}
			if want := [4]string{s.c1, s.c2, s.regionNotKnown, s.since}; got != want {
				t.Errorf("%s, %s: c1, c2, region not known, since %q; want %q", c, s.name, got, want)
			}
		}
	}
}

// strip drops the break-glass answers from a body of R18.
func strip(body map[string]any) map[string]any {
	delete(body, "breakGlass")
	items, _ := body["items"].([]any)
	for _, it := range items {
		delete(it.(map[string]any), "breakGlass")
	}
	return body
}

// Never scored: no score, state, tone or order of any route reads the uses.
func TestNoAnswerReadsTheBreakGlassUses(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, c := range []cell{
		{held: true, modelListed: true, model: true, workloadListed: true, workload: "ready", reports: "fresh", own: true},
		{held: true, modelListed: true, model: true, workloadListed: true, workload: "not-ready", reports: "old"},
	} {
		g := newRig(t, c, now)
		answers := map[string]string{}
		for _, src := range []compliance.BreakGlassSource{nil, useSource{uses: map[string]int{}, since: now}, useSource{uses: map[string]int{"c1": 40, "c2": 9, "": 3}, since: now}, useSource{unknown: "x"}} {
			h := withUses(g, src)
			for _, path := range []string{"/posture", "/posture?scope=region&scopeId=c2", "/checks", "/findings", "/subjects", "/frameworks", "/clusters"} {
				rec := httptest.NewRecorder()
				h.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/s1/compliance"+path, nil))
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("%s %s: %v", c, path, err)
				}
				out, _ := json.Marshal(strip(body))
				if was, seen := answers[path]; seen && was != string(out) {
					t.Errorf("%s: %s changes with the uses %v:\n%s\nwas\n%s", c, path, src, out, was)
				}
				answers[path] = string(out)
			}
		}
	}
}
