package handlers

import (
	"context"
	"errors"
	"net/http"
	"testing"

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
// the Organization counts as not launched, and the next offer sends it.
func TestLaunchPaid_ALostInstallIsOfferedAgain(t *testing.T) {
	h := &Handler{Producer: &noInstallProducer{}}
	s := parkedOrder()
	if code, _ := offer(t, h, s); code != http.StatusServiceUnavailable || s.t.Status != statusPendingPayment {
		t.Fatalf("install not sent: %d, status %q; want 503 and %q", code, s.t.Status, statusPendingPayment)
	}
	prod := &recordingProducer{}
	h.Producer = prod
	if code, _ := offer(t, h, s); code != http.StatusOK {
		t.Fatalf("the next offer = %d, want 200", code)
	}
	if slugs, _ := cartSlugs(t, prod.published); len(slugs) != 2 {
		t.Errorf("installs %v, want both Applications of the cart", slugs)
	}
}
