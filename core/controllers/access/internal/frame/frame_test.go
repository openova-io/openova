package frame

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

const (
	tUID    = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"
	tPrefix = "org/acme/2026/11/20/" + tUID + "/"
	tCaller = "system:serviceaccount:openova-system:access-controller"
	tEvery  = 64
)

var (
	tRetain = time.Date(2027, 11, 20, 15, 0, 0, 0, time.UTC)
	tNow    = time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	tSizes  = []int{7, 13, 1, 31, 64, 5, 200, 3}
)

// fakeBrowser opens players whose screen is the instructions they were
// given: a state is that screen, so a frame drawn from a state equals the
// full replay only when the replay after the state gave exactly the bytes.
type fakeBrowser struct {
	mu      sync.Mutex
	openErr error
	block   bool
	hold    chan struct{}
	players []*fakePlayer
}

func (b *fakeBrowser) Open(context.Context) (Player, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openErr != nil {
		return nil, b.openErr
	}
	p := &fakePlayer{block: b.block, hold: b.hold}
	b.players = append(b.players, p)
	return p, nil
}

func (b *fakeBrowser) setBlock(v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.block = v
}

// setHold makes a blocked player hang past its limit until hold is closed,
// as a browser that does not answer its cancel.
func (b *fakeBrowser) setHold(hold chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hold = hold
}

func (b *fakeBrowser) opened() []*fakePlayer {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.players)
}

// fakePlayer keeps, as the real one does, the drawing streams it was told
// about: an img or a video opens one, and a blob or an end of a stream it
// was not told about is dropped. A state does not carry them, so a state cut
// while an image is open draws its rest differently from a full replay. And
// as the real one's display waits for an image's stream to end before it
// draws, it gives no PNG and no state while a stream is open.
type fakePlayer struct {
	mu       sync.Mutex
	block    bool
	hold     chan struct{}
	content  []byte
	imported []byte
	open     map[string]bool
	fed      int
	closed   bool
	waiting  bool
}

func (p *fakePlayer) Import(_ context.Context, state []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.imported, p.content, p.open = bytes.Clone(state), bytes.Clone(state), nil
	return nil
}

// wait is a blocked render: it ends at its limit, or with hold set only
// once the test lets it go.
func (p *fakePlayer) wait(ctx context.Context) error {
	p.setWaiting(true)
	defer p.setWaiting(false)
	<-ctx.Done()
	if p.hold != nil {
		<-p.hold
	}
	return ctx.Err()
}

func (p *fakePlayer) setWaiting(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waiting = v
}

// isWaiting is a player in a blocked render.
func (p *fakePlayer) isWaiting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waiting
}

func (p *fakePlayer) Feed(ctx context.Context, text []byte) error {
	if p.block {
		return p.wait(ctx)
	}
	all, err := parseWhole(text)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fed += len(text)
	for _, in := range all {
		id := ""
		if len(in.el) > 1 {
			id = in.el[1]
		}
		switch in.el[0] {
		case "img", "video":
			if p.open == nil {
				p.open = map[string]bool{}
			}
			p.open[id] = true
		case "blob", "end":
			if !p.open[id] {
				continue
			}
			if in.el[0] == "end" {
				delete(p.open, id)
			}
		}
		p.content = append(p.content, in.raw...)
	}
	return nil
}

// instr is one instruction the fake player read: its elements and its bytes.
type instr struct {
	el  []string
	raw []byte
}

// parseWhole reads text as whole instructions, apart from the scanner it
// checks: text cut inside an instruction or not the protocol is refused.
func parseWhole(text []byte) ([]instr, error) {
	var all []instr
	for start, i := 0, 0; i < len(text); start = i {
		var el []string
		for {
			dot := bytes.IndexByte(text[i:], '.')
			n, err := strconv.Atoi(string(text[i : i+max(dot, 0)]))
			if dot <= 0 || err != nil {
				return nil, fmt.Errorf("no length at byte %d", i)
			}
			j := i + dot + 1
			for range n {
				if j >= len(text) {
					return nil, fmt.Errorf("an instruction cut at byte %d", j)
				}
				_, w := utf8.DecodeRune(text[j:])
				j += w
			}
			if j >= len(text) {
				return nil, fmt.Errorf("an instruction cut at byte %d", j)
			}
			el, i = append(el, string(text[i+dot+1:j])), j+1
			if text[j] == ';' {
				break
			}
			if text[j] != ',' {
				return nil, fmt.Errorf("byte %q where an element ends", text[j])
			}
		}
		all = append(all, instr{el: el, raw: text[start:i]})
	}
	return all, nil
}

// drawn is the display once every frame is drawn; with a stream open the
// real one's flush never ends.
func (p *fakePlayer) drawn() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.open) > 0 {
		return nil, errors.New("the display waits for an image stream to end")
	}
	return bytes.Clone(p.content), nil
}

func (p *fakePlayer) Export(context.Context) ([]byte, error) {
	return p.drawn()
}

func (p *fakePlayer) PNG(ctx context.Context) ([]byte, error) {
	if p.block {
		return nil, p.wait(ctx)
	}
	b, err := p.drawn()
	if err == nil && len(b) == 0 {
		return nil, errors.New("the page gave no PNG")
	}
	return b, err
}

func (p *fakePlayer) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
}

// ins is one instruction of the protocol; a length counts code points.
func ins(op string, args ...string) string {
	var b strings.Builder
	for i, a := range append([]string{op}, args...) {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d.%s", utf8.RuneCountInString(a), a)
	}
	b.WriteByte(';')
	return b.String()
}

// synth is a synthetic screen stream: its bytes, the offset after each sync,
// the recording's clock there, from the first sync and never going back, and
// whether every image and video stream is closed there.
type synth struct {
	text  []byte
	ends  []int64
	ms    []int64
	clean []bool
}

