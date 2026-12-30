package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

// pngBytes is a frame as the renderer answers one: the PNG signature first.
var pngBytes = []byte("\x89PNG\r\n\x1a\nthe frame")

// frames is the frame renderer as the review tools see it: each call in the
// rig's log, its arguments and the time it was given kept, and the answers
// set; once, while set, is the answer of the next frame only, and block
// holds each frame until its context is done.
type frames struct {
	g                   *rig
	png                 []byte
	err, indexErr, once error
	asked, indexed      []string
	limits              []time.Duration
	complete, block     bool
}

func (f *frames) Frame(ctx context.Context, prefix, digest, stream string, offsetMs int64) ([]byte, error) {
	f.g.set(func() { f.g.log = append(f.g.log, "frame") })
	f.asked = append(f.asked, fmt.Sprintf("%s %s %s %d", prefix, digest, stream, offsetMs))
	limit := time.Duration(0)
	if d, ok := ctx.Deadline(); ok {
		limit = time.Until(d)
	}
	f.limits = append(f.limits, limit)
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.once; err != nil {
		f.once = nil
		return nil, err
	}
	return f.png, f.err
}

func (f *frames) Index(_ context.Context, prefix, digest string) (bool, error) {
	f.indexed = append(f.indexed, prefix+" "+digest)
	return f.complete, f.indexErr
}

// digested is s with the digest of the stored manifest in its status, as the
// controller writes it when it seals.
func digested(t *testing.T, w *watched, s *accessv1.AccessSession) *accessv1.AccessSession {
	t.Helper()
	s.Status.Recording.ManifestSHA256 = recording.Digest(storedManifest(t, w))
	return s
}

// frameRig is the sealed recording of s-1 with screen-0 and typescript-0, its
// digest in the session's status, and the review tools on it with the frame
// renderer f.
func frameRig(t *testing.T) (*rig, *watched, *Review, *frames) {
	t.Helper()
	g, w := sealedRig(t, map[string][]string{"screen-0": {screen}, "typescript-0": {"hello "}}, nil)
	rv, _ := reviewOn(t, g, "selfhosted")
	g.put(digested(t, w, sealedSession()))
	f := &frames{g: g, png: pngBytes}
	rv.Frames = f
	return g, w, rv, f
}

func frameArgs(stream string, offset any) map[string]any {
	return map[string]any{"uid": recUID, "stream": stream, "offsetSeconds": offset}
}

// frameOf calls access_session_frame with args as the review agent.
func frameOf(t *testing.T, rv *Review, args any) toolResult {
	t.Helper()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "access_session_frame", "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	resp := rpcOf(t, mcpPost(rv, "agent", string(b)))
	var r toolResult
	if resp.Error != nil || string(resp.ID) != "7" || json.Unmarshal(resp.Result, &r) != nil || len(r.Content) != 1 {
		t.Fatalf("tools/call access_session_frame: %+v %s", resp.Error, resp.Result)
	}
	return r
}

// imageOf is the PNG of an answer that is one.
func imageOf(t *testing.T, r toolResult) []byte {
	t.Helper()
	c := r.Content[0]
	b, err := base64.StdEncoding.DecodeString(c.Data)
	if r.IsError || c.Type != "image" || c.MimeType != "image/png" || c.Text != "" || err != nil {
		t.Fatalf("not an image: %+v (%v)", r, err)
	}
	return b
}

// refusalOf is the code of a refusal, and "yes" or "no" for whether it says
// to ask again, "" when it does not say.
func refusalOf(t *testing.T, r toolResult) (string, string) {
	t.Helper()
	var e struct {
		Error, Message string
		Retryable      *bool
	}
	if !r.IsError || r.Content[0].Type != "text" || json.Unmarshal([]byte(r.Content[0].Text), &e) != nil || e.Error == "" || e.Message == "" {
		t.Fatalf("not a refusal with a code and a sentence: %+v", r)
	}
	switch {
	case e.Retryable == nil:
		return e.Error, ""
	case *e.Retryable:
		return e.Error, "yes"
	}
	return e.Error, "no"
}

