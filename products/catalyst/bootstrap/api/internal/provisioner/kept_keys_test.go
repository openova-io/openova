package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// keptCase is one deployment with a store and a record that write down, in one
// list, what is asked of them.
type keptCase struct {
	mu                 sync.Mutex
	did                []string
	entry              []byte
	seal, open, remove error // what the store answers
	land               bool  // an entry lands although Seal answers an error
	saveErr            error

	keys   KeptKeys
	status string
	ended  time.Time
	req    Request
}

func (c *keptCase) do(what string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.did = append(c.did, what)
}

func (c *keptCase) Seal(_ context.Context, _ string, sealed []byte) error {
	c.do("seal")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seal == nil || c.land {
		c.entry = slices.Clone(sealed)
	}
	return c.seal
}

func (c *keptCase) Open(context.Context, string) ([]byte, error) {
	c.do("open")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil && c.entry == nil {
		return nil, ErrNoKeptKeys
	}
	return c.entry, c.open
}

func (c *keptCase) Remove(context.Context, string) error {
	c.do("remove")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remove == nil {
		c.entry = nil
	}
	return c.remove
}

func (c *keptCase) owner() KeyOwner {
	return KeyOwner{
		ID:  "0a1b",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		State: func() (string, time.Time, bool) {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.status, c.ended, true
		},
		Save: func() error {
			if c.saveErr != nil {
				return c.saveErr
			}
			if c.keys.Marked() {
				c.do("save marked")
			} else {
				c.do("save")
			}
			return nil
		},
		Fill: func(fill func(*Request)) { fill(&c.req) },
	}
}

func (c *keptCase) wantDone(t *testing.T, want ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Equal(c.did, want) {
		t.Errorf("done %q, want %q", c.did, want)
	}
	c.did = nil
}

func (c *keptCase) held() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entry != nil
}

func newKeptCase(t *testing.T) *keptCase {
	t.Helper()
	c := &keptCase{status: "provisioning"}
	was := keyVault.Load()
	SetKeyVault(c)
	bounds := SetKeptKeysBounds(KeptKeysBounds{Call: time.Second, Start: 200 * time.Millisecond, First: time.Millisecond, Again: 5 * time.Millisecond, Failed: 24 * time.Hour})
	t.Cleanup(func() { keyVault.Store(was); SetKeptKeysBounds(*bounds) })
	return c
}

func keptRequest() Request {
	r := Request{SovereignFQDN: "t90.example.com", ObjectStorageSecretKey: "bucket-key", GHCRPullToken: RedactedMarker}
	r.Credentials = map[string]string{"token": "a", "old": RedactedMarker}
	r.CredentialsByProvider = map[string]map[string]string{"b": {"token": "b"}}
	return r
}

var errSilent = errors.New("silent")

// The mark is on disk before the entry is written, and leaves it after the entry
// is gone: a stop at any point leaves no entry that no record names.
func TestKeptKeys_MarkBeforeAndAfterTheEntry(t *testing.T) {
	c := newKeptCase(t)
	if err := c.keys.Seal(c.owner(), keptRequest(), true); err != nil {
		t.Fatal(err)
	}
	c.wantDone(t, "save marked", "seal")
	if strings.Contains(string(c.entry), RedactedMarker) {
		t.Errorf("the entry holds the marker of a value that was not given: %s", c.entry)
	}
	c.keys.Settle(c.owner()) // it still runs
	c.wantDone(t)
	c.status, c.ended = "ready", time.Now()
	c.keys.Settle(c.owner())
	c.wantDone(t, "remove", "save")
	c.keys.Settle(c.owner())
	c.wantDone(t)
}

func TestKeptKeys_SealFails(t *testing.T) {
	for name, tc := range map[string]struct {
		set    func(*keptCase)
		done   []string
		marked bool
	}{
		"the store was not reached":           {func(c *keptCase) { c.seal = errors.Join(ErrNothingSealed, errSilent) }, []string{"save marked", "seal", "save"}, false},
		"unclear, and then removed":           {func(c *keptCase) { c.seal, c.land = errSilent, true }, []string{"save marked", "seal", "remove", "save"}, false},
		"unclear, and the removal is as well": {func(c *keptCase) { c.seal, c.remove, c.land = errSilent, errSilent, true }, []string{"save marked", "seal", "remove"}, true},
		"the record cannot be saved":          {func(c *keptCase) { c.saveErr = errSilent }, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newKeptCase(t)
			tc.set(c)
			if err := c.keys.Seal(c.owner(), keptRequest(), true); err == nil {
				t.Error("no error")
			}
			c.wantDone(t, tc.done...)
			if c.keys.Marked() != tc.marked || (c.held() && !tc.marked) {
				t.Errorf("marked %v, an entry %v; want the mark %v", c.keys.Marked(), c.held(), tc.marked)
			}
		})
	}
}

