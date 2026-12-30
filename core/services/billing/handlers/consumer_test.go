package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// mkTenantDeletedEvent builds the event shape published by the tenant
// service — envelope TenantID + inner {id, slug} payload.
func mkTenantDeletedEvent(tenantID, slug string) *events.Event {
	payload, _ := json.Marshal(map[string]string{"id": tenantID, "slug": slug})
	return &events.Event{
		ID:       "evt-tenant-deleted",
		Type:     "tenant.deleted",
		TenantID: tenantID,
		Data:     payload,
	}
}

// TestHandleTenantDeleted_RecordsItAndMarksTheCreditLedger is the regression
// test of the tenant.deleted cascade: the two writes are the record of the
// deletion and the credit-ledger marker for the deleted tenant. There is no subscription to cancel and no invoice to
// void any more; sqlmock fails the test on any statement it was not told to
// expect, so a write to either table would turn it red.
func TestHandleTenantDeleted_RecordsItAndMarksTheCreditLedger(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	c := &TenantConsumer{Store: store.New(db)}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO deleted_organizations")).
		WithArgs("tenant-42").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE credit_ledger\n\t\t SET status = 'tenant_deleted'")).
		WithArgs("tenant-42").
		WillReturnResult(sqlmock.NewResult(0, 2))

	if err := c.handleTenantDeleted(context.Background(), mkTenantDeletedEvent("tenant-42", "acme")); err != nil {
		t.Fatalf("handleTenantDeleted: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestHandleTenantDeleted_IdempotentWhenAlreadyMarked confirms re-delivery of
// a tenant.deleted event does nothing harmful: the credit-ledger UPDATE finds
// no row left to flip and the consumer still returns nil.
func TestHandleTenantDeleted_IdempotentWhenAlreadyMarked(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	c := &TenantConsumer{Store: store.New(db)}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO deleted_organizations")).
		WithArgs("tenant-42").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE credit_ledger")).
		WithArgs("tenant-42").
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := c.handleTenantDeleted(context.Background(), mkTenantDeletedEvent("tenant-42", "acme")); err != nil {
		t.Fatalf("handleTenantDeleted (idempotent): %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestHandleTenantDeleted_MarkerFailurePropagates: a failed ledger marker is
// returned, so the broker does not commit and the event is delivered again.
func TestHandleTenantDeleted_MarkerFailurePropagates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	c := &TenantConsumer{Store: store.New(db)}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO deleted_organizations")).
		WithArgs("tenant-42").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE credit_ledger")).
		WithArgs("tenant-42").
		WillReturnError(fmt.Errorf("connection reset"))

	err = c.handleTenantDeleted(context.Background(), mkTenantDeletedEvent("tenant-42", "acme"))
	want := "store: mark credit ledger tenant_deleted for tenant-42: connection reset"
	if err == nil || err.Error() != want {
		t.Fatalf("want error %q, got %v", want, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

// TestHandleTenantDeleted_MalformedPayloadCommits confirms a payload we can't
// unmarshal does not re-deliver forever — the handler logs + returns nil so
// the broker commits past the poison pill.
func TestHandleTenantDeleted_MalformedPayloadCommits(t *testing.T) {
	c := &TenantConsumer{Store: nil} // nil store would panic if touched
	evt := &events.Event{
		ID:       "evt-bad",
		Type:     "tenant.deleted",
		TenantID: "tenant-x",
		Data:     json.RawMessage(`"not an object"`),
	}
	if err := c.handleTenantDeleted(context.Background(), evt); err != nil {
		t.Fatalf("malformed payload should return nil, got %v", err)
	}
}

// TestHandleTenantDeleted_RecordFailurePropagates: a deletion that was not
// recorded is delivered again, before anything else is written.
func TestHandleTenantDeleted_RecordFailurePropagates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	c := &TenantConsumer{Store: store.New(db)}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO deleted_organizations")).
		WithArgs("tenant-42").
		WillReturnError(fmt.Errorf("connection reset"))

	err = c.handleTenantDeleted(context.Background(), mkTenantDeletedEvent("tenant-42", "acme"))
	want := "store: record deleted organization tenant-42: connection reset"
	if err == nil || err.Error() != want {
		t.Fatalf("want error %q, got %v", want, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
