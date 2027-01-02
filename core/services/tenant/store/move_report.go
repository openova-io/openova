package store

import (
	"errors"
	"regexp"
	"slices"
	"time"
)

// The stores that the marker can name.
const (
	StoreDocuments = "documents"
	StoreTables    = "tables"
)

// The results of a rehearsal.
const (
	RehearsalNotRun       = "not_run"
	RehearsalRunning      = "running"
	RehearsalWouldSucceed = "would_succeed"
	RehearsalWouldFail    = "would_fail"
	RehearsalNotFinished  = "not_finished" // it says nothing about the move
)

// RehearsalReport is what a sovereign-admin reads about the move of the
// Organizations from the documents into the tables (docs/RUNBOOKS.md 2.49).
//
// It holds ids, names of fields and sums. It never holds a mail address, a name
// or any other value of a record, nor the text of a database error, which can
// quote one.
type RehearsalReport struct {
	// StoreInUse is the store of this release, StoreMarked the one that the
	// marker in the new database names: "" when it could not be read.
	StoreInUse  string `json:"store_in_use"`
	StoreMarked string `json:"store_marked"`

	Result    string     `json:"result"`
	Reason    string     `json:"reason,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// DurationSeconds is the time of the copy and the comparison, without the
	// wait for the database: about as long the move itself will take.
	DurationSeconds float64 `json:"duration_seconds"`

	Organizations MoveSums      `json:"organizations"`
	Members       MoveSums      `json:"members"`
	Findings      []MoveFinding `json:"findings"`
}

// MoveSums are the sums of one table. Read is Copied + LeftOut + Merged + Failed.
type MoveSums struct {
	Read    int64 `json:"read"`
	Copied  int64 `json:"copied"`   // and found again as they were
	LeftOut int64 `json:"left_out"` // for a reason that does not stop the move
	Merged  int64 `json:"merged"`   // into the row that the person has already
	Failed  int64 `json:"failed"`
	Added   int64 `json:"added"` // rows that no document holds
}

// MoveFinding is one kind of finding in one table.
type MoveFinding struct {
	Kind         string `json:"kind"`
	Table        string `json:"table"`
	Means        string `json:"means"`
	StopsTheMove bool   `json:"stops_the_move"`
	Count        int64  `json:"count"`
	// Records are the first ones, shownRecords at most.
	Records []MoveRecord `json:"records"`
}

// MoveRecord names a record of a finding by its ids.
type MoveRecord struct {
	ID           string   `json:"id,omitempty"`
	Organization string   `json:"organization_id,omitempty"`
	Other        string   `json:"other_id,omitempty"` // the row that is there already
	Fields       []string `json:"fields,omitempty"`
}

const (
	shownRecords = 100
	shownFields  = 20
	notShown     = "(not shown)"
)

const (
	tableOrganizations = "organizations"
	tableMembers       = "organization_members"
)

// The kinds of findings.
const (
	foundRefused      = "refused"
	foundDifferent    = "different"
	foundLost         = "lost"
	foundTwice        = "second_row_of_a_person"
	foundWithoutOwn   = "organization_not_copied"
	foundMore         = "rows_too_many"
	foundOrphan       = "without_organization"
	foundMeanwhile    = "came_while_it_ran"
	foundOwnerAdded   = "owner_added"
	foundOwnerDiffers = "owner_has_another_role"
)

// findings says for each kind what it means and whether the move would stop.
var findings = map[string]struct {
	means string
	stops bool
}{
	foundRefused:      {"The tables do not take this record as it is.", true},
	foundDifferent:    {"The copy is not the same as the document in the fields named.", true},
	foundLost:         {"The record was written and is not there.", true},
	foundTwice:        {"The person is a member of this Organization twice. The move keeps one row, the owner's, otherwise the newest; other_id is the row that was there first.", false},
	foundWithoutOwn:   {"The Organization of this member could not be copied, so the member was not either.", true},
	foundMore:         {"The tables hold more rows than were copied.", true},
	foundOrphan:       {"The Organization of this member does not exist. The move leaves the member out.", false},
	foundMeanwhile:    {"The Organization of this member was created while the rehearsal ran.", false},
	foundOwnerAdded:   {"No member of this Organization was its owner. The move adds the person who created it.", false},
	foundOwnerDiffers: {"No member of this Organization is its owner, and the person who created it is a member with another role. The move leaves that as it is.", false},
}

// found adds count records of one kind, of which record is the first.
func (r *RehearsalReport) found(kind, table string, record MoveRecord) {
	r.foundMany(kind, table, 1, record)
}

func (r *RehearsalReport) foundMany(kind, table string, count int64, records ...MoveRecord) {
	i := slices.IndexFunc(r.Findings, func(f MoveFinding) bool { return f.Kind == kind && f.Table == table })
	if i < 0 {
		i = len(r.Findings)
		r.Findings = append(r.Findings, MoveFinding{Kind: kind, Table: table,
			Means: findings[kind].means, StopsTheMove: findings[kind].stops, Records: []MoveRecord{}})
	}
	f := &r.Findings[i]
	f.Count += count
	for _, record := range records {
		if len(f.Records) < shownRecords {
			f.Records = append(f.Records, record.shown())
		}
	}
}

// stops says whether a finding would end the move.
func (r *RehearsalReport) stops() bool {
	return slices.ContainsFunc(r.Findings, func(f MoveFinding) bool { return f.StopsTheMove })
}

// An id or the name of a field is shown only when it looks like one: both come
// from documents, and an address in the wrong place must not reach a report.
var (
	idShape    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	fieldShape = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
)

func shown(text string, shape *regexp.Regexp) string {
	if text == "" || shape.MatchString(text) {
		return text
	}
	return notShown
}

func (m MoveRecord) shown() MoveRecord {
	m.ID, m.Organization, m.Other = shown(m.ID, idShape), shown(m.Organization, idShape), shown(m.Other, idShape)
	fields := m.Fields
	m.Fields = nil
	for _, name := range fields[:min(len(fields), shownFields)] {
		m.Fields = append(m.Fields, shown(name, fieldShape))
	}
	return m
}

// wrongField says that a field of a document does not have the form that the
// tables need. It names the field and holds nothing of its value.
type wrongField struct{ name, is string }

func (w *wrongField) Error() string { return "the field " + w.name + " " + w.is }

// wrongFields are the fields that an error names.
func wrongFields(err error) []string {
	if several, ok := err.(interface{ Unwrap() []error }); ok {
		var names []string
		for _, one := range several.Unwrap() {
			names = append(names, wrongFields(one)...)
		}
		return names
	}
	var wrong *wrongField
	if errors.As(err, &wrong) {
		return []string{wrong.name}
	}
	return nil
}