// The keys come back into the request read from the record, once.
func TestKeptKeys_Open(t *testing.T) {
	c := newKeptCase(t)
	var err error
	if c.entry, err = json.Marshal(givenKeysOf(keptRequest())); err != nil {
		t.Fatal(err)
	}
	c.keys.SetMark(true)
	c.req = Request{SovereignFQDN: "t90.example.com", ObjectStorageSecretKey: RedactedMarker}
	c.open = errSilent
	if err := c.keys.Open(c.owner()); !errors.Is(err, errSilent) || !c.keys.Marked() {
		t.Errorf("a silent store: %v, marked %v", err, c.keys.Marked())
	}
	c.open = nil
	for range 2 {
		if err := c.keys.Open(c.owner()); err != nil {
			t.Fatal(err)
		}
	}
	c.wantDone(t, "open", "open")
	if c.req.DeploymentID != "0a1b" || c.req.Credential("token") != "a" || c.req.CredentialsByProvider["b"]["token"] != "b" || c.req.ObjectStorageSecretKey != "bucket-key" {
		t.Errorf("the request holds %v, %v, %q", c.req.Credentials, c.req.CredentialsByProvider, c.req.ObjectStorageSecretKey)
	}
}

func TestKeptKeys_OpenWithoutAnEntry(t *testing.T) {
	c := newKeptCase(t)
	c.keys.SetMark(true)
	if err := c.keys.OpenAtStart(c.owner()); !errors.Is(err, ErrNoKeptKeys) || c.keys.Marked() {
		t.Errorf("%v, marked %v", err, c.keys.Marked())
	}
	c.wantDone(t, "open", "save")
}

// At the start the store is asked again until its time ends; the mark stays.
func TestKeptKeys_OpenAtStartEnds(t *testing.T) {
	c := newKeptCase(t)
	c.keys.SetMark(true)
	c.open = errSilent
	if err := c.keys.OpenAtStart(c.owner()); !errors.Is(err, errSilent) || !c.keys.Marked() {
		t.Errorf("%v, marked %v", err, c.keys.Marked())
	}
	if len(c.did) < 3 {
		t.Errorf("asked %d times", len(c.did))
	}
}

func TestKeysDue(t *testing.T) {
	now := time.Now()
	for status, want := range map[string]time.Duration{"ready": 0, "adopted": 0, "released": 0, "wiped": 0, "failed": time.Hour, "partial-failure": time.Hour} {
		if due, over := keysDue(status, now, time.Hour); !over || !due.Equal(now.Add(want)) {
			t.Errorf("%s: %v, %v", status, due, over)
		}
	}
	for _, status := range []string{"pending", "provisioning", "phase1-watching", "wiping", "a status to come"} {
		if _, over := keysDue(status, now, time.Hour); over {
			t.Errorf("%s: the work is not over", status)
		}
	}
}

// The keys of a failed deployment stay for a second try and go when its time
// ends; a removal the store did not confirm is tried again until it is.
func TestKeptKeys_AfterAFailure(t *testing.T) {
	c := newKeptCase(t)
	if err := c.keys.Seal(c.owner(), keptRequest(), true); err != nil {
		t.Fatal(err)
	}
	c.status, c.ended = "failed", time.Now().Add(-23*time.Hour)
	c.keys.Settle(c.owner())
	c.wantDone(t, "save marked", "seal")
	c.mu.Lock()
	c.ended, c.remove = time.Now().Add(-25*time.Hour), errSilent
	c.mu.Unlock()
	c.keys.Settle(c.owner())
	if !c.keys.Marked() || !c.held() {
		t.Error("the mark went before the entry")
	}
	c.mu.Lock()
	c.remove = nil
	c.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); c.keys.Marked() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if c.keys.Marked() || c.held() {
		t.Error("the removal was not tried again")
	}
}

// End takes the entry at once, whatever the status; one that is not confirmed
// goes on by itself although the 24 hours of a failure are not over.
func TestKeptKeys_End(t *testing.T) {
	c := newKeptCase(t)
	if err := c.keys.Seal(c.owner(), keptRequest(), true); err != nil {
		t.Fatal(err)
	}
	c.status, c.ended, c.remove = "failed", time.Now(), errSilent
	if err := c.keys.End(c.owner()); !errors.Is(err, errKeysStay) || !c.keys.Marked() {
		t.Errorf("%v, marked %v", err, c.keys.Marked())
	}
	c.mu.Lock()
	c.remove = nil
	c.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); c.keys.Marked() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if c.held() || c.keys.Marked() {
		t.Error("the removal was not tried again")
	}
	if err := c.keys.End(c.owner()); err != nil {
		t.Error(err)
	}
}

// EndIf asks before it removes: work that moved on keeps its entry and its mark.
func TestKeptKeys_EndIfTheDeploymentMoved(t *testing.T) {
	c := newKeptCase(t)
	if err := c.keys.Seal(c.owner(), keptRequest(), true); err != nil {
		t.Fatal(err)
	}
	if err := c.keys.EndIf(c.owner(), func() bool { return false }); !errors.Is(err, ErrKeysInUse) || !c.held() || !c.keys.Marked() {
		t.Errorf("%v, held %v, marked %v", err, c.held(), c.keys.Marked())
	}
	if err := c.keys.EndIf(c.owner(), func() bool { return true }); err != nil || c.held() || c.keys.Marked() {
		t.Errorf("%v, held %v, marked %v", err, c.held(), c.keys.Marked())
	}
}