// TestTools_Frame: the frame of a screen stream at a second of the
// recording's clock is the renderer's PNG, asked at the milliseconds of that
// second for the recording's digest, after the read is audited.
func TestTools_Frame(t *testing.T) {
	g, w, rv, f := frameRig(t)
	digest := recording.Digest(storedManifest(t, w))
	if b := imageOf(t, frameOf(t, rv, frameArgs("screen-0", 61))); !bytes.Equal(b, pngBytes) {
		t.Fatalf("the frame %q", b)
	}
	if want := []string{recPrefix + " " + digest + " screen-0 61000"}; !reflect.DeepEqual(f.asked, want) {
		t.Fatalf("the renderer asked %q, want %q", f.asked, want)
	}
	if n := len(g.log); n < 2 || g.log[n-2] != "send "+replayed || g.log[n-1] != "frame" {
		t.Fatalf("the read audited after the renderer was asked: %q", g.log)
	}
	ev := g.ev.data(replayed)
	if len(ev) != 1 || ev[0]["sessionUID"] != recUID || ev[0]["session"] != "s-1" || ev[0]["namespace"] != "acme" || ev[0]["prefix"] != recPrefix ||
		ev[0]["stream"] != "screen-0" || ev[0]["by"] != reviewAgent || ev[0]["live"] != false {
		t.Fatalf("the events %v", ev)
	}
	if imageOf(t, frameOf(t, rv, frameArgs("screen-0", 0))); f.asked[1] != recPrefix+" "+digest+" screen-0 0" || len(f.indexed) != 0 {
		t.Fatalf("the second ask %q, indexed %q", f.asked, f.indexed)
	}
}

// TestTools_FrameIndexing: a recording the renderer has no index of is
// indexed and answered as being indexed, which says to ask again; an index
// that answers complete, made since the frame was asked, answers the frame
// asked again.
func TestTools_FrameIndexing(t *testing.T) {
	g, w, rv, f := frameRig(t)
	noIndex := &FrameError{Code: FrameIndexing, Message: "no index yet", Status: http.StatusConflict}
	f.err = noIndex
	if code, again := refusalOf(t, frameOf(t, rv, frameArgs("screen-0", 3))); code != FrameIndexing || again != "yes" {
		t.Fatalf("%s %s", code, again)
	}
	if want := []string{recPrefix + " " + recording.Digest(storedManifest(t, w))}; !reflect.DeepEqual(f.indexed, want) || len(f.asked) != 1 || len(g.ev.sent) != 1 {
		t.Fatalf("indexed %q, asked %q, %d events", f.indexed, f.asked, len(g.ev.sent))
	}
	f.err, f.once, f.complete = nil, noIndex, true
	if b := imageOf(t, frameOf(t, rv, frameArgs("screen-0", 3))); !bytes.Equal(b, pngBytes) || len(f.asked) != 3 || len(f.indexed) != 2 || len(g.ev.sent) != 2 {
		t.Fatalf("an index made between the two calls: %q, asked %q, indexed %q, %d events", b, f.asked, f.indexed, len(g.ev.sent))
	}
	f.once, f.indexErr = noIndex, &FrameError{Code: FrameBusy, Message: "busy", Status: http.StatusServiceUnavailable}
	if code, again := refusalOf(t, frameOf(t, rv, frameArgs("screen-0", 3))); code != FrameBusy || again != "yes" || len(f.asked) != 4 {
		t.Fatalf("an index refused as busy: %s %s, asked %q", code, again, f.asked)
	}
	// An index failed for good answers its failure, which says not to ask
	// again, never indexing.
	f.once, f.indexErr = noIndex, &FrameError{Code: "integrity-failed", Message: "a chunk was altered", Status: http.StatusUnprocessableEntity}
	if code, again := refusalOf(t, frameOf(t, rv, frameArgs("screen-0", 3))); code != "integrity-failed" || again != "no" || len(f.asked) != 5 {
		t.Fatalf("an index failed for good: %s %s, asked %q", code, again, f.asked)
	}
}

