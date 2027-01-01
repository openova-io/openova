package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

// The chain of "hello " then "world" on typescript-0 of session uid,
// computed with sha256sum (recording/chain_test.go).
const (
	seedHex = "0e8a0b908b39d5328d0695a948508badd86994e9882f3301d9435b7dd5921717"
	c1Hex   = "da4a0b5fbede34b74a4510ce62f0a4ea6a13fef01b0daca6bafa98a9854305c6"
	c2Hex   = "a5df03b4ccc0cfdc7eac2a8cfe44c8ec886e73039144f5ddcc5664f9295a3840"
	prefix  = "org/acme/2026/11/20/" + uid + "/"
)

var (
	created = time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	nowRec  = created.Add(10 * time.Minute)
)

func digestOf(b string) string {
	d := sha256.Sum256([]byte(b))
	return hex.EncodeToString(d[:])
}

// chunkRig is a session whose pod is 10.0.0.7, with typescript-0's first
// chunk ("hello ") stored by an earlier copy of the controller.
type chunkRig struct {
	h    *Internal
	st   *recordingtest.Store
	wake chan event.GenericEvent
}

func newChunkRig(t *testing.T, rec *accessv1.RecordingStatus) *chunkRig {
	t.Helper()
	s := runtime.NewScheme()
	_, _ = clientgoscheme.AddToScheme(s), accessv1.AddToScheme(s)
	sess := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme", UID: uid, CreationTimestamp: metav1.NewTime(created)},
		Spec: accessv1.AccessSessionSpec{RetentionDays: 30}, Status: accessv1.AccessSessionStatus{PodIP: "10.0.0.7", Recording: rec}}
	st := &recordingtest.Store{}
	if err := st.Put(context.Background(), prefix+"typescript-0/00000001.chunk", []byte("hello "), map[string]string{"chain": c1Hex, "prev": seedHex}, created); err != nil {
		t.Fatal(err)
	}
	wake := make(chan event.GenericEvent, 8)
	return &chunkRig{st: st, wake: wake, h: &Internal{Reader: fake.NewClientBuilder().WithScheme(s).WithObjects(sess).Build(), Signals: NewSignals(),
		Ingest: &Ingest{Store: st, Wake: wake, Every: 5 * time.Second, Now: func() time.Time { return nowRec }}}}
}

func (g *chunkRig) put(method, path, from, digest, body string) *httptest.ResponseRecorder {
	return g.putAfter("", method, path, from, digest, body)
}

// putAfter is put with the chain value the sender holds before the chunk.
func (g *chunkRig) putAfter(before, method, path, from, digest, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = from + ":40000"
	if digest != "" {
		req.Header.Set(HeaderDigest, digest)
	}
	if before != "" {
		req.Header.Set(HeaderPrev, before)
	}
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, req)
	return rec
}

func chunkPath(stream, seq string) string {
	return "/internal/v1/sessions/" + uid + "/streams/" + stream + "/chunks/" + seq
}

// TestChunk_Skipped: a chunk skipped in a stream the controller has taken a
// chunk of itself is the sender's fault, and no list is asked about it.
func TestChunk_Skipped(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	if res := g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world"); res.Code != 204 {
		t.Fatalf("chunk 2: %d %s", res.Code, res.Body)
	}
	if res := g.put("PUT", chunkPath("typescript-0", "4"), "10.0.0.7", digestOf("!"), "!"); res.Code != 409 || !strings.Contains(res.Body.String(), "takes chunk 3 next, not 4") {
		t.Errorf("chunk 4 after 2: %d %s, want 409", res.Code, res.Body)
	}
}

// TestChunk_FollowsTheSendersChain: the sender says which chain value its chunk
// comes after, and a store that holds another one takes no chunk.
func TestChunk_FollowsTheSendersChain(t *testing.T) {
	for _, c := range []struct {
		name, before string
		code         int
		errCode      string
	}{
		{"the chain the store holds", c1Hex, 204, ""},
		{"another chain", seedHex, 409, "chain-mismatch"},
		{"no chain value", "da4a", 400, "bad-digest"},
		{"an upper-case chain value", strings.ToUpper(c1Hex), 400, "bad-digest"},
	} {
		g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
		res := g.putAfter(c.before, "PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world")
		if res.Code != c.code || !strings.Contains(res.Body.String(), c.errCode) {
			t.Errorf("%s: %d %s; want %d %s", c.name, res.Code, res.Body, c.code, c.errCode)
		}
		if n, want := len(g.st.Keys()), map[bool]int{true: 2, false: 1}[c.code == 204]; n != want {
			t.Errorf("%s: %d objects in the store, want %d", c.name, n, want)
		}
		for _, p := range g.h.Ingest.Get(uid).Streams {
			if c.code != 204 {
				t.Errorf("%s: the session's status would name %+v", c.name, p)
			}
		}
	}
}

