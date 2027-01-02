package store

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lib/pq"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// move copies the documents into the tables inside one transaction and compares
// every row with the document it was made from (docs/adr/0049, "The rule of the
// comparison"). Who began the transaction decides what becomes of it.
//
// Each document that is read ends in exactly one of four sums: copied, left
// out, merged, or failed. A record that the tables refuse is a finding with its id and
// does not end the copy, so that one run names all of them; an error of the
// database itself ends it.
type move struct {
	tx                     *sql.Tx
	organizations, members *mongo.Collection
	report                 *RehearsalReport
	// held says that nobody can write the documents meanwhile, so each number
	// has to be exact and a record that came since is a fault.
	held bool
}

// errCutShort says that fewer documents were read than there are.
var errCutShort = errors.New("store: the documents were not read to their end")

func (m *move) run(ctx context.Context) error {
	for _, part := range []struct {
		table string
		from  *mongo.Collection
		which bson.D // what the service itself reads there as a record
		sums  *MoveSums
		copy  func(context.Context, []bson.Raw) error
	}{
		{tableOrganizations, m.organizations, organizationsOnly, &m.report.Organizations, m.copyOrganizations},
		{tableMembers, m.members, bson.D{}, &m.report.Members, m.copyMembers},
	} {
		before, err := count(ctx, part.from, part.which)
		if err != nil {
			return err
		}
		if err := each(ctx, part.from, part.which, func(some []bson.Raw) error {
			part.sums.Read += int64(len(some))
			return part.copy(ctx, some)
		}); err != nil {
			return err
		}
		after, err := count(ctx, part.from, part.which)
		if err != nil {
			return err
		}
		if part.sums.Read < min(before, after) || m.held && (before != after || part.sums.Read != after) {
			return errCutShort
		}
	}
	// Counted before the owners are added: they are no copies.
	for table, sums := range map[string]*MoveSums{tableOrganizations: &m.report.Organizations, tableMembers: &m.report.Members} {
		var rows int64
		if err := m.tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&rows); err != nil {
			return err
		}
		if more := rows - sums.Copied - m.different(table); more > 0 {
			m.report.foundMany(foundMore, table, more)
		}
	}
	return m.addOwners(ctx)
}

// different is how many rows of the table are there and are not their document.
func (m *move) different(table string) int64 {
	for _, f := range m.report.Findings {
		if f.Kind == foundDifferent && f.Table == table {
			return f.Count
		}
	}
	return 0
}

func (m *move) fail(sums *MoveSums, kind, table string, record MoveRecord) {
	sums.Failed++
	m.report.found(kind, table, record)
}

// organizationCopy is a document and its row.
type organizationCopy struct {
	doc bson.D
	row row
}

