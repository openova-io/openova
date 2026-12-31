package storagekey

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const (
	oldKey = "STOREKEYOLD0001OLD1"
	newKey = "STOREKEYNEW0002NEW2"
	signer = "CLOUDKEYSIGN0003SIG3"
)

var now = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// reader is a pack that reads the key alone, cloud one that has all verbs. calls
// are the calls that change a key.
type reader struct {
	providers.CloudProvider
	keys  []providers.OwnKey
	fail  error
	calls []string
}

func (c *reader) ReadStorageKeys(context.Context, providers.StorageKeyInput) (providers.OwnKeys, error) {
	return providers.OwnKeys{User: "shop-obj", Keys: slices.Clone(c.keys)}, nil
}

// lab and labAddress are the pack and the identity address of the cloud here.
const lab, labAddress = "lab", "https://identity.example.test"

type cloud struct {
	reader
	name, address string
}

func (c *cloud) Name() string { return c.name }

func (c *cloud) IdentityAddress(providers.ProviderCreds) (string, error) {
	if c.address == "" {
		return labAddress, errors.New("the credentials of " + signer + " hold no identity address")
	}
	return c.address, nil
}

func (c *cloud) DisableStorageKey(_ context.Context, in providers.StorageKeyInput) error {
	c.calls = append(c.calls, "disable "+in.KeyID)
	for i := range c.keys {
		if c.fail == nil && c.keys[i].ID == in.KeyID {
			c.keys[i].Active = false
		}
	}
	return c.fail
}

func (c *cloud) EndStorageKey(_ context.Context, in providers.StorageKeyInput) error {
	c.calls = append(c.calls, "end "+in.KeyID)
	if c.fail == nil {
		c.keys = slices.DeleteFunc(c.keys, func(k providers.OwnKey) bool { return k.ID == in.KeyID })
	}
	return c.fail
}

// world is a cloud, the pack's profile and a request; off says whether the old
// key is switched off, eight days ago, which is long enough to end it.
type world struct {
	cloud *cloud
	ident cloudprofile.Identity
	req   Request
}

func newWorld(off bool) *world {
	alone := false
	w := &world{
		cloud: &cloud{name: lab, address: labAddress, reader: reader{keys: []providers.OwnKey{
			{ID: oldKey, Active: !off, LastUsedAt: now.Add(-10 * 24 * time.Hour)}, {ID: newKey, Active: true, LastUsedAt: now}}}},
		ident: cloudprofile.Identity{
			ObjectStorageKey: cloudprofile.ObjectStorageKey{Source: providers.StorageKeyOfInstallation},
			OwnKey: cloudprofile.OwnKey{KeyIDField: "id", Measured: &cloudprofile.KeyMeasured{Version: 2, Pack: lab, Address: labAddress,
				Calls: []string{"identity", "machines", "storage"}, Day: "2026-12-01", Caller: true,
				OffAnswer: "403 Off", DeletedAnswer: "403 Gone", LastUseDelaySeconds: 1, LastUseRoundingSeconds: 1}},
		},
		req: Request{Shared: &alone, StorageKeyInput: providers.StorageKeyInput{Identity: "shop-obj", KeyID: oldKey,
			Creds: providers.ProviderCreds{Raw: map[string]string{"id": signer}}}},
	}
	if off {
		w.req.DisabledAt = now.Add(-8 * 24 * time.Hour)
	}
	return w
}

func (w *world) keys() Keys {
	return Keys{Pack: w.cloud, Identity: w.ident, Now: func() time.Time { return now }}
}

