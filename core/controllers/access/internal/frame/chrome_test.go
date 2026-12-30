package frame

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/access/internal/recording/recordingtest"
)

// TestChrome_KeyframeEqualsFullReplay draws frames of a synthetic recording
// of real drawing instructions in headless Chromium, from the nearest state
// of its index, each within the 5 s a frame has, and compares each PNG byte
// for byte with the PNG of a fresh player fed the whole recording to the
// last sync at or before the same offset with every image ended.
//
// It runs where the renderer's image is built: ACCESS_FRAME_CHROME names the
// browser, ACCESS_FRAME_CHROME_MB the recording's size (32 by default, with
// a state every 4 MB; a smaller size keeps the same number of states).
func TestChrome_KeyframeEqualsFullReplay(t *testing.T) {
	path := os.Getenv("ACCESS_FRAME_CHROME")
	if path == "" {
		t.Skip("ACCESS_FRAME_CHROME names no browser")
	}
	mb := 32
	if v := os.Getenv("ACCESS_FRAME_CHROME_MB"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 64 {
			t.Fatalf("ACCESS_FRAME_CHROME_MB=%q", v)
		}
		mb = n
	}
	every := int64(Every) * int64(mb) / 32
	logf := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	c, _, stop, err := StartChrome(ctx, path, logf)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	s := screen(int64(mb) << 20)
	st := &recordingtest.Store{}
	putStream(t, st, "screen-1", s.text, []int{1 << 20})
	g := &rig{st: st, s: s, digest: seal(t, st)}
	began := time.Now()
	j, err := newIndexJob(ctx, st, c, tPrefix, g.digest, every, tNow)
	if err != nil {
		t.Fatal(err)
	}
	for done := false; !done; {
		if done, err = j.step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	idx := g.readIndex(t)
	is := idx.Streams[0]
	var stateBytes int64
	for _, x := range is.States {
		stateBytes += x.Size
	}
	t.Logf("indexed %d bytes in %s: %d states, %d bytes of states (%.1f %%), %d ms of recording",
		len(s.text), time.Since(began).Round(time.Millisecond), len(is.States), stateBytes, 100*float64(stateBytes)/float64(len(s.text)), is.DurationMs)
	if len(is.States) < 4 {
		t.Fatalf("%d states", len(is.States))
	}

	limit := (&Server{}).frameTimeout() // the 5 s a frame has
	draw := func(ms int64) ([]byte, time.Duration, error) {
		fctx, fcancel := context.WithTimeout(ctx, limit)
		defer fcancel()
		began := time.Now()
		got, err := Frame(fctx, st, c, tPrefix, g.digest, "screen-1", ms, tNow)
		return got, time.Since(began), err
	}
	// At 0 ms an image is open: nothing is drawn yet, and that is answered
	// at once, not when the display has waited out the frame's limit.
	if _, took, err := draw(0); took > limit || errorOf(err).Code != CodeOutOfRange {
		t.Fatalf("0 ms: answered in %s: %v", took, err)
	}
	// 40 ms is the first sync with every image ended; held is the first sync
	// after the first state with an image open, drawn as the sync before it.
	held := is.States[0].Ms
	for i := range s.ms {
		if s.ms[i] > held && !s.clean[i] {
			held = s.ms[i]
			break
		}
	}
	offsets := []int64{40, is.States[0].Ms - 1, is.States[0].Ms, held, is.States[len(is.States)/2].Ms + 333, is.DurationMs}
	var first []byte
	for _, ms := range offsets {
		got, took, err := draw(ms)
		if err != nil || took > limit {
			t.Fatalf("%d ms: drawn in %s, over the %s a frame has: %v", ms, took, limit, err)
		}
		want := s.expect(ms)
		began = time.Now()
		full := replayFull(ctx, t, c, want)
		t.Logf("%d ms: the frame from the nearest state in %s, the full replay of %d bytes in %s", ms, took.Round(time.Millisecond), len(want), time.Since(began).Round(time.Millisecond))
		if !bytes.Equal(got, full) {
			t.Fatalf("%d ms: the frame from the state (%d bytes) is not the full replay's (%d bytes)", ms, len(got), len(full))
		}
		img, err := png.Decode(bytes.NewReader(got))
		if err != nil || img.Bounds() != image.Rect(0, 0, 1024, 768) {
			t.Fatalf("%d ms: not the screen's PNG: %v", ms, err)
		}
		if first == nil {
			first = got
		} else if bytes.Equal(first, got) {
			t.Fatalf("%d ms: the same picture as at the start", ms)
		}
	}
}

func replayFull(ctx context.Context, t *testing.T, b Browser, text []byte) []byte {
	t.Helper()
	p, err := b.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Feed(ctx, text); err != nil {
		t.Fatal(err)
	}
	out, err := p.PNG(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// screen is a recording of at least n bytes of what guacd writes for a
// desktop: rectangles filled with opaque colours and 128x128 images of
// noise, in blobs, one sync every 40 ms. Each image spans a sync, as guacd's
// large images do: its first blob comes before the sync, its other blobs and
// its end after it, so a state cut at that sync would lose the image, and the
// player's display draws nothing at that sync until the image ends.
func screen(n int64) synth {
	r := &seq{s: 205}
	var s synth
	var b strings.Builder
	b.WriteString(ins("size", "0", "1024", "768"))
	itoa := func(n int) string { return strconv.Itoa(n) }
	rest := "" // the open image's other blobs and its end, after the sync
	for i := 0; int64(b.Len()) < n; i++ {
		b.WriteString(rest)
		rest = ""
		for range 3 {
			b.WriteString(ins("rect", "0", r.pick(0, 1000), r.pick(0, 740), r.pick(1, 200), r.pick(1, 200)))
			b.WriteString(ins("cfill", "14", "0", r.pick(0, 256), r.pick(0, 256), r.pick(0, 256), "255"))
		}
		if i%4 == 0 {
			stream := itoa(1 + i%8)
			b.WriteString(ins("img", stream, "14", "0", "image/png", r.pick(0, 896), r.pick(0, 640)))
			data := base64.StdEncoding.EncodeToString(noise(r))
			var after strings.Builder
			for k := 0; len(data) > 0; k++ {
				w := &after
				if k == 0 {
					w = &b
				}
				c := min(8<<10, len(data))
				w.WriteString(ins("blob", stream, data[:c]))
				data = data[c:]
			}
			after.WriteString(ins("end", stream))
			rest = after.String()
		}
		b.WriteString(ins("sync", strconv.FormatInt(1700000000000+40*int64(i), 10), "1"))
		s.ends, s.ms, s.clean = append(s.ends, int64(b.Len())), append(s.ms, 40*int64(i)), append(s.clean, rest == "")
	}
	s.text = []byte(b.String())
	return s
}

// seq is a fixed sequence (splitmix64): every run writes the same
// recording, and nothing secret is drawn from it.
type seq struct{ s uint64 }

func (q *seq) next() uint64 {
	q.s += 0x9e3779b97f4a7c15
	z := q.s
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// pick is a number in [lo, lo+n), in decimal.
func (q *seq) pick(lo, n uint64) string { return strconv.FormatUint(lo+q.next()%n, 10) }

// fill writes the next bytes of the sequence into p.
func (q *seq) fill(p []byte) {
	var w [8]byte
	for i := range p {
		if i%8 == 0 {
			binary.LittleEndian.PutUint64(w[:], q.next())
		}
		p[i] = w[i%8]
	}
}

func noise(r *seq) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	r.fill(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		panic(err)
	}
	return out.Bytes()
}