func synthesize(frames int, draw func(i int) string) synth {
	var s synth
	var b strings.Builder
	var first, top int64
	open := map[string]bool{}
	for i := range frames {
		d := draw(i)
		all, err := parseWhole([]byte(d))
		if err != nil {
			panic(err)
		}
		for _, in := range all {
			switch in.el[0] {
			case "img", "video":
				open[in.el[1]] = true
			case "end":
				delete(open, in.el[1])
			}
		}
		s.clean = append(s.clean, len(open) == 0)
		b.WriteString(d)
		ts := int64(1700000000000 + 40*i)
		if i == 7 { // a clock that goes back does not take the replay's back
			ts -= 500
		}
		b.WriteString(ins("sync", strconv.FormatInt(ts, 10), "1"))
		if i == 0 {
			first = ts
		}
		top = max(top, ts-first)
		s.ends, s.ms = append(s.ends, int64(b.Len())), append(s.ms, top)
	}
	b.WriteString(ins("rect", "0", "1", "1", "2", "2")) // a frame never synced is never drawn
	s.text = []byte(b.String())
	return s
}

// fakeDraw is one frame of instructions the scanner must walk through: an
// image whose stream spans the sync after it (opened with its first blob in
// every fifth frame, its last blob and its end in the frame after), text of
// every width of UTF-8, separators inside a value and an instruction whose
// argument reads sync.
func fakeDraw(i int) string {
	d := ins("rect", "0", strconv.Itoa(i%50), "0", "8", "8") + ins("cfill", "14", "0", "255", "0", "0", "255")
	switch i % 5 {
	case 0:
		d += ins("img", "1", "14", "0", "image/png", "0", "0") + ins("blob", "1", "aGVs")
	case 1:
		d += ins("blob", "1", "bG8=") + ins("end", "1")
	}
	return d + ins("x-note", "żółć ☃ 𝄞") + ins("x-args", "a;b,c.1;") + ins("name", "sync")
}

// expect is what the console shows at t: the full replay to the last sync at
// or before t with every image and video stream closed, or nil when there is
// none.
func (s synth) expect(t int64) []byte {
	var end int64
	for i, ms := range s.ms {
		if ms <= t && s.clean[i] {
			end = s.ends[i]
		}
	}
	if end == 0 {
		return nil
	}
	return s.text[:end]
}

func putStream(t testing.TB, st recording.Store, stream string, text []byte, sizes []int) {
	t.Helper()
	prev := recording.Seed(tUID, stream)
	for seq, at := 1, 0; at < len(text); seq++ {
		n := min(sizes[(seq-1)%len(sizes)], len(text)-at)
		chunk := text[at : at+n]
		next := recording.Next(prev, sha256.Sum256(chunk))
		meta := map[string]string{"prev": hex.EncodeToString(prev[:]), "chain": hex.EncodeToString(next[:])}
		if err := st.Put(context.Background(), recording.ChunkKey(tPrefix, stream, seq), chunk, meta, tRetain); err != nil {
			t.Fatal(err)
		}
		prev, at = next, at+n
	}
}

// seal seals the recording as the access controller does and gives the
// manifest's digest.
func seal(t testing.TB, st recording.Store) string {
	t.Helper()
	ctx := context.Background()
	m := &recording.Manifest{SessionUID: tUID, Namespace: "acme", Organization: "acme", Session: "s-1",
		Target: recording.Target{Name: "shell", Kind: "pod", DisplayName: "Shell"}, Subject: "alice",
		CreatedAt: "2026-11-20T09:00:00Z", EndReason: "user", KeyVersion: 1}
	sv := recordingtest.NewSigner()
	stored, err := recordingtest.Stored(ctx, st, tPrefix)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := recording.Seal(ctx, st, sv, tPrefix, "", stored, true, m, tRetain)
	if !errors.Is(err, recording.ErrUnrecorded) {
		t.Fatalf("the first seal: %v", err)
	}
	if _, _, err := recording.Seal(ctx, st, sv, tPrefix, recording.Digest(b), stored, true, m, tRetain); err != nil {
		t.Fatal(err)
	}
	return recording.Digest(b)
}

type rig struct {
	st     *recordingtest.Store
	b      *fakeBrowser
	s      synth
	digest string
}

func newRig(t *testing.T, frames int) *rig {
	t.Helper()
	return newRigDraw(t, frames, fakeDraw)
}

// newRigDraw is a sealed recording whose screen draws each frame with draw.
func newRigDraw(t *testing.T, frames int, draw func(i int) string) *rig {
	t.Helper()
	st := &recordingtest.Store{}
	s := synthesize(frames, draw)
	putStream(t, st, "screen-1", s.text, tSizes)
	putStream(t, st, "typescript-1", []byte("$ ls\r\nfile\r\n"), []int{4})
	return &rig{st: st, b: &fakeBrowser{}, s: s, digest: seal(t, st)}
}

// index builds the index, checking the index document is not there before
// the last step; it gives the steps.
func (g *rig) index(t *testing.T, every int64) int {
	t.Helper()
	ctx := context.Background()
	j, err := newIndexJob(ctx, g.st, g.b, tPrefix, g.digest, every, tNow)
	if err != nil || j == nil {
		t.Fatalf("the index job: %v %v", j, err)
	}
	for n := 1; n < 1<<16; n++ {
		if len(g.st.Versions(IndexKey(tPrefix, g.digest))) != 0 {
			t.Fatalf("the index document is there before the last step %d", n)
		}
		done, err := j.step(ctx)
		if err != nil {
			t.Fatalf("step %d: %v", n, err)
		}
		if done {
			return n
		}
	}
	t.Fatal("the index never completed")
	return 0
}

func (g *rig) readIndex(t *testing.T) *Index {
	t.Helper()
	idx, err := readIndex(context.Background(), g.st, tPrefix, g.digest)
	if err != nil || idx == nil {
		t.Fatalf("the index: %v %v", idx, err)
	}
	return idx
}

func (g *rig) frame(stream string, ms int64) ([]byte, error) {
	return Frame(context.Background(), g.st, g.b, tPrefix, g.digest, stream, ms, tNow)
}

func wantCode(t *testing.T, err error, code string, status int) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s", code)
	}
	if e := errorOf(err); e.Code != code || e.Status != status {
		t.Fatalf("got %s %d (%v), want %s %d", e.Code, e.Status, err, code, status)
	}
}