// TestChunk_ReadsPastAShortList: a controller that restarted, and a list that
// leaves out what is stored: the stream is read by its keys before its first
// new chunk, so a chunk never gets a second version.
func TestChunk_ReadsPastAShortList(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	if res := g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world"); res.Code != 204 {
		t.Fatalf("chunk 2: %d %s", res.Code, res.Body)
	}
	for shown := range 2 {
		g.h.Ingest = &Ingest{Store: g.st, Wake: g.wake, Every: 5 * time.Second}
		g.st.Listed = func(o []recording.Object) []recording.Object { return o[:shown] }
		// The answer to chunk 2 was lost on the way: the same put comes again.
		if res := g.putAfter(c1Hex, "PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world"); res.Code != 204 {
			t.Errorf("%d of 2 listed, chunk 2 again: %d %s", shown, res.Code, res.Body)
		}
		if n := len(g.st.Versions(prefix + "typescript-0/00000002.chunk")); n != 1 {
			t.Fatalf("%d of 2 listed: %d versions of chunk 2, want 1", shown, n)
		}
		if p := g.h.Ingest.Get(uid).Streams; len(p) != 1 || p[0].Chunks != 2 || p[0].Bytes != 11 || p[0].Chain != c2Hex {
			t.Errorf("%d of 2 listed: progress %+v", shown, p)
		}
	}
}

// TestChunk_StoreAgainstTheStatus: a stream whose last chunk is not the one
// the session's status names takes no further chunk.
func TestChunk_StoreAgainstTheStatus(t *testing.T) {
	for _, c := range []struct {
		name  string
		known accessv1.RecordingStream
		code  int
	}{
		{"the chunk stored", accessv1.RecordingStream{Name: "typescript-0", Chunks: 1, Bytes: 6, Chain: c1Hex}, 204},
		{"another chunk", accessv1.RecordingStream{Name: "typescript-0", Chunks: 1, Bytes: 6, Chain: c2Hex}, 503},
		{"more chunks than the store holds", accessv1.RecordingStream{Name: "typescript-0", Chunks: 2, Bytes: 11, Chain: c2Hex}, 503},
	} {
		g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix, Streams: []accessv1.RecordingStream{c.known}})
		if res := g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world"); res.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, res.Code, res.Body, c.code)
		}
	}
}

