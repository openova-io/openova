package ownerkey

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// reasons is every reason of the notice, as ADR-0060 names them.
var reasons = []string{
	"shared-key", "no-api", "unsuitable-identity", "right-missing", "limit-reached", "unconfirmed-key",
	"new-key-refused", "reader-held", "still-used", "use-unreadable", "end-refused", "first-key-still-valid",
}

type fakeJob struct {
	running  bool
	runErr   error
	starts   int
	startErr error
}

func (f *fakeJob) Running(context.Context) (bool, error) { return f.running, f.runErr }
func (f *fakeJob) Start(context.Context) error           { f.starts++; return f.startErr }

// fixture reads the status keys as the replacement writes them: the contract
// between this package and sovereign-ops.
func fixture(t *testing.T, reason, shared string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("testdata/cloud-key-status.json")
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]string
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	status[noticeKey] = strings.ReplaceAll(status[noticeKey], "no-api", reason)
	status[sharedKey] = shared
	return status
}

func noticeRig(t *testing.T, reason, shared string) *rig {
	r := newRig()
	r.status = fixture(t, reason, shared)
	return r
}

func (r *rig) read(t *testing.T, claims *auth.Claims) (*httptest.ResponseRecorder, KeyView) {
	t.Helper()
	w := r.call(r.route.Read, http.MethodGet, claims, "", "")
	var v KeyView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return w, v
}

func (r *rig) check(claims *auth.Claims) *httptest.ResponseRecorder {
	return r.call(r.route.Check, http.MethodPost, claims, "", "")
}

func TestTheNoticeOfEachReason(t *testing.T) {
	ends := map[string]bool{"use-unreadable": true, "end-refused": true, "first-key-still-valid": true}
	noForm := map[string]bool{"use-unreadable": true, "reader-held": true, "still-used": true, "end-refused": true, "first-key-still-valid": true}
	if len(acts) != len(reasons) {
		t.Errorf("%d reasons are judged, the record names %d", len(acts), len(reasons))
	}
	for _, reason := range reasons {
		for _, shared := range []string{"false", "true", "", "False", "no"} {
			r := noticeRig(t, reason, shared)
			if _, v := r.read(t, owner); v.Notice == nil || v.Notice.MayDeleteOldKey || v.Notice.TakesKey == noForm[reason] {
				t.Errorf("%s, before every reader left the old key: %+v", reason, v.Notice)
			}
			r.status[replacedAtKey] = "2026-12-28T10:00:00Z"
			_, v := r.read(t, owner)
			if v.Notice == nil || v.Notice.Reason != reason {
				t.Fatalf("%s: %+v", reason, v)
			}
			// A key that is not known to serve this Sovereign alone is never deleted.
			if want := ends[reason] && shared == "false"; v.Notice.MayDeleteOldKey != want {
				t.Errorf("%s, shared %q: mayDeleteOldKey %v, want %v", reason, shared, v.Notice.MayDeleteOldKey, want)
			}
			if v.Notice.KeyIDEnd != "WXYZ" {
				t.Errorf("%s: more or less than four characters of the key id: %q", reason, v.Notice.KeyIDEnd)
			}
		}
	}
}

func TestNoNotice(t *testing.T) {
	for name, change := range map[string]func(map[string]string){
		"no notice":                  func(m map[string]string) { m[noticeKey] = "" },
		"nothing written yet":        func(m map[string]string) { clear(m) },
		"a notice that is no JSON":   func(m map[string]string) { m[noticeKey] = "{" },
		"a notice without a reason":  func(m map[string]string) { m[noticeKey] = `{"provider":"aws"}` },
		"a provider that is a path":  func(m map[string]string) { m[noticeKey] = `{"reason":"no-api","provider":"../aws"}` },
		"a notice with another type": func(m map[string]string) { m[noticeKey] = `{"reason":1}` },
	} {
		r := noticeRig(t, "no-api", "false")
		change(r.status)
		r.status["cutoverComplete"] = "" // after it, a key is taken without a notice too
		if w, v := r.read(t, owner); w.Code != http.StatusOK || v.Notice != nil {
			t.Errorf("%s: %d %+v", name, w.Code, v.Notice)
		}
		if w := r.check(owner); w.Code != http.StatusConflict || r.job.starts != 0 {
			t.Errorf("%s: check answered %d and started %d", name, w.Code, r.job.starts)
		}
		if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusConflict || len(r.store.writes) != 0 {
			t.Errorf("%s: put answered %d, writes %d", name, w.Code, len(r.store.writes))
		}
	}
}

