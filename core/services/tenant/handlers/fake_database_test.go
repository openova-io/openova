package handlers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"reflect"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// fakeDatabase holds collections in memory behind the wire protocol, so the
// real store runs over it with the real driver. It answers what the store
// sends: insert (a second document with an _id is refused), find, the
// aggregate of a count, update and findAndModify with $set and $unset or a
// whole document, delete; filters with equality, $or, $exists, $ne, $gt, $lt
// and $lte. Anything else fails the test. One command runs at a time, as writes
// to one document do in the real one.
type fakeDatabase struct {
	t           *testing.T
	mu          sync.Mutex
	collections map[string][]bson.M
	// onInsert, when set, is told each insert after it was stored.
	onInsert func(collection string)
	// onFind, when set, is told each find after its answer was read and before
	// it is sent.
	onFind func(collection string, filter bson.M)
}

// newStore is the real store over an empty fakeDatabase.
func newStore(t *testing.T) (*store.Store, *fakeDatabase) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	db := &fakeDatabase{t: t, collections: map[string][]bson.M{}}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go db.serve(conn)
		}
	}()
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + listener.Addr().String() + "/?loadBalanced=true").
		SetTimeout(10 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return store.New(client, "tenants"), db
}

// all returns the documents of a collection.
func (db *fakeDatabase) all(collection string) []bson.M {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]bson.M(nil), db.collections[collection]...)
}

// set changes one field of the document id.
func (db *fakeDatabase) set(collection, id, field string, value any) {
	db.mu.Lock()
	defer db.mu.Unlock()
	for _, doc := range db.collections[collection] {
		if doc["_id"] == id {
			doc[field] = value
			return
		}
	}
	db.t.Errorf("no %s in %s", id, collection)
}

// serve answers the driver on conn. Messages are OP_MSG, the only form a
// load-balanced client sends: a 16-byte header, 4 bytes of flags, then
// sections: 0 and the command, or 1 and a named list of documents.
func (db *fakeDatabase) serve(conn net.Conn) {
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
		command, lists := sections(message[4:])
		raw, err := bson.Marshal(db.answer(command, lists))
		if err != nil {
			return
		}
		reply := make([]byte, 21, 21+len(raw))
		binary.LittleEndian.PutUint32(reply[0:4], 21+binary.LittleEndian.Uint32(raw)) // a document begins with its size
		copy(reply[8:12], header[4:8])                                                // responseTo = the request's id
		binary.LittleEndian.PutUint32(reply[12:16], 2013)
		if _, err := conn.Write(append(reply, raw...)); err != nil {
			return
		}
	}
}

func sections(b []byte) (command bson.D, lists map[string][]bson.M) {
	lists = map[string][]bson.M{}
	for len(b) > 4 {
		size := int(binary.LittleEndian.Uint32(b[1:5]))
		body := b[1 : 1+size]
		if b[0] == 0 {
			_ = bson.Unmarshal(body, &command)
		} else {
			end := bytes.IndexByte(body[4:], 0) + 4
			name := string(body[4:end])
			for docs := body[end+1:]; len(docs) > 0; {
				n := int(binary.LittleEndian.Uint32(docs[:4]))
				lists[name] = append(lists[name], decodeDocument(docs[:n]))
				docs = docs[n:]
			}
		}
		b = b[1+size:]
	}
	return command, lists
}

func decodeDocument(raw []byte) bson.M {
	var m bson.M
	d := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
	d.DefaultDocumentM()
	_ = d.Decode(&m)
	return m
}

