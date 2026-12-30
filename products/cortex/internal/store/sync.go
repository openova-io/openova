package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The sync runs of the connectors that fetch (migration 0003). The query process starts a run;
// the index process creates its fetch Job, takes what the Job posts and ends the run. Only a
// posted run whose count equals the items it saw removes documents: a failed, incomplete or
// timed-out fetch is unknown, never empty.

// SyncRun is one fetch of a source, with the connector block of the source.
type SyncRun struct {
	ID        string
	SourceID  string
	State     string // requested, running, posted, failed or timed_out
	JobName   string
	Items     int
	Deadline  time.Time // zero until the run is running
	Connector string
	Config    []byte // the source's connector block, as JSON
}

// Errors of the sync runs.
var (
	ErrRunClosed = errors.New("store: the sync run is not running")
	ErrRunFull   = errors.New("store: the sync run holds its largest number of items")
	// ErrBadCredential: the source's credential is not the name of a secret of its own namespace.
	ErrBadCredential = errors.New("store: the source's credential is not a secret name")
	// ErrNotFetched: the source's connector fetches nothing; it takes uploads.
	ErrNotFetched = errors.New("store: the source's connector does not fetch")
)

// credentialName is the form of a credential's name: a DNS-1123 label, so it names one secret of
// the Organization's own namespace and never a path, another namespace or a second line.
var credentialName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// SyncItem is the payload of a sync job: the run and the step, start or check.
type SyncItem struct {
	RunID string `json:"runId"`
	Step  string `json:"step"`
}

// StartSync opens a sync run of the source id and queues its start job, in one transaction,
// and returns the job's id. It returns ErrSyncRunning when a run of the source is open,
// ErrNotFound when the source does not exist, ErrNotFetched when it is not a git or web source
// and ErrBadCredential when the source's credential is not a secret name.
func (p *Postgres) StartSync(ctx context.Context, sourceID string) (string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", wrap(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var connector, credential string
	err = tx.QueryRow(ctx, `SELECT coalesce(connector, ''), coalesce(connector_config->>'credential', '') FROM source WHERE id = $1`,
		sourceID).Scan(&connector, &credential)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: source %s", ErrNotFound, sourceID)
	}
	if err != nil {
		return "", wrap(err)
	}
	if connector != "git" && connector != "web" {
		return "", fmt.Errorf("%w: %q", ErrNotFetched, connector)
	}
	if credential != "" && !credentialName.MatchString(credential) {
		return "", fmt.Errorf("%w: %q", ErrBadCredential, credential)
	}
	var runID string
	err = tx.QueryRow(ctx, `INSERT INTO sync_run (id, source_id) VALUES (gen_random_uuid(), $1) RETURNING id::text`, sourceID).Scan(&runID)
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return "", ErrSyncRunning
		case "23503":
			return "", fmt.Errorf("%w: source %s", ErrNotFound, sourceID)
		}
	}
	if err != nil {
		return "", wrap(err)
	}
	item, _ := json.Marshal(SyncItem{RunID: runID, Step: "start"})
	jobID, err := enqueue(ctx, tx, Job{Kind: "sync", SourceID: sourceID, Item: item})
	if err != nil {
		return "", err
	}
	return jobID, wrap(tx.Commit(ctx))
}

// SyncRun returns the run id with the connector block of its source; ErrNotFound when there is
// none.
func (p *Postgres) SyncRun(ctx context.Context, id string) (SyncRun, error) {
	var r SyncRun
	if !uuidForm.MatchString(id) {
		return r, fmt.Errorf("%w: sync run %q", ErrNotFound, id)
	}
	var deadline *time.Time
	err := p.pool.QueryRow(ctx, `SELECT r.id::text, r.source_id, r.state, coalesce(r.job_name, ''), coalesce(r.items, 0), r.deadline,
  coalesce(s.connector, ''), s.connector_config FROM sync_run r JOIN source s ON s.id = r.source_id WHERE r.id = $1::uuid`, id).
		Scan(&r.ID, &r.SourceID, &r.State, &r.JobName, &r.Items, &deadline, &r.Connector, &r.Config)
	if deadline != nil {
		r.Deadline = *deadline
	}
	return r, notFound(err, "sync run "+id)
}

