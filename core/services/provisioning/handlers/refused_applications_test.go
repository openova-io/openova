package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

const refusedAnswer = `{"status":"committed","complete":true,"applications":{"committed":["wordpress-tenant"],"present":[],"waiting":[],` +
	`"refused":[{"name":"stalwart-tenant","reason":"placement-mode-not-allowed: placement mode \"active-passive\" is not allowed by Blueprint bp-stalwart-tenant (placementSchema.modes: singleton)"}]}}`

// TestTenantCreated_ARefusedApplicationEndsWithItsReason — the order is not
// sent again, the refusal is one failed Job with its reason, and the
// Organization is created all the same. A second delivery records nothing twice.
func TestTenantCreated_ARefusedApplicationEndsWithItsReason(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, refusedAnswer)
	jobs := newMemJobs()
	h.Jobs = jobs
	for delivery := 1; delivery <= 2; delivery++ {
		if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload)); err != nil {
			t.Fatalf("delivery %d: %v, want an ack: the order can never complete by coming again", delivery, err)
		}
	}
	if len(jobs.byKey) != 1 {
		t.Fatalf("Jobs = %d, want one for the refused Application", len(jobs.byKey))
	}
	job := jobs.byKey[refusedJobKey(orderPayload.ID, "stalwart-mail")]
	if job == nil || job.Status != "failed" || job.TenantID != orderPayload.ID || job.AppSlug != "stalwart-mail" || job.Kind != "install" {
		t.Fatalf("Job = %+v, want the failed install of stalwart-mail", job)
	}
	msg := job.Steps[0].Message
	if job.Steps[0].Status != "failed" || !strings.Contains(msg, "cannot be installed") || !strings.Contains(msg, "placement-mode-not-allowed") {
		t.Errorf("step = %+v, want the plain sentence and the reason", job.Steps[0])
	}
	if strings.Contains(strings.ToLower(msg), "tenant") {
		t.Errorf("the customer reads an internal name: %q", msg)
	}
	count := map[string]int{}
	for _, e := range pub.events() {
		count[e.Type]++
	}
	if count["provision.app_failed"] != 1 || count["provision.org_created"] != 2 || count["provision.org_create_failed"] != 0 {
		t.Errorf("events = %v, want one app_failed and org_created of each delivery", count)
	}
}

// The refusal has the number of its launch, so the failure of the app's own
// install is the same result; an order from before that number has 1.
func TestTenantCreated_ARefusalHasTheNumberOfItsLaunch(t *testing.T) {
	for launch, want := range map[int64]int64{8: 8, 0: 1} {
		h, _, pub := apiHarness(t, http.StatusCreated, refusedAnswer)
		h.Jobs = newMemJobs()
		order := orderPayload
		order.AppRequest = launch
		if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, order)); err != nil {
			t.Fatal(err)
		}
		for _, e := range pub.events() {
			var p struct {
				AppRequest int64 `json:"app_request"`
			}
			if e.Type != "provision.app_failed" {
				continue
			}
			if err := json.Unmarshal(e.Data, &p); err != nil || p.AppRequest != want {
				t.Errorf("launch %d: the refusal has the number %d, %v, want %d", launch, p.AppRequest, err, want)
			}
			want = -1
		}
		if want != -1 {
			t.Errorf("launch %d: no refusal was sent", launch)
		}
	}
}

// failingJobs cannot write a Job.
type failingJobs struct{ *memJobs }

func (failingJobs) CreateJobIfAbsent(context.Context, *store.Job) error {
	return errors.New("the store is away")
}

// TestTenantCreated_ARefusalThatIsNotRecordedComesAgain — the refusal is never
// lost: without its record the order is delivered again.
func TestTenantCreated_ARefusalThatIsNotRecordedComesAgain(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, refusedAnswer)
	h.Jobs = failingJobs{newMemJobs()}
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload)); err == nil {
		t.Fatal("acked although the refusal was not recorded")
	}
	if n := len(pub.events()); n != 0 {
		t.Errorf("events = %d, want none before the record", n)
	}
}

// TestWaitForOrderedApp_ARefusedProductIsNotWaitedFor — the deploy of the
// order names the refusal and goes on; every other app is waited for.
func TestWaitForOrderedApp_ARefusedProductIsNotWaitedFor(t *testing.T) {
	h, _, _ := apiHarness(t, http.StatusCreated, refusedAnswer)
	h.Jobs = newMemJobs()
	if err := h.handleTenantCreated(context.Background(), tenantCreatedEvent(t, orderPayload)); err != nil {
		t.Fatal(err)
	}
	refused, err := h.waitForOrderedApp(context.Background(), orderPayload.ID, "acme", "stalwart-mail", time.Minute, nil)
	if err != nil || !strings.Contains(refused, "cannot be installed") {
		t.Errorf("refused product = %q, %v; want its sentence at once", refused, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if refused, err := h.waitForOrderedApp(ctx, orderPayload.ID, "acme", "wordpress", time.Millisecond, nil); err == nil || refused != "" {
		t.Errorf("other product = %q, %v; want the failed wait", refused, err)
	}
}

// A refusal whose event the outbox did not take is not acked: the order comes
// again, finds the Job of the refusal and keeps the event then.
func TestRecordRefused_AnEventThatIsNotKeptComesAgain(t *testing.T) {
	h, _, pub := apiHarness(t, http.StatusCreated, refusedAnswer)
	h.Jobs = newMemJobs()
	away := &awayStore{outboxStore: h.Outbox}
	away.away.Store(true)
	h.Outbox = away
	var answer map[string]any
	if err := json.Unmarshal([]byte(refusedAnswer), &answer); err != nil {
		t.Fatal(err)
	}
	if err := h.recordRefusedApplications(context.Background(), orderPayload, answer); err == nil {
		t.Fatal("acked although the event of the refusal is not kept")
	}
	away.away.Store(false)
	if err := h.recordRefusedApplications(context.Background(), orderPayload, answer); err != nil {
		t.Fatal(err)
	}
	if e := pub.byType("provision.app_failed"); e == nil {
		t.Error("the refusal was not sent by the next delivery")
	}
}
