package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// WHICH Organization a customer record belongs to (DESIGN.md §4.2, BSS-619).
//
// An Organization's name is free again once the Organization is deleted, so
// the name alone cannot say whose usage, price and invoices a record holds.
// The record therefore carries the Organization's own identity: the tenant id
// its creator stamps on it (it survives a restore and a failover) and the uid
// the cluster gave the object (every object has one). A record of another
// identity is closed and kept, never continued; one that cannot be decided is
// left alone and shown to the sovereign-admin.

// OrganizationIdentity is the identity of one Organization object.
type OrganizationIdentity struct {
	// TenantID is the openova.io/tenant-id label; "" on an older object.
	TenantID string
	// UID is metadata.uid; "" only on an object no cluster ever stored.
	UID string
	// CreatedAt is metadata.creationTimestamp.
	CreatedAt time.Time
}

// IdentityVerdict says how a customer record and an Organization relate.
type IdentityVerdict int

const (
	// IdentitySame: the record is this Organization's.
	IdentitySame IdentityVerdict = iota
	// IdentityOther: the record is an earlier Organization's of that name.
	IdentityOther
	// IdentityUndecided: neither can be shown.
	IdentityUndecided
)

// CompareOrganization decides whether the record is l's.
//
// The uid is asked first: it names one object, so an equal uid is the same
// Organization whatever its tenant-id label was corrected to. The label
// decides between two objects, for a restore and a failover give a new uid.
//
// A record without an identity is from before this version. It takes l's when
// l already existed as the record was made, or when no Organization was ever
// metered on it (an API or import row waiting for its Organization). An l
// younger than the record is a successor or a restored object: undecided.
func (c Customer) CompareOrganization(l OrganizationIdentity) IdentityVerdict {
	if l.UID == "" {
		return IdentitySame
	}
	if c.OrgUID == l.UID {
		return IdentitySame
	}
	if c.OrgTenantID == "" && c.OrgUID == "" {
		if c.PlatformSourceCount == 0 || l.CreatedAt.IsZero() || !l.CreatedAt.After(c.CreatedAt) {
			return IdentitySame
		}
		return IdentityUndecided
	}
	if c.OrgTenantID != "" && l.TenantID != "" {
		if c.OrgTenantID == l.TenantID {
			return IdentitySame
		}
		return IdentityOther
	}
	if c.OrgDeletedAt != nil {
		return IdentityOther
	}
	return IdentityUndecided
}

// BillsOrganization reports whether the record is the billing record of the
// live Organization of its slug. A closed record is of kind external, and an
// undecided one is nobody's until the sovereign-admin decides.
func (c Customer) BillsOrganization() bool {
	return c.Kind == "organization" && c.OrgCandidateUID == ""
}

// carriesOrganization reports whether adopting l would change nothing.
func (c Customer) carriesOrganization(l OrganizationIdentity) bool {
	return (l.TenantID == "" || c.OrgTenantID == l.TenantID) && (l.UID == "" || c.OrgUID == l.UID) &&
		c.OrgDeletedAt == nil && c.OrgCandidateUID == ""
}

// AdoptOrganizationIdentity writes l onto its record: once for a record from
// before, and again when a restored Organization got a new uid.
func (s *Store) AdoptOrganizationIdentity(ctx context.Context, c Customer, l OrganizationIdentity) error {
	if c.carriesOrganization(l) {
		return nil
	}
	return s.execOneCustomer(ctx, `UPDATE customers SET
		org_tenant_id = COALESCE(NULLIF($2, ''), org_tenant_id), org_uid = COALESCE(NULLIF($3, ''), org_uid), org_deleted_at = NULL,
		org_candidate_tenant_id = '', org_candidate_uid = '', org_candidate_since = NULL, updated_at = now()
		WHERE id = $1 AND org_closed_at IS NULL`, c.ID, l.TenantID, l.UID)
}

