package handlers

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// TestReadsOrganizationEvents: catalyst.tenant.deleted, in the stored form the
// outbox sends, records the deletion and marks the credit ledger of the
// Organization it names. The CloudEvents form of the same event writes nothing,
// without an error.
func TestReadsOrganizationEvents(t *testing.T) {
	const subject = "catalyst.tenant.deleted"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := &TenantConsumer{Store: store.New(db)}
	event := outboxtest.Example(t, subject)

	// No statement is expected yet: sqlmock refuses any.
	if err := c.Start(context.Background(), outboxtest.AsCloudEvent(t, subject, event)); err != nil {
		t.Fatalf("CloudEvents form: %v, want it dropped", err)
	}

	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO deleted_organizations")).
		WithArgs("org-0001").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE credit_ledger\n\t\t SET status = 'tenant_deleted'")).
		WithArgs("org-0001").WillReturnResult(sqlmock.NewResult(0, 2))
	if err := c.Start(context.Background(), event); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the deletion was not recorded or the credit ledger not marked: %v", err)
	}
}
