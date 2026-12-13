package suite

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// prdG11CronOf is the CronJob the chart renders for source id on schedule, with one part replaced.
func prdG11CronOf(id, schedule string, replace ...string) string {
	j := `{"metadata":{"name":"cortex-sync-` + id + `","labels":{"cortex.openova.io/source":"` + id + `"}},"spec":{"schedule":"` + schedule + `","timeZone":"Etc/UTC","concurrencyPolicy":"Forbid",
"jobTemplate":{"metadata":{"labels":{"app.kubernetes.io/managed-by":"flux"}},"spec":{"backoffLimit":0,"activeDeadlineSeconds":120,"template":{"metadata":{"labels":{"cortex.openova.io/role":"schedule"}},"spec":{"serviceAccountName":"cortex-schedule","automountServiceAccountToken":false,
"volumes":[{"name":"token","projected":{"sources":[{"serviceAccountToken":{"audience":"cortex-internal","expirationSeconds":600,"path":"token"}}]}}],
"containers":[{"name":"request-sync","args":["request-sync","--url=http://cortex-results.gate-prd-g11.svc:9091/internal/v1/sources/` + id + `/sync","--token-file=/var/run/cortex/token/token"]}]}}}}}}`
	return strings.NewReplacer(replace...).Replace(j)
}

// prdG11Cron is the CronJob the chart renders for the scheduled source, with one part replaced.
func prdG11Cron(replace ...string) string {
	return prdG11CronOf(prdG11Source, prdG11Schedule, replace...)
}

// prdG11Want fails the test when err is not nil and want is empty, or err does not hold want.
func prdG11Want(t *testing.T, fn string, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("%s: %v, want nil", fn, err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Fatalf("%s: %v, want an error with %q", fn, err, want)
	}
}

func TestPrdG11CronJob(t *testing.T) {
	for _, tc := range []struct {
		name, cron, want string
	}{
		{"the chart's CronJob", prdG11Cron(), ""},
		{"another schedule", prdG11Cron(`"schedule":"* * * * *"`, `"schedule":"0 * * * *"`), `schedule is "0 * * * *"`},
		{"the node's time zone", prdG11Cron(`"timeZone":"Etc/UTC",`, ``), `timeZone is ""`},
		{"runs side by side", prdG11Cron(`"Forbid"`, `"Allow"`), `concurrencyPolicy is "Allow"`},
		{"a retry", prdG11Cron(`"backoffLimit":0`, `"backoffLimit":3`), "backoffLimit is not 0"},
		{"no backoffLimit", prdG11Cron(`"backoffLimit":0,`, ``), "backoffLimit is not 0"},
		{"no deadline", prdG11Cron(`"activeDeadlineSeconds":120,`, ``), "no activeDeadlineSeconds"},
		{"another service account", prdG11Cron(`"cortex-schedule"`, `"cortex-fetch"`), `serviceAccountName is "cortex-fetch", want "cortex-schedule"`},
		{"the default service account", prdG11Cron(`"serviceAccountName":"cortex-schedule",`, ``), `serviceAccountName is "", want "cortex-schedule"`},
		{"the API token", prdG11Cron(`"automountServiceAccountToken":false`, `"automountServiceAccountToken":true`), "the API token is mounted"},
		{"the API token by default", prdG11Cron(`"automountServiceAccountToken":false,`, ``), "the API token is mounted"},
		{"a token for another audience", prdG11Cron(`"cortex-internal"`, `"api"`), `audience "api"`},
		{"a token for an hour", prdG11Cron(`"expirationSeconds":600`, `"expirationSeconds":3600`), "expires after 3600 seconds, want 600"},
		{"a token of the default life", prdG11Cron(`"expirationSeconds":600,`, ``), "expires after 0 seconds, want 600"},
		{"no projected token", prdG11Cron(`"serviceAccountToken":{"audience":"cortex-internal","expirationSeconds":600,"path":"token"}`, `"configMap":{"name":"x"}`), "no projected token"},
		{"another source's route", prdG11Cron(`/sources/scheduled/sync`, `/sources/other/sync`), "do not ask the schedule route"},
		{"another command", prdG11Cron(`"args":["request-sync",`, `"args":["serve",`), "do not ask the schedule route"},
		{"a second container", prdG11Cron(`"containers":[{"name":"request-sync"`, `"containers":[{"name":"x"},{"name":"request-sync"`), "2 containers"},
		{"no job template", prdG11Cron(`"jobTemplate"`, `"x"`), "backoffLimit is not 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prdG11Want(t, "prdG11CronJob", prdG11CronJob(prdG02Object(t, tc.cron), "cortex", prdG11Source, prdG11Schedule), tc.want)
		})
	}
}

