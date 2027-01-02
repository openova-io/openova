package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/openova-io/openova/core/services/shared/outbox"
)

// Tables keeps the Organizations, their members and their waiting events in
// PostgreSQL (docs/adr/0049, step 4). It is the second store behind
// Organizations. The service works on it once the marker says that the records
// were moved here (store_in_use.go), which a later release does. Until then only
// the rehearsal of that move writes into the tables, and it takes back what it
// wrote (rehearsal.go).
//
// Its one rule: a change locks the row of its Organization (SELECT ... FOR
// UPDATE), reads the record under that lock, decides on it, and commits the
// record together with its events. Two changes of one Organization therefore
// run one after the other, in every process, and a change that is cut off
// leaves nothing behind. The boundary of this order is one Organization; two of
// them never wait for each other. The pattern is a pessimistic row lock with a
// transactional outbox; of the two sides of CAP it takes consistency: without
// the database a change is refused.
//
// The files: postgres_transaction.go runs the transactions, postgres_record.go
// puts a record into its row, postgres_changes.go holds the changes,
// postgres_members.go the members and postgres_reads.go the reads. move_copy.go
// copies the documents into the tables and compares them.
type Tables struct {
	db          *sql.DB
	unannounced seenAnnouncements
	teams       organizationLocks // LockTeam
	clock       func() time.Time  // nil: the machine's
}

// NewTables is the store on the database db, whose tables CreateSchema made.
func NewTables(db *sql.DB) *Tables { return &Tables{db: db} }

// SetClock gives the store another clock than the machine's, before its first
// use.
func (s *Tables) SetClock(now func() time.Time) { s.clock = now }

func (s *Tables) now() time.Time {
	if s.clock != nil {
		return s.clock().UTC()
	}
	return time.Now().UTC()
}

// Organizations is the seam in front of this store. The events of a change wait
// beside its record (Tables.Events), so out is not used.
func (s *Tables) Organizations(Events) Organizations { return s }

// Launches is what a launch reads and writes.
func (s *Tables) Launches() LaunchRecords { return s }

// schema are the tables. Every statement may run again and only adds: a program
// of an earlier release works on with what it finds.
//
// The columns are what the database itself searches, sorts or compares. The
// rest of a record is data, one value with the names of the document store, so
// a field that this program does not know is kept as well.
//
// A name (slug) has no unique index: that is a rule of its own with a clean-up
// in front of it. The open invitations of one mail address are not an index
// either but a decision under the lock of the Organization (AddMember), because
// an older record may hold several.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS organizations (
		id         TEXT PRIMARY KEY CHECK (id <> ''),
		slug       TEXT NOT NULL,
		owner_id   TEXT NOT NULL,
		status     TEXT NOT NULL,
		launch_run BIGINT NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL,
		data       JSONB NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS organizations_slug_idx ON organizations (slug)`,
	`CREATE INDEX IF NOT EXISTS organizations_owner_idx ON organizations (owner_id)`,
	`CREATE INDEX IF NOT EXISTS organizations_created_idx ON organizations (created_at DESC, id)`,
	`CREATE TABLE IF NOT EXISTS organization_members (
		id              TEXT PRIMARY KEY CHECK (id <> ''),
		organization_id TEXT NOT NULL REFERENCES organizations (id),
		user_id         TEXT NOT NULL DEFAULT '',
		email           TEXT NOT NULL DEFAULT '',
		role            TEXT NOT NULL,
		joined_at       TIMESTAMPTZ NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS organization_members_organization_idx ON organization_members (organization_id)`,
	`CREATE INDEX IF NOT EXISTS organization_members_user_idx ON organization_members (user_id) WHERE user_id <> ''`,
	`CREATE UNIQUE INDEX IF NOT EXISTS organization_members_person_key
	   ON organization_members (organization_id, user_id) WHERE user_id <> ''`,
	// The marker of a finished move: with its one row the tables are the store,
	// without it the documents are (ChooseStore). Nothing in this release writes
	// it. Its columns are its form: a service refuses to start on a marker with
	// others, because it cannot know what they say.
	`CREATE TABLE IF NOT EXISTS organizations_moved (
		only_row BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (only_row),
		moved_at TIMESTAMPTZ NOT NULL
	)`,
}

// oneAtATime is the lock of whoever makes the tables or rehearses the move.
const oneAtATime = `SELECT pg_advisory_xact_lock(hashtextextended('organizations schema ' || current_schema(), 0))`

// makeTables creates what is missing of the tables.
func makeTables(ctx context.Context, tx *sql.Tx) error {
	for _, statement := range append(slices.Clone(schema), outbox.Statements()...) {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// CreateSchema creates what is missing of the tables, in one transaction. Two
// processes that start at the same moment do it one after the other: without the
// lock the second of two CREATE TABLE IF NOT EXISTS at once can fail.
func (s *Tables) CreateSchema(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: create the tables of the organizations: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // after the commit there is nothing to roll back
	if _, err = tx.ExecContext(ctx, oneAtATime); err == nil {
		err = makeTables(ctx, tx)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("store: create the tables of the organizations: %w", err)
	}
	return nil
}