// TestASharedKeyThatWasLeft: the Sovereign runs on the owner's key; the notice
// only says so.
func TestASharedKeyThatWasLeft(t *testing.T) {
	r := noticeRig(t, "shared-key", "true")
	r.status[replacedAtKey] = "2026-12-28T10:00:00Z"
	_, v := r.read(t, owner)
	if v.Notice == nil || v.Notice.TakesKey || v.Notice.MayDeleteOldKey || v.ReplacedAt == "" {
		t.Errorf("%+v", v)
	}
}

func TestAReasonThisCodeDoesNotKnow(t *testing.T) {
	_, v := noticeRig(t, "a-later-reason", "false").read(t, owner)
	if v.Notice == nil || v.Notice.TakesKey || v.Notice.MayDeleteOldKey {
		t.Errorf("%+v", v.Notice)
	}
}

func TestOnlyAnOwnerReadsAndChecks(t *testing.T) {
	for name, tc := range map[string]struct {
		claims *auth.Claims
		status int
	}{
		"no session":                   {nil, 401},
		"an administrator":             {&auth.Claims{Email: "a@example.test", Tier: "admin"}, 403},
		"an owner of one Organization": {&auth.Claims{Email: "a@example.test", Tier: "owner", Org: "acme"}, 403},
	} {
		r := noticeRig(t, "no-api", "false")
		if w := r.call(r.route.Read, http.MethodGet, tc.claims, "", ""); w.Code != tc.status || strings.Contains(w.Body.String(), "WXYZ") {
			t.Errorf("%s reads: %d %s", name, w.Code, w.Body)
		}
		if w := r.check(tc.claims); w.Code != tc.status || r.job.starts != 0 || len(r.events) != 1 {
			t.Errorf("%s checks: %d, starts %d, events %d", name, w.Code, r.job.starts, len(r.events))
		}
	}
}