// TestFrame_KeyframeEqualsFullReplay: a frame drawn from the nearest state is
// the full replay to the last sync at or before its offset where no image is
// open, at every offset, on a player that drops the rest of an image it was
// not told about and draws nothing while one is open. A state is cut at the
// first sync at least Every bytes after the last where no image is open,
// never inside the image that spans a sync, and a frame replays exactly the
// bytes from its state to that sync; before the first such sync nothing is
// drawn. Every spans several frames, so a frame replays clean and unclean
// syncs after its state.
func TestFrame_KeyframeEqualsFullReplay(t *testing.T) {
	const every = 8 * tEvery
	g := newRig(t, 120)
	g.index(t, every)
	idx := g.readIndex(t)
	if len(idx.Streams) != 1 || idx.Streams[0].Name != "screen-1" {
		t.Fatalf("the index holds %+v, want the screen stream alone", idx.Streams)
	}
	is := idx.Streams[0]
	if len(is.States) < 10 || is.Bytes != int64(len(g.s.text)) || is.DurationMs != g.s.ms[len(g.s.ms)-1] || is.FirstSync != 1700000000000 {
		t.Fatalf("the stream's index: %d states, %d bytes, %d ms, first %d", len(is.States), is.Bytes, is.DurationMs, is.FirstSync)
	}
	var cuts []int64
	for i, last := 0, int64(0); i < len(g.s.ends); i++ {
		if i%5 != 0 && g.s.ends[i]-last >= every { // after a fifth frame the image is open
			cuts, last = append(cuts, g.s.ends[i]), g.s.ends[i]
		}
	}
	var offsets []int64
	for _, s := range is.States {
		offsets = append(offsets, s.Offset)
		if i := slices.Index(g.s.ends, s.Offset); i < 0 || s.Ms != g.s.ms[i] {
			t.Fatalf("the state at %d, %d ms, is not at the end of a sync", s.Offset, s.Ms)
		}
	}
	if !slices.Equal(offsets, cuts) {
		t.Fatalf("the states are cut at %v, want %v", offsets, cuts)
	}
	for _, p := range g.b.opened() {
		if !p.closed {
			t.Fatal("the index left a player open")
		}
	}
	for ms := int64(0); ms <= is.DurationMs; ms += 10 {
		got, err := g.frame("screen-1", ms)
		want := g.s.expect(ms)
		switch {
		case want == nil: // the first sync has an image open: nothing is drawn yet
			wantCode(t, err, CodeOutOfRange, http.StatusRequestedRangeNotSatisfiable)
		case err != nil:
			t.Fatalf("%d ms: %v", ms, err)
		case !bytes.Equal(got, want):
			t.Fatalf("%d ms: the frame is %d bytes of the stream, the full replay %d", ms, len(got), len(want))
		}
		ps := g.b.opened()
		p := ps[len(ps)-1]
		var from *State
		for i := range is.States {
			if is.States[i].Ms <= ms {
				from = &is.States[i]
			}
		}
		if (from == nil) != (p.imported == nil) {
			t.Fatalf("%d ms: a state was due %v, imported %v", ms, from != nil, p.imported != nil)
		}
		replayed := int64(len(want))
		if from != nil {
			replayed -= from.Offset
		}
		if int64(p.fed) != replayed {
			t.Fatalf("%d ms: %d bytes replayed, want the %d from the state to the offset", ms, p.fed, replayed)
		}
		if !p.closed {
			t.Fatalf("%d ms: the frame left its player open", ms)
		}
	}
}

// TestFrame_WithoutStates: a recording shorter than Every has no state and
// its frames are replayed from the start; before its first sync with no image
// open nothing is drawn.
func TestFrame_WithoutStates(t *testing.T) {
	g := newRig(t, 30)
	g.index(t, 1<<30)
	if n := len(g.readIndex(t).Streams[0].States); n != 0 {
		t.Fatalf("%d states", n)
	}
	for _, ms := range []int64{0, 39} {
		_, err := g.frame("screen-1", ms)
		wantCode(t, err, CodeOutOfRange, http.StatusRequestedRangeNotSatisfiable)
	}
	for _, ms := range []int64{40, 200, 210, 300, g.s.ms[len(g.s.ms)-1]} {
		got, err := g.frame("screen-1", ms)
		if want := g.s.expect(ms); err != nil || want == nil || !bytes.Equal(got, want) {
			t.Fatalf("%d ms: %v", ms, err)
		}
	}
}

// TestIndex_CompleteOnlyWithItsLastDocument: until the index document is put
// the frame answers indexing; an index without it is built again.
func TestIndex_CompleteOnlyWithItsLastDocument(t *testing.T) {
	g := newRig(t, 60)
	ctx := context.Background()
	wantCode(t, func() error { _, err := g.frame("screen-1", 0); return err }(), CodeIndexing, http.StatusConflict)
	j, err := newIndexJob(ctx, g.st, g.b, tPrefix, g.digest, tEvery, tNow)
	if err != nil || j == nil {
		t.Fatal(err)
	}
	for range 3 { // a part of the states, no document
		if done, err := j.step(ctx); done || err != nil {
			t.Fatalf("%v %v", done, err)
		}
	}
	j.close()
	wantCode(t, func() error { _, err := g.frame("screen-1", 0); return err }(), CodeIndexing, http.StatusConflict)
	g.index(t, tEvery) // started again from the start
	if _, err := g.frame("screen-1", 100); err != nil {
		t.Fatal(err)
	}
	if j, err := newIndexJob(ctx, g.st, g.b, tPrefix, g.digest, tEvery, tNow); j != nil || err != nil {
		t.Fatalf("a complete index is built again: %v", err)
	}
	g.st.Remove(IndexKey(tPrefix, g.digest))
	wantCode(t, func() error { _, err := g.frame("screen-1", 100); return err }(), CodeIndexing, http.StatusConflict)
	if j, err := newIndexJob(ctx, g.st, g.b, tPrefix, g.digest, tEvery, tNow); j == nil || err != nil {
		t.Fatalf("an index without its document is not built again: %v", err)
	}
	for _, k := range g.st.Keys() {
		if strings.HasPrefix(k, tPrefix) && strings.Contains(k, "state-") {
			t.Fatalf("a state was put inside the recording: %s", k)
		}
	}
}

