package handlers

import (
	"database/sql/driver"
	"encoding/json"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
)

// expectOrderPlaced expects the order.placed event of a paid order in the
// checkout's transaction: the lock that keeps the Organization's events in
// order, then the outbox row. A test that needs the event's content passes a
// *capturedPayload.
func expectOrderPlaced(mock sqlmock.Sqlmock, tenantID string, payload driver.Value) {
	mock.ExpectExec(regexp.QuoteMeta("SELECT pg_advisory_xact_lock(")).
		WithArgs(tenantID).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO event_outbox (id, subject, ce_subject, payload, created_at)")).
		WithArgs(sqlmock.AnyArg(), store.OrderPlacedSubject, tenantID, payload).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// capturedPayload accepts any payload and keeps it for the test to read.
type capturedPayload struct{ raw []byte }

func (c *capturedPayload) Match(v driver.Value) bool {
	b, ok := v.([]byte)
	c.raw = b
	return ok
}

func (c *capturedPayload) decode(t *testing.T) map[string]any {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(c.raw, &p); err != nil {
		t.Fatalf("order.placed payload: %v (%s)", err, c.raw)
	}
	return p
}