// TestChunk_Routes: every input of a put against the answer and what is stored.
func TestChunk_Routes(t *testing.T) {
	streaming := &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix}
	sealedAt := metav1.NewTime(nowRec)
	big := strings.Repeat("x", MaxChunk+1)
	for _, c := range []struct {
		name, method, stream, seq, from, digest, body string
		rec                                           *accessv1.RecordingStatus
		closed, storeDown                             bool
		code                                          int
		errCode                                       string
		stored                                        int // the objects the put added to the store
	}{
		{"the next chunk", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world", streaming, false, false, 204, "", 1},
		{"the chunk stored last, again", "PUT", "typescript-0", "1", "10.0.0.7", digestOf("hello "), "hello ", streaming, false, false, 204, "", 0},
		{"chunk 1 again with other bytes", "PUT", "typescript-0", "1", "10.0.0.7", digestOf("HELLO "), "HELLO ", streaming, false, false, 409, "out-of-order", 0},
		{"a chunk skipped, the list just read", "PUT", "typescript-0", "3", "10.0.0.7", digestOf("world"), "world", streaming, false, false, 503, "store-unavailable", 0},
		{"the first chunk of a new stream", "PUT", "screen-0", "1", "10.0.0.7", digestOf("4.size;"), "4.size;", streaming, false, false, 204, "", 1},
		{"a new stream from chunk 2, the list just read", "PUT", "screen-0", "2", "10.0.0.7", digestOf("4.size;"), "4.size;", streaming, false, false, 503, "store-unavailable", 0},
		{"bytes that are not the digest", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "w0rld", streaming, false, false, 409, "digest-mismatch", 0},
		{"no digest", "PUT", "typescript-0", "2", "10.0.0.7", "", "world", streaming, false, false, 400, "bad-digest", 0},
		{"an upper-case digest", "PUT", "typescript-0", "2", "10.0.0.7", strings.ToUpper(digestOf("world")), "world", streaming, false, false, 400, "bad-digest", 0},
		{"a chunk too large", "PUT", "typescript-0", "2", "10.0.0.7", digestOf(big), big, streaming, false, false, 413, "too-large", 0},
		{"a sequence with a leading zero", "PUT", "typescript-0", "02", "10.0.0.7", digestOf("world"), "world", streaming, false, false, 400, "bad-seq", 0},
		{"sequence 0", "PUT", "typescript-0", "0", "10.0.0.7", digestOf("world"), "world", streaming, false, false, 400, "bad-seq", 0},
		{"a stream of no kind", "PUT", "audio-0", "1", "10.0.0.7", digestOf("world"), "world", streaming, false, false, 400, "bad-stream", 0},
		{"POST", "POST", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world", streaming, false, false, 405, "method-not-allowed", 0},
		{"another address", "PUT", "typescript-0", "2", "10.0.0.8", digestOf("world"), "world", streaming, false, false, 403, "address-mismatch", 0},
		{"a session with no recording", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world", nil, false, false, 409, "no-recording", 0},
		{"a sealed recording", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world",
			&accessv1.RecordingStatus{State: accessv1.RecordingSealed, Prefix: prefix}, false, false, 409, "recording-closed", 0},
		{"a recording being sealed", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world",
			&accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix, SealedAt: &sealedAt}, false, false, 409, "recording-closed", 0},
		{"a recording closed by the reconciler", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world", streaming, true, false, 409, "recording-closed", 0},
		{"the store down", "PUT", "typescript-0", "2", "10.0.0.7", digestOf("world"), "world", streaming, false, true, 503, "store-unavailable", 0},
	} {
		g := newChunkRig(t, c.rec)
		if c.closed {
			g.h.Ingest.Close(uid)
		}
		if c.storeDown {
			g.st.Fail = errors.New("connection refused")
		}
		res := g.put(c.method, chunkPath(c.stream, c.seq), c.from, c.digest, c.body)
		if res.Code != c.code || (c.errCode != "" && !strings.Contains(res.Body.String(), `"error":"`+c.errCode+`"`)) {
			t.Errorf("%s: %d %s; want %d %s", c.name, res.Code, strings.TrimSpace(res.Body.String()), c.code, c.errCode)
		}
		g.st.Fail = nil
		n := 0
		for _, k := range g.st.Keys() {
			n += len(g.st.Versions(k))
		}
		if n != 1+c.stored {
			t.Errorf("%s: %d objects in the store, want %d", c.name, n, 1+c.stored)
		}
	}
}

// The stored chunk carries the chain after it and before it, and is locked
// until the session's creation plus its retention and one day.
func TestChunk_Stored(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	if res := g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world"); res.Code != 204 {
		t.Fatalf("put: %d %s", res.Code, res.Body)
	}
	v := g.st.Versions(prefix + "typescript-0/00000002.chunk")
	if len(v) != 1 || string(v[0].Body) != "world" || v[0].Meta["chain"] != c2Hex || v[0].Meta["prev"] != c1Hex ||
		!v[0].RetainUntil.Equal(time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)) {
		t.Fatalf("stored %+v", v)
	}
	p := g.h.Ingest.Get(uid)
	if len(p.Streams) != 1 || p.Streams[0] != (accessv1.RecordingStream{Name: "typescript-0", Chunks: 2, Bytes: 11, Chain: c2Hex}) || !p.FailingSince.IsZero() {
		t.Fatalf("progress %+v", p)
	}
	// A third chunk, by a controller that restarted: the chain is read back.
	g.h.Ingest = &Ingest{Store: g.st, Wake: g.wake, Every: 5 * time.Second}
	if res := g.put("PUT", chunkPath("typescript-0", "3"), "10.0.0.7", digestOf("!"), "!"); res.Code != 204 {
		t.Fatalf("put after a restart: %d %s", res.Code, res.Body)
	}
	v = g.st.Versions(prefix + "typescript-0/00000003.chunk")
	c2, _ := hex.DecodeString(c2Hex)
	c3 := recording.Next([32]byte(c2), sha256.Sum256([]byte("!")))
	if len(v) != 1 || v[0].Meta["prev"] != c2Hex || v[0].Meta["chain"] != hex.EncodeToString(c3[:]) {
		t.Fatalf("after a restart %+v", v)
	}
	if p := g.h.Ingest.Get(uid); len(p.Streams) != 1 || p.Streams[0].Chunks != 3 || p.Streams[0].Bytes != 12 {
		t.Fatalf("progress after a restart %+v", p)
	}
}