func TestPrdG11Crons(t *testing.T) {
	all := func() []string {
		var l []string
		for _, s := range prdG11Sources {
			l = append(l, prdG11CronOf(s.id, s.schedule))
		}
		return l
	}
	for _, tc := range []struct {
		name  string
		crons []string
		found []string
		want  string
	}{
		{"one CronJob of each source", all(), []string{"held", "public", "scheduled"}, ""},
		{"a source with none", all()[:2], []string{"public", "scheduled"}, "source held has 0 CronJobs, want 1"},
		{"a source with two", append(all(), prdG11CronOf(prdG11Public, prdG11Schedule)), []string{"held", "scheduled"}, "source public has 2 CronJobs, want 1"},
		{"a source the check did not define", append(all(), prdG11CronOf("other", prdG11Schedule)), []string{"held", "public", "scheduled"}, `1 CronJobs of source "other"`},
		{"held on the schedule of every minute", append(all()[:2], prdG11CronOf(prdG11Held, prdG11Schedule)), []string{"held", "public", "scheduled"}, `schedule is "* * * * *", want "0 0 1 1 *"`},
		{"another release", all(), []string{"held", "public", "scheduled"}, `want "other-schedule"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var list []kube.Object
			for _, c := range tc.crons {
				list = append(list, prdG02Object(t, c))
			}
			release := "cortex"
			if tc.name == "another release" {
				release = "other"
			}
			crons, err := prdG11Crons(list, release)
			var found []string
			for id, cj := range crons {
				if cj.Str("metadata", "labels", "cortex.openova.io/source") != id {
					t.Fatalf("prdG11Crons maps %s to the CronJob %s", id, cj.Name())
				}
				found = append(found, id)
			}
			slices.Sort(found)
			if !slices.Equal(found, tc.found) {
				t.Fatalf("prdG11Crons found %v, want %v", found, tc.found)
			}
			prdG11Want(t, "prdG11Crons", err, tc.want)
		})
	}
}

func TestPrdG11Asked(t *testing.T) {
	job := func(owner, succeeded string) string {
		return `{"metadata":{"name":"j-` + owner + `","ownerReferences":[{"kind":"CronJob","name":"` + owner + `"}]},"status":{` + succeeded + `}}`
	}
	for _, tc := range []struct {
		name string
		jobs []string
		got  string
		want string
	}{
		{"a Job of the CronJob succeeded", []string{job("other", `"succeeded":1`), job("cron", `"succeeded":1`)}, "j-cron", ""},
		{"the Job still runs", []string{job("cron", `"active":1`)}, "", "of 1 Jobs of the CronJob cron none succeeded"},
		{"the Job failed", []string{job("cron", `"failed":1`)}, "", "none succeeded"},
		{"only another CronJob's Job succeeded", []string{job("other", `"succeeded":1`)}, "", "of 0 Jobs"},
		{"a Job owned by a Job", []string{strings.Replace(job("cron", `"succeeded":1`), `"kind":"CronJob"`, `"kind":"Job"`, 1)}, "", "of 0 Jobs"},
		{"no Job", nil, "", "of 0 Jobs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var jobs []kube.Object
			for _, j := range tc.jobs {
				jobs = append(jobs, prdG02Object(t, j))
			}
			got, err := prdG11Asked(jobs, "cron")
			if got != tc.got {
				t.Fatalf("prdG11Asked is %q, want %q", got, tc.got)
			}
			prdG11Want(t, "prdG11Asked", err, tc.want)
		})
	}
}

func TestPrdG11Failed(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		done       bool
		want       string
	}{
		{"refused as not public", `{"items":[{"id":"scheduled","state":"error","documents":0,"lastError":"refused by rule 3: address-not-public: 10.96.0.1"}]}`, true, ""},
		{"still syncing", `{"items":[{"id":"scheduled","state":"syncing","documents":0}]}`, false, `state "syncing"`},
		{"never synced", `{"items":[{"id":"scheduled","state":"idle","documents":0}]}`, false, `state "idle"`},
		{"failed for another reason", `{"items":[{"id":"scheduled","state":"error","documents":0,"lastError":"connect: connection refused"}]}`, true, "does not name address-not-public"},
		{"failed with no reason", `{"items":[{"id":"scheduled","state":"error","documents":0}]}`, true, "does not name address-not-public"},
		{"documents after the refusal", `{"items":[{"id":"scheduled","state":"error","documents":1,"lastError":"address-not-public"}]}`, true, "holds 1 documents"},
		{"no such source", `{"items":[{"id":"other","state":"error"}]}`, false, "lists no source scheduled"},
		{"not JSON", `<html>`, false, "not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := prdG11Failed([]byte(tc.body), "scheduled")
			if done != tc.done {
				t.Fatalf("prdG11Failed done %v, want %v", done, tc.done)
			}
			prdG11Want(t, "prdG11Failed", err, tc.want)
		})
	}
}

func TestPrdG11Synced(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		done       bool
		want       string
	}{
		{"synced with documents", `{"items":[{"id":"public","state":"idle","documents":1,"lastSyncAt":"2026-12-13T10:00:00Z","lastError":null}]}`, true, ""},
		{"never synced", `{"items":[{"id":"public","state":"idle","documents":0,"lastSyncAt":null}]}`, false, `state "idle" and has not been synced yet`},
		{"syncing", `{"items":[{"id":"public","state":"syncing","documents":0}]}`, false, `state "syncing"`},
		{"synced before and syncing again", `{"items":[{"id":"public","state":"syncing","documents":1,"lastSyncAt":"2026-12-13T10:00:00Z"}]}`, false, `state "syncing"`},
		{"failed", `{"items":[{"id":"public","state":"error","documents":0,"lastError":"timeout"}]}`, true, `source public failed: "timeout"`},
		{"synced with an error left", `{"items":[{"id":"public","state":"idle","documents":1,"lastSyncAt":"2026-12-13T10:00:00Z","lastError":"x"}]}`, true, `holds the last error "x"`},
		{"synced with no document", `{"items":[{"id":"public","state":"idle","documents":0,"lastSyncAt":"2026-12-13T10:00:00Z"}]}`, true, "synced with no document"},
		{"no such source", `{"items":[{"id":"scheduled","state":"idle","documents":1,"lastSyncAt":"2026-12-13T10:00:00Z"}]}`, false, "lists no source public"},
		{"not JSON", `<html>`, false, "not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := prdG11Synced([]byte(tc.body), "public")
			if done != tc.done {
				t.Fatalf("prdG11Synced done %v, want %v", done, tc.done)
			}
			prdG11Want(t, "prdG11Synced", err, tc.want)
		})
	}
}

func TestPrdG11Untouched(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"never synced", `{"items":[{"id":"held","state":"idle","documents":0,"lastSyncAt":null,"lastError":null}]}`, ""},
		{"syncing", `{"items":[{"id":"held","state":"syncing","documents":0}]}`, `in state "syncing", want idle`},
		{"synced", `{"items":[{"id":"held","state":"idle","documents":1,"lastSyncAt":"2026-12-13T10:00:00Z"}]}`, "was synced at 2026-12-13T10:00:00Z, holds 1 documents"},
		{"failed", `{"items":[{"id":"held","state":"error","documents":0,"lastError":"timeout"}]}`, `holds the last error "timeout"`},
		{"no such source", `{"items":[]}`, "lists no source held"},
		{"not JSON", `refused`, "not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prdG11Want(t, "prdG11Untouched", prdG11Untouched([]byte(tc.body), "held"), tc.want)
		})
	}
}

func TestPrdG11Text(t *testing.T) {
	result := func(source, text string) string {
		b, _ := json.Marshal(map[string]any{"documentId": "d", "sourceId": source, "title": "t", "uri": "https://example.com/",
			"chunk": map[string]any{"id": "c", "text": text, "page": 0, "score": 0.5}})
		return string(b)
	}
	body := func(results ...string) string { return `{"results":[` + strings.Join(results, ",") + `]}` }
	for _, tc := range []struct {
		name, body, want string
	}{
		{"the page's text", body(result("public", "Example Domain\n\nThis domain is for use in documentation examples.")), ""},
		{"the text in a second passage", body(result("public", "More information"), result("public", "Example Domain")), ""},
		{"a passage with a tag", body(result("public", "<h1>Example Domain</h1>")), `holds markup "<h"`},
		{"a passage with a closing tag", body(result("public", "Example Domain</title>")), `holds markup "</"`},
		{"a passage with a comment", body(result("public", "<!-- x --> Example Domain")), `holds markup "<!"`},
		{"a comparison is not markup", body(result("public", "Example Domain: a < b")), ""},
		{"another source's passage", body(result("public", "Example Domain"), result("scheduled", "x")), `a result of source "scheduled"`},
		{"no passage holds the text", body(result("public", "Another page")), `no passage of source public holds "Example Domain"`},
		{"no result", body(), "no passage of source public"},
		{"not JSON", `refused`, "POST /v1/search is not JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prdG11Want(t, "prdG11Text", prdG11Text([]byte(tc.body), "public", prdG11Phrase), tc.want)
		})
	}
}

func TestPrdG11Cross(t *testing.T) {
	cj := prdG02Object(t, prdG11Cron())
	manifest, err := prdG11Cross(cj, "cortex-sync-scheduled-cross", prdG11Source, prdG11Held)
	if err != nil {
		t.Fatalf("prdG11Cross: %v", err)
	}
	job := prdG02Object(t, manifest)
	if job.Str("apiVersion") != "batch/v1" || job.Str("kind") != "Job" || job.Name() != "cortex-sync-scheduled-cross" {
		t.Fatalf("prdG11Cross is not the Job cortex-sync-scheduled-cross: %s", manifest)
	}
	if got := job.Str("metadata", "labels", "app.kubernetes.io/managed-by"); got != "flux" {
		t.Fatalf("the Job carries the label managed-by %q, want the job template's flux", got)
	}
	pod := kube.Object(job.Get("spec", "template", "spec").(map[string]any))
	if pod.Str("serviceAccountName") != "cortex-schedule" || job.Str("spec", "template", "metadata", "labels", "cortex.openova.io/role") != "schedule" {
		t.Fatalf("the Job does not run as the schedule's pod: %s", manifest)
	}
	args, _ := pod.Objects("containers")[0].Get("args").([]any)
	want := "--url=http://cortex-results.gate-prd-g11.svc:9091/internal/v1/sources/held/sync"
	if !slices.Contains(args, any(want)) || slices.Contains(args, any(strings.Replace(want, "held", "scheduled", 1))) {
		t.Fatalf("the Job's arguments are %v, want %s instead of the route of scheduled", args, want)
	}
	if again, _ := cj.Get("spec", "jobTemplate", "spec", "template", "spec", "containers").([]any)[0].(map[string]any)["args"].([]any); !slices.Contains(again, any(strings.Replace(want, "held", "scheduled", 1))) {
		t.Fatalf("prdG11Cross changed the CronJob's own arguments to %v", again)
	}
	for _, tc := range []struct{ name, cron, want string }{
		{"no job template", prdG11Cron(`"jobTemplate"`, `"x"`), "has no job template"},
		{"another source's route", prdG11Cron(`/sources/scheduled/sync`, `/sources/other/sync`), "has 0 arguments --url= of the schedule route of scheduled"},
		{"two routes", prdG11Cron(`"--token-file`, `"--url=http://x/internal/v1/sources/scheduled/sync","--token-file`), "has 2 arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prdG11Cross(prdG02Object(t, tc.cron), "x", prdG11Source, prdG11Held)
			prdG11Want(t, "prdG11Cross", err, tc.want)
		})
	}
}

