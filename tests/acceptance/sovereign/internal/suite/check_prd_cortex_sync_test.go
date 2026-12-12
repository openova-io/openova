package suite

import (
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// prdG11Cron is the CronJob the chart renders for the scheduled source, with one part replaced.
func prdG11Cron(replace ...string) string {
	j := `{"metadata":{"name":"cortex-sync-0123456789"},"spec":{"schedule":"* * * * *","timeZone":"Etc/UTC","concurrencyPolicy":"Forbid",
"jobTemplate":{"spec":{"backoffLimit":0,"activeDeadlineSeconds":120,"template":{"spec":{"automountServiceAccountToken":false,
"volumes":[{"name":"token","projected":{"sources":[{"serviceAccountToken":{"audience":"cortex-internal","expirationSeconds":600,"path":"token"}}]}}],
"containers":[{"name":"request-sync","args":["request-sync","--url=http://cortex-results.gate-prd-g11.svc:9091/internal/v1/sources/scheduled/sync","--token-file=/var/run/cortex/token/token"]}]}}}}}}`
	return strings.NewReplacer(replace...).Replace(j)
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
		{"the API token", prdG11Cron(`"automountServiceAccountToken":false`, `"automountServiceAccountToken":true`), "the API token is mounted"},
		{"the API token by default", prdG11Cron(`"automountServiceAccountToken":false,`, ``), "the API token is mounted"},
		{"a token for another audience", prdG11Cron(`"cortex-internal"`, `"api"`), `audience "api"`},
		{"no projected token", prdG11Cron(`"serviceAccountToken":{"audience":"cortex-internal","expirationSeconds":600,"path":"token"}`, `"configMap":{"name":"x"}`), "no projected token"},
		{"another source's route", prdG11Cron(`/sources/scheduled/sync`, `/sources/other/sync`), "do not ask the schedule route"},
		{"another command", prdG11Cron(`"args":["request-sync",`, `"args":["serve",`), "do not ask the schedule route"},
		{"a second container", prdG11Cron(`"containers":[{"name":"request-sync"`, `"containers":[{"name":"x"},{"name":"request-sync"`), "2 containers"},
		{"no job template", prdG11Cron(`"jobTemplate"`, `"x"`), "backoffLimit is not 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := prdG11CronJob(prdG02Object(t, tc.cron))
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("prdG11CronJob: %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("prdG11CronJob: %v, want an error with %q", err, tc.want)
			}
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
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("prdG11Asked: %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("prdG11Asked: %v, want an error with %q", err, tc.want)
			}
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
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("prdG11Failed: %v, want nil", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("prdG11Failed: %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestPrdSyncValues(t *testing.T) {
	v := prdSyncValues(1024)
	src := kube.Object(v["sources"].([]any)[0].(map[string]any))
	if got := src.Str("connector", "type"); got != "web" {
		t.Fatalf("the source's connector is %q, want web", got)
	}
	if got := src.Str("connector", "schedule"); got != prdG11Schedule {
		t.Fatalf("the source's schedule is %q, want %q", got, prdG11Schedule)
	}
	if urls, _ := src.Get("connector", "web", "urls").([]string); len(urls) != 1 || urls[0] != prdG11Page {
		t.Fatalf("the source's pages are %v, want [%s]", urls, prdG11Page)
	}
}