// TestFrame_StateFailsClosed: a state missing, changed or not of the stream
// is an index that does not hold, never a frame.
func TestFrame_StateFailsClosed(t *testing.T) {
	g := newRig(t, 60)
	g.index(t, tEvery)
	states := g.readIndex(t).Streams[0].States
	last := states[len(states)-1]
	at := g.s.ms[len(g.s.ms)-1]

	g.st.Rewrite(last.Key, 0, []byte("another screen"), nil)
	wantCode(t, func() error { _, err := g.frame("screen-1", at); return err }(), CodeIndex, http.StatusUnprocessableEntity)

	// The same size with other bytes: only the hash tells them apart.
	g.st.Rewrite(last.Key, 0, bytes.Repeat([]byte("x"), int(last.Size)), nil)
	wantCode(t, func() error { _, err := g.frame("screen-1", at); return err }(), CodeIndex, http.StatusUnprocessableEntity)

	g.st.Remove(last.Key)
	wantCode(t, func() error { _, err := g.frame("screen-1", at); return err }(), CodeIndex, http.StatusUnprocessableEntity)

	idx := g.readIndex(t)
	idx.Streams[0].States[0].Key = StateKey(tPrefix, g.digest, "screen-2", last.Offset, last.SHA256)
	b, _ := json.Marshal(idx)
	g.st.Rewrite(IndexKey(tPrefix, g.digest), 0, b, nil)
	wantCode(t, func() error { _, err := g.frame("screen-1", idx.Streams[0].States[0].Ms); return err }(), CodeIndex, http.StatusUnprocessableEntity)

	idx.ManifestSHA256 = strings.Repeat("0", 64)
	b, _ = json.Marshal(idx)
	g.st.Rewrite(IndexKey(tPrefix, g.digest), 0, b, nil)
	wantCode(t, func() error { _, err := g.frame("screen-1", 0); return err }(), CodeIndex, http.StatusUnprocessableEntity)
}

// TestFrame_NotTheManifestsStream: an index whose stream is not the size the
// manifest names, or a stream a chunk short of its manifest, is never drawn,
// though the frame asked for reads no byte of what differs.
func TestFrame_NotTheManifestsStream(t *testing.T) {
	g := newRig(t, 60)
	g.index(t, tEvery)
	idx := g.readIndex(t)
	idx.Streams[0].Bytes++
	b, _ := json.Marshal(idx)
	g.st.Rewrite(IndexKey(tPrefix, g.digest), 0, b, nil)
	wantCode(t, func() error { _, err := g.frame("screen-1", 0); return err }(), CodeIndex, http.StatusUnprocessableEntity)

	h := newRig(t, 60)
	h.index(t, tEvery)
	n := 0
	for _, k := range h.st.Keys() {
		if strings.HasPrefix(k, tPrefix+"screen-1/") {
			n++
		}
	}
	h.st.Remove(recording.ChunkKey(tPrefix, "screen-1", n))
	wantCode(t, func() error { _, err := h.frame("screen-1", 0); return err }(), CodeIntegrity, http.StatusUnprocessableEntity)
}

// TestFrame_Refusals: each named answer of the renderer.
func TestFrame_Refusals(t *testing.T) {
	g := newRig(t, 60)
	g.index(t, tEvery)
	dur := g.readIndex(t).Streams[0].DurationMs
	ctx := context.Background()
	for _, c := range []struct {
		name, prefix, digest, stream string
		ms                           int64
		code                         string
		status                       int
	}{
		{"typescript", tPrefix, g.digest, "typescript-1", 0, CodeInvalid, 400},
		{"stream name", tPrefix, g.digest, "screen-x", 0, CodeInvalid, 400},
		{"before the start", tPrefix, g.digest, "screen-1", -1, CodeInvalid, 400},
		{"digest form", tPrefix, "ABC", "screen-1", 0, CodeInvalid, 400},
		{"prefix form", "../etc/", g.digest, "screen-1", 0, CodeInvalid, 400},
		{"another digest", tPrefix, strings.Repeat("ab", 32), "screen-1", 0, CodeIntegrity, 422},
		{"not sealed", "org/acme/2026/11/20/6c1f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a12/", g.digest, "screen-1", 0, CodeIntegrity, 422},
		{"no stream", tPrefix, g.digest, "screen-2", 0, CodeNoStream, 404},
		{"after the end", tPrefix, g.digest, "screen-1", dur + 1, CodeOutOfRange, 416},
		{"before the first whole picture", tPrefix, g.digest, "screen-1", 39, CodeOutOfRange, 416},
	} {
		_, err := Frame(ctx, g.st, g.b, c.prefix, c.digest, c.stream, c.ms, tNow)
		t.Run(c.name, func(t *testing.T) { wantCode(t, err, c.code, c.status) })
	}
	if _, err := g.frame("screen-1", dur); err != nil {
		t.Fatalf("the last frame: %v", err)
	}
	// Past retain-until a frame is not drawn, though the index still holds.
	opened := len(g.b.opened())
	_, err := Frame(ctx, g.st, g.b, tPrefix, g.digest, "screen-1", 0, tRetain)
	wantCode(t, err, CodeExpired, http.StatusGone)
	if len(g.b.opened()) != opened {
		t.Fatal("a player was opened for a recording whose retention has ended")
	}
	g.b.openErr = errors.New("the browser is gone")
	wantCode(t, func() error { _, err := g.frame("screen-1", 0); return err }(), CodeFailed, 500)
}

