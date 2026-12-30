package writerlease

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// worker is an in-memory copy of the witness Worker's lease contract
// (products/continuum/cloudflare-worker/src/handlers): CAS on the generation
// in If-Match, 412 with the current state, a released shell is takeable.
type worker struct {
	mu    sync.Mutex
	now   func() time.Time
	slots map[string]Lease
	// seen records method, escaped path and the headers the contract needs.
	seen []string
	// puts records the holder and op of every well-formed PUT, granted or not.
	puts []string
	// down makes every request fail with 503.
	down bool
}

func newWorker(now func() time.Time) *worker {
	return &worker{now: now, slots: map[string]Lease{}}
}

func (w *worker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, r.Method+" "+r.URL.EscapedPath()+" auth="+r.Header.Get("Authorization")+
		" if-match="+r.Header.Get("If-Match")+" x-holder="+r.Header.Get("X-Holder"))
	if w.down {
		rw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("Authorization") != "Bearer s3" {
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	slot := strings.TrimPrefix(r.URL.Path, "/lease/")
	cur, found := w.slots[slot]
	now := w.now()
	reply := func(code int, l *Lease) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		if l != nil {
			_ = json.NewEncoder(rw).Encode(l)
		}
	}
	gen, _ := strconv.ParseInt(strings.Trim(r.Header.Get("If-Match"), `"`), 10, 64)
	var curGen int64
	if found {
		curGen = cur.Generation
	}
	state := func() *Lease {
		if !found {
			return nil
		}
		c := cur
		return &c
	}
	switch r.Method {
	case http.MethodGet:
		if !found {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		reply(http.StatusOK, &cur)
	case http.MethodPut:
		var body struct {
			Holder     string `json:"holder"`
			TTLSeconds int64  `json:"ttlSeconds"`
			Op         string `json:"op"`
		}
		b, _ := io.ReadAll(r.Body)
		if json.Unmarshal(b, &body) != nil || body.Holder == "" || body.TTLSeconds <= 0 {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.puts = append(w.puts, body.Holder+" "+body.Op)
		if gen != curGen {
			reply(http.StatusPreconditionFailed, state())
			return
		}
		held := found && cur.HeldAt(now)
		same := found && cur.Holder == body.Holder
		if held && !same {
			reply(http.StatusPreconditionFailed, state())
			return
		}
		if body.Op == "renew" && (!held || !same) {
			reply(http.StatusPreconditionFailed, state())
			return
		}
		next := Lease{Holder: body.Holder, AcquiredAt: now.UTC().Format(time.RFC3339Nano),
			ExpiresAt:  now.Add(time.Duration(body.TTLSeconds) * time.Second).UTC().Format(time.RFC3339Nano),
			Generation: curGen + 1}
		if held && same {
			next.AcquiredAt = cur.AcquiredAt
		}
		w.slots[slot] = next
		reply(http.StatusOK, &next)
	case http.MethodDelete:
		if !found {
			rw.WriteHeader(http.StatusNoContent)
			return
		}
		if gen != curGen || r.Header.Get("X-Holder") != cur.Holder {
			reply(http.StatusPreconditionFailed, state())
			return
		}
		w.slots[slot] = Lease{Generation: curGen + 1}
		rw.WriteHeader(http.StatusNoContent)
	default:
		rw.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)} }

func testClient(srv *httptest.Server) Client {
	return Client{BaseURL: srv.URL + "/", Auth: func() (string, error) { return "s3", nil }, HTTP: srv.Client()}
}

const slot = "t1.omani.works/writer"

func TestClientWireFormat(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	c := testClient(srv)
	ctx := context.Background()

	if _, found, err := c.Get(ctx, slot); err != nil || found {
		t.Fatalf("empty slot: found=%v err=%v, want not found", found, err)
	}
	l, err := c.Acquire(ctx, slot, "fsn", 60*time.Second, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if l.Holder != "fsn" || l.Generation != 1 || l.ExpiresAt != "2026-12-01T10:01:00Z" {
		t.Fatalf("acquire returned %+v, want holder fsn generation 1 expiring 10:01:00", l)
	}
	if _, err := c.Renew(ctx, slot, "fsn", 60*time.Second, 1); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if err := c.Release(ctx, slot, "fsn", 2); err != nil {
		t.Fatalf("release: %v", err)
	}
	want := []string{
		"GET /lease/t1.omani.works%2Fwriter auth=Bearer s3 if-match= x-holder=",
		"PUT /lease/t1.omani.works%2Fwriter auth=Bearer s3 if-match=0 x-holder=",
		"PUT /lease/t1.omani.works%2Fwriter auth=Bearer s3 if-match=1 x-holder=",
		"DELETE /lease/t1.omani.works%2Fwriter auth=Bearer s3 if-match=2 x-holder=fsn",
	}
	if strings.Join(w.seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(w.seen, "\n"), strings.Join(want, "\n"))
	}
	got, found, err := c.Get(ctx, slot)
	if err != nil || !found || got.Holder != "" || got.Generation != 3 {
		t.Fatalf("released slot reads %+v found=%v err=%v, want empty holder at generation 3", got, found, err)
	}
}

func TestClientLostCarriesTheHolder(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	c := testClient(srv)
	ctx := context.Background()

	if _, err := c.Acquire(ctx, slot, "fsn", time.Minute, 0); err != nil {
		t.Fatal(err)
	}
	_, err := c.Acquire(ctx, slot, "hel", time.Minute, 1)
	var le *LostError
	if !errors.Is(err, ErrLost) || !errors.As(err, &le) || !le.Found || le.Current.Holder != "fsn" || le.Current.Generation != 1 {
		t.Fatalf("acquire of a held slot: err=%v lost=%+v, want ErrLost naming holder fsn at generation 1", err, le)
	}
	// A stale generation loses even for the holder.
	if _, err := c.Renew(ctx, slot, "fsn", time.Minute, 0); !errors.Is(err, ErrLost) {
		t.Fatalf("renew with a stale generation: err=%v, want ErrLost", err)
	}
	// Past the expiry another region takes the slot by CAS on the generation.
	clk.Add(61 * time.Second)
	l, err := c.Acquire(ctx, slot, "hel", time.Minute, 1)
	if err != nil || l.Holder != "hel" || l.Generation != 2 {
		t.Fatalf("acquire after expiry: %+v err=%v, want hel at generation 2", l, err)
	}
	if err := c.Release(ctx, slot, "fsn", 2); !errors.Is(err, ErrLost) {
		t.Fatalf("release by a non-holder: err=%v, want ErrLost", err)
	}
}

func TestClientErrors(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	c := testClient(srv)
	c.Auth = func() (string, error) { return "wrong", nil }
	if _, _, err := c.Get(context.Background(), slot); err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("401: err=%v, want a non-CAS error", err)
	}
	c.Auth = func() (string, error) { return "", errors.New("no file") }
	if _, err := c.Acquire(context.Background(), slot, "fsn", time.Minute, 0); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("credential failure: err=%v", err)
	}
	if _, _, err := (Client{}).Get(context.Background(), slot); err == nil {
		t.Fatal("no Worker URL: want an error")
	}
}

func TestLeaseHeldAt(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		l    Lease
		want bool
	}{
		{Lease{Holder: "fsn", ExpiresAt: "2026-12-01T10:00:01Z"}, true},
		{Lease{Holder: "fsn", ExpiresAt: "2026-12-01T10:00:00Z"}, false},
		{Lease{Holder: "", ExpiresAt: "2026-12-01T11:00:00Z"}, false},
		{Lease{Holder: "fsn", ExpiresAt: "garbage"}, true},
	}
	for _, c := range cases {
		if got := c.l.HeldAt(now); got != c.want {
			t.Errorf("%+v HeldAt = %v, want %v", c.l, got, c.want)
		}
	}
}
