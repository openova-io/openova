package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// All returns the latest MaxListed requests of every submitter, newest first. An approved request
// carries what the registrar holds for its client.
func (s *Store) All(ctx context.Context) ([]AdminRequest, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, partner_id, legal_name, application, state, created_at, decided_at,
			submitted_by, decided_by
		FROM onboarding_request ORDER BY id DESC LIMIT $1`, MaxListed)
	if err != nil {
		return nil, fmt.Errorf("portal store: read the requests: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AdminRequest, error) {
		var r AdminRequest
		err := row.Scan(&r.ID, &r.PartnerID, &r.LegalName, &r.Application, &r.State, &r.CreatedAt, &r.DecidedAt,
			&r.SubmittedBy, &r.DecidedBy)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("portal store: read the requests: %w", err)
	}
	for i := range out {
		if out[i].State != "approved" {
			continue
		}
		g, err := s.registration(ctx, out[i].Request)
		if err != nil {
			return nil, err
		}
		out[i].Registrar = g
	}
	return out, nil
}

// Decide records state on a submitted request, by the admin by. The update holds only while the
// request is submitted, so of two admins deciding at once one records and the other reads the
// state the first recorded. An approval files the request's certificate request for the registrar
// in the same transaction, so an approved request has it filed exactly once or is not approved.
func (s *Store) Decide(ctx context.Context, id int64, state, by string) error {
	recorded := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var partnerID string
		var application []byte
		err := tx.QueryRow(ctx, `UPDATE onboarding_request SET state = $2, decided_by = $3, decided_at = $4
			WHERE id = $1 AND state = 'submitted' RETURNING partner_id, application`,
			id, state, by, s.now().UTC().Truncate(time.Microsecond)).Scan(&partnerID, &application)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		recorded = true
		if state != "approved" {
			return nil
		}
		return fileCertificateRequest(ctx, tx, partnerID, application)
	})
	if err != nil {
		return fmt.Errorf("portal store: record the decision: %w", err)
	}
	if recorded {
		return nil
	}
	var held string
	err = s.pool.QueryRow(ctx, `SELECT state FROM onboarding_request WHERE id = $1`, id).Scan(&held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrUnknown
	case err != nil:
		return fmt.Errorf("portal store: read the request: %w", err)
	case held == state:
		return nil
	}
	return &StateError{State: held}
}

// fileCertificateRequest adds the certificate request of a stored submission to the registrar's
// table as a pending row, which wakes the registrar at commit. A submission with a certificate of
// its own has nothing to sign.
func fileCertificateRequest(ctx context.Context, tx pgx.Tx, partnerID string, application []byte) error {
	var sub Submission
	if err := json.Unmarshal(application, &sub); err != nil {
		return fmt.Errorf("read the stored submission: %w", err)
	}
	app := sub.Application
	if app.CertificateRequest == "" || app.Certificate != "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO registrar_certificate_requests (partner_id, application_id, request)
		VALUES ($1, $2, $3)`, partnerID, app.ID, app.CertificateRequest); err != nil {
		return fmt.Errorf("file the certificate request: %w", err)
	}
	return nil
}

// Dead returns the latest MaxListed dead deliveries of the relay's log, newest first.
func (s *Store) Dead(ctx context.Context) ([]Delivery, error) {
	rows, err := s.pool.Query(ctx, `SELECT d.id::text, d.outbox_id::text, coalesce(o.type, ''), coalesce(o.client_id, ''),
			d.attempt, d.status_code, d.at
		FROM delivery d LEFT JOIN outbox o ON o.id = d.outbox_id
		WHERE d.state = 'dead' ORDER BY d.at DESC, d.id DESC LIMIT $1`, MaxListed)
	if err != nil {
		return nil, logError("read the delivery log", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Delivery, error) {
		var d Delivery
		err := row.Scan(&d.ID, &d.OutboxID, &d.Type, &d.ClientID, &d.Attempt, &d.StatusCode, &d.At)
		return d, err
	})
	if err != nil {
		return nil, logError("read the delivery log", err)
	}
	return out, nil
}

// Replay makes a dead delivery pending again and due now. Its attempts are left as they are:
// the relay makes one more.
func (s *Store) Replay(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE delivery SET state = 'pending', next_at = $2 WHERE id::text = $1 AND state = 'dead'`,
		id, s.now().UTC())
	if err != nil {
		return logError("replay the delivery", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var held string
	err = s.pool.QueryRow(ctx, `SELECT state FROM delivery WHERE id::text = $1`, id).Scan(&held)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ErrUnknown
	case err != nil:
		return logError("read the delivery", err)
	}
	return &StateError{State: held}
}

// logError names a delivery log that does not exist ErrNoLog: the relay creates its tables.
func logError(doing string, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42P01" {
		return ErrNoLog
	}
	return fmt.Errorf("portal store: %s: %w", doing, err)
}
