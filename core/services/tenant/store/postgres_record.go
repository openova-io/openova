package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// A record is one document in both stores. Here some of its fields are columns
// and the rest is the value data, in the extended JSON of the document store,
// which keeps the type of every value. The record is always read and written as
// a whole, and a field that Tenant does not have stays in it: a program of a
// later release may have put it there.

const columns = "id, slug, owner_id, status, launch_run, created_at, updated_at, data"

// record is a row: the document it holds and the Tenant that the document says.
type record struct {
	doc bson.D
	*Tenant
}

// launchNumber is the number in launch_run. In the document the mark of a
// launch is text of a fixed width, which sorts as its number: the
// documents take a time in milliseconds for it, and this store counts on from
// whatever it finds.
func launchNumber(mark string) (int64, error) {
	if mark == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(mark, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("the mark %q of a launch is no number", mark)
	}
	return n, nil
}

func launchMark(n int64) string { return fmt.Sprintf("%013d", n) }

// nextLaunch is the mark of a launch after the one that cur is in. It is a
// fencing token: it only rises, under the lock of the Organization, and no
// clock has a part in it.
func nextLaunch(cur *Tenant) (string, error) {
	n, err := launchNumber(cur.LaunchRun)
	return launchMark(n + 1), err
}

// row is a document as the columns of its table.
type row struct {
	id, slug, owner, status string
	launch                  int64
	created, updated        time.Time
	data                    []byte
}

// rowOf takes the document apart. It refuses one that would not come back as it
// is: a field without its value is refused here and never dropped.
func rowOf(doc bson.D) (row, error) {
	var r row
	rest := slices.Clone(doc)
	take := func(name string) any {
		i := slices.IndexFunc(rest, func(e bson.E) bool { return e.Key == name })
		if i < 0 {
			return nil
		}
		value := rest[i].Value
		rest = slices.Delete(rest, i, i+1)
		return value
	}
	var wrong []error
	text := func(name string, to *string) {
		value, ok := take(name).(string)
		if !ok {
			wrong = append(wrong, &wrongField{name, "is no text"})
		}
		*to = value
	}
	moment := func(name string, to *time.Time) {
		value, ok := take(name).(bson.DateTime)
		if !ok {
			wrong = append(wrong, &wrongField{name, "is no time"})
		}
		*to = value.Time().UTC()
	}
	text("_id", &r.id)
	text("slug", &r.slug)
	text("owner_id", &r.owner)
	text("status", &r.status)
	moment("created_at", &r.created)
	moment("updated_at", &r.updated)
	if value := take("launch_run"); value != nil {
		mark, ok := value.(string)
		if !ok {
			wrong = append(wrong, &wrongField{"launch_run", "is no text"})
		}
		n, err := launchNumber(mark)
		if err != nil {
			wrong = append(wrong, fmt.Errorf("%w: %w", &wrongField{"launch_run", "is no number"}, err))
		}
		r.launch = n
	}
	if err := errors.Join(wrong...); err != nil {
		return row{}, err
	}
	data, err := bson.MarshalExtJSON(rest, true, false)
	if err != nil {
		return row{}, err
	}
	r.data = data
	var back bson.D
	if err := bson.UnmarshalExtJSON(data, true, &back); err != nil {
		return row{}, err
	}
	was, err := bson.Marshal(rest)
	if err != nil {
		return row{}, err
	}
	is, err := bson.Marshal(back)
	if err != nil {
		return row{}, err
	}
	if !bytes.Equal(was, is) {
		return row{}, errors.New("the record holds a value that does not come back as it is")
	}
	return r, nil
}

// record puts the document together again.
func (r row) record() (*record, error) {
	doc := bson.D{
		{Key: "_id", Value: r.id}, {Key: "slug", Value: r.slug}, {Key: "owner_id", Value: r.owner},
		{Key: "status", Value: r.status},
		{Key: "created_at", Value: bson.NewDateTimeFromTime(r.created)},
		{Key: "updated_at", Value: bson.NewDateTimeFromTime(r.updated)},
	}
	if r.launch != 0 {
		doc = append(doc, bson.E{Key: "launch_run", Value: launchMark(r.launch)})
	}
	var rest bson.D
	if err := bson.UnmarshalExtJSON(r.data, true, &rest); err != nil {
		return nil, fmt.Errorf("store: read the record %s: %w", r.id, err)
	}
	return recordOf(append(doc, rest...))
}

func recordOf(doc bson.D) (*record, error) {
	raw, err := bson.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("store: read a record: %w", err)
	}
	var t Tenant
	if err := bson.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("store: read a record: %w", err)
	}
	return &record{doc: doc, Tenant: &t}, nil
}

// scan reads one row of columns.
func scan(from interface{ Scan(...any) error }) (*record, error) {
	var r row
	if err := from.Scan(r.fields()...); err != nil {
		return nil, err
	}
	return r.record()
}

// fields are where the columns are read into.
func (r *row) fields() []any {
	return []any{&r.id, &r.slug, &r.owner, &r.status, &r.launch, &r.created, &r.updated, &r.data}
}

