package handlers

import (
	"context"
	"testing"

	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// TestReadsARegisteredDomain: catalyst.domain.registered, in the stored form the
// outbox sends, tells the owner of the Organization, and does so once when it
// arrives twice. The CloudEvents form of the same event sends no mail.
func TestReadsARegisteredDomain(t *testing.T) {
	const subject = "catalyst.domain.registered"
	event := outboxtest.Example(t, subject)
	mails := func(delivered outboxtest.Wire) []sentEmail {
		h, mailer, tenantSvc, authSvc := handlerWithMocks(t)
		defer tenantSvc.Close()
		defer authSvc.Close()
		for range 2 {
			if err := h.StartConsumer(context.Background(), delivered); err != nil {
				t.Fatalf("delivery: %v", err)
			}
		}
		return mailer.sent
	}

	if sent := mails(outboxtest.AsCloudEvent(t, subject, event)); len(sent) != 0 {
		t.Errorf("CloudEvents form: sent %+v, want it dropped", sent)
	}
	sent := mails(event)
	if len(sent) != 1 || sent[0].To != "owner@acme.example" || sent[0].Subject != "Domain added: shop.example.com" {
		t.Errorf("sent %+v, want one mail about shop.example.com to the owner", sent)
	}
}
