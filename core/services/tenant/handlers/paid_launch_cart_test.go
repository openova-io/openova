package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
)

// noInstallProducer takes every event but the install of an Application.
type noInstallProducer struct{ recordingProducer }

func (p *noInstallProducer) Publish(ctx context.Context, topic string, e *events.Event) error {
	if e.Type == "tenant.app_install_requested" {
		return errors.New("no broker")
	}
	return p.recordingProducer.Publish(ctx, topic, e)
}

// A paid Application whose install event the broker did not take is not lost:
// the launch stays and its announcement stays due, so a later offer sends it.
// Billing hears that the launch was announced: the Organization is being made,
// and no money goes back by itself.
func TestLaunchPaid_ALostInstallIsOfferedAgain(t *testing.T) {
	h := &Handler{Producer: &noInstallProducer{}}
	s := parkedOrder()
	rec := httptest.NewRecorder()
	h.launchPaid(rec, httptest.NewRequest(http.MethodPost, "/", nil), s, "t-1", launchRequest{OrderID: "o-1"})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"announced":true`) {
		t.Fatalf("install not sent: %d %s, want 503 and announced", rec.Code, rec.Body)
	}
	if s.t.Status != statusProvisioning || s.t.AnnounceBy == nil {
		t.Fatalf("status %q, due %v; want %q and an announcement that is due", s.t.Status, s.t.AnnounceBy, statusProvisioning)
	}
	past := time.Now().Add(-time.Second)
	s.t.AnnounceBy = &past
	prod := &recordingProducer{}
	h.Producer = prod
	if code, _ := offer(t, h, s); code != http.StatusOK {
		t.Fatalf("the next offer = %d, want 200", code)
	}
	if slugs, _ := cartSlugs(t, prod.published); len(slugs) != 2 {
		t.Errorf("installs %v, want both Applications of the cart", slugs)
	}
}

// Both events of a launch carry its number, by which a result of an earlier
// request is told from one of this launch.
func TestLaunchPaid_BothEventsCarryTheNumberOfTheLaunch(t *testing.T) {
	prod := &recordingProducer{}
	s := parkedOrder()
	if code, _ := offer(t, &Handler{Producer: prod}, s); code != http.StatusOK {
		t.Fatalf("the launch = %d, want 200", code)
	}
	for kind, want := range map[string]int{"tenant.created": 1, "tenant.app_install_requested": 2} {
		sent := eventsByType(prod.published, kind)
		if len(sent) != want {
			t.Errorf("%d events %s, want %d", len(sent), kind, want)
		}
		for _, e := range sent {
			var p struct {
				AppRequest int64 `json:"app_request"`
			}
			if err := json.Unmarshal(e.Data, &p); err != nil || p.AppRequest == 0 || p.AppRequest != s.t.LaunchAppRequest() {
				t.Errorf("%s has the number %d (%v), want %d", kind, p.AppRequest, err, s.t.LaunchAppRequest())
			}
		}
	}
}

// impatientProducer sends nothing for a caller that has hung up.
type impatientProducer struct{ recordingProducer }

func (p *impatientProducer) Publish(ctx context.Context, topic string, e *events.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.recordingProducer.Publish(ctx, topic, e)
}

// The installs of a paid cart leave also when the caller has hung up.
func TestDispatchFunnelCartInstall_ACallerThatHungUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prod := &impatientProducer{}
	s := parkedOrder()
	if err := (&Handler{Producer: prod}).dispatchFunnelCartInstall(ctx, &s.t, ""); err != nil {
		t.Fatal(err)
	}
	if slugs, _ := cartSlugs(t, prod.published); len(slugs) != 2 {
		t.Errorf("installs %v, want both Applications of the cart", slugs)
	}
}