// hold locks the row of the Organization until the transaction ends and returns
// the record as it is now, nil when there is none.
func (tx *transaction) hold(ctx context.Context, id string) (*record, error) {
	found, err := scan(tx.tx.QueryRowContext(ctx, `SELECT `+columns+` FROM organizations WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, tx.ends(err)
	}
	return found, nil
}

// insert writes a new record.
func (tx *transaction) insert(ctx context.Context, t *Tenant) error {
	doc, err := plain(t)
	if err != nil {
		return err
	}
	fields, ok := doc.(bson.D)
	if !ok {
		return fmt.Errorf("a record is a document, not %T", doc)
	}
	r, err := rowOf(fields)
	if err != nil {
		return err
	}
	_, err = tx.exec(ctx, `INSERT INTO organizations (`+columns+`) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		r.id, r.slug, r.owner, r.status, r.launch, r.created, r.updated, r.data)
	return err
}

// update writes the held record cur with the update, and the number of its
// write one higher, and returns it as it is now. The key that closes a version
// belongs to the document store.
func (tx *transaction) update(ctx context.Context, cur *record, update bson.D) (*record, error) {
	update = withField(withField(update, "$set", "version", cur.Version+1), "$unset", "version_key", "")
	doc, err := updated(cur.doc, update)
	if err != nil {
		return nil, fmt.Errorf("store: change the record %s: %w", cur.ID, err)
	}
	return tx.replace(ctx, cur, doc)
}

func (tx *transaction) replace(ctx context.Context, cur *record, doc bson.D) (*record, error) {
	r, err := rowOf(doc)
	if err != nil {
		return nil, fmt.Errorf("store: change the record %s: %w", cur.ID, err)
	}
	// What is written is read back first: a record that no program could read
	// any more is refused.
	written, err := r.record()
	if err != nil {
		return nil, err
	}
	if _, err := tx.exec(ctx, `UPDATE organizations SET slug = $2, owner_id = $3, status = $4, launch_run = $5,
		created_at = $6, updated_at = $7, data = $8 WHERE id = $1`,
		cur.ID, r.slug, r.owner, r.status, r.launch, r.created, r.updated, r.data); err != nil {
		return nil, err
	}
	return written, nil
}

// plain is a value as the document store would keep it: documents, lists and
// single values, and no type of this program.
func plain(value any) (any, error) {
	raw, err := bson.Marshal(bson.D{{Key: "v", Value: value}})
	if err != nil {
		return nil, err
	}
	var doc bson.D
	if err := bson.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc[0].Value, nil
}

// updated is a document after an update, with the operators that the changes of
// this package use (record_updates.go) and with the meaning they have in the
// document store. Both stores can so write the same update. The document itself
// stays as it is.
func updated(doc, update bson.D) (bson.D, error) {
	var result any = doc
	for _, operator := range update {
		fields, ok := operator.Value.(bson.D)
		if !ok {
			return nil, fmt.Errorf("the operator %s has no fields", operator.Key)
		}
		for _, field := range fields {
			value, err := plain(field.Value)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", operator.Key, field.Key, err)
			}
			change, err := operation(operator.Key, value)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", operator.Key, field.Key, err)
			}
			result, err = at(result, strings.Split(field.Key, "."), operator.Key == "$unset" || operator.Key == "$pull", change)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", operator.Key, field.Key, err)
			}
		}
	}
	return result.(bson.D), nil
}

// absent is the value of a field that a document does not have.
type absent struct{}

// at changes the value at path and returns what holds it, as a copy. only says
// that the change concerns a value that is there: nothing is created for it.
func at(holder any, path []string, only bool, change func(old any) (any, error)) (any, error) {
	if len(path) == 0 {
		return change(holder)
	}
	if path[0] == "" {
		return nil, errors.New("the path has an empty part")
	}
	var doc bson.D
	switch held := holder.(type) {
	case bson.D:
		doc = slices.Clone(held)
	case absent:
		if only {
			return holder, nil
		}
	default:
		if only {
			return holder, nil
		}
		return nil, fmt.Errorf("%q is a field of a value that has none", path[0])
	}
	i := slices.IndexFunc(doc, func(e bson.E) bool { return e.Key == path[0] })
	var old any = absent{}
	if i >= 0 {
		old = doc[i].Value
	}
	value, err := at(old, path[1:], only, change)
	if err != nil {
		return nil, err
	}
	_, gone := value.(absent)
	switch {
	case gone && i >= 0:
		doc = slices.Delete(doc, i, i+1)
	case gone:
	case i >= 0:
		doc[i].Value = value
	default:
		doc = append(doc, bson.E{Key: path[0], Value: value})
	}
	return doc, nil
}

func operation(operator string, value any) (func(old any) (any, error), error) {
	switch operator {
	case "$set":
		return func(any) (any, error) { return value, nil }, nil
	case "$unset":
		return func(any) (any, error) { return absent{}, nil }, nil
	case "$pull":
		return func(old any) (any, error) {
			if _, ok := old.(absent); ok {
				return old, nil
			}
			list, err := listOf(old)
			return slices.DeleteFunc(list, func(e any) bool { return reflect.DeepEqual(e, value) }), err
		}, nil
	case "$addToSet", "$push":
		more := []any{value}
		if each, ok := value.(bson.D); ok && len(each) == 1 && each[0].Key == "$each" {
			list, ok := each[0].Value.(bson.A)
			if !ok {
				return nil, errors.New("$each has no list")
			}
			more = list
		}
		return func(old any) (any, error) {
			list, err := listOf(old)
			for _, e := range more {
				if operator == "$push" || !slices.ContainsFunc(list, func(o any) bool { return reflect.DeepEqual(o, e) }) {
					list = append(list, e)
				}
			}
			return list, err
		}, nil
	}
	return nil, errors.New("an unknown operator")
}

// listOf is a copy of a list; a field that is absent is an empty one.
func listOf(value any) (bson.A, error) {
	switch list := value.(type) {
	case absent:
		return bson.A{}, nil
	case bson.A:
		return append(bson.A{}, list...), nil
	}
	return nil, errors.New("the value is no list")
}