func (db *fakeDatabase) answer(command bson.D, lists map[string][]bson.M) bson.M {
	raw, _ := bson.Marshal(command)
	c := decodeDocument(raw)
	name := command[0].Key
	collection, _ := command[0].Value.(string)
	list := func(key string) []bson.M {
		out := lists[key]
		inline, _ := c[key].(bson.A)
		for _, d := range inline {
			out = append(out, d.(bson.M))
		}
		return out
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	docs := db.collections[collection]
	ok := func(more bson.M) bson.M { more["ok"] = 1; return more }
	cursor := func(batch bson.A) bson.M {
		return ok(bson.M{"cursor": bson.M{"id": int64(0), "ns": "tenants." + collection, "firstBatch": batch}})
	}
	switch name {
	case "hello", "isMaster":
		return ok(bson.M{
			"isWritablePrimary": true, "maxWireVersion": 21, "maxBsonObjectSize": 16777216,
			"maxMessageSizeBytes": 48000000, "maxWriteBatchSize": 100000,
			"logicalSessionTimeoutMinutes": 30, "serviceId": bson.NewObjectID(),
		})
	case "endSessions":
		return ok(bson.M{})
	case "insert":
		for _, d := range list("documents") {
			for _, have := range docs {
				if reflect.DeepEqual(have["_id"], d["_id"]) {
					return ok(bson.M{"n": 0, "writeErrors": bson.A{bson.M{"index": 0, "code": 11000, "errmsg": "E11000 duplicate key error"}}})
				}
			}
			docs = append(docs, d)
		}
		db.collections[collection] = docs
		if told := db.onInsert; told != nil {
			db.mu.Unlock()
			told(collection)
			db.mu.Lock()
		}
		return ok(bson.M{"n": len(list("documents"))})
	case "find":
		batch := bson.A{}
		filter, _ := c["filter"].(bson.M)
		for _, d := range docs {
			if db.matches(d, filter) {
				batch = append(batch, d)
			}
		}
		if told := db.onFind; told != nil {
			db.mu.Unlock()
			told(collection, filter)
			db.mu.Lock()
		}
		return cursor(batch)
	case "aggregate":
		n := 0
		filter := c["pipeline"].(bson.A)[0].(bson.M)["$match"].(bson.M)
		for _, d := range docs {
			if db.matches(d, filter) {
				n++
			}
		}
		if n == 0 {
			return cursor(bson.A{})
		}
		return cursor(bson.A{bson.M{"_id": 1, "n": n}})
	case "update":
		n := 0
		for _, u := range list("updates") {
			for i, d := range docs {
				if !db.matches(d, u["q"].(bson.M)) {
					continue
				}
				n++
				docs[i] = db.changed(d, u["u"].(bson.M))
				break
			}
		}
		return ok(bson.M{"n": n, "nModified": n})
	case "findAndModify":
		for i, d := range docs {
			if db.matches(d, c["query"].(bson.M)) {
				docs[i] = db.changed(d, c["update"].(bson.M))
				return ok(bson.M{"value": docs[i]})
			}
		}
		return ok(bson.M{"value": nil})
	case "delete":
		var kept []bson.M
		for _, d := range docs {
			gone := false
			for _, q := range list("deletes") {
				gone = gone || db.matches(d, q["q"].(bson.M))
			}
			if !gone {
				kept = append(kept, d)
			}
		}
		db.collections[collection] = kept
		return ok(bson.M{"n": len(docs) - len(kept)})
	}
	db.t.Errorf("the fake database has no answer to %s", name)
	return bson.M{"ok": 0, "errmsg": "not implemented: " + name, "code": 59}
}

// changed is doc after an update: the operators applied to a copy, or the whole
// new document.
func (db *fakeDatabase) changed(doc, change bson.M) bson.M {
	after := bson.M{}
	for k, v := range doc {
		after[k] = v
	}
	for op, fields := range change {
		switch op {
		case "$set":
			for k, v := range fields.(bson.M) {
				after[k] = v
			}
		case "$unset":
			for k := range fields.(bson.M) {
				delete(after, k)
			}
		default:
			if op[0] == '$' {
				db.t.Errorf("the fake database has no %s", op)
			}
			return change
		}
	}
	return after
}

// compare orders two values of one type; false when they cannot be ordered.
func compare(a, b any) (int, bool) {
	switch x := a.(type) {
	case bson.DateTime:
		y, ok := b.(bson.DateTime)
		return cmp.Compare(x, y), ok
	case int64:
		y, ok := b.(int64)
		return cmp.Compare(x, y), ok
	case string:
		y, ok := b.(string)
		return cmp.Compare(x, y), ok
	}
	return 0, false
}

func (db *fakeDatabase) matches(doc, filter bson.M) bool {
	for field, want := range filter {
		if field == "$or" {
			any := false
			for _, f := range want.(bson.A) {
				any = any || db.matches(doc, f.(bson.M))
			}
			if !any {
				return false
			}
			continue
		}
		have, there := doc[field]
		tests, isTests := want.(bson.M)
		if !isTests {
			if !reflect.DeepEqual(have, want) {
				return false
			}
			continue
		}
		for op, value := range tests {
			var holds bool
			order, ordered := compare(have, value)
			switch op {
			case "$exists":
				holds = there == value.(bool)
			case "$ne":
				holds = !reflect.DeepEqual(have, value)
			case "$gt":
				holds = ordered && order > 0
			case "$lt":
				holds = ordered && order < 0
			case "$lte":
				holds = ordered && order <= 0
			default:
				panic(fmt.Sprintf("the fake database has no %s", op))
			}
			if !holds {
				return false
			}
		}
	}
	return true
}