func TestPrdG11Ended(t *testing.T) {
	for _, tc := range []struct {
		name, job string
		done      bool
		want      string
	}{
		{"refused", `{"metadata":{"name":"j"},"status":{"failed":1}}`, true, ""},
		{"taken", `{"metadata":{"name":"j"},"status":{"succeeded":1}}`, true, "the Job j succeeded"},
		{"running", `{"metadata":{"name":"j"},"status":{"active":1}}`, false, "the Job j has not ended"},
		{"not started", `{"metadata":{"name":"j"}}`, false, "has not ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := prdG11Ended(prdG02Object(t, tc.job))
			if done != tc.done {
				t.Fatalf("prdG11Ended done %v, want %v", done, tc.done)
			}
			prdG11Want(t, "prdG11Ended", err, tc.want)
		})
	}
}

func TestPrdG11Fetches(t *testing.T) {
	job := func(name string, urls ...string) kube.Object {
		args := []string{"--connector=web"}
		for _, u := range urls {
			args = append(args, "--url="+u)
		}
		b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": name},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "fetch", "args": args}}}}}})
		return prdG02Object(t, string(b))
	}
	jobs := []kube.Object{job("a", prdG11PublicPage), job("b", prdG11Page, prdG11HeldPage), job("c", prdG11HeldPage+"x")}
	if got := prdG11Fetches(jobs, prdG11HeldPage); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("prdG11Fetches is %v, want [b]", got)
	}
	if got := prdG11Fetches(jobs[:1], prdG11HeldPage); len(got) != 0 {
		t.Fatalf("prdG11Fetches is %v, want none", got)
	}
}