// TestFrame_BrokenChain: a chunk not the recorded one fails closed, in the
// index and in a frame.
func TestFrame_BrokenChain(t *testing.T) {
	g := newRig(t, 60)
	g.index(t, tEvery)
	keys := []string{}
	for _, k := range g.st.Keys() {
		if strings.HasPrefix(k, tPrefix+"screen-1/") {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	lastChunk := keys[len(keys)-1]
	body := g.st.Versions(lastChunk)[0].Body
	g.st.Rewrite(lastChunk, 0, bytes.Repeat([]byte("x"), len(body)), nil)
	wantCode(t, func() error { _, err := g.frame("screen-1", g.s.ms[len(g.s.ms)-1]); return err }(), CodeIntegrity, 422)

	h := newRig(t, 60)
	h.st.Rewrite(recording.ChunkKey(tPrefix, "screen-1", 3), 0, nil, map[string]string{"chain": strings.Repeat("0", 64)})
	j, err := newIndexJob(context.Background(), h.st, h.b, tPrefix, h.digest, tEvery, tNow)
	if err != nil {
		t.Fatal(err)
	}
	for {
		done, err := j.step(context.Background())
		if err != nil {
			wantCode(t, err, CodeIntegrity, 422)
			break
		}
		if done {
			t.Fatal("an index was completed over a broken chain")
		}
	}
	if len(h.st.Versions(IndexKey(tPrefix, h.digest))) != 0 {
		t.Fatal("the index document was put")
	}

	// altered is a sealed recording whose first chunk of the screen is no
	// longer the recorded one, under a bucket that counts its puts.
	altered := func(t *testing.T) (*rig, *countingStore, string, string) {
		f := newRig(t, 60)
		key := recording.ChunkKey(tPrefix, "screen-1", 1)
		f.st.Rewrite(key, 0, bytes.Repeat([]byte("x"), len(f.st.Versions(key)[0].Body)), nil)
		return f, &countingStore{Store: f.st}, `{"prefix":"` + tPrefix + `","digest":"` + f.digest + `"}`,
			`{"prefix":"` + tPrefix + `","digest":"` + f.digest + `","stream":"screen-1","offsetMs":0}`
	}

	// The first request indexes and fails; its failure is put once as the
	// marker, and the next requests, of this renderer and of one restarted,
	// answer it at once: no index starts, no player opens, nothing is put.
	t.Run("failed for good, said once", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f, cs, index, frame := altered(t)
		marker := []string{FailedKey(tPrefix, f.digest)}
		s := f.server()
		s.Store = cs
		h := s.Handler()
		go s.Run(ctx)
		if w := post(h, "/v1/index", "controller", index); w.Code != 202 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		waitFor(t, func() bool { return idle(s) })
		players := len(f.b.opened())
		if !slices.Equal(cs.keys(), marker) || players == 0 {
			t.Fatalf("the failed index put %v and opened %d players", cs.keys(), players)
		}
		answer(t, post(h, "/v1/index", "controller", index), 422, CodeIntegrity)
		answer(t, post(h, "/v1/frame", "controller", frame), 422, CodeIntegrity)
		restarted := &Server{Store: cs, Browser: f.b, Authenticate: authenticate, Caller: tCaller, Every: tEvery, Now: func() time.Time { return tNow }}
		rh := restarted.Handler()
		answer(t, post(rh, "/v1/index", "controller", index), 422, CodeIntegrity)
		if !idle(restarted) {
			t.Fatal("the restarted renderer queued an index failed for good")
		}
		go restarted.Run(ctx)
		answer(t, post(rh, "/v1/frame", "controller", frame), 422, CodeIntegrity)
		if !slices.Equal(cs.keys(), marker) || len(f.b.opened()) != players || len(f.st.Versions(marker[0])) != 1 {
			t.Fatalf("the answers from the failure put %v and opened %d players", cs.keys(), len(f.b.opened())-players)
		}
	})

	// A bucket that does not take the marker: the failure is held in the
	// process, and the marker is not asked again.
	t.Run("the bucket refuses the marker", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f, cs, index, frame := altered(t)
		cs.refuse = errors.New("the bucket refuses the put")
		s := f.server()
		s.Store = cs
		h := s.Handler()
		go s.Run(ctx)
		if w := post(h, "/v1/index", "controller", index); w.Code != 202 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		waitFor(t, func() bool { return idle(s) })
		players := len(f.b.opened())
		answer(t, post(h, "/v1/index", "controller", index), 422, CodeIntegrity)
		answer(t, post(h, "/v1/frame", "controller", frame), 422, CodeIntegrity)
		if !slices.Equal(cs.keys(), []string{FailedKey(tPrefix, f.digest)}) || len(f.b.opened()) != players {
			t.Fatalf("puts %v, players opened since the failure %d", cs.keys(), len(f.b.opened())-players)
		}
	})

	// An index that fails for good between the recall and the queue is
	// answered, not queued.
	t.Run("failed between the recall and the queue", func(t *testing.T) {
		g := newRig(t, 10)
		cs := &countingStore{Store: g.st}
		s := g.server()
		s.Store = cs
		h := s.Handler()
		req := indexReq{prefix: tPrefix, digest: g.digest}
		cs.listed = func(prefix string) {
			if prefix == FailedKey(tPrefix, g.digest) {
				s.mu.Lock()
				s.failed[req] = named(CodeIntegrity, http.StatusUnprocessableEntity, "failed since the recall")
				s.mu.Unlock()
			}
		}
		answer(t, post(h, "/v1/index", "controller", `{"prefix":"`+tPrefix+`","digest":"`+g.digest+`"}`), 422, CodeIntegrity)
		if !idle(s) {
			t.Fatal("an index failed for good was queued")
		}
	})

	// No clean sync within maxStep bytes of the last state, or a state over
	// maxState bytes, fails the index as unindexable: never a state that
	// draws otherwise than the full replay.
	t.Run("unindexable", func(t *testing.T) {
		ctx := context.Background()
		u := newRigDraw(t, 60, func(i int) string {
			d := ins("rect", "0", strconv.Itoa(i), "0", "8", "8")
			if i == 3 { // an image never ended: no sync after it is clean
				d += ins("img", "2", "14", "0", "image/png", "0", "0") + ins("blob", "2", "aGVs")
			}
			return d
		})
		fail := func(lower func(*indexJob)) {
			t.Helper()
			j, err := newIndexJob(ctx, u.st, u.b, tPrefix, u.digest, tEvery, tNow)
			if err != nil {
				t.Fatal(err)
			}
			defer j.close()
			lower(j)
			for {
				done, err := j.step(ctx)
				if err != nil {
					wantCode(t, err, CodeUnindexable, http.StatusUnprocessableEntity)
					return
				}
				if done {
					t.Fatal("an index was completed")
				}
			}
		}
		fail(func(j *indexJob) { j.maxState = 10 })
		for _, k := range u.st.Keys() {
			if strings.HasPrefix(k, Root) {
				t.Fatalf("%s was put", k)
			}
		}
		fail(func(j *indexJob) { j.maxStep = 400 })
		if len(u.st.Versions(IndexKey(tPrefix, u.digest))) != 0 {
			t.Fatal("the index document was put")
		}
	})

	// The marker is put once, locked as the recording is, and read back as
	// the failure it names; a marker not of this recording, or naming a
	// failure that is not for good, is an index that does not hold.
	t.Run("marker", func(t *testing.T) {
		ctx := context.Background()
		d := strings.Repeat("ab", 32)
		st := &recordingtest.Store{}
		if fe, err := readFailed(ctx, st, tPrefix, d); fe != nil || err != nil {
			t.Fatalf("no marker read as %v %v", fe, err)
		}
		fe := named(CodeUnindexable, http.StatusUnprocessableEntity, "no state can be cut")
		for range 2 {
			if err := writeFailed(ctx, st, tPrefix, d, tRetain, fe); err != nil {
				t.Fatal(err)
			}
		}
		vs := st.Versions(FailedKey(tPrefix, d))
		sum := sha256.Sum256(vs[0].Body)
		if len(vs) != 1 || !vs[0].RetainUntil.Equal(tRetain) || vs[0].Meta["sha256"] != hex.EncodeToString(sum[:]) {
			t.Fatalf("the marker: %d versions, retained until %s, meta %v", len(vs), vs[0].RetainUntil, vs[0].Meta)
		}
		if got, err := readFailed(ctx, st, tPrefix, d); err != nil || got == nil || *got != *fe {
			t.Fatalf("read back as %v %v", got, err)
		}
		marshal := func(edit func(*Failed)) string {
			f := Failed{Schema: FailedSchema, ManifestSHA256: d, Prefix: tPrefix, Code: CodeIntegrity, Message: "altered"}
			edit(&f)
			b, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		for _, row := range []struct{ raw, code string }{
			{marshal(func(*Failed) {}), CodeIntegrity},
			{marshal(func(f *Failed) { f.ManifestSHA256 = strings.Repeat("0", 64) }), CodeIndex},
			{marshal(func(f *Failed) { f.Prefix = "org/acme/2026/11/20/other/" }), CodeIndex},
			{marshal(func(f *Failed) { f.Code = CodeTimeout }), CodeIndex},
			{marshal(func(f *Failed) { f.Schema = "openova.io/access-frame-failed/v0" }), CodeIndex},
			{"x", CodeIndex},
			{strings.TrimSuffix(marshal(func(*Failed) {}), "}") + `,"x":1}`, CodeIndex},
		} {
			st := &recordingtest.Store{}
			if err := st.Put(ctx, FailedKey(tPrefix, d), []byte(row.raw), nil, tRetain); err != nil {
				t.Fatal(err)
			}
			fe, err := readFailed(ctx, st, tPrefix, d)
			if fe != nil {
				err = fe
			}
			wantCode(t, err, row.code, http.StatusUnprocessableEntity)
		}
	})
}

// TestIndex_Expired: a recording past its retention is not indexed.
func TestIndex_Expired(t *testing.T) {
	g := newRig(t, 10)
	_, err := newIndexJob(context.Background(), g.st, g.b, tPrefix, g.digest, tEvery, tRetain)
	wantCode(t, err, CodeExpired, http.StatusGone)
}

// TestIndex_StatesLocked: every state and the document are kept until the
// recording's retain-until date, and the sealed recording is not touched.
func TestIndex_StatesLocked(t *testing.T) {
	g := newRig(t, 60)
	before := map[string]int{}
	for _, k := range g.st.Keys() {
		before[k] = len(g.st.Versions(k))
	}
	g.index(t, tEvery)
	for _, k := range g.st.Keys() {
		vs := g.st.Versions(k)
		if strings.HasPrefix(k, Root) {
			if !strings.HasPrefix(k, Base(tPrefix, g.digest)) || !vs[0].RetainUntil.Equal(tRetain) || vs[0].Meta["sha256"] == "" {
				t.Fatalf("%s: retained until %s, meta %v", k, vs[0].RetainUntil, vs[0].Meta)
			}
			continue
		}
		if len(vs) != before[k] {
			t.Fatalf("the index wrote %s of the recording", k)
		}
	}
}

func post(h http.Handler, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func answer(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var a map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &a)
	if w.Code != status || a["error"] != code {
		t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
}

func authenticate(_ context.Context, token string) (string, error) {
	switch token {
	case "controller":
		return tCaller, nil
	case "other":
		return "system:serviceaccount:acme:reviewer", nil
	case "boom":
		return "", errors.New("the API server does not answer")
	}
	return "", ErrUnauthenticated
}

func (g *rig) server() *Server {
	return &Server{Store: g.st, Browser: g.b, Authenticate: authenticate, Caller: tCaller, Every: tEvery, Now: func() time.Time { return tNow }}
}

// countingStore counts the puts asked of the bucket under it; with refuse
// set the bucket takes none, and listed is told the prefix of each list.
type countingStore struct {
	recording.Store
	mu     sync.Mutex
	puts   []string
	refuse error
	listed func(prefix string)
}

func (c *countingStore) Put(ctx context.Context, key string, body []byte, meta map[string]string, retain time.Time) error {
	c.mu.Lock()
	c.puts = append(c.puts, key)
	refuse := c.refuse
	c.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	return c.Store.Put(ctx, key, body, meta, retain)
}

func (c *countingStore) List(ctx context.Context, prefix string) ([]recording.Object, error) {
	if c.listed != nil {
		c.listed(prefix)
	}
	return c.Store.List(ctx, prefix)
}

func (c *countingStore) keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.puts)
}

