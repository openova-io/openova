package shipper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const uid = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"

// ingest is the controller's internal port: it answers each request with the
// next status of answers (the last one repeats) and records what arrived.
type ingest struct {
	mu      sync.Mutex
	answers []int
	calls   []call
}

type call struct{ method, path, sum, prev, body string }

func (in *ingest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	in.mu.Lock()
	in.calls = append(in.calls, call{r.Method, r.URL.Path, r.Header.Get("X-Chunk-SHA256"), r.Header.Get("X-Chunk-Prev"), string(b)})
	status := in.answers[0]
	if len(in.answers) > 1 {
		in.answers = in.answers[1:]
	}
	in.mu.Unlock()
	w.WriteHeader(status)
}

func (in *ingest) seen() []call {
	in.mu.Lock()
	defer in.mu.Unlock()
	return slices.Clone(in.calls)
}

func client(t *testing.T, answers ...int) (*Client, *ingest) {
	t.Helper()
	in := &ingest{answers: answers}
	h := httptest.NewServer(in)
	t.Cleanup(h.Close)
	return &Client{Base: h.URL, UID: uid, HTTP: h.Client(), Pause: 10 * time.Millisecond}, in
}

func TestReadyRetriesUntilTaken(t *testing.T) {
	c, in := client(t, 503, 503, 204)
	if err := c.Ready(context.Background(), "01:02:ab", ""); err != nil {
		t.Fatal(err)
	}
	want := call{"POST", "/internal/v1/sessions/" + uid + "/ready", "", "", `{"credentialID":"01:02:ab"}`}
	if got := in.seen(); len(got) != 3 || got[2] != want {
		t.Fatalf("got %+v, want 3 attempts, the last %+v", got, want)
	}
}

// TestAccessorIsSent: kind database sends the accessor of the pod's token with
// ready and with closed, so the controller can revoke it at the close (ACC-132).
func TestAccessorIsSent(t *testing.T) {
	c, in := client(t, 204, 204)
	if err := c.Ready(context.Background(), "v-user", "Xy7.ab-3"); err != nil {
		t.Fatal(err)
	}
	if err := c.Closed(context.Background(), "user", "Xy7.ab-3", nil); err != nil {
		t.Fatal(err)
	}
	base := "/internal/v1/sessions/" + uid
	want := []call{{"POST", base + "/ready", "", "", `{"credentialID":"v-user","tokenAccessor":"Xy7.ab-3"}`},
		{"POST", base + "/closed", "", "", `{"reason":"user","tokenAccessor":"Xy7.ab-3"}`}}
	if got := in.seen(); !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestRefusalIsNotRetried(t *testing.T) {
	c, in := client(t, 403)
	var refused *Refused
	if err := c.Closed(context.Background(), "user", "", nil); !errors.As(err, &refused) || refused.Status != 403 {
		t.Fatalf("got %v, want the refusal 403", err)
	}
	if n := len(in.seen()); n != 1 {
		t.Fatalf("a refusal was tried %d times", n)
	}
}

func TestChunkGivesUp(t *testing.T) {
	c, in := client(t, 503)
	start := time.Now()
	if err := c.Chunk(context.Background(), "screen-1", 1, seed(uid, "screen-1"), []byte("x"), 200*time.Millisecond); err == nil {
		t.Fatal("a chunk the controller never took was delivered")
	}
	if took, n := time.Since(start), len(in.seen()); took < 200*time.Millisecond || n < 2 {
		t.Fatalf("gave up after %s and %d attempts", took, n)
	}
}

func recorder(c *Client, dir string, used float64) *Recorder {
	return &Recorder{Client: c, Dir: dir, ChunkBytes: 10, ChunkTime: 150 * time.Millisecond, Terminal: true,
		GiveUp: 300 * time.Millisecond, Settle: 50 * time.Millisecond, Used: func() (float64, error) { return used, nil }}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// chunks are the chunks of one stream, in the order they arrived; each must
// carry the SHA-256 of its body and the chain value before it.
func chunks(t *testing.T, calls []call, stream string) []string {
	t.Helper()
	prefix, out := "/internal/v1/sessions/"+uid+"/streams/"+stream+"/chunks/", []string{}
	chain := seed(uid, stream)
	for _, c := range calls {
		if seq, ok := strings.CutPrefix(c.path, prefix); ok {
			if sum := sha256.Sum256([]byte(c.body)); c.method != "PUT" || c.sum != hex.EncodeToString(sum[:]) {
				t.Fatalf("chunk %s of %s: %s with digest %s", seq, stream, c.method, c.sum)
			}
			if want := strconv.Itoa(len(out) + 1); seq != want {
				t.Fatalf("chunk %s of %s has the number %s", want, stream, seq)
			}
			if c.prev != hex.EncodeToString(chain[:]) {
				t.Fatalf("chunk %s of %s comes after %s, want %x", seq, stream, c.prev, chain)
			}
			chain = next(chain, sha256.Sum256([]byte(c.body)))
			out = append(out, c.body)
		}
	}
	return out
}

func TestRecorderSealsBySizeByTimeAndAtTheEnd(t *testing.T) {
	c, in := client(t, 204)
	dir := t.TempDir()
	failures := make(chan Failure, 8)
	conn, err := recorder(c, dir, 0.1).Follow(context.Background(), 1, func(f Failure) { failures <- f })
	if err != nil {
		t.Fatal(err)
	}
	appendTo(t, filepath.Join(dir, "screen-1"), "0123456789abcdefghijKLMNO")
	deadline := time.Now().Add(3 * time.Second)
	for len(chunks(t, in.seen(), "screen-1")) < 3 && time.Now().Before(deadline) {
		<-time.After(20 * time.Millisecond)
	}
	if got := chunks(t, in.seen(), "screen-1"); !slices.Equal(got, []string{"0123456789", "abcdefghij", "KLMNO"}) {
		t.Fatalf("before the end the screen stream shipped %q, want two full chunks and the rest after the chunk time", got)
	}
	appendTo(t, filepath.Join(dir, "typescript-1"), "ls\n")
	conn.Stop()
	calls := in.seen()
	if got := chunks(t, calls, "typescript-1"); !slices.Equal(got, []string{"ls\n"}) {
		t.Fatalf("at the end the typescript stream shipped %q", got)
	}
	if got := chunks(t, calls, "typescript-timing-1"); len(got) != 0 {
		t.Fatalf("a file guacd never wrote shipped %q", got)
	}
	if len(failures) != 0 {
		t.Fatalf("the recording failed: %+v", <-failures)
	}
}

// TestChainIsTheControllers: the values are those of the controller's own test
// (core/controllers/access/internal/recording/chain_test.go).
func TestChainIsTheControllers(t *testing.T) {
	s := seed(uid, "typescript-0")
	c1 := next(s, sha256.Sum256([]byte("hello ")))
	c2 := next(c1, sha256.Sum256([]byte("world")))
	for i, got := range [][32]byte{s, c1, c2} {
		want := []string{"0e8a0b908b39d5328d0695a948508badd86994e9882f3301d9435b7dd5921717",
			"da4a0b5fbede34b74a4510ce62f0a4ea6a13fef01b0daca6bafa98a9854305c6",
			"a5df03b4ccc0cfdc7eac2a8cfe44c8ec886e73039144f5ddcc5664f9295a3840"}[i]
		if hex.EncodeToString(got[:]) != want {
			t.Errorf("chain value %d is %x, want %s", i, got, want)
		}
	}
}

// TestRecorded: what the recorder states at the end is what the controller
// took, and nothing while a stream ships or after a part was given up.
func TestRecorded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []int
		whole   bool
	}{{"every chunk taken", []int{204}, true}, {"an answer lost on the way", []int{503, 204}, true},
		{"the last chunk refused", []int{204, 409}, false}, {"the last chunk never answered", []int{204, 503}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := client(t, tc.answers...)
			dir := t.TempDir()
			r := recorder(c, dir, 0.1)
			if got := r.Recorded(); got == nil || len(got) != 0 {
				t.Fatalf("before the first connection: %+v, want an empty statement", got)
			}
			conn, err := r.Follow(context.Background(), 1, func(Failure) {})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Recorded(); got != nil {
				t.Fatalf("while the streams ship: %+v, want nothing said", got)
			}
			appendTo(t, filepath.Join(dir, "screen-1"), "0123456789abc")
			conn.Stop()
			chain := next(seed(uid, "screen-1"), sha256.Sum256([]byte("0123456789")))
			chain = next(chain, sha256.Sum256([]byte("abc")))
			want := []Stream{{Name: "screen-1", Chunks: 2, Bytes: 13, Chain: hex.EncodeToString(chain[:])}}
			if got := r.Recorded(); tc.whole != (got != nil) || (tc.whole && !slices.Equal(got, want)) {
				t.Fatalf("stated %+v, want %+v only if whole (%t)", got, want, tc.whole)
			}
		})
	}
}