// BeginRun sets the requested run id running under the Job jobName with a deadline of within
// from now, sets its source syncing and queues the check job due at the deadline, in one
// transaction. It returns false when the run is not requested.
func (p *Postgres) BeginRun(ctx context.Context, id, jobName string, within time.Duration) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, wrap(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var sourceID string
	var deadline time.Time
	err = tx.QueryRow(ctx, `UPDATE sync_run SET state = 'running', job_name = $2, deadline = now() + $3 * interval '1 second', updated_at = now()
WHERE id = $1::uuid AND state = 'requested' RETURNING source_id, deadline`, id, jobName, within.Seconds()).Scan(&sourceID, &deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, wrap(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE source SET state = 'syncing' WHERE id = $1`, sourceID); err != nil {
		return false, wrap(err)
	}
	item, _ := json.Marshal(SyncItem{RunID: id, Step: "check"})
	if _, err := enqueue(ctx, tx, Job{Kind: "sync", SourceID: sourceID, Item: item, NotBefore: deadline}); err != nil {
		return false, err
	}
	return true, wrap(tx.Commit(ctx))
}

// EndRun sets the running run id failed or timed_out with reason, and its source error with
// reason as the last error, in one transaction; nothing is removed. timed_out holds only once
// the deadline passed by the database's clock. It returns false when the run did not change.
func (p *Postgres) EndRun(ctx context.Context, id, state, reason string) (bool, error) {
	if state != "failed" && state != "timed_out" {
		return false, fmt.Errorf("store: a run does not end %q", state)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, wrap(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var sourceID string
	err = tx.QueryRow(ctx, `UPDATE sync_run SET state = $2, error = $3, updated_at = now()
WHERE id = $1::uuid AND state = 'running' AND ($2 = 'failed' OR deadline <= now()) RETURNING source_id`, id, state, reason).Scan(&sourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, wrap(err)
	}
	if err := closeRun(ctx, tx, id, sourceID, reason); err != nil {
		return false, err
	}
	return true, wrap(tx.Commit(ctx))
}

// closeRun sets the source error with reason, or idle with a new last sync when reason is
// empty, and forgets the items the run saw.
func closeRun(ctx context.Context, tx pgx.Tx, runID, sourceID, reason string) error {
	q := `UPDATE source SET state = 'error', last_error = $2 WHERE id = $1`
	args := []any{sourceID, reason}
	if reason == "" {
		q, args = `UPDATE source SET state = 'idle', last_error = NULL, last_sync_at = now() WHERE id = $1`, args[:1]
	}
	if _, err := tx.Exec(ctx, q, args...); err != nil {
		return wrap(err)
	}
	_, err := tx.Exec(ctx, `DELETE FROM sync_seen WHERE run_id = $1::uuid`, runID)
	return wrap(err)
}

// SeeItem records that the running run id saw the item externalID with the content hash sum,
// and queues job, its index job, unless the source holds that item with that content already,
// in one transaction. It returns false when the run saw the item before or the content did not
// change; ErrRunClosed when the run is not running; ErrRunFull when the run saw limit items.
func (p *Postgres) SeeItem(ctx context.Context, id, externalID, sum string, limit int, job Job) (bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, wrap(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var state, sourceID string
	// FOR UPDATE: the posts of one run take their turns, so the count of the items it saw
	// never passes limit between two posts that each read it below limit.
	err = tx.QueryRow(ctx, `SELECT state, source_id FROM sync_run WHERE id = $1::uuid FOR UPDATE`, id).Scan(&state, &sourceID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && state != "running" {
		return false, ErrRunClosed
	}
	if err != nil {
		return false, wrap(err)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO sync_seen (run_id, external_id, sha256)
SELECT $1::uuid, $2, $3 WHERE (SELECT count(*) FROM sync_seen WHERE run_id = $1::uuid) < $4
ON CONFLICT DO NOTHING`, id, externalID, sum, limit)
	if err != nil {
		return false, wrap(err)
	}
	if tag.RowsAffected() == 0 {
		var seen bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sync_seen WHERE run_id = $1::uuid AND external_id = $2)`, id, externalID).Scan(&seen); err != nil {
			return false, wrap(err)
		}
		if !seen {
			return false, ErrRunFull
		}
		return false, wrap(tx.Commit(ctx))
	}
	var same bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM document WHERE source_id = $1 AND external_id = $2
  AND content_sha256 = $3 AND state <> 'failed')`, sourceID, externalID, sum).Scan(&same); err != nil {
		return false, wrap(err)
	}
	if !same {
		job.SourceID = sourceID
		if _, err := enqueue(ctx, tx, job); err != nil {
			return false, err
		}
	}
	return !same, wrap(tx.Commit(ctx))
}

// CompleteRun ends the running run id with the count of items the Job reported, in one
// transaction. When count equals the items the run saw, the run is posted, its source idle,
// and a delete job is queued for each document of the source the run did not see; otherwise
// the run fails as incomplete and nothing is removed. It returns the state of the run after:
// a run that was not running is unchanged. ErrNotFound when there is no run id.
func (p *Postgres) CompleteRun(ctx context.Context, id string, count int) (string, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", wrap(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// As in PutDocument: no removal is decided beside a change of the definitions.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, applyLock); err != nil {
		return "", wrap(err)
	}
	var state, sourceID string
	err = tx.QueryRow(ctx, `SELECT state, source_id FROM sync_run WHERE id = $1::uuid FOR UPDATE`, id).Scan(&state, &sourceID)
	if err != nil {
		return "", notFound(err, "sync run "+id)
	}
	if state != "running" {
		return state, nil
	}
	var seen int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM sync_seen WHERE run_id = $1::uuid`, id).Scan(&seen); err != nil {
		return "", wrap(err)
	}
	if seen != count {
		reason := fmt.Sprintf("incomplete: the fetch reported %d items and posted %d", count, seen)
		if _, err := tx.Exec(ctx, `UPDATE sync_run SET state = 'failed', error = $2, updated_at = now() WHERE id = $1::uuid`, id, reason); err != nil {
			return "", wrap(err)
		}
		if err := closeRun(ctx, tx, id, sourceID, reason); err != nil {
			return "", err
		}
		return "failed", wrap(tx.Commit(ctx))
	}
	if _, err := tx.Exec(ctx, `INSERT INTO job (id, kind, source_id, document_id, state, item)
SELECT gen_random_uuid(), 'delete', d.source_id, d.id, 'queued', jsonb_build_object('object', d.object_key)
FROM document d WHERE d.source_id = $2 AND NOT EXISTS (
  SELECT 1 FROM sync_seen s WHERE s.run_id = $1::uuid AND s.external_id = d.external_id)`, id, sourceID); err != nil {
		return "", wrap(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE sync_run SET state = 'posted', items = $2, updated_at = now() WHERE id = $1::uuid`, id, count); err != nil {
		return "", wrap(err)
	}
	if err := closeRun(ctx, tx, id, sourceID, ""); err != nil {
		return "", err
	}
	return "posted", wrap(tx.Commit(ctx))
}