// MarkOrganizationUndecided records which Organization the record could not
// be matched with; until the sovereign-admin decides nothing is metered,
// suspended or debited through the record.
func (s *Store) MarkOrganizationUndecided(ctx context.Context, c Customer, l OrganizationIdentity) error {
	if c.OrgCandidateUID == l.UID && c.OrgCandidateTenantID == l.TenantID {
		return nil
	}
	return s.execOneCustomer(ctx, `UPDATE customers SET
		org_candidate_tenant_id = $2, org_candidate_uid = $3, org_candidate_since = $4, updated_at = now()
		WHERE id = $1 AND org_closed_at IS NULL`, c.ID, l.TenantID, l.UID, nullTime(&l.CreatedAt))
}

// MarkOrganizationDeleted suspends the record of a deleted Organization and
// notes that the deletion was seen. The deletion of any other Organization of
// that name changes nothing, except that an undecided one is no longer there
// to decide about. It reports whether the record was suspended.
func (s *Store) MarkOrganizationDeleted(ctx context.Context, c Customer, l OrganizationIdentity) (bool, error) {
	if l.UID != "" && c.OrgCandidateUID == l.UID {
		l = OrganizationIdentity{}
	} else if c.CompareOrganization(l) != IdentitySame {
		return false, nil
	}
	return true, s.execOneCustomer(ctx, `UPDATE customers SET status = 'suspended',
		org_tenant_id = COALESCE(NULLIF(org_tenant_id, ''), $2), org_uid = COALESCE(NULLIF($3, ''), org_uid),
		org_deleted_at = COALESCE(org_deleted_at, now()),
		org_candidate_tenant_id = '', org_candidate_uid = '', org_candidate_since = NULL, updated_at = now()
		WHERE id = $1 AND org_closed_at IS NULL`, c.ID, l.TenantID, l.UID)
}

