package handlers

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// fakeDatabase holds documents, so that a request can be driven through the
// real routes and the real store. It knows the commands and operators the store
// uses on one Organization, and answers any other with an error: a write it did
// not understand is never one that seemed to change nothing. A second document
// with an _id is refused, as the real one does: the claim of a change rests on it.
type fakeDatabase struct {
	mu   sync.Mutex
	docs map[string][]bson.M
	// ahead is how far the store's clock runs before the machine's.
	ahead atomic.Int64
	// onInsert, when set, is told each insert after it was stored.
	onInsert func(collection string)
	// refuseInsert, when set, makes an insert fail that it says true of.
	refuseInsert func(collection string) bool
	// onFind, when set, is told each find after its answer was read and before
	// it is sent.
	onFind func(collection string, filter bson.M)
}

// newStore is the real store over an empty fakeDatabase.
func newStore(t *testing.T) (*store.Store, *fakeDatabase) {
	t.Helper()
	db := &fakeDatabase{}
	return storeOver(t, db), db
}

// storeOver is the real store over db.
func storeOver(t *testing.T, db *fakeDatabase) *store.Store {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go answerDatabase(conn, db.answer)
		}
	}()
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + listener.Addr().String() + "/?loadBalanced=true&retryWrites=false").
		SetTimeout(10 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	s := store.New(client, "tenants")
	s.SetClock(func() time.Time { return time.Now().Add(time.Duration(db.ahead.Load())) })
	return s
}

// put stores v in the collection.
func (db *fakeDatabase) put(t *testing.T, collection string, v any) {
	t.Helper()
	raw, err := bson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var doc bson.M
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.docs == nil {
		db.docs = map[string][]bson.M{}
	}
	db.docs[collection] = append(db.docs[collection], doc)
}

// all returns copies of the documents of a collection.
func (db *fakeDatabase) all(collection string) []bson.M {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []bson.M
	for _, doc := range db.docs[collection] {
		out = append(out, maps.Clone(doc))
	}
	return out
}

// set changes one field of the document id.
func (db *fakeDatabase) set(collection, id, field string, value any) {
	db.mu.Lock()
	defer db.mu.Unlock()
	for _, doc := range db.docs[collection] {
		if doc["_id"] == id {
			doc[field] = value
			return
		}
	}
	panic("the fake database has no " + id + " in " + collection)
}

// tell calls a hook without the lock, so that it may use the database.
func (db *fakeDatabase) tell(hook func()) {
	db.mu.Unlock()
	defer db.mu.Lock()
	hook()
}

// statuses are the statuses of the stored Organizations.
func (db *fakeDatabase) statuses() []any {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := []any{}
	for _, doc := range db.docs["tenants"] {
		out = append(out, doc["status"])
	}
	return out
}