// A stream whose stored chunks have a gap is not taken up: the store is not
// what the ingest wrote, which is a failure to store.
func TestChunk_StoredGap(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	_ = g.st.Put(context.Background(), prefix+"typescript-0/00000003.chunk", []byte("x"), map[string]string{"chain": c2Hex, "prev": c1Hex}, created)
	if res := g.put("PUT", chunkPath("typescript-0", "4"), "10.0.0.7", digestOf("y"), "y"); res.Code != 503 || !strings.Contains(res.Body.String(), "store-unavailable") {
		t.Fatalf("a gap: %d %s", res.Code, res.Body)
	}
	if p := g.h.Ingest.Get(uid); !p.FailingSince.Equal(nowRec) {
		t.Fatalf("failing since %v", p.FailingSince)
	}
}

// A failure wakes the reconciler at once, and so does the recovery; progress
// wakes it at most once per Every.
func TestChunk_Wake(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	g.h.Ingest.Every = 50 * time.Millisecond
	woken := func() int {
		n := len(g.wake)
		for range n {
			if ev := <-g.wake; ev.Object.GetUID() != uid || ev.Object.GetName() != "s-1" || ev.Object.GetNamespace() != "acme" {
				t.Fatalf("woke %+v", ev.Object)
			}
		}
		return n
	}
	g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("a"), "a")
	g.put("PUT", chunkPath("typescript-0", "3"), "10.0.0.7", digestOf("b"), "b")
	g.put("PUT", chunkPath("typescript-0", "4"), "10.0.0.7", digestOf("c"), "c")
	if n := woken(); n != 1 {
		t.Fatalf("three chunks woke the reconciler %d times at once, want 1", n)
	}
	time.Sleep(120 * time.Millisecond)
	if n := woken(); n != 1 {
		t.Fatalf("the progress after Every woke it %d times, want 1", n)
	}
	g.st.Fail = errors.New("connection refused")
	g.put("PUT", chunkPath("typescript-0", "5"), "10.0.0.7", digestOf("d"), "d")
	if n, p := woken(), g.h.Ingest.Get(uid); n != 1 || !p.FailingSince.Equal(nowRec) {
		t.Fatalf("a failure: %d wake-ups, failing since %v", n, p.FailingSince)
	}
	g.st.Fail = nil
	g.put("PUT", chunkPath("typescript-0", "5"), "10.0.0.7", digestOf("d"), "d")
	if n, p := woken(), g.h.Ingest.Get(uid); n != 1 || !p.FailingSince.IsZero() || p.Streams[0].Chunks != 5 {
		t.Fatalf("a recovery: %d wake-ups, %+v", n, p)
	}
}

// blocking holds a put until it is released.
type blocking struct {
	*recordingtest.Store
	entered, release chan struct{}
}

func (b blocking) Put(ctx context.Context, key string, body []byte, meta map[string]string, until time.Time) error {
	close(b.entered)
	<-b.release
	return b.Store.Put(ctx, key, body, meta, until)
}

// firstHeld holds the first put until it is released and lets the others through.
type firstHeld struct {
	*recordingtest.Store
	entered, release chan struct{}
	calls            *atomic.Int32
}

func (b firstHeld) Put(ctx context.Context, key string, body []byte, meta map[string]string, until time.Time) error {
	if b.calls.Add(1) == 1 {
		close(b.entered)
		<-b.release
	}
	return b.Store.Put(ctx, key, body, meta, until)
}

