package handlers

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// fakeDocStore is an in-memory document database that speaks the wire protocol
// the real driver uses, so that a test runs the real handler, the real store
// and its real filters. It knows only the commands and operators the tenant
// store's event paths use and answers anything else with an error, so a filter
// it does not understand fails the test instead of matching.
type fakeDocStore struct {
	mu          sync.Mutex
	collections map[string][]map[string]any
	// refuse makes a command fail before it does anything.
	refuse func(command string, cmd map[string]any) bool
	// afterMatch runs, with the store open to other clients, when a command has
	// evaluated its filter and before an update writes. The database the chart
	// deploys leaves the same gap: two updates of one document at the same
	// moment can both match before either has written.
	afterMatch func(command string)
}

// set changes the hooks, or what they read, while the driver may be asking.
func (f *fakeDocStore) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// matched leaves the gap described at afterMatch. The caller holds f.mu.
func (f *fakeDocStore) matched(command string) {
	if hook := f.afterMatch; hook != nil {
		f.mu.Unlock()
		defer f.mu.Lock()
		hook(command)
	}
}

const opMsg = 2013

func newFakeDocStore(t *testing.T) (*fakeDocStore, *store.Store) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeDocStore{collections: map[string][]map[string]any{}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	client, err := mongo.Connect(options.Client().
		ApplyURI("mongodb://" + ln.Addr().String() + "/?directConnection=true").
		SetServerAPIOptions(options.ServerAPI(options.ServerAPIVersion1)))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Disconnect(t.Context())
		_ = ln.Close()
	})
	return f, store.New(client, "test")
}

func (f *fakeDocStore) insert(collection string, doc map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.collections[collection] = append(f.collections[collection], doc)
}

func (f *fakeDocStore) count(collection string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.collections[collection])
}

func (f *fakeDocStore) serve(conn net.Conn) {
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
		if binary.LittleEndian.Uint32(head[12:]) != opMsg {
			return
		}
		reply, err := f.answer(body[4:])
		if err != nil {
			reply = bson.M{"ok": 0, "errmsg": err.Error(), "code": 59, "codeName": "CommandNotFound"}
		}
		raw, err := bson.Marshal(reply)
		if err != nil {
			return
		}
		out := make([]byte, 21, 21+len(raw))
		// A document begins with its own length.
		binary.LittleEndian.PutUint32(out, 21+binary.LittleEndian.Uint32(raw))
		copy(out[8:12], head[4:8])
		binary.LittleEndian.PutUint32(out[12:], opMsg)
		if _, err := conn.Write(append(out, raw...)); err != nil {
			return
		}
	}
}

// command joins the sections of a message into one command document. name is
// the first key of the body, which is the command.
func command(sections []byte) (name string, cmd map[string]any, err error) {
	cmd = map[string]any{}
	for len(sections) > 0 {
		kind := sections[0]
		sections = sections[1:]
		size := int(binary.LittleEndian.Uint32(sections))
		part := sections[:size]
		sections = sections[size:]
		if kind == 0 {
			var d bson.D
			if err := bson.Unmarshal(part, &d); err != nil {
				return "", nil, err
			}
			name = d[0].Key
			for k, v := range plain(d).(map[string]any) {
				cmd[k] = v
			}
			continue
		}
		id, docs, _ := strings.Cut(string(part[4:]), "\x00")
		list := []any{}
		for rest := []byte(docs); len(rest) > 0; {
			n := int(binary.LittleEndian.Uint32(rest))
			var d bson.D
			if err := bson.Unmarshal(rest[:n], &d); err != nil {
				return "", nil, err
			}
			list = append(list, plain(d))
			rest = rest[n:]
		}
		cmd[id] = list
	}
	return name, cmd, nil
}

// plain turns the driver's ordered types into maps and slices.
func plain(v any) any {
	switch x := v.(type) {
	case bson.D:
		m := map[string]any{}
		for _, e := range x {
			m[e.Key] = plain(e.Value)
		}
		return m
	case bson.A:
		l := make([]any, len(x))
		for i := range x {
			l[i] = plain(x[i])
		}
		return l
	}
	return v
}