// TestTools_FrameLimit: the renderer is given 5 s for a frame from the tool's
// call to it, the index asked within the same 5 s, and a renderer that has
// not drawn the frame by then answers timeout, which says to ask again.
func TestTools_FrameLimit(t *testing.T) {
	g, _, rv, f := frameRig(t)
	imageOf(t, frameOf(t, rv, frameArgs("screen-0", 1)))
	if len(f.limits) != 1 || f.limits[0] <= 4*time.Second || f.limits[0] > 5*time.Second {
		t.Fatalf("the frame was given %v, want 5s", f.limits)
	}
	f.block = true
	start := time.Now()
	code, again := refusalOf(t, frameOf(t, rv, frameArgs("screen-0", 1)))
	if took := time.Since(start); code != FrameTimeout || again != "yes" || took < 5*time.Second || took > 7*time.Second {
		t.Fatalf("a renderer that does not answer: %s %s after %v", code, again, took)
	}
	if len(g.ev.sent) != 2 || len(f.asked) != 2 {
		t.Fatalf("%d events, asked %q", len(g.ev.sent), f.asked)
	}
}

// TestTools_FrameReadsTheManifestOnly: the tool reads the manifest, first for
// the end of its keeping time, and its signature, and no chunk, however large the recording; a chunk changed is
// the renderer's to find as it replays it against the chain.
func TestTools_FrameReadsTheManifestOnly(t *testing.T) {
	g, w, rv, f := frameRig(t)
	w.Rewrite(recording.ChunkKey(recPrefix, "screen-0", 1), 0, []byte("4.size,1.0;"), nil)
	g.set(func() { g.log = nil })
	imageOf(t, frameOf(t, rv, frameArgs("screen-0", 61)))
	var reads []string
	for _, l := range g.log {
		if strings.HasPrefix(l, "list ") || strings.HasPrefix(l, "get ") {
			reads = append(reads, l)
		}
	}
	want := []string{"list " + recording.ManifestKey, "get " + recording.ManifestKey, "list " + recording.ManifestKey, "get " + recording.ManifestKey, "list " + recording.SignatureKey, "get " + recording.SignatureKey}
	if !reflect.DeepEqual(reads, want) || len(f.asked) != 1 {
		t.Fatalf("the reads %q, want %q; asked %q", reads, want, f.asked)
	}
}

