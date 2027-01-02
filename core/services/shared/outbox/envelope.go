package outbox

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// form is the envelope of a message on the bus.
type form int

const (
	formCloudEvents form = iota + 1
	formLegacy
)

// forms holds every subject an outbox may write and its envelope, which is the
// `envelope` of the subject in docs/contracts/C3-event-subjects.yaml
// (TestOutboxEnvelopeMatchesC3 compares the two). The envelope is a property
// of the subject and not of the sender: the readers of the domain subject, of
// the Organization subjects and of a paid order look for the older envelope's
// type and tenant_id, and drop a message without them as somebody else's.
var forms = map[string]form{
	"catalyst.erasure.answered.v1":            formCloudEvents,
	"catalyst.erasure.requested.v1":           formCloudEvents,
	"catalyst.wallet.credited.v1":             formCloudEvents,
	"catalyst.billing.order.placed":           formLegacy,
	"catalyst.domain.registered":              formLegacy,
	"catalyst.tenant.created":                 formLegacy,
	"catalyst.tenant.deleted":                 formLegacy,
	"catalyst.tenant.app_install_requested":   formLegacy,
	"catalyst.tenant.app_uninstall_requested": formLegacy,
	"catalyst.tenant.order_applied":           formLegacy,
}

const (
	// cloudEventsType prefixes the NATS subject in the CloudEvents type.
	cloudEventsType = "io.openova."
	// canonicalPrefix is what a canonical subject has in front of the older
	// envelope's type.
	canonicalPrefix = "catalyst."
	// billingPrefix is what stands in front of the type of an order event,
	// which is `order.placed` on the subject catalyst.billing.order.placed.
	billingPrefix = "catalyst.billing."
)

type cloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	Subject         string          `json:"subject,omitempty"`
	Time            time.Time       `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	Data            json.RawMessage `json:"data"`
}

// legacyEvent is the older envelope as events.Event writes it. Its fields and
// their order are those of events.Event without metadata, which no producer of
// these subjects sets.
type legacyEvent struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Source    string          `json:"source"`
	Timestamp time.Time       `json:"timestamp"`
	TenantID  string          `json:"tenant_id"`
	Data      json.RawMessage `json:"data"`
}

// legacyType returns the older envelope's type of a subject, the inverse of
// events.CanonicalSubject.
func legacyType(subject string) string {
	if t := strings.TrimPrefix(subject, billingPrefix); strings.HasPrefix(t, "order.") {
		return t
	}
	return strings.TrimPrefix(subject, canonicalPrefix)
}

// Encode returns the message of an event that a service without an outbox sends
// itself, in the envelope of its subject. Such a service repeats the work, under
// the same e.ID, until the bus has taken the message.
func Encode(e Event, source string) ([]byte, error) { return encode(e, source) }

// encode returns the message of a row, sent by source.
func encode(e Event, source string) ([]byte, error) {
	switch forms[e.Subject] {
	case formCloudEvents:
		return json.Marshal(cloudEvent{
			SpecVersion:     "1.0",
			ID:              e.ID,
			Type:            cloudEventsType + e.Subject,
			Source:          source,
			Subject:         e.CESubject,
			Time:            e.CreatedAt.UTC(),
			DataContentType: "application/json",
			Data:            e.Payload,
		})
	case formLegacy:
		if e.CESubject == "" {
			return nil, fmt.Errorf("outbox: an event on %s without its Organization", e.Subject)
		}
		return json.Marshal(legacyEvent{
			ID:        e.ID,
			Type:      legacyType(e.Subject),
			Source:    source,
			Timestamp: e.CreatedAt.UTC(),
			TenantID:  e.CESubject,
			Data:      e.Payload,
		})
	}
	return nil, fmt.Errorf("outbox: %q is no subject of the outbox", e.Subject)
}