// TestRecordedOfAFileThatStillGrows: a file that never comes to rest is read as
// far as it is there, and nothing is stated about its end. The changes are
// reported to the streams directly, so a slow disk is never taken for rest.
func TestRecordedOfAFileThatStillGrows(t *testing.T) {
	c, in := client(t, 204)
	dir := t.TempDir()
	r := recorder(c, dir, 0.1)
	r.Settle = 300 * time.Millisecond
	conn, err := r.Follow(context.Background(), 1, func(Failure) {})
	if err != nil {
		t.Fatal(err)
	}
	appendTo(t, filepath.Join(dir, "screen-1"), "0123456789abc")
	stop := make(chan struct{})
	var changes sync.WaitGroup
	for _, s := range conn.streams {
		changes.Add(1)
		go func() {
			defer changes.Done()
			for {
				select {
				case s.wake <- struct{}{}:
				case <-stop:
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	conn.Stop()
	close(stop)
	changes.Wait()
	if got, want := chunks(t, in.seen(), "screen-1"), []string{"0123456789", "abc"}; !slices.Equal(got, want) {
		t.Fatalf("shipped %q, want %q", got, want)
	}
	if got := r.Recorded(); got != nil {
		t.Fatalf("stated %+v, want nothing said about an end that was not seen", got)
	}
}

func TestRecorderFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer int
		used   float64
		want   string
	}{{"undeliverable", 503, 0.1, RecordingFailed}, {"refused", 409, 0.1, RecordingFailed}, {"volume", 204, 0.95, RecordingVolumeFull}} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := client(t, tc.answer)
			dir := t.TempDir()
			failed := make(chan Failure, 4)
			conn, err := recorder(c, dir, tc.used).Follow(context.Background(), 1, func(f Failure) { failed <- f })
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Stop()
			appendTo(t, filepath.Join(dir, "screen-1"), "0123456789")
			select {
			case f := <-failed:
				if f.Reason != tc.want {
					t.Fatalf("failed with %q (%v), want %q", f.Reason, f.Err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("no failure, want %q", tc.want)
			}
		})
	}
}