func (m *move) copyOrganizations(ctx context.Context, some []bson.Raw) error {
	sums := &m.report.Organizations
	copies := map[string]organizationCopy{}
	var ids []string
	for _, raw := range some {
		var doc bson.D
		r, err := row{}, bson.Unmarshal(raw, &doc)
		if err == nil {
			r, err = rowOf(doc)
		}
		if err != nil {
			m.fail(sums, foundRefused, tableOrganizations, MoveRecord{ID: textOf(raw, "_id"), Fields: wrongFields(err)})
			continue
		}
		ids = append(ids, r.id)
		copies[r.id] = organizationCopy{doc, r}
	}
	written, err := m.write(ctx, ids, func(ids []string) (string, []any) {
		rows := make([]row, len(ids))
		for i, id := range ids {
			rows[i] = copies[id].row
		}
		column := func(of func(row) string) any { return pq.Array(valuesOf(rows, of)) }
		return `INSERT INTO organizations (` + columns + `)
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::bigint[], $6::timestamptz[],
				$7::timestamptz[], $8::jsonb[]) RETURNING id`,
			[]any{
				column(func(r row) string { return r.id }),
				column(func(r row) string { return r.slug }),
				column(func(r row) string { return r.owner }),
				column(func(r row) string { return r.status }),
				pq.Array(valuesOf(rows, func(r row) int64 { return r.launch })),
				column(func(r row) string { return moment(r.created) }),
				column(func(r row) string { return moment(r.updated) }),
				column(func(r row) string { return string(r.data) }),
			}
	})
	if err != nil {
		return err
	}
	for _, id := range written.refused {
		m.fail(sums, foundRefused, tableOrganizations, MoveRecord{ID: id})
	}
	there, err := m.readOrganizations(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range written.taken {
		is, ok := there[id]
		if !ok {
			m.fail(sums, foundLost, tableOrganizations, MoveRecord{ID: id})
			continue
		}
		fields, err := difference(copies[id].doc, is)
		if err != nil {
			return err
		}
		if len(fields) > 0 {
			m.fail(sums, foundDifferent, tableOrganizations, MoveRecord{ID: id, Fields: fields})
			continue
		}
		sums.Copied++
	}
	return nil
}

// readOrganizations reads rows back as the documents they stand for; one that
// cannot be read any more is an empty document, which differs in every field.
func (m *move) readOrganizations(ctx context.Context, ids []string) (map[string]bson.D, error) {
	rows, err := m.tx.QueryContext(ctx, `SELECT `+columns+` FROM organizations WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	there := map[string]bson.D{}
	for rows.Next() {
		var r row
		if err := rows.Scan(r.fields()...); err != nil {
			return nil, err
		}
		there[r.id] = bson.D{}
		if found, err := r.record(); err == nil {
			there[r.id] = found.doc
		}
	}
	return there, rows.Err()
}

func (m *move) copyMembers(ctx context.Context, some []bson.Raw) error {
	sums := &m.report.Members
	copies := map[string]Member{}
	var read []Member
	var owners []string // the Organizations that the members name
	for _, raw := range some {
		member, err := memberOf(raw)
		if err != nil {
			m.fail(sums, foundRefused, tableMembers, MoveRecord{ID: textOf(raw, "_id"),
				Organization: textOf(raw, "tenant_id"), Fields: wrongFields(err)})
			continue
		}
		read = append(read, member)
		owners = append(owners, member.TenantID)
	}
	copied := map[string]bool{}
	if err := m.pairs(ctx, func(id, _ string) { copied[id] = true },
		`SELECT id, id FROM organizations WHERE id = ANY($1)`, pq.Array(owners)); err != nil {
		return err
	}
	var ids, apart []string
	for _, member := range read {
		copies[member.ID] = member
		if copied[member.TenantID] {
			ids = append(ids, member.ID)
		} else {
			apart = append(apart, member.ID)
		}
	}
	if err := m.withoutOrganization(ctx, apart, copies); err != nil {
		return err
	}
	written, err := m.write(ctx, ids, func(ids []string) (string, []any) {
		rows := make([]Member, len(ids))
		for i, id := range ids {
			rows[i] = copies[id]
		}
		column := func(of func(Member) string) any { return pq.Array(valuesOf(rows, of)) }
		// A person who is there already is not an error of the statement: the
		// row that is missing in the answer is looked at below.
		return `INSERT INTO organization_members (` + memberColumns + `)
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::timestamptz[])
			ON CONFLICT (organization_id, user_id) WHERE user_id <> '' DO NOTHING RETURNING id`,
			[]any{
				column(func(m Member) string { return m.ID }),
				column(func(m Member) string { return m.TenantID }),
				column(func(m Member) string { return m.UserID }),
				column(func(m Member) string { return m.Email }),
				column(func(m Member) string { return m.Role }),
				column(func(m Member) string { return moment(m.JoinedAt) }),
			}
	})
	if err != nil {
		return err
	}
	for _, id := range written.refused {
		m.fail(sums, foundRefused, tableMembers, MoveRecord{ID: id, Organization: copies[id].TenantID})
	}
	there, err := m.readMembers(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range written.taken {
		was := copies[id]
		is, ok := there[id]
		if !ok {
			if err := m.notThere(ctx, was); err != nil {
				return err
			}
			continue
		}
		if fields := memberDifference(was, is); len(fields) > 0 {
			m.fail(sums, foundDifferent, tableMembers, MoveRecord{ID: id, Organization: was.TenantID, Fields: fields})
			continue
		}
		sums.Copied++
	}
	return nil
}

func (m *move) readMembers(ctx context.Context, ids []string) (map[string]Member, error) {
	rows, err := m.tx.QueryContext(ctx, `SELECT `+memberColumns+` FROM organization_members WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	there := map[string]Member{}
	for rows.Next() {
		member, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		there[member.ID] = member
	}
	return there, rows.Err()
}

// notThere settles a member whose row is missing after its insert. A person who
// is a member of the Organization already keeps one row, the one that keptFirst
// names: removing a member then always ends that person's access.
func (m *move) notThere(ctx context.Context, was Member) error {
	sums := &m.report.Members
	var kept Member
	if was.UserID != "" {
		var err error
		kept, err = scanMember(m.tx.QueryRowContext(ctx, `SELECT `+memberColumns+` FROM organization_members WHERE organization_id = $1 AND user_id = $2`,
			was.TenantID, was.UserID))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	record := MoveRecord{ID: was.ID, Organization: was.TenantID, Other: kept.ID}
	if kept.ID == "" {
		m.fail(sums, foundLost, tableMembers, record)
		return nil
	}
	if keptFirst(was, kept) < 0 {
		written, err := m.write(ctx, []string{was.ID}, func([]string) (string, []any) {
			return `UPDATE organization_members SET id = $2, email = $3, role = $4, joined_at = $5::timestamptz WHERE id = $1`,
				[]any{kept.ID, was.ID, was.Email, was.Role, moment(was.JoinedAt)}
		})
		if err != nil {
			return err
		}
		there, err := m.readMembers(ctx, []string{was.ID})
		if err != nil {
			return err
		}
		if len(written.refused) > 0 {
			m.fail(sums, foundRefused, tableMembers, record)
			return nil
		}
		if fields := memberDifference(was, there[was.ID]); len(fields) > 0 {
			record.Fields = fields
			m.fail(sums, foundDifferent, tableMembers, record)
			return nil
		}
	}
	sums.Merged++
	m.report.found(foundTwice, tableMembers, record)
	return nil
}

// keptFirst orders the rows that one person has in one Organization: the higher
// role first, and of two equal ones the older row. The move keeps the first, and
// the documents answer with its role before the move.
func keptFirst(a, b Member) int {
	return cmp.Or(cmp.Compare(rankOf(b.Role), rankOf(a.Role)), a.JoinedAt.Compare(b.JoinedAt), cmp.Compare(a.ID, b.ID))
}

// rankOf orders the roles: owner, then admin, then every other.
func rankOf(role string) int {
	switch role {
	case RoleOwner:
		return 2
	case "admin":
		return 1
	}
	return 0
}

// withoutOrganization sorts the members whose Organization is not in the
// tables. Only a member whose Organization does not exist may be left out; for
// that the documents are asked again, because one may have been created since
// they were read.
func (m *move) withoutOrganization(ctx context.Context, ids []string, members map[string]Member) error {
	if len(ids) == 0 {
		return nil
	}
	asked := make([]string, len(ids))
	for i, id := range ids {
		asked[i] = members[id].TenantID
	}
	exist, err := present(ctx, m.organizations, asked)
	if err != nil {
		return err
	}
	for _, id := range ids {
		record := MoveRecord{ID: id, Organization: members[id].TenantID}
		switch {
		case !exist[record.Organization]:
			m.report.Members.LeftOut++
			m.report.found(foundOrphan, tableMembers, record)
		case m.report.Organizations.Failed > 0 || m.held:
			m.fail(&m.report.Members, foundWithoutOwn, tableMembers, record)
		default:
			m.report.Members.LeftOut++
			m.report.found(foundMeanwhile, tableMembers, record)
		}
	}
	return nil
}

// present says which of the ids are documents of the collection.
func present(ctx context.Context, from *mongo.Collection, ids []string) (map[string]bool, error) {
	found, err := findAll[struct {
		ID string `bson:"_id"`
	}](ctx, from, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}},
		options.Find().SetProjection(bson.D{{Key: "_id", Value: 1}}))
	there := map[string]bool{}
	for _, one := range found {
		there[one.ID] = true
	}
	return there, err
}