// TestTools_FrameRefused: a row per refusal of the tool and per answer of the
// renderer, with the events sent and the frames asked.
func TestTools_FrameRefused(t *testing.T) {
	named := func(code string) error {
		return &FrameError{Code: code, Message: "the renderer's sentence", Status: http.StatusConflict}
	}
	for _, c := range []struct {
		name, code, again string
		args              map[string]any
		setup             func(g *rig, w *watched, rv *Review, f *frames)
		sends, asked      int
	}{
		{name: "a live recording", code: "not-sealed", setup: func(g *rig, w *watched, _ *Review, _ *frames) {
			unseal(w)
			g.put(liveSession())
		}},
		{name: "a seal written, the state not yet", code: "not-sealed", setup: func(g *rig, w *watched, _ *Review, _ *frames) {
			s := digested(t, w, sessionIn(accessv1.RecordingStreaming))
			now := metav1.Now()
			s.Status.Recording.SealedAt = &now
			g.put(s)
		}},
		{name: "a failed recording", code: "not-sealed", setup: func(g *rig, w *watched, _ *Review, _ *frames) {
			g.put(digested(t, w, sessionIn(accessv1.RecordingFailed)))
		}},
		{name: "no digest", code: "integrity-failed", setup: func(g *rig, _ *watched, _ *Review, _ *frames) { g.put(sealedSession()) }},
		{name: "a digest in upper case", code: "integrity-failed", setup: func(g *rig, w *watched, _ *Review, _ *frames) {
			s := digested(t, w, sealedSession())
			s.Status.Recording.ManifestSHA256 = "ABCDEF" + s.Status.Recording.ManifestSHA256[6:]
			g.put(s)
		}},
		{name: "the manifest changed", code: "integrity-failed", setup: func(_ *rig, w *watched, _ *Review, _ *frames) {
			w.Rewrite(recPrefix+recording.ManifestKey, 0, append(storedManifest(t, w), ' '), nil)
		}},
		{name: "the manifest changed with its digest recorded", code: "integrity-failed", setup: func(g *rig, w *watched, _ *Review, _ *frames) {
			w.Rewrite(recPrefix+recording.ManifestKey, 0, append(storedManifest(t, w), ' '), nil)
			g.put(digested(t, w, sealedSession()))
		}},
		{name: "a signature not of the transit key", code: "integrity-failed", setup: func(_ *rig, w *watched, _ *Review, _ *frames) {
			w.Rewrite(recPrefix+recording.SignatureKey, 0, []byte("vault:v1:AAAA"), nil)
		}},
		{name: "no signature", code: "integrity-failed", setup: func(_ *rig, w *watched, _ *Review, _ *frames) {
			w.Remove(recPrefix + recording.SignatureKey)
		}},
		{name: "OpenBao failing", code: "unavailable", setup: func(g *rig, _ *watched, _ *Review, _ *frames) {
			g.b.Verifier.(*recordingtest.Signer).Fail = errors.New("OpenBao does not answer")
		}},
		{name: "no renderer", code: FrameUnavailable, again: "yes", setup: func(_ *rig, _ *watched, rv *Review, _ *frames) { rv.Frames = nil }},
		{name: "no audit", code: "audit-unavailable", setup: func(g *rig, _ *watched, _ *Review, _ *frames) { g.ev.fail[replayed] = errors.New("no stream") }},
		{name: "no store", code: "unavailable", setup: func(g *rig, _ *watched, _ *Review, _ *frames) { g.b.Store = nil }},
		{name: "the store failing", code: "unavailable", setup: func(_ *rig, w *watched, _ *Review, _ *frames) { w.Fail = errors.New("the bucket does not answer") }},
		{name: "no such session", code: "not-found", args: map[string]any{"uid": "uid-9", "stream": "screen-0", "offsetSeconds": 1}},
		{name: "no recording", code: "not-recorded", args: map[string]any{"uid": "uid-s-2", "stream": "screen-0", "offsetSeconds": 1},
			setup: func(g *rig, _ *watched, _ *Review, _ *frames) { g.put(session("s-2", jane, accessv1.PhaseClosed)) }},
		{name: "no such stream", code: "no-stream", args: frameArgs("screen-1", 1)},
		{name: "a terminal stream", code: "invalid-arguments", args: frameArgs("typescript-0", 1)},
		{name: "a stream that is not one", code: "invalid-arguments", args: frameArgs("screen-x", 1)},
		{name: "no offset", code: "invalid-arguments", args: map[string]any{"uid": recUID, "stream": "screen-0"}},
		{name: "a negative offset", code: "invalid-arguments", args: frameArgs("screen-0", -1)},
		{name: "an offset past the bound", code: "invalid-arguments", args: frameArgs("screen-0", int64(maxOffsetSeconds)+1)},
		{name: "an offset of a fraction", code: "invalid-arguments", args: frameArgs("screen-0", 1.5)},
		{name: "an argument not of the tool", code: "invalid-arguments", args: map[string]any{"uid": recUID, "stream": "screen-0", "offsetSeconds": 1, "live": true}},
		{name: "the renderer busy", code: FrameBusy, again: "yes", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named(FrameBusy) }},
		{name: "the render cut", code: FrameTimeout, again: "yes", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named(FrameTimeout) }},
		{name: "an offset past the stream", code: "out-of-range", again: "no", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named("out-of-range") }},
		{name: "a state missing", code: "index-broken", again: "no", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named("index-broken") }},
		{name: "the renderer's integrity", code: "integrity-failed", again: "no", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named("integrity-failed") }},
		{name: "a recording with no state to cut", code: "unindexable", again: "no", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named("unindexable") }},
		{name: "the retention ended", code: "retention-ended", again: "no", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named("retention-ended") }},
		{name: "the render failed", code: FrameFailed, again: "no", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named(FrameFailed) }},
		{name: "the renderer refusing the controller", code: FrameUnavailable, again: "yes", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = named("forbidden") }},
		{name: "the renderer not answering", code: FrameUnavailable, again: "yes", sends: 1, asked: 1, setup: func(_ *rig, _ *watched, _ *Review, f *frames) { f.err = errors.New("connection refused") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, w, rv, f := frameRig(t)
			if c.setup != nil {
				c.setup(g, w, rv, f)
			}
			args := c.args
			if args == nil {
				args = frameArgs("screen-0", 61)
			}
			r := frameOf(t, rv, args)
			if code, again := refusalOf(t, r); code != c.code || again != c.again {
				t.Fatalf("%s %s %s, want %s %s", code, again, r.Content[0].Text, c.code, c.again)
			}
			if len(g.ev.sent) != c.sends || len(f.asked) != c.asked || len(f.indexed) != 0 {
				t.Fatalf("%d events, %d frames asked, %d indexes, want %d %d 0", len(g.ev.sent), len(f.asked), len(f.indexed), c.sends, c.asked)
			}
		})
	}
}