// answerDatabase answers the driver's commands on conn until it closes, with
// what answer adds to a plain acknowledgement. Messages are OP_MSG (a 16-byte
// header, 4 bytes of flags, then sections), the only form a load-balanced client
// sends.
func answerDatabase(conn net.Conn, answer func(command string, body bson.M) (bson.M, error)) {
	defer func() { _ = conn.Close() }()
	for {
		var header [16]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return
		}
		message := make([]byte, binary.LittleEndian.Uint32(header[0:4])-16)
		if _, err := io.ReadFull(conn, message); err != nil {
			return
		}
		reply := bson.M{
			"ok": 1, "n": 1,
			"cursor":            bson.D{{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.tenants"}, {Key: "firstBatch", Value: bson.A{}}},
			"isWritablePrimary": true, "maxWireVersion": 21,
			"maxBsonObjectSize": 16777216, "maxMessageSizeBytes": 48000000,
			"maxWriteBatchSize": 100000, "logicalSessionTimeoutMinutes": 30,
			"serviceId": bson.NewObjectID(),
		}
		command, body, err := readCommand(message[4:])
		if err == nil {
			var more bson.M
			more, err = answer(command, body)
			for k, v := range more {
				reply[k] = v
			}
		}
		if err != nil {
			reply = bson.M{"ok": 0, "code": 59, "errmsg": "fake database: " + err.Error()}
		}
		raw, err := bson.Marshal(reply)
		if err != nil {
			return
		}
		out := make([]byte, 21, 21+len(raw))
		binary.LittleEndian.PutUint32(out[0:4], 21+binary.LittleEndian.Uint32(raw)) // a document begins with its length
		copy(out[8:12], header[4:8])                                                // responseTo = the request's id
		binary.LittleEndian.PutUint32(out[12:16], 2013)
		if _, err := conn.Write(append(out, raw...)); err != nil {
			return
		}
	}
}

// readCommand reads the sections of an OP_MSG: the command, and the lists of
// documents that are sent beside it, which are put back into it.
func readCommand(sections []byte) (string, bson.M, error) {
	command, body := "", bson.M{}
	for len(sections) > 0 {
		kind, rest := sections[0], sections[1:]
		if len(rest) < 4 {
			return "", nil, io.ErrUnexpectedEOF
		}
		size := int(binary.LittleEndian.Uint32(rest))
		if size < 5 || size > len(rest) {
			return "", nil, io.ErrUnexpectedEOF
		}
		part := rest[:size]
		sections = rest[size:]
		if kind == 0 {
			var ordered bson.D
			if err := bson.Unmarshal(part, &ordered); err != nil {
				return "", nil, err
			}
			command = ordered[0].Key
			for _, e := range ordered {
				body[e.Key] = e.Value
			}
			continue
		}
		name, docs, found := bytes.Cut(part[4:], []byte{0})
		if !found {
			return "", nil, io.ErrUnexpectedEOF
		}
		list := bson.A{}
		for len(docs) > 0 {
			var doc bson.D
			n := int(binary.LittleEndian.Uint32(docs))
			if err := bson.Unmarshal(docs[:n], &doc); err != nil {
				return "", nil, err
			}
			list, docs = append(list, doc), docs[n:]
		}
		body[string(name)] = list
	}
	return command, body, nil
}

// answer runs one command on the documents.
func (db *fakeDatabase) answer(command string, body bson.M) (bson.M, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.docs == nil {
		db.docs = map[string][]bson.M{}
	}
	name, _ := body[command].(string)
	switch command {
	case "hello", "isMaster", "ismaster", "ping", "endSessions", "createIndexes":
		return nil, nil
	case "insert":
		if refuse := db.refuseInsert; refuse != nil && refuse(name) {
			return nil, fmt.Errorf("the insert into %s is refused", name)
		}
		docs := body["documents"].(bson.A)
		for i, d := range docs {
			doc := asMap(d)
			if slices.ContainsFunc(db.docs[name], func(have bson.M) bool { return order(have["_id"], doc["_id"]) == 0 }) {
				return bson.M{"n": i, "writeErrors": bson.A{bson.M{"index": i, "code": 11000, "errmsg": "E11000 duplicate key error"}}}, nil
			}
			db.docs[name] = append(db.docs[name], doc)
		}
		if told := db.onInsert; told != nil {
			db.tell(func() { told(name) })
		}
		return bson.M{"n": len(docs)}, nil
	case "find":
		found, err := db.find(name, body["filter"])
		answer := bson.M{"cursor": cursorOf(found)}
		if told := db.onFind; told != nil {
			db.tell(func() { told(name, asMap(body["filter"])) })
		}
		return answer, err
	case "aggregate": // the driver's count
		first := asMap(body["pipeline"].(bson.A)[0])
		found, err := db.find(name, first["$match"])
		if err != nil || len(found) == 0 {
			return bson.M{"cursor": cursorOf(nil)}, err
		}
		return bson.M{"cursor": cursorOf([]bson.M{{"n": len(found)}})}, nil
	case "delete":
		n := 0
		for _, d := range body["deletes"].(bson.A) {
			found, err := db.find(name, asMap(d)["q"])
			if err != nil {
				return nil, err
			}
			n += len(found)
			db.docs[name] = slices.DeleteFunc(db.docs[name], func(doc bson.M) bool {
				return slices.ContainsFunc(found, func(f bson.M) bool { return reflect.DeepEqual(f, doc) })
			})
		}
		return bson.M{"n": n}, nil
	case "update":
		n := 0
		for _, u := range body["updates"].(bson.A) {
			change := asMap(u)
			found, err := db.find(name, change["q"])
			if err != nil {
				return nil, err
			}
			if len(found) == 0 && change["upsert"] == true {
				return nil, fmt.Errorf("upsert into %s", name)
			}
			for _, doc := range found {
				if err := write(doc, asMap(change["u"])); err != nil {
					return nil, err
				}
				n++
			}
		}
		return bson.M{"n": n, "nModified": n}, nil
	case "findAndModify":
		found, err := db.find(name, body["query"])
		if err != nil || len(found) == 0 {
			return bson.M{"value": nil}, err
		}
		err = write(found[0], asMap(body["update"]))
		return bson.M{"value": maps.Clone(found[0])}, err
	}
	return nil, fmt.Errorf("command %s", command)
}

func cursorOf(docs []bson.M) bson.D {
	batch := bson.A{}
	for _, d := range docs {
		batch = append(batch, maps.Clone(d))
	}
	return bson.D{{Key: "id", Value: int64(0)}, {Key: "ns", Value: "test.any"}, {Key: "firstBatch", Value: batch}}
}

func asMap(v any) bson.M {
	out := bson.M{}
	d, _ := v.(bson.D)
	for _, e := range d {
		out[e.Key] = e.Value
	}
	return out
}

func (db *fakeDatabase) find(collection string, filter any) ([]bson.M, error) {
	var found []bson.M
	for _, doc := range db.docs[collection] {
		ok, err := matches(doc, asMap(filter))
		if err != nil {
			return nil, err
		}
		if ok {
			found = append(found, doc)
		}
	}
	return found, nil
}

func matches(doc, filter bson.M) (bool, error) {
	for key, want := range filter {
		ok, err := false, error(nil)
		if key == "$or" {
			for _, one := range want.(bson.A) {
				var hit bool
				if hit, err = matches(doc, asMap(one)); hit || err != nil {
					ok = hit
					break
				}
			}
		} else {
			ok, err = fulfils(doc, key, want)
		}
		if !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}

// fulfils: one condition on one field.
func fulfils(doc bson.M, key string, want any) (bool, error) {
	if strings.ContainsAny(key, ".$") {
		return false, fmt.Errorf("condition on %s", key)
	}
	have, there := doc[key]
	ops, isDoc := want.(bson.D)
	if !isDoc {
		return there && order(have, want) == 0, nil
	}
	for _, op := range ops {
		ok := false
		switch op.Key {
		case "$exists":
			ok = there == op.Value.(bool)
		case "$ne":
			ok = !there || order(have, op.Value) != 0
		case "$in":
			ok = there && slices.ContainsFunc(op.Value.(bson.A), func(v any) bool { return order(have, v) == 0 })
		case "$lt":
			ok = there && order(have, op.Value) == -1
		case "$lte":
			ok = there && (order(have, op.Value) == -1 || order(have, op.Value) == 0)
		case "$gt":
			ok = there && order(have, op.Value) == 1
		default:
			return false, fmt.Errorf("operator %s", op.Key)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// order compares two values as the database does; 2: they have no order.
func order(a, b any) int {
	x, isNumber := number(a)
	y, alsoNumber := number(b)
	if isNumber && alsoNumber {
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	}
	s, isText := a.(string)
	u, alsoText := b.(string)
	if isText && alsoText {
		return strings.Compare(s, u)
	}
	if reflect.DeepEqual(a, b) {
		return 0
	}
	return 2
}

func number(v any) (int64, bool) {
	switch n := v.(type) {
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case bson.DateTime:
		return int64(n), true
	}
	return 0, false
}

// write applies an update, or puts a whole document in the place of doc.
func write(doc, update bson.M) error {
	replaced := false
	for op, v := range update {
		if !strings.HasPrefix(op, "$") {
			if !replaced {
				id := doc["_id"]
				clear(doc)
				doc["_id"], replaced = id, true
			}
			doc[op] = v
			continue
		}
		for key, value := range asMap(v) {
			if err := writeField(doc, op, key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeField(doc bson.M, op, key string, value any) error {
	if parent, child, nested := strings.Cut(key, "."); nested {
		inner := asMap(doc[parent])
		if err := writeField(inner, op, child, value); err != nil {
			return err
		}
		out := bson.D{}
		for k, v := range inner {
			out = append(out, bson.E{Key: k, Value: v})
		}
		doc[parent] = out
		return nil
	}
	switch op {
	case "$set":
		doc[key] = value
	case "$unset":
		delete(doc, key)
	case "$addToSet":
		list, _ := doc[key].(bson.A)
		for _, v := range asMap(value)["$each"].(bson.A) {
			if !slices.Contains(list, v) {
				list = append(list, v)
			}
		}
		doc[key] = list
	case "$pull":
		list, _ := doc[key].(bson.A)
		doc[key] = slices.DeleteFunc(slices.Clone(list), func(v any) bool { return order(v, value) == 0 })
	default:
		return fmt.Errorf("update operator %s", op)
	}
	return nil
}