// ownerless are the Organizations that lack an owner among their members and
// know who created them.
const ownerless = ` FROM organizations o WHERE o.status <> 'deleted' AND o.owner_id <> ''
	AND NOT EXISTS (SELECT 1 FROM organization_members m WHERE m.organization_id = o.id AND m.role = '` + RoleOwner + `')`

// addOwners heals the one thing that the move heals: an Organization without
// its owner gets the row of the person who created it, as a launch would write
// it (addMember).
func (m *move) addOwners(ctx context.Context) error {
	if err := m.pairs(ctx, func(organization, member string) {
		m.report.found(foundOwnerDiffers, tableMembers, MoveRecord{Organization: organization, Other: member})
	}, `SELECT o.id, p.id FROM (SELECT o.id, o.owner_id`+ownerless+`) o
		JOIN organization_members p ON p.organization_id = o.id AND p.user_id = o.owner_id`); err != nil {
		return err
	}
	return m.pairs(ctx, func(organization, _ string) {
		m.report.Members.Added++
		m.report.found(foundOwnerAdded, tableMembers, MoveRecord{Organization: organization})
	}, `INSERT INTO organization_members (`+memberColumns+`)
		SELECT gen_random_uuid()::text, o.id, o.owner_id, '', '`+RoleOwner+`', now()`+ownerless+`
		ON CONFLICT (organization_id, user_id) WHERE user_id <> '' DO NOTHING RETURNING organization_id, organization_id`)
}

