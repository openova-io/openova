package handlers

// mongo_standin_test.go — a document store in memory that speaks as much of the
// MongoDB wire protocol (OP_MSG) as this service's store needs, so a test drives
// the real store and the real driver. It takes one command at a time, as the
// real one does for one document.

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"sync"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/openova-io/openova/core/services/tenant/store"
)

type mongoStandIn struct {
	t    *testing.T
	mu   sync.Mutex
	docs map[string][]bson.M
	// before runs ahead of each write command, outside the lock.
	before func(command, collection string)
}

func newMongoStandIn(t *testing.T) (*mongoStandIn, *store.Store) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mongoStandIn{t: t, docs: map[string][]bson.M{}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(conn)
		}
	}()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://" + ln.Addr().String() + "/?loadBalanced=true&retryWrites=false"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Disconnect(t.Context())
		_ = ln.Close()
	})
	return m, store.New(client, "test")
}

func (m *mongoStandIn) all(collection string) []bson.M {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]bson.M(nil), m.docs[collection]...)
}

func (m *mongoStandIn) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	for {
		head := make([]byte, 16)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(head)-16)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		if op := binary.LittleEndian.Uint32(head[12:]); op != 2013 {
			m.t.Errorf("stand-in: opcode %d", op)
			return
		}
		command, err := decodeOpMsg(body[4:])
		if err != nil {
			m.t.Errorf("stand-in: %v", err)
			return
		}
		doc, err := bson.Marshal(m.answer(command))
		if err != nil {
			m.t.Errorf("stand-in: %v", err)
			return
		}
		out := binary.LittleEndian.AppendUint32(nil, uint32(16+4+1+len(doc))) //nolint:gosec // a test's small document
		out = append(out, 0, 0, 0, 0)
		out = append(out, head[4:8]...) // responseTo
		out = binary.LittleEndian.AppendUint32(out, 2013)
		out = append(out, 0, 0, 0, 0, 0) // flags, section kind 0
		if _, err := conn.Write(append(out, doc...)); err != nil {
			return
		}
	}
}

// decodeOpMsg reads the sections: kind 0 is the command, kind 1 a list of
// documents that belongs into it under its name.
func decodeOpMsg(b []byte) (bson.D, error) {
	var command bson.D
	lists := bson.D{}
	size := func(b []byte) int { return int(binary.LittleEndian.Uint32(b)) }
	for len(b) > 0 {
		kind := b[0]
		b = b[1:]
		section := b[:size(b)]
		b = b[len(section):]
		if kind == 0 {
			if err := bson.Unmarshal(section, &command); err != nil {
				return nil, err
			}
			continue
		}
		name, rest, _ := bytes.Cut(section[4:], []byte{0})
		list := bson.A{}
		for len(rest) > 0 {
			var doc bson.D
			if err := bson.Unmarshal(rest[:size(rest)], &doc); err != nil {
				return nil, err
			}
			list, rest = append(list, doc), rest[size(rest):]
		}
		lists = append(lists, bson.E{Key: string(name), Value: list})
	}
	return append(command, lists...), nil
}

func get(d bson.D, key string) any {
	for _, e := range d {
		if e.Key == key {
			return e.Value
		}
	}
	return nil
}

func toM(d any) bson.M {
	out := bson.M{}
	for _, e := range d.(bson.D) {
		out[e.Key] = e.Value
	}
	return out
}

func matches(doc bson.M, filter any) bool {
	for _, e := range filter.(bson.D) {
		if !meets(doc[e.Key], e.Value) {
			return false
		}
	}
	return true
}

// meets compares one field with a value or with one of the operators $in, $ne.
func meets(have, want any) bool {
	if op, ok := want.(bson.D); ok && len(op) == 1 {
		switch op[0].Key {
		case "$ne":
			return !reflect.DeepEqual(have, op[0].Value)
		case "$in":
			for _, v := range op[0].Value.(bson.A) {
				if reflect.DeepEqual(have, v) {
					return true
				}
			}
			return false
		}
	}
	return reflect.DeepEqual(have, want)
}

func (m *mongoStandIn) answer(command bson.D) bson.M {
	name := command[0].Key
	collection, _ := command[0].Value.(string)
	if (name == "insert" || name == "update") && m.before != nil {
		m.before(name, collection)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch name {
	case "hello", "isMaster":
		return bson.M{"ok": 1, "isWritablePrimary": true, "msg": "isdbgrid", "minWireVersion": 0, "maxWireVersion": 21,
			"maxBsonObjectSize": 16 << 20, "maxMessageSizeBytes": 48 << 20, "maxWriteBatchSize": 100000,
			"logicalSessionTimeoutMinutes": 30, "serviceId": bson.NewObjectID()}
	case "find":
		found := bson.A{}
		for _, doc := range m.docs[collection] {
			if matches(doc, get(command, "filter")) {
				found = append(found, doc)
			}
		}
		return bson.M{"ok": 1, "cursor": bson.M{"id": int64(0), "ns": "test." + collection, "firstBatch": found}}
	case "aggregate": // CountDocuments: $match, $group
		n := 0
		match := get(get(command, "pipeline").(bson.A)[0].(bson.D), "$match")
		for _, doc := range m.docs[collection] {
			if matches(doc, match) {
				n++
			}
		}
		groups := bson.A{}
		if n > 0 {
			groups = append(groups, bson.M{"_id": 1, "n": n})
		}
		return bson.M{"ok": 1, "cursor": bson.M{"id": int64(0), "ns": "test." + collection, "firstBatch": groups}}
	case "insert":
		added := get(command, "documents").(bson.A)
		for _, doc := range added {
			m.docs[collection] = append(m.docs[collection], toM(doc))
		}
		return bson.M{"ok": 1, "n": len(added)}
	case "update":
		n := 0
		for _, u := range get(command, "updates").(bson.A) {
			for i, doc := range m.docs[collection] {
				if matches(doc, get(u.(bson.D), "q")) {
					m.docs[collection][i] = m.updated(doc, get(u.(bson.D), "u").(bson.D))
					n++
					break
				}
			}
		}
		return bson.M{"ok": 1, "n": n, "nModified": n}
	case "delete": // DeleteMany
		n := 0
		for _, d := range get(command, "deletes").(bson.A) {
			var kept []bson.M
			for _, doc := range m.docs[collection] {
				if matches(doc, get(d.(bson.D), "q")) {
					n++
				} else {
					kept = append(kept, doc)
				}
			}
			m.docs[collection] = kept
		}
		return bson.M{"ok": 1, "n": n}
	case "ping", "endSessions":
		return bson.M{"ok": 1}
	}
	m.t.Errorf("stand-in: command %q is not known", name)
	return bson.M{"ok": 0, "errmsg": "not known", "code": 59}
}

// updated is the document after a replacement or an update with $set.
func (m *mongoStandIn) updated(doc bson.M, u bson.D) bson.M {
	if u[0].Key[0] != '$' {
		return toM(u)
	}
	out := bson.M{}
	for k, v := range doc {
		out[k] = v
	}
	for _, op := range u {
		if op.Key != "$set" {
			m.t.Errorf("stand-in: operator %s is not known", op.Key)
			continue
		}
		for _, e := range op.Value.(bson.D) {
			out[e.Key] = e.Value
		}
	}
	return out
}