// idle is a server with no index queued or being built.
func idle(s *Server) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue) == 0 && len(s.pending) == 0
}

// TestServer_Auth: only the access controller's account is let in.
func TestServer_Auth(t *testing.T) {
	g := newRig(t, 10)
	s := g.server()
	h := s.Handler()
	body := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `"}`
	w := post(h, "/v1/index", "", body)
	answer(t, w, 401, CodeUnauthenticated)
	if w.Header().Get("WWW-Authenticate") != `Bearer realm="access-frame"` {
		t.Fatalf("%q", w.Header().Get("WWW-Authenticate"))
	}
	answer(t, post(h, "/v1/index", "forged", body), 401, CodeUnauthenticated)
	answer(t, post(h, "/v1/frame", "other", body), 403, CodeForbidden)
	answer(t, post(h, "/v1/index", "other", body), 403, CodeForbidden)
	answer(t, post(h, "/v1/index", "boom", body), 503, CodeUnavailable)
	s.Caller = ""
	answer(t, post(h, "/v1/index", "controller", body), 503, CodeUnavailable)
	s.Caller, s.Authenticate = tCaller, nil
	answer(t, post(h, "/v1/index", "controller", body), 503, CodeUnavailable)
	s.Authenticate = authenticate
	answer(t, post(h, "/v1/index", "controller", `{"prefix":"`+tPrefix+`","digest":"`+g.digest+`","x":1}`), 400, CodeInvalid)
	if w := post(h, "/v1/index", "controller", body); w.Code != 202 || !strings.Contains(w.Body.String(), `"indexing"`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// TestServer_IndexThenFrame: an index asked for is built between frames,
// answered complete once its document is put; a frame is one PNG.
func TestServer_IndexThenFrame(t *testing.T) {
	g := newRig(t, 60)
	s := g.server()
	h := s.Handler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	frame := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `","stream":"screen-1","offsetMs":1000}`
	answer(t, post(h, "/v1/frame", "controller", frame), 409, CodeIndexing)
	body := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `"}`
	deadline := time.Now().Add(10 * time.Second)
	for {
		w := post(h, "/v1/index", "controller", body)
		if w.Code == 200 && strings.Contains(w.Body.String(), `"complete"`) {
			break
		}
		if w.Code != 202 || time.Now().After(deadline) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	w := post(h, "/v1/frame", "controller", frame)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), g.s.expect(1000)) {
		t.Fatalf("%d %s", w.Code, w.Header().Get("Content-Type"))
	}
}

// TestServer_IndexQueueFull: an index asked for when the queue is full is
// refused as renderer-busy; one asked again while waiting is not queued twice.
func TestServer_IndexQueueFull(t *testing.T) {
	g := newRig(t, 10)
	s := g.server()
	s.Queue = 1
	h := s.Handler()
	body := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `"}`
	for range 2 {
		if w := post(h, "/v1/index", "controller", body); w.Code != 202 {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	if s.mu.Lock(); len(s.queue) != 1 {
		t.Fatalf("%d queued", len(s.queue))
	}
	s.mu.Unlock()
	h2 := newRig(t, 11) // another recording
	s.Store = h2.st
	answer(t, post(h, "/v1/index", "controller", `{"prefix":"`+tPrefix+`","digest":"`+h2.digest+`"}`), 503, CodeBusy)
	s.Now = func() time.Time { return tRetain }
	s.mu.Lock()
	s.queue = nil
	s.mu.Unlock()
	answer(t, post(h, "/v1/index", "controller", `{"prefix":"`+tPrefix+`","digest":"`+h2.digest+`"}`), 410, CodeExpired)
}

// TestServer_BusyAndTimeout: one frame is drawn at a time; a frame asked for
// when the queue is full is refused as renderer-busy, and a render over its
// limit is cut as timeout. The test waits for the first frame's own player,
// beside the players the index opened, and that render hangs past its limit
// until the end of the test: the runner has taken the first frame and stays
// busy, so the second waits in the queue however slow the host is.
func TestServer_BusyAndTimeout(t *testing.T) {
	g := newRig(t, 60)
	g.index(t, tEvery)
	g.b.setBlock(true)
	hold := make(chan struct{})
	defer close(hold)
	g.b.setHold(hold)
	s := g.server()
	s.Queue, s.FrameTimeout = 1, 300*time.Millisecond
	h := s.Handler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	frame := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `","stream":"screen-1","offsetMs":1000}`
	answers := make(chan *httptest.ResponseRecorder, 2)
	indexed := len(g.b.opened()) // the index's own players
	go func() { answers <- post(h, "/v1/frame", "controller", frame) }()
	waitFor(t, func() bool { return len(g.b.opened()) == indexed+1 })
	go func() { answers <- post(h, "/v1/frame", "controller", frame) }()
	waitFor(t, func() bool { return len(s.frames) == 1 })
	answer(t, post(h, "/v1/frame", "controller", frame), 503, CodeBusy)
	for range 2 {
		answer(t, <-answers, 504, CodeTimeout)
	}
}

// TestServer_FrameLimitCountsFromArrival: a frame that arrives while the
// runner is in a step of an index whose player does not answer waits behind
// that step, and is cut at the limit counted from its arrival, not at the
// limit plus the step.
func TestServer_FrameLimitCountsFromArrival(t *testing.T) {
	g := newRig(t, 60)
	g.b.setBlock(true)
	s := g.server()
	s.FrameTimeout, s.StepTimeout = 200*time.Millisecond, time.Minute
	h := s.Handler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if w := post(h, "/v1/index", "controller", `{"prefix":"`+tPrefix+`","digest":"`+g.digest+`"}`); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	waitFor(t, func() bool { ps := g.b.opened(); return len(ps) == 1 && ps[0].isWaiting() }) // the step feeds a player that hangs
	frame := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `","stream":"screen-1","offsetMs":1000}`
	began := time.Now()
	answer(t, post(h, "/v1/frame", "controller", frame), 504, CodeTimeout)
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("a frame that waited behind a step was cut after %s, its limit is %s", took, s.FrameTimeout)
	}
	if !g.b.opened()[0].isWaiting() {
		t.Fatal("the step ended before the frame was cut: the frame did not wait behind it")
	}
}

// TestServer_FrameLimitCountsTheReview: the token's review is within the
// frame's limit; a review that spends it is answered timeout at the limit.
func TestServer_FrameLimitCountsTheReview(t *testing.T) {
	g := newRig(t, 10)
	s := g.server()
	s.FrameTimeout = 200 * time.Millisecond
	s.Authenticate = func(ctx context.Context, _ string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	frame := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `","stream":"screen-1","offsetMs":0}`
	answers := make(chan *httptest.ResponseRecorder, 1)
	go func() { answers <- post(s.Handler(), "/v1/frame", "controller", frame) }()
	select {
	case w := <-answers:
		answer(t, w, 504, CodeTimeout)
	case <-time.After(5 * time.Second):
		t.Fatal("a frame whose review did not end was not cut at its limit")
	}
}

// TestServer_FrameRetentionEnded: past the recording's retain-until a frame
// is refused as retention-ended, though its index is complete.
func TestServer_FrameRetentionEnded(t *testing.T) {
	g := newRig(t, 10)
	g.index(t, tEvery)
	s := g.server()
	s.Now = func() time.Time { return tRetain }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	frame := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `","stream":"screen-1","offsetMs":0}`
	answer(t, post(s.Handler(), "/v1/frame", "controller", frame), 410, CodeExpired)
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// TestTokenReview: the token is reviewed for the renderer's audience alone;
// another audience or an unauthenticated token is not let in.
func TestTokenReview(t *testing.T) {
	var asked [][]string
	c := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, o client.Object, _ ...client.CreateOption) error {
		tr := o.(*authenticationv1.TokenReview)
		asked = append(asked, tr.Spec.Audiences)
		user := authenticationv1.UserInfo{Username: tCaller}
		switch tr.Spec.Token {
		case "controller":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{Audience}, User: user}
		case "wrongaud":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"access-review"}, User: user}
		case "other":
			tr.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{Audience}, User: authenticationv1.UserInfo{Username: "system:serviceaccount:acme:reviewer"}}
		case "boom":
			return errors.New("the API server does not answer")
		}
		return nil
	}})
	review := TokenReview(c)
	ctx := context.Background()
	if u, err := review(ctx, "controller"); err != nil || u != tCaller {
		t.Fatalf("%q %v", u, err)
	}
	for _, tok := range []string{"wrongaud", "nope"} {
		if _, err := review(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%s: %v", tok, err)
		}
	}
	if _, err := review(ctx, "boom"); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("boom: %v", err)
	}
	for _, a := range asked {
		if !slices.Equal(a, []string{Audience}) {
			t.Fatalf("reviewed for %v", a)
		}
	}
	g := newRig(t, 10)
	s := g.server()
	s.Authenticate = review
	body := `{"prefix":"` + tPrefix + `","digest":"` + g.digest + `"}`
	answer(t, post(s.Handler(), "/v1/index", "other", body), 403, CodeForbidden)
	answer(t, post(s.Handler(), "/v1/index", "wrongaud", body), 401, CodeUnauthenticated)
	if w := post(s.Handler(), "/v1/index", "controller", body); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// TestScanner: the scanner finds the end of each instruction and the sync's