// CloseOrganizationCustomer ends the record of an earlier Organization and
// frees its name, in one transaction. The record keeps its usage, prices,
// invoices and people under a slug no Organization has. A record made by an
// import is closed likewise once it took an Organization's identity; one that
// never belonged to an Organization is not (ErrNotFound).
func (s *Store) CloseOrganizationCustomer(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := closeOrganizationCustomer(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// lockOrganizationName takes the lock RecordDecision takes, and like there
// before any row: no decision about the name is taken while its record closes.
func lockOrganizationName(ctx context.Context, tx *sql.Tx, id string) error {
	var slug string
	if err := tx.QueryRowContext(ctx, `SELECT slug FROM customers WHERE id = $1`, id).Scan(&slug); err != nil {
		return mapErr(err)
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, decisionLockKey, slug)
	return mapErr(err)
}

func closeOrganizationCustomer(ctx context.Context, tx *sql.Tx, id string) error {
	if err := lockOrganizationName(ctx, tx, id); err != nil {
		return err
	}
	var slug string
	if err := tx.QueryRowContext(ctx, `SELECT slug FROM customers WHERE id = $1 AND org_closed_at IS NULL
		AND (kind = 'organization' OR org_tenant_id <> '' OR org_uid <> '' OR org_candidate_uid <> '') FOR UPDATE`, id).Scan(&slug); err != nil {
		return mapErr(err)
	}
	// Kind external, like RetireOrganizationCustomer: nothing that acts on an
	// Organization by its name (a suspension, a wallet debit, a spend limit)
	// acts for a closed record. closed_at is what the erasure of a person reads
	// (erasure.go): without it the customer would count as still served.
	if _, err := tx.ExecContext(ctx, `UPDATE customers SET slug = slug || '-closed-' || left(id::text, 8), org_former_slug = slug,
		kind = 'external', org_slug = NULL, status = 'suspended', org_closed_at = now(), org_deleted_at = COALESCE(org_deleted_at, now()),
		closed_at = COALESCE(closed_at, now()),
		org_candidate_tenant_id = '', org_candidate_uid = '', org_candidate_since = NULL, updated_at = now()
		WHERE id = $1`, id); err != nil {
		return mapErr(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE cost_sources SET status = $2 WHERE customer_id = $1`, id, StatusDisabled); err != nil {
		return mapErr(err)
	}
	// Its spend stops end with it: lifting one later would act on the name.
	if _, err := tx.ExecContext(ctx, `UPDATE spend_stops SET cleared_at = now()
		WHERE cleared_at IS NULL AND source_id IN (SELECT id FROM cost_sources WHERE customer_id = $1)`, id); err != nil {
		return mapErr(err)
	}
	// A decision taken about the earlier Organization is neither delivered
	// to its successor nor returned as the successor's own.
	if _, err := tx.ExecContext(ctx, `DELETE FROM event_outbox e USING entitlement_decisions d
		WHERE e.id = d.id AND e.published_at IS NULL AND d.org_slug = $1`, slug); err != nil {
		return mapErr(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE entitlement_decisions SET superseded_at = now() WHERE org_slug = $1 AND superseded_at IS NULL`, slug); err != nil {
		return mapErr(err)
	}
	return nil
}

// The sovereign-admin's two answers for an undecided record.
const (
	OrgIdentityContinue = "continue"
	OrgIdentityClose    = "close"
)

// DecideOrganizationIdentity applies the sovereign-admin's answer. candidate
// is the uid of the Organization the answer was given about: ErrConflict when
// the record waits for no answer or for one about another Organization.
//
// Continue makes the record the Organization's own; the time between the two
// Organizations is not metered. Close ends the record, and the Organization
// gets its own at the next synchronisation.
func (s *Store) DecideOrganizationIdentity(ctx context.Context, id, decision, candidate string) (Customer, error) {
	if decision != OrgIdentityContinue && decision != OrgIdentityClose {
		return Customer{}, fmt.Errorf("%w: decision must be %s or %s", ErrInvalid, OrgIdentityContinue, OrgIdentityClose)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Customer{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var waiting string
	if decision == OrgIdentityClose {
		if err := lockOrganizationName(ctx, tx, id); err != nil {
			return Customer{}, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT org_candidate_uid FROM customers WHERE id = $1 FOR UPDATE`, id).Scan(&waiting); err != nil {
		return Customer{}, mapErr(err)
	}
	if waiting == "" || waiting != candidate {
		return Customer{}, fmt.Errorf("%w: this record does not wait for a decision about that Organization; read it again", ErrConflict)
	}
	if decision == OrgIdentityClose {
		if err := closeOrganizationCustomer(ctx, tx, id); err != nil {
			return Customer{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE cost_sources s SET last_collected_at = GREATEST(s.last_collected_at, c.org_candidate_since)
			FROM customers c WHERE c.id = $1 AND s.customer_id = c.id AND s.kind = $2`, id, SourceKindOrg); err != nil {
			return Customer{}, mapErr(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE customers SET status = 'active', org_tenant_id = org_candidate_tenant_id, org_uid = org_candidate_uid,
			org_deleted_at = NULL, org_candidate_tenant_id = '', org_candidate_uid = '', org_candidate_since = NULL, updated_at = now()
			WHERE id = $1`, id); err != nil {
			return Customer{}, mapErr(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Customer{}, err
	}
	return s.GetCustomer(ctx, OperatorScope, id)
}

// execOneCustomer runs an update of one customer row; no row is ErrNotFound.
func (s *Store) execOneCustomer(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MigrationOrgIdentity is the schema version that adds the Organization's
// identity to its customer. Located by content, like the others.
var MigrationOrgIdentity = func() int {
	for i, m := range migrations {
		if m == orgIdentityMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// orgIdentityMigrationSQL only adds columns: a record gets its identity from
// the live Organization at the first synchronisation, where the two can be
// compared. org_since is set on the record of an Organization that took a
// name over: usage from before it belongs to the closed record org_former_slug
// names.
const orgIdentityMigrationSQL = `
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_tenant_id TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_uid TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_since TIMESTAMPTZ;
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_deleted_at TIMESTAMPTZ;
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_closed_at TIMESTAMPTZ;
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_former_slug TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_candidate_tenant_id TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_candidate_uid TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN IF NOT EXISTS org_candidate_since TIMESTAMPTZ;
`