// TestTheEnteredKeyCarriesItsOwnAnswer: only an explicit "no" makes the key
// one that the product may end some day.
func TestTheEnteredKeyCarriesItsOwnAnswer(t *testing.T) {
	keys := goodBody[:len(goodBody)-1]
	for body, shared := range map[string]bool{
		keys + `,"cloudCredentialShared":false}`: false, keys + `,"cloudCredentialShared":true}`: true, keys + `,"cloudCredentialShared":null}`: true, goodBody: true,
	} {
		r := noticeRig(t, "shared-key", "true")
		w := r.put(owner, "application/json", body)
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"result":"stored"}` {
			t.Fatalf("answer %d %s", w.Code, w.Body)
		}
		want := []stored{{"secret", "catalyst/cloud/aws/sovereign-next", map[string]any{
			"credentials": map[string]string{"access_key": markID, "secret_key": markSecret},
			"mode":        "supplied", "origin": "owner", "shared": shared, "storedAt": "2026-12-25T08:00:00Z", "fingerprint": ownPrint(),
		}}}
		if !reflect.DeepEqual(r.store.writes, want) {
			t.Errorf("stored %+v, want %+v", r.store.writes, want)
		}
		if r.job.starts != 1 || r.fires != 0 {
			t.Errorf("replacement started %d times, the cutover engine %d", r.job.starts, r.fires)
		}
		if len(r.events) != 1 || r.events[0].AuditType != "cloud-key-entered" || r.events[0].Result != "ok" {
			t.Errorf("events %+v", r.events)
		}
		r.noKey(t, w)
	}
	r := noticeRig(t, "shared-key", "true")
	if w := r.put(owner, "application/json", keys+`,"cloudCredentialShared":"no"}`); w.Code != http.StatusBadRequest || len(r.store.writes) != 0 {
		t.Errorf("an answer that is no answer: %d, writes %d", w.Code, len(r.store.writes))
	}
}

func TestAKeyIsNotTakenWhileNothingCanWorkWithIt(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*rig)
		status int
		code   string
	}{
		"the platform mints the key": {func(r *rig) { r.status[noticeKey] = ""; r.cloud.Minted = true }, 409, "not-requested"},
		"the cloud is unreadable":    {func(r *rig) { r.status[noticeKey] = ""; r.cloudNo = errors.New("x") }, 503, "cloud-unavailable"},
		"nobody names the fields": {func(r *rig) {
			r.status[noticeKey], r.status[bootstrapSecretKeysKey], r.cloud.Fields = "", "", nil
		}, 409, "not-requested"},
		"the key in use by its fingerprint": {func(r *rig) { r.status[fingerprintsKey] = `{"current":"` + ownPrint() + `"}` }, 422, "is-current-key"},
		"the key before it":                 {func(r *rig) { r.status[fingerprintsKey] = `{"old":"` + ownPrint() + `"}` }, 422, "is-old-key"},
		"a key that was replaced":           {func(r *rig) { r.store.held = map[string]any{"replaced": []any{"a", ownPrint()}} }, 422, "is-replaced-key"},
		"an unreadable list of them":        {func(r *rig) { r.store.held = map[string]any{"replaced": "a"} }, 503, "cannot-compare"},
		"the job is not installed":          {func(r *rig) { r.job.runErr = ErrNoReplacement }, 503, "replacement-not-installed"},
		"the job is unreadable":             {func(r *rig) { r.job.runErr = errors.New("x") }, 503, "replacement-unavailable"},
	} {
		r := noticeRig(t, "no-api", "false")
		tc.change(r)
		w := r.put(owner, "application/json", goodBody)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) || len(r.store.writes) != 0 || r.job.starts != 0 {
			t.Errorf("%s: %d %s, writes %d, starts %d", name, w.Code, w.Body, len(r.store.writes), r.job.starts)
		}
		r.noKey(t, w)
	}
	r := noticeRig(t, "no-api", "false")
	r.job.startErr = errors.New("x")
	if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "stored-not-started") {
		t.Errorf("a start that fails: %d %s", w.Code, w.Body)
	}
}

// TestTheKeyInUseIsRefusedWithoutARecordOfItsFields: a cutover that pivots
// nothing by hand leaves no record; the Secret itself still tells.
func TestTheKeyInUseIsRefusedWithoutARecordOfItsFields(t *testing.T) {
	for name, tc := range map[string]struct {
		id, secret string
		change     func(*rig)
		status     int
		writes     int
	}{
		"a new key":           {markID, markSecret, func(*rig) {}, 200, 1},
		"the id in use":       {bootID, markSecret, func(*rig) {}, 422, 0},
		"the secret in use":   {markID, bootSecret, func(*rig) {}, 422, 0},
		"an empty Secret":     {markID, markSecret, func(r *rig) { r.boot = nil }, 503, 0},
		"an unreadable one":   {markID, markSecret, func(r *rig) { r.bootErr = errors.New("x") }, 503, 0},
		"a record that broke": {bootID, markSecret, func(r *rig) { r.status[bootstrapSecretKeysKey] = "{" }, 422, 0},
	} {
		r := noticeRig(t, "no-api", "false")
		delete(r.status, bootstrapSecretKeysKey)
		tc.change(r)
		w := r.put(owner, "application/json", `{"credentials":{"access_key":"`+tc.id+`","secret_key":"`+tc.secret+`"},"cloudCredentialShared":false}`)
		if w.Code != tc.status || len(r.store.writes) != tc.writes {
			t.Errorf("%s: %d %s, writes %d", name, w.Code, w.Body, len(r.store.writes))
		}
	}
}

func TestCheckNow(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*rig)
		status int
		want   string
		starts int
	}{
		"starts one run":           {func(*rig) {}, 200, `"result":"started"`, 1},
		"a run that works already": {func(r *rig) { r.job.running = true }, 200, `"result":"running"`, 0},
		"no job":                   {func(r *rig) { r.job.runErr = ErrNoReplacement }, 503, "replacement-not-installed", 0},
		"a start that fails":       {func(r *rig) { r.job.startErr = errors.New("x") }, 503, "replacement-unavailable", 1},
		"no status":                {func(r *rig) { r.statErr = errors.New("x") }, 503, "status-unavailable", 0},
	} {
		r := noticeRig(t, "first-key-still-valid", "false")
		tc.change(r)
		w := r.check(owner)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) || r.job.starts != tc.starts {
			t.Errorf("%s: %d %s, starts %d", name, w.Code, w.Body, r.job.starts)
		}
		if len(r.events) != 1 || r.events[0].AuditType != "cloud-key-check-requested" {
			t.Errorf("%s: events %+v", name, r.events)
		}
	}
	// Entering and checking share one limit.
	r := noticeRig(t, "no-api", "false")
	for range perMinute {
		r.check(owner)
	}
	if w := r.put(owner, "application/json", goodBody); w.Code != http.StatusTooManyRequests {
		t.Errorf("the act over the limit: %d", w.Code)
	}
}

func TestTheAddressesAreHTTPS(t *testing.T) {
	for raw, want := range map[string]string{
		"https://console.example.test/keys?a=b#c": "https://console.example.test/keys?a=b#c",
		" https://console.example.test/ ":         "https://console.example.test/",
		"http://console.example.test/":            "",
		"javascript:alert(1)":                     "",
		"//console.example.test/":                 "",
		"https:///keys":                           "",
		"https://user@console.example.test/":      "",
		"https://console.example.test\\@x.test/":  "",
		"https://console.example.test/a b":        "",
		"":                                        "",
	} {
		if got := httpsAddress(raw); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
	r := noticeRig(t, "no-api", "false")
	r.pages = Pages{AccessKeys: "http://plain.example.test/", SignIn: "https://sso.example.test/", Steps: []string{" Open the page. ", ""}}
	_, v := r.read(t, owner)
	if n := v.Notice; n.AccessKeysURL != "" || n.SignInURL != "https://sso.example.test/" || !reflect.DeepEqual(n.Steps, []string{"Open the page."}) {
		t.Errorf("%+v", n)
	}
}

// TestTheRunIsMadeFromTheCronJob: the Job carries the labels that admission
// asks for and belongs to the CronJob; a run that works is seen, one that has
// ended or belongs to another CronJob is not.
func TestTheRunIsMadeFromTheCronJob(t *testing.T) {
	ctx := context.Background()
	cron := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst", Name: "cloud-key-replacement", UID: "u1"}}
	cron.Spec.JobTemplate.Labels = map[string]string{"app.kubernetes.io/managed-by": "flux"}
	cron.Spec.JobTemplate.Annotations = map[string]string{"note": "x"}
	limit := int64(7)
	cron.Spec.JobTemplate.Spec.ActiveDeadlineSeconds = &limit
	run := func(name, owner string, ended bool) *batchv1.Job {
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst", Name: name, OwnerReferences: []metav1.OwnerReference{{Kind: "CronJob", Name: owner}}}}
		if ended {
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: "True"}}
		}
		return j
	}
	client := fake.NewSimpleClientset(cron, run("old", "cloud-key-replacement", true), run("other", "credential-rotation", false))
	c := cronReplacement{func() (kubernetes.Interface, error) { return client, nil }}
	if running, err := c.Running(ctx); err != nil || running {
		t.Fatalf("running %v, %v", running, err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	jobs, err := client.BatchV1().Jobs("catalyst").List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/managed-by=flux"})
	if err != nil || len(jobs.Items) != 1 {
		t.Fatalf("%d runs with the label of the template, %v", len(jobs.Items), err)
	}
	job := jobs.Items[0]
	if job.Annotations["note"] != "x" || job.Annotations["cronjob.kubernetes.io/instantiate"] != "manual" ||
		len(job.OwnerReferences) != 1 || job.OwnerReferences[0].UID != "u1" || *job.Spec.ActiveDeadlineSeconds != limit {
		t.Errorf("%+v", job)
	}
	if running, err := c.Running(ctx); err != nil || !running {
		t.Errorf("the run is not seen: %v, %v", running, err)
	}
	if len(cron.Spec.JobTemplate.Labels) != 1 {
		t.Error("the template was changed")
	}
	none := cronReplacement{func() (kubernetes.Interface, error) { return fake.NewSimpleClientset(), nil }}
	if err := none.Start(ctx); !errors.Is(err, ErrNoReplacement) {
		t.Errorf("no CronJob: %v", err)
	}
	broken := cronReplacement{func() (kubernetes.Interface, error) { return nil, errors.New("x") }}
	if _, err := broken.Running(ctx); err == nil {
		t.Error("no cluster is no error")
	}
}