func TestPrdSyncValues(t *testing.T) {
	v := prdSyncValues(1024)
	sources, _ := v["sources"].([]any)
	if len(sources) != len(prdG11Sources) {
		t.Fatalf("%d sources, want %d", len(sources), len(prdG11Sources))
	}
	for i, want := range prdG11Sources {
		src := kube.Object(sources[i].(map[string]any))
		if got := src.Str("id"); got != want.id {
			t.Fatalf("source %d is %q, want %q", i, got, want.id)
		}
		if got := src.Str("connector", "type"); got != "web" {
			t.Fatalf("the connector of %s is %q, want web", want.id, got)
		}
		if got := src.Str("connector", "schedule"); got != want.schedule {
			t.Fatalf("the schedule of %s is %q, want %q", want.id, got, want.schedule)
		}
		if urls, _ := src.Get("connector", "web", "urls").([]string); len(urls) != 1 || urls[0] != want.page {
			t.Fatalf("the pages of %s are %v, want [%s]", want.id, urls, want.page)
		}
		if managers, _ := src.Get("access", "managers").([]string); len(managers) != 1 || managers[0] != prdPrincipal("manager") {
			t.Fatalf("the managers of %s are %v, want the manager", want.id, managers)
		}
	}
	if got := prdG11Sources[2].schedule; got != prdG11Yearly {
		t.Fatalf("the schedule of %s is %q, want the yearly %q", prdG11Held, got, prdG11Yearly)
	}
}