// TestLifeOfAKey: off, a repeat, the wait, the end, a repeat. A repeat succeeds
// and sends nothing.
func TestLifeOfAKey(t *testing.T) {
	w := newWorld(false)
	k, ctx := w.keys(), context.Background()
	got, err := k.Disable(ctx, w.req)
	if err != nil || got.State != Off || !got.Changed || got.At == nil || got.KeyIDEnd != "...OLD1" || got.Identity != "shop-obj" {
		t.Fatalf("switch off: %+v, %v", got, err)
	}
	if again, err := k.Disable(ctx, w.req); err != nil || again.State != Off || again.Changed || again.At != nil {
		t.Fatalf("switch off again: %+v, %v", again, err)
	}
	w.req.DisabledAt = *got.At
	for _, tc := range []struct {
		after time.Duration
		ends  bool
	}{{0, false}, {Wait - time.Second, false}, {Wait, true}, {Wait + time.Hour, false}} {
		k.Now = func() time.Time { return now.Add(tc.after) }
		got, err := k.End(ctx, w.req)
		if tc.after < Wait {
			if r := (*Refused)(nil); !errors.As(err, &r) {
				t.Fatalf("ended after %s: %+v, %v", tc.after, got, err)
			}
			continue
		}
		if err != nil || got.State != Gone || got.Changed != tc.ends {
			t.Fatalf("end after %s: %+v, %v", tc.after, got, err)
		}
	}
	if want := []string{"disable " + oldKey, "end " + oldKey}; !slices.Equal(w.cloud.calls, want) {
		t.Fatalf("the cloud was sent %v, want %v", w.cloud.calls, want)
	}
}

// TestNothingChangesWithoutEveryCondition: each condition taken away alone, for
// both verbs: a refusal, and no call that changes a key.
func TestNothingChangesWithoutEveryCondition(t *testing.T) {
	yes := true
	both := map[string]func(*world){
		"no mark":              func(w *world) { w.req.Shared = nil },
		"marked as shared":     func(w *world) { w.req.Shared = &yes },
		"no measurement":       func(w *world) { w.ident.OwnKey.Measured = nil },
		"the older form":       func(w *world) { w.ident.OwnKey.Measured.Version = 0 },
		"an unknown form":      func(w *world) { w.ident.OwnKey.Measured.Version = 3 },
		"no pack":              func(w *world) { w.ident.OwnKey.Measured.Pack, w.cloud.name = "", "" },
		"another pack":         func(w *world) { w.cloud.name = "other" },
		"no address":           func(w *world) { w.ident.OwnKey.Measured.Address = "" },
		"another address":      func(w *world) { w.cloud.address = "https://identity.other.test" },
		"an unknown address":   func(w *world) { w.cloud.address = "" },
		"no call to identity":  func(w *world) { w.ident.OwnKey.Measured.Calls = []string{"machines", "storage"} },
		"no call to machines":  func(w *world) { w.ident.OwnKey.Measured.Calls = []string{"identity", "storage"} },
		"no call to storage":   func(w *world) { w.ident.OwnKey.Measured.Calls = []string{"identity", "machines"} },
		"no day":               func(w *world) { w.ident.OwnKey.Measured.Day = "" },
		"a day to come":        func(w *world) { w.ident.OwnKey.Measured.Day = "2026-12-21" },
		"no caller":            func(w *world) { w.ident.OwnKey.Measured.Caller = false },
		"no answer when off":   func(w *world) { w.ident.OwnKey.Measured.OffAnswer = "" },
		"a status alone":       func(w *world) { w.ident.OwnKey.Measured.DeletedAnswer = "403" },
		"no delay":             func(w *world) { w.ident.OwnKey.Measured.LastUseDelaySeconds = 0 },
		"no rounding":          func(w *world) { w.ident.OwnKey.Measured.LastUseRoundingSeconds = 0 },
		"no other key":         func(w *world) { w.cloud.keys = w.cloud.keys[:1] },
		"the other key is off": func(w *world) { w.cloud.keys[1].Active = false },
		"the cloud key's user": func(w *world) { w.cloud.keys[1].ID = signer },
		"no key named":         func(w *world) { w.req.KeyID = "" },
	}
	end := map[string]func(*world){
		"still switched on":        func(w *world) { w.cloud.keys[0].Active = true },
		"no time of switching off": func(w *world) { w.req.DisabledAt = time.Time{} },
		"off for six days":         func(w *world) { w.req.DisabledAt = now.Add(-6 * 24 * time.Hour) },
		"off in the future":        func(w *world) { w.req.DisabledAt = now.Add(time.Hour) },
		"used since":               func(w *world) { w.cloud.keys[0].LastUsedAt = now.Add(-time.Hour) },
		"last use not read":        func(w *world) { w.cloud.keys[0].LastUsedAt = time.Time{} },
	}
	try := func(verb, name string, take func(*world)) {
		w := newWorld(verb == "end")
		take(w)
		call := w.keys().Disable
		if verb == "end" {
			call = w.keys().End
		}
		got, err := call(context.Background(), w.req)
		if r := (*Refused)(nil); !errors.As(err, &r) || len(w.cloud.calls) != 0 {
			t.Errorf("%s, %s: %+v, %v; the cloud was sent %v", verb, name, got, err, w.cloud.calls)
		} else if strings.Contains(r.Why, signer) {
			t.Errorf("%s, %s: a whole key id is told: %v", verb, name, err)
		} else if w.req.DisabledAt.IsZero() && verb == "end" && !strings.Contains(r.Why, "nothing records") {
			t.Errorf("%s, %s: refused for another reason: %v", verb, name, err)
		}
	}
	for name, take := range both {
		try("disable", name, take)
		try("end", name, take)
	}
	for name, take := range end {
		try("end", name, take)
	}
	// With every condition both go through, so none of the above is refused for
	// another reason.
	for _, off := range []bool{false, true} {
		w := newWorld(off)
		call := w.keys().Disable
		if off {
			call = w.keys().End
		}
		if got, err := call(context.Background(), w.req); err != nil || !got.Changed {
			t.Errorf("off %v: %+v, %v", off, got, err)
		}
	}
}