// pairs hands each row of a query, two ids, to do.
func (m *move) pairs(ctx context.Context, do func(a, b string), query string, args ...any) error {
	rows, err := m.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		do(a, b)
	}
	return rows.Err()
}

// written says what became of the records that one statement was given.
type written struct {
	taken   []string // the statement ended without an error
	refused []string // the database refused the value of this record
}

// write inserts the records with these ids in one statement. When the database
// refuses a value, each goes alone, so that the refusal names its record; the
// savepoint keeps the transaction alive for the others.
func (m *move) write(ctx context.Context, ids []string, statement func(ids []string) (string, []any)) (written, error) {
	if len(ids) == 0 {
		return written{}, nil
	}
	query, args := statement(ids)
	_, err := m.tx.ExecContext(ctx, `SAVEPOINT one_statement`)
	if err == nil {
		_, err = m.tx.ExecContext(ctx, query, args...)
	}
	if err == nil {
		_, err = m.tx.ExecContext(ctx, `RELEASE SAVEPOINT one_statement`)
		return written{taken: ids}, err
	}
	if !refusesTheValue(err) {
		return written{}, err
	}
	if _, err := m.tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT one_statement`); err != nil {
		return written{}, err
	}
	if len(ids) == 1 {
		return written{refused: ids}, nil
	}
	var all written
	for _, id := range ids {
		one, err := m.write(ctx, []string{id}, statement)
		if err != nil {
			return written{}, err
		}
		all.taken = append(all.taken, one.taken...)
		all.refused = append(all.refused, one.refused...)
	}
	return all, nil
}

// refusesTheValue says that the database does not take what a record holds: a
// value it cannot keep (class 22), one that breaks a rule of the table (23), or
// one that is too large (54).
func refusesTheValue(err error) bool {
	var refused *pq.Error
	return errors.As(err, &refused) && slices.Contains([]pq.ErrorClass{"22", "23", "54"}, refused.Code.Class())
}

// memberOf reads the document of a member. It refuses a field that the table
// has no column for, and a value that is not what the column holds. One that
// names no Organization is not refused: it is left out like one whose
// Organization does not exist.
func memberOf(raw bson.Raw) (Member, error) {
	var doc bson.D
	if err := bson.Unmarshal(raw, &doc); err != nil {
		return Member{}, err
	}
	var m Member
	texts := map[string]*string{"_id": &m.ID, "tenant_id": &m.TenantID, "user_id": &m.UserID, "email": &m.Email, "role": &m.Role}
	var wrong []error
	joined := false
	for _, field := range doc {
		switch to := texts[field.Key]; {
		case to != nil:
			value, ok := field.Value.(string)
			if !ok && field.Value != nil {
				wrong = append(wrong, &wrongField{field.Key, "is no text"})
			}
			*to = value
		case field.Key == "joined_at":
			value, ok := field.Value.(bson.DateTime)
			if joined = ok; ok {
				m.JoinedAt = value.Time().UTC()
			}
		default:
			wrong = append(wrong, &wrongField{field.Key, "has no column"})
		}
	}
	if m.ID == "" {
		wrong = append(wrong, &wrongField{"_id", "is no text"})
	}
	if !joined {
		wrong = append(wrong, &wrongField{"joined_at", "is no time"})
	}
	return m, errors.Join(wrong...)
}

// memberDifference names the fields, as the document has them, in which the
// two are not the same.
func memberDifference(was, is Member) []string {
	var fields []string
	for _, field := range []struct {
		name string
		same bool
	}{
		{"tenant_id", was.TenantID == is.TenantID},
		{"user_id", was.UserID == is.UserID},
		{"email", was.Email == is.Email},
		{"role", was.Role == is.Role},
		{"joined_at", was.JoinedAt.Equal(is.JoinedAt)},
	} {
		if !field.same {
			fields = append(fields, field.name)
		}
	}
	return fields
}

// difference names the fields in which two documents are not the same. The
// order of fields, which a table does not keep, is no difference, and a mark of
// a launch that is absent or empty is none.
func difference(was, is bson.D) ([]string, error) {
	before, err := fieldsOf(was)
	if err != nil {
		return nil, err
	}
	after, err := fieldsOf(is)
	if err != nil {
		return nil, err
	}
	var fields []string
	for name, value := range before {
		if other, ok := after[name]; !ok || !bytes.Equal(value, other) {
			fields = append(fields, name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			fields = append(fields, name)
		}
	}
	slices.Sort(fields)
	return fields, nil
}

func fieldsOf(doc bson.D) (map[string][]byte, error) {
	fields := map[string][]byte{}
	for _, field := range doc {
		if field.Key == "launch_run" && (field.Value == nil || field.Value == "") {
			continue
		}
		value, err := bson.Marshal(bson.D{{Key: "v", Value: inOrder(field.Value)}})
		if err != nil {
			return nil, fmt.Errorf("store: compare a record: %w", err)
		}
		fields[field.Key] = value
	}
	return fields, nil
}

// inOrder is the value with the fields of every document in it sorted by name.
func inOrder(value any) any {
	switch held := value.(type) {
	case bson.D:
		sorted := make(bson.D, len(held))
		for i, field := range held {
			sorted[i] = bson.E{Key: field.Key, Value: inOrder(field.Value)}
		}
		slices.SortStableFunc(sorted, func(a, b bson.E) int { return bytes.Compare([]byte(a.Key), []byte(b.Key)) })
		return sorted
	case bson.A:
		list := make(bson.A, len(held))
		for i, one := range held {
			list[i] = inOrder(one)
		}
		return list
	}
	return value
}

// textOf is a field of the document when it is text.
func textOf(raw bson.Raw, name string) string {
	text, _ := raw.Lookup(name).StringValueOK()
	return text
}

func moment(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func valuesOf[T, V any](all []T, of func(T) V) []V {
	values := make([]V, len(all))
	for i, one := range all {
		values[i] = of(one)
	}
	return values
}