// TestTools_FrameAgent: only the review agent's service account reaches the
// tool, and nothing is read or asked for another one.
func TestTools_FrameAgent(t *testing.T) {
	g, _, rv, f := frameRig(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"access_session_frame","arguments":{"uid":"` + recUID + `","stream":"screen-0","offsetSeconds":1}}}`
	for token, code := range map[string]string{"other": "not-agent", "elsewhere": "not-agent", "neighbour": "not-agent"} {
		if got := failOf(t, mcpPost(rv, token, body), http.StatusForbidden); got != code {
			t.Fatalf("%s: %s", token, got)
		}
	}
	if failOf(t, mcpPost(rv, "nope", body), http.StatusUnauthorized); len(f.asked) != 0 || len(g.ev.sent) != 0 || len(g.log) != 0 {
		t.Fatalf("a caller refused reached the tool: %q %d %q", f.asked, len(g.ev.sent), g.log)
	}
}

// frameServer is a renderer that answers with answer, and what it was sent:
// the method, path, bearer, content type and body of each call.
func frameServer(t *testing.T, answer http.HandlerFunc) (*FrameClient, func() []string, string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Content-Type")+" "+string(b))
		mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &FrameClient{URL: srv.URL + "/", TokenFile: tok}, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}, tok
}

func answering(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// codeOf is the code and status of a FrameError, "" for nil, "?" for another
// error.
func codeOf(err error) string {
	var fe *FrameError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &fe):
		return fmt.Sprintf("%s %d", fe.Code, fe.Status)
	}
	return "?"
}

// TestFrameClient_Index: an index is complete on 200 complete and being made
// on 202 indexing; any other answer is the renderer's code, or unavailable.
func TestFrameClient_Index(t *testing.T) {
	for _, c := range []struct {
		name     string
		answer   http.HandlerFunc
		complete bool
		code     string
	}{
		{"complete", answering(200, `{"state":"complete"}`), true, ""},
		{"being made", answering(202, `{"state":"indexing"}`), false, ""},
		{"complete answered as accepted", answering(202, `{"state":"complete"}`), false, FrameUnavailable + " 202"},
		{"being made answered as done", answering(200, `{"state":"indexing"}`), false, FrameUnavailable + " 200"},
		{"not JSON", answering(200, `complete`), false, FrameUnavailable + " 200"},
		{"busy", answering(503, `{"error":"renderer-busy","message":"one render at a time"}`), false, FrameBusy + " 503"},
		{"the controller refused", answering(403, `{"error":"forbidden","message":"not the controller"}`), false, "forbidden 403"},
		{"an answer without a code", answering(500, `oops`), false, FrameUnavailable + " 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc, seen, _ := frameServer(t, c.answer)
			complete, err := fc.Index(context.Background(), "p/", "d")
			if complete != c.complete || codeOf(err) != c.code {
				t.Fatalf("%v %v, want %v %q", complete, err, c.complete, c.code)
			}
			if want := []string{`POST /v1/index Bearer tok-1 application/json {"digest":"d","prefix":"p/"}`}; !reflect.DeepEqual(seen(), want) {
				t.Fatalf("sent %q", seen())
			}
		})
	}
}

// TestFrameClient_Frame: a frame is the PNG answered; an answer that is not
// one, or is above the bound, is the renderer unavailable.
func TestFrameClient_Frame(t *testing.T) {
	big := append(append([]byte(nil), pngBytes...), make([]byte, maxFrame)...)
	for _, c := range []struct {
		name   string
		answer http.HandlerFunc
		png    []byte
		code   string
	}{
		{"a frame", answering(200, string(pngBytes)), pngBytes, ""},
		{"not a PNG", answering(200, `{"state":"complete"}`), nil, FrameUnavailable + " 200"},
		{"above the bound", answering(200, string(big)), nil, FrameUnavailable + " 0"},
		{"an offset past the stream", answering(416, `{"error":"out-of-range","message":"the stream ends at 61 s"}`), nil, "out-of-range 416"},
		{"no index", answering(409, `{"error":"indexing","message":"no index yet"}`), nil, FrameIndexing + " 409"},
		{"the render cut", answering(504, `{"error":"timeout","message":"cut at 5 s"}`), nil, FrameTimeout + " 504"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc, seen, _ := frameServer(t, c.answer)
			png, err := fc.Frame(context.Background(), "p/", "d", "screen-0", 61000)
			if !bytes.Equal(png, c.png) || codeOf(err) != c.code {
				t.Fatalf("%q %v, want %q", png, err, c.code)
			}
			if want := []string{`POST /v1/frame Bearer tok-1 application/json {"digest":"d","offsetMs":61000,"prefix":"p/","stream":"screen-0"}`}; !reflect.DeepEqual(seen(), want) {
				t.Fatalf("sent %q", seen())
			}
		})
	}
}

// TestFrameClient_Token: the token is read again on each call, and no call is
// made without one.
func TestFrameClient_Token(t *testing.T) {
	fc, seen, tok := frameServer(t, answering(200, `{"state":"complete"}`))
	ctx := context.Background()
	if _, err := fc.Index(ctx, "p/", "d"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tok, []byte("tok-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fc.Index(ctx, "p/", "d"); err != nil {
		t.Fatal(err)
	}
	if s := seen(); len(s) != 2 || !bytes.Contains([]byte(s[0]), []byte(" Bearer tok-1 ")) || !bytes.Contains([]byte(s[1]), []byte(" Bearer tok-2 ")) {
		t.Fatalf("sent %q", s)
	}
	if err := os.WriteFile(tok, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fc.Index(ctx, "p/", "d"); codeOf(err) != FrameUnavailable+" 0" {
		t.Fatalf("an empty token: %v", err)
	}
	if err := os.Remove(tok); err != nil {
		t.Fatal(err)
	}
	if _, err := fc.Frame(ctx, "p/", "d", "screen-0", 0); codeOf(err) != FrameUnavailable+" 0" {
		t.Fatalf("no token: %v", err)
	}
	if len(seen()) != 2 {
		t.Fatalf("a call without a token: %q", seen())
	}
}

// TestFrameClient_Down: a renderer not configured or not answering is
// unavailable; one that does not answer in time is a timeout.
func TestFrameClient_Down(t *testing.T) {
	ctx := context.Background()
	var none *FrameClient
	for name, fc := range map[string]*FrameClient{"no client": none, "no address": {TokenFile: "/x"}, "no token file": {URL: "http://127.0.0.1:1"}} {
		if _, err := fc.Index(ctx, "p/", "d"); codeOf(err) != FrameUnavailable+" 0" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	fc, _, _ := frameServer(t, answering(200, `{"state":"complete"}`))
	bad := *fc
	bad.URL = "http://[::1"
	if _, err := bad.Index(ctx, "p/", "d"); codeOf(err) != FrameUnavailable+" 0" {
		t.Fatalf("an address that is not one: %v", err)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := *fc
	gone.URL = closed.URL
	closed.Close()
	if _, err := gone.Frame(ctx, "p/", "d", "screen-0", 0); codeOf(err) != FrameUnavailable+" 0" {
		t.Fatalf("a renderer down: %v", err)
	}
	release := make(chan struct{})
	slow, _, _ := frameServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	cut, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := slow.Frame(cut, "p/", "d", "screen-0", 0); codeOf(err) != FrameTimeout+" 0" {
		t.Fatalf("the call's deadline: %v", err)
	}
	slow.HTTP = &http.Client{Timeout: 100 * time.Millisecond}
	if _, err := slow.Index(ctx, "p/", "d"); codeOf(err) != FrameTimeout+" 0" {
		t.Fatalf("the client's timeout: %v", err)
	}
}