// TestPackWithoutTheVerb: a pack without a separate key, or whose owner gave it,
// says so for each verb, even when its adapter had the calls.
func TestPackWithoutTheVerb(t *testing.T) {
	for source, says := range map[string]string{
		providers.StorageKeyOfOwner: "only the owner", providers.StorageKeyIsCloudKey: "no separate key",
		providers.StorageKeyNone: "no key of the cloud", "": "does not say",
	} {
		w := newWorld(true)
		w.ident.ObjectStorageKey.Source = source
		k, ctx := w.keys(), context.Background()
		_, errRead := k.Read(ctx, w.req)
		_, errOff := k.Disable(ctx, w.req)
		_, errEnd := k.End(ctx, w.req)
		if source == providers.StorageKeyOfOwner {
			if errRead != nil {
				t.Errorf("an owner's key cannot be read: %v", errRead)
			}
			errRead = errOff
		}
		for _, err := range []error{errRead, errOff, errEnd} {
			if n := (*NoVerb)(nil); !errors.As(err, &n) || !strings.Contains(err.Error(), says) {
				t.Errorf("source %q: %v", source, err)
			}
		}
		if len(w.cloud.calls) != 0 {
			t.Errorf("source %q: the cloud was sent %v", source, w.cloud.calls)
		}
	}
	w := newWorld(true)
	k := w.keys()
	k.Pack = &w.cloud.reader
	if _, err := k.End(context.Background(), w.req); err == nil {
		t.Error("an adapter that only reads ended a key")
	}
}

// TestCloudRefuses: the cloud's own words are passed on without a whole key id,
// and a key that another run ended first is done.
func TestCloudRefuses(t *testing.T) {
	for _, fail := range []error{
		&providers.OwnKeyError{Kind: providers.OwnKeyRightMissing, Said: signer + " may not change " + oldKey},
		errors.New("no answer about " + oldKey),
	} {
		for _, off := range []bool{false, true} {
			w := newWorld(off)
			w.cloud.fail = fail
			call := w.keys().Disable
			if off {
				call = w.keys().End
			}
			_, err := call(context.Background(), w.req)
			if err == nil || strings.Contains(err.Error(), oldKey) || strings.Contains(err.Error(), signer) || !strings.Contains(err.Error(), "...OLD1") {
				t.Errorf("%v", err)
			}
			var said, want *providers.OwnKeyError
			if errors.As(fail, &want) && (!errors.As(err, &said) || said.Kind != want.Kind) {
				t.Errorf("the kind of the answer is lost: %v", err)
			}
		}
	}
	w := newWorld(true)
	w.cloud.fail = &providers.OwnKeyError{Kind: providers.OwnKeyGone}
	if got, err := w.keys().End(context.Background(), w.req); err != nil || got.State != Gone || got.Changed {
		t.Errorf("ended by another run: %+v, %v", got, err)
	}
	if end("SHORT-ID") != "..." {
		t.Error("a short id is told")
	}
}