// timestamp, counts code points, and refuses what is not the protocol.
func TestScanner(t *testing.T) {
	run := func(s string) (ends []int64, err error) {
		var sc scanner
		for _, c := range []byte(s) {
			end, err := sc.step(c)
			if err != nil {
				return ends, err
			}
			if end {
				ts, ok := sc.sync()
				if !ok {
					ts = -1
				}
				ends = append(ends, ts)
				sc.reset()
			}
		}
		return ends, nil
	}
	for in, want := range map[string][]int64{
		ins("sync", "123"):                              {123},
		ins("sync", "1700000000000", "4"):               {1700000000000},
		ins("name", "sync") + ins("sync", "7"):          {-1, 7},
		ins("x", "ż☃𝄞;") + ins("sync", "0"):             {-1, 0},
		ins("sync", "-5"):                               {-1},
		ins("sync", "12x"):                              {-1},
		ins("sync"):                                     {-1},
		ins("blob", "1", "a;b,c.1;") + ins("sync", "9"): {-1, 9},
	} {
		got, err := run(in)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%q: %v %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"x.", ".4", "4.sync,3.123,", "1234567890.x", "4.synca", "1.żb"} {
		if _, err := run(in + ";"); err == nil {
			t.Fatalf("%q was taken", in)
		}
	}

	// A sync is clean when no image or video stream is open and none could
	// not be told apart.
	cleanAt := func(s string) bool {
		var sc scanner
		for _, c := range []byte(s) {
			end, err := sc.step(c)
			if err != nil {
				t.Fatalf("%q: %v", s, err)
			}
			if end {
				sc.reset()
			}
		}
		return sc.clean()
	}
	img := func(id string) string { return ins("img", id, "14", "0", "image/png", "0", "0") }
	many := func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(img(strconv.Itoa(i)))
		}
		for i := range n {
			b.WriteString(ins("end", strconv.Itoa(i)))
		}
		return b.String()
	}
	for in, want := range map[string]bool{
		img("1") + ins("blob", "1", "aGVs") + ins("end", "1"):  true,
		ins("video", "2", "0", "video/webm") + ins("end", "2"): true,
		ins("audio", "3", "1", "audio/L16"):                    true,
		ins("end", "4"):                                        true,
		many(maxOpen):                                          true,
		img("1"):                                               false,
		ins("video", "2", "0", "video/webm"):                   false,
		img("1") + ins("end", "2"):                             false,
		img("-1") + ins("end", "-1"):                           false,
		img("") + ins("end", ""):                               false,
		img("1234567890") + ins("end", "1234567890"):           false,
		img("x") + ins("end", "0"):                             false,
		img("0") + ins("end", "x"):                             false,
		ins("nest", "0", "x"):                                  false,
		many(maxOpen + 1):                                      false,
	} {
		if got := cleanAt(in); got != want {
			t.Errorf("%.60q: clean %v, want %v", in, got, want)
		}
	}
}