func (f *fakeDocStore) answer(sections []byte) (bson.M, error) {
	name, cmd, err := command(sections)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	coll, _ := cmd[name].(string)
	if f.refuse != nil && f.refuse(name, cmd) {
		return nil, fmt.Errorf("%s refused by the test", name)
	}
	switch name {
	case "hello":
		return bson.M{"ok": 1, "isWritablePrimary": true, "minWireVersion": 0, "maxWireVersion": 21,
			"maxBsonObjectSize": 16 << 20, "maxMessageSizeBytes": 48000000, "maxWriteBatchSize": 100000}, nil
	case "ping", "endSessions":
		return bson.M{"ok": 1}, nil
	case "find":
		docs, _, err := f.split(coll, cmd["filter"])
		// The answer is what the document was at this moment.
		reply := cursor(coll, copyOf(docs))
		f.matched(name)
		return reply, err
	case "insert":
		doc := cmd["documents"].([]any)[0].(map[string]any)
		same, _, err := f.split(coll, map[string]any{"_id": doc["_id"]})
		if err != nil {
			return nil, err
		}
		if len(same) > 0 {
			return bson.M{"ok": 1, "n": 0, "writeErrors": bson.A{
				bson.M{"index": 0, "code": 11000, "errmsg": "E11000 duplicate key"}}}, nil
		}
		f.collections[coll] = append(f.collections[coll], doc)
		return bson.M{"ok": 1, "n": 1}, nil
	case "delete":
		op := cmd["deletes"].([]any)[0].(map[string]any)
		gone, kept, err := f.split(coll, op["q"])
		if err != nil {
			return nil, err
		}
		f.collections[coll] = kept
		return bson.M{"ok": 1, "n": len(gone)}, nil
	case "update":
		op := cmd["updates"].([]any)[0].(map[string]any)
		update := op["u"].(map[string]any)
		docs, _, err := f.split(coll, op["q"])
		if err != nil {
			return nil, err
		}
		f.matched(name)
		for _, d := range docs {
			if err := change(d, update); err != nil {
				return nil, err
			}
		}
		return bson.M{"ok": 1, "n": len(docs), "nModified": len(docs)}, nil
	}
	return nil, fmt.Errorf("fake document store: command %q is not known", name)
}

// copyOf copies the documents, which a later command changes in place.
func copyOf(docs []map[string]any) []map[string]any {
	out := make([]map[string]any, len(docs))
	for i, d := range docs {
		out[i] = map[string]any{}
		for k, v := range d {
			if sub, ok := v.(map[string]any); ok {
				v = copyOf([]map[string]any{sub})[0]
			}
			out[i][k] = v
		}
	}
	return out
}

func cursor(coll string, docs []map[string]any) bson.M {
	batch := bson.A{}
	for _, d := range docs {
		batch = append(batch, d)
	}
	return bson.M{"ok": 1, "cursor": bson.M{"id": int64(0), "ns": "test." + coll, "firstBatch": batch}}
}

func (f *fakeDocStore) split(coll string, filter any) (hit, miss []map[string]any, err error) {
	for _, d := range f.collections[coll] {
		ok := true
		for path, want := range filter.(map[string]any) {
			got, _ := at(d, path)
			m, err := fieldMatches(got, want)
			if err != nil {
				return nil, nil, err
			}
			ok = ok && m
		}
		if ok {
			hit = append(hit, d)
		} else {
			miss = append(miss, d)
		}
	}
	return hit, miss, nil
}

func fieldMatches(got, want any) (bool, error) {
	ops, isOps := want.(map[string]any)
	if !isOps {
		return got == want, nil
	}
	for op, arg := range ops {
		var ok bool
		switch op {
		case "$ne":
			ok = got != arg
		case "$gte":
			g, isTime := got.(bson.DateTime)
			ok = isTime && g >= arg.(bson.DateTime)
		case "$gt":
			g, isNumber := got.(int64)
			ok = isNumber && g > arg.(int64)
		case "$lte":
			g, isNumber := got.(int64)
			ok = isNumber && g <= arg.(int64)
		case "$exists":
			ok = (got != nil) == arg.(bool)
		case "$in":
			ok = slices.Contains(arg.([]any), got)
		case "$not":
			m, err := fieldMatches(got, arg)
			if err != nil {
				return false, err
			}
			ok = !m
		default:
			return false, fmt.Errorf("fake document store: filter operator %q is not known", op)
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func at(doc map[string]any, path string) (any, bool) {
	head, rest, nested := strings.Cut(path, ".")
	v, ok := doc[head]
	if !nested || !ok {
		return v, ok
	}
	sub, isDoc := v.(map[string]any)
	if !isDoc {
		return nil, false
	}
	return at(sub, rest)
}

// parent returns the map that holds the last segment of path, created on the way.
func parent(doc map[string]any, path string) (map[string]any, string) {
	head, rest, nested := strings.Cut(path, ".")
	if !nested {
		return doc, head
	}
	sub, ok := doc[head].(map[string]any)
	if !ok {
		sub = map[string]any{}
		doc[head] = sub
	}
	return parent(sub, rest)
}

func change(doc, update map[string]any) error {
	for op, fields := range update {
		for path, v := range fields.(map[string]any) {
			m, key := parent(doc, path)
			list, _ := m[key].([]any)
			if op == "$push" {
				m[key] = append(slices.Clone(list), v.(map[string]any)["$each"].([]any)...)
				continue
			}
			kept := []any{}
			for _, e := range list {
				if e != v {
					kept = append(kept, e)
				}
			}
			switch op {
			case "$set":
				m[key] = v
			case "$unset":
				delete(m, key)
			case "$pull":
				m[key] = kept
			case "$addToSet":
				if _, isDoc := v.(map[string]any); isDoc {
					return fmt.Errorf("fake document store: $addToSet with a document is not known")
				}
				if len(kept) == len(list) {
					m[key] = append(kept, v)
				}
			default:
				return fmt.Errorf("fake document store: update operator %q is not known", op)
			}
		}
	}
	return nil
}