// A second writer of a chunk that is being stored waits for the first and is
// then judged against what the first stored: the same bytes are a resend, other
// bytes are out of order. The key keeps the one version the first wrote.
func TestChunk_SecondWriter(t *testing.T) {
	for _, c := range []struct {
		body string
		code int
	}{{"world", 204}, {"WORLD", 409}} {
		g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
		b := firstHeld{Store: g.st, entered: make(chan struct{}), release: make(chan struct{}), calls: &atomic.Int32{}}
		g.h.Ingest.Store = b
		first, second := make(chan int, 1), make(chan int, 1)
		go func() {
			first <- g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world").Code
		}()
		<-b.entered
		go func() {
			second <- g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf(c.body), c.body).Code
		}()
		select {
		case code := <-second:
			t.Fatalf("%s: the second writer was answered %d while the first was being stored", c.body, code)
		case <-time.After(50 * time.Millisecond):
		}
		close(b.release)
		if code := <-first; code != 204 {
			t.Fatalf("%s: the first writer: %d", c.body, code)
		}
		if code := <-second; code != c.code {
			t.Errorf("%s: the second writer: %d, want %d", c.body, code, c.code)
		}
		if v := g.st.Versions(prefix + "typescript-0/00000002.chunk"); len(v) != 1 || string(v[0].Body) != "world" || v[0].Meta["chain"] != c2Hex {
			t.Errorf("%s: stored %+v", c.body, v)
		}
		if p := g.h.Ingest.Get(uid); len(p.Streams) != 1 || p.Streams[0].Chunks != 2 || p.Streams[0].Bytes != 11 {
			t.Errorf("%s: progress %+v", c.body, p)
		}
	}
}

// Close waits for the chunk being stored, and takes no chunk after it.
func TestChunk_CloseWaitsForThePut(t *testing.T) {
	g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
	b := blocking{Store: g.st, entered: make(chan struct{}), release: make(chan struct{})}
	g.h.Ingest.Store = b
	put, closed := make(chan int), make(chan struct{})
	go func() {
		put <- g.put("PUT", chunkPath("typescript-0", "2"), "10.0.0.7", digestOf("world"), "world").Code
	}()
	<-b.entered
	go func() { g.h.Ingest.Close(uid); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a chunk was being stored")
	case <-time.After(50 * time.Millisecond):
	}
	close(b.release)
	if code := <-put; code != 204 {
		t.Fatalf("the put being stored: %d", code)
	}
	<-closed
	g.h.Ingest.Store = g.st
	for _, c := range []struct{ stream, seq, body string }{{"typescript-0", "3", "!"}, {"screen-0", "1", "x"}} {
		if res := g.put("PUT", chunkPath(c.stream, c.seq), "10.0.0.7", digestOf(c.body), c.body); res.Code != 409 || !strings.Contains(res.Body.String(), "recording-closed") {
			t.Errorf("%s after Close: %d %s", c.stream, res.Code, res.Body)
		}
	}
	if got := g.st.Keys(); len(got) != 2 {
		t.Errorf("stored %v", got)
	}
	g.h.Ingest.Forget(uid)
	if p := g.h.Ingest.Get(types.UID(uid)); len(p.Streams) != 0 {
		t.Errorf("a forgotten session has progress %+v", p)
	}
}

// A chunk whose request came before Close, and whose turn at the stream came
// after it, is refused and not stored: the seal has listed the stream.
func TestChunk_ClosedWhileTheChunkCame(t *testing.T) {
	for _, stream := range []string{"typescript-0", "screen-0"} { // a stream with chunks, and a new one
		g := newChunkRig(t, &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix})
		seq := map[string]string{"typescript-0": "2", "screen-0": "1"}[stream]
		pr, pw := io.Pipe()
		req := httptest.NewRequest("PUT", chunkPath(stream, seq), pr)
		req.RemoteAddr = "10.0.0.7:40000"
		req.Header.Set(HeaderDigest, digestOf("world"))
		res, done := httptest.NewRecorder(), make(chan struct{})
		go func() { g.h.ServeHTTP(res, req); close(done) }()
		if _, err := pw.Write([]byte("wor")); err != nil { // read by the handler: it is past the session's checks
			t.Fatal(err)
		}
		g.h.Ingest.Close(uid)
		if _, err := pw.Write([]byte("ld")); err != nil {
			t.Fatal(err)
		}
		_ = pw.Close()
		<-done
		if res.Code != 409 || !strings.Contains(res.Body.String(), "recording-closed") {
			t.Errorf("%s: a chunk that came before Close: %d %s", stream, res.Code, res.Body)
		}
		if got := g.st.Keys(); len(got) != 1 {
			t.Errorf("%s: stored %v", stream, got)
		}
	}
}
