package httpapi

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

const scheduleSA = "system:serviceaccount:org-acme:cortex-schedule"

// scheduleToken is a projected token of the schedule service account in a pod of the CronJob
// cronJob; more overrides its claims.
func scheduleToken(t *testing.T, f *fixture, cronJob string, more map[string]any) string {
	t.Helper()
	claims := map[string]any{"aud": []string{FetchAudience}, "sub": scheduleSA, "groups": nil,
		"kubernetes.io": map[string]any{"namespace": "org-acme", "pod": map[string]string{"name": cronJob + "-29412360-q8x2m"}}}
	for k, v := range more {
		claims[k] = v
	}
	return f.token(t, claims)
}

// TestCronJobName: the route names a source's CronJob as the chart does, within 52 characters.
func TestCronJobName(t *testing.T) {
	if got := CronJobName("cortex-sync-", "docs"); got != "cortex-sync-46b42b4229" {
		t.Errorf("CronJobName(docs) = %q", got)
	}
	if got := CronJobName("cortex-sync-", strings.Repeat("a", 41)); len(got) != len("cortex-sync-")+10 {
		t.Errorf("the name of a 41-character id: %q", got)
	}
}

// TestScheduleRoute: only a pod of a source's own CronJob, holding the schedule service account's
// token for the internal audience, starts the source's sync; every other caller gets the same
// opaque 403, counted by check, and the public router does not serve the route at all.
func TestScheduleRoute(t *testing.T) {
	r := newResultsFixture(t, 10)
	logs := &bytes.Buffer{}
	x := &Schedule{Auth: r.x.Auth, Syncs: r.store, Subject: scheduleSA, Prefix: "cortex-sync-", Log: slog.New(slog.NewJSONHandler(logs, nil))}
	site, hr, nothing := CronJobName(x.Prefix, "site"), CronJobName(x.Prefix, "hr"), CronJobName(x.Prefix, "nothing")
	own := scheduleToken(t, r.fixture, site, nil)
	for _, c := range []struct {
		what, source, token string
		code                int
		body                string
	}{
		{"no token", "site", "", http.StatusForbidden, `"refused"`},
		{"a token of the product audience", "site", scheduleToken(t, r.fixture, site, map[string]any{"aud": []string{"cortex"}}), http.StatusForbidden, `"refused"`},
		{"a token of the fetch service account", "site", scheduleToken(t, r.fixture, site, map[string]any{"sub": fetchSA}), http.StatusForbidden, `"refused"`},
		{"a token bound to no pod", "site", scheduleToken(t, r.fixture, site, map[string]any{"kubernetes.io": map[string]any{"namespace": "org-acme"}}), http.StatusForbidden, `"refused"`},
		{"the schedule of another source", "site", scheduleToken(t, r.fixture, hr, nil), http.StatusForbidden, `"refused"`},
		{"the source's own schedule", "site", own, http.StatusAccepted, `"jobId":"job-sync-site"`},
		{"the source's own schedule again", "site", own, http.StatusConflict, `"sync-running"`},
		{"the schedule of a source that takes uploads", "hr", scheduleToken(t, r.fixture, hr, nil), http.StatusConflict, `"not-a-fetched-source"`},
		{"the schedule of a source that is gone", "nothing", scheduleToken(t, r.fixture, nothing, nil), http.StatusNotFound, `"not-found"`},
		{"the schedule of a source whose credential is no secret of its namespace", "locked",
			scheduleToken(t, r.fixture, CronJobName(x.Prefix, "locked"), nil), http.StatusConflict, `"bad-credential"`},
		{"the schedule of a source whose run the database does not open", "broken",
			scheduleToken(t, r.fixture, CronJobName(x.Prefix, "broken"), nil), http.StatusInternalServerError, `"internal"`},
	} {
		w := r.call(t, x.Handler(), http.MethodPost, "/internal/v1/sources/"+c.source+"/sync", c.token, "")
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s: %d %s, want %d %s", c.what, w.Code, w.Body, c.code, c.body)
		}
	}
	if len(r.store.syncing) != 1 || !r.store.syncing["site"] {
		t.Errorf("runs opened: %v, want only the scheduled web source's", r.store.syncing)
	}
	var m bytes.Buffer
	x.WriteMetrics(&m)
	for _, line := range []string{`cortex_schedule_sync_refused_total{reason="token"} 2`, `cortex_schedule_sync_refused_total{reason="subject"} 1`,
		`cortex_schedule_sync_refused_total{reason="pod"} 2`} {
		if !strings.Contains(m.String(), line) {
			t.Errorf("metrics lack %s:\n%s", line, m.String())
		}
	}
	if strings.Contains(logs.String(), own) {
		t.Error("a token reached the log")
	}
	for _, token := range []string{own, r.token(t, nil)} {
		if w := r.call(t, r.srv.Handler(), http.MethodPost, "/internal/v1/sources/repo/sync", token, ""); w.Code < 400 || r.store.syncing["repo"] {
			t.Errorf("the public router served the schedule route: %d %s", w.Code, w.Body)
		}
	}
}
