package aws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// userFake is the identity service with the keys of two users. missing is the
// error code for the last use of a key that nobody holds.
type userFake struct {
	keys    map[string]map[string]string // user, key id, state
	missing string
	changes []string
}

func (f *userFake) serve(t *testing.T) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || !strings.Contains(r.Header.Get("Authorization"), "Credential=fixture-access/") {
			t.Errorf("a call that the cloud key does not sign: %v, %v", r.PostForm, err)
		}
		user, id := r.PostForm.Get("UserName"), r.PostForm.Get("AccessKeyId")
		refuse := func(code string) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(fault(code)))
		}
		switch action := r.PostForm.Get("Action"); action {
		case "ListAccessKeys":
			_, _ = w.Write([]byte(`<ListAccessKeysResponse><ListAccessKeysResult><AccessKeyMetadata>`))
			for id, state := range f.keys[user] {
				_, _ = fmt.Fprintf(w, `<member><AccessKeyId>%s</AccessKeyId><Status>%s</Status></member>`, id, state)
			}
			_, _ = w.Write([]byte(`</AccessKeyMetadata></ListAccessKeysResult></ListAccessKeysResponse>`))
		case "GetAccessKeyLastUsed":
			for owner, keys := range f.keys {
				if keys[id] != "" {
					_, _ = fmt.Fprintf(w, `<GetAccessKeyLastUsedResponse><GetAccessKeyLastUsedResult><UserName>%s</UserName><AccessKeyLastUsed><LastUsedDate>2025-11-30T10:01:00Z</LastUsedDate></AccessKeyLastUsed></GetAccessKeyLastUsedResult></GetAccessKeyLastUsedResponse>`, owner)
					return
				}
			}
			refuse(f.missing)
		case "UpdateAccessKey", "DeleteAccessKey":
			if f.keys[user][id] == "" {
				refuse("NoSuchEntity")
				return
			}
			f.changes = append(f.changes, strings.TrimSpace(action+" "+user+" "+id+" "+r.PostForm.Get("Status")))
			if f.keys[user][id] = r.PostForm.Get("Status"); action == "DeleteAccessKey" {
				delete(f.keys[user], id)
			}
		default:
			t.Errorf("an unexpected call %s", action)
		}
	}))
	t.Cleanup(srv.Close)
	p := New()
	p.client, p.iam = srv.Client(), func() string { return srv.URL }
	return p
}

func newUserFake() *userFake {
	return &userFake{missing: "NoSuchEntity", keys: map[string]map[string]string{
		"shop-obj": {"OLD": keyActive, "NEW": keyActive}, "person": {"fixture-access": keyActive, "OTHER": keyActive}}}
}

func storageIn(user, id string) providers.StorageKeyInput {
	return providers.StorageKeyInput{Creds: fixtureCreds(), Identity: user, KeyID: id}
}

func TestStorageKey(t *testing.T) {
	f, ctx := newUserFake(), context.Background()
	p := f.serve(t)
	state := func() string {
		got, err := p.ReadStorageKeys(ctx, storageIn("shop-obj", "OLD"))
		if err != nil || got.User != "shop-obj" {
			t.Fatalf("%+v, %v", got, err)
		}
		for _, k := range got.Keys {
			if k.ID == "OLD" {
				return fmt.Sprint(k.Active, k.LastUsedAt.IsZero())
			}
		}
		return "gone"
	}
	for _, step := range []struct {
		call func(context.Context, providers.StorageKeyInput) error
		want string
	}{{nil, "true false"}, {p.DisableStorageKey, "false false"}, {p.EndStorageKey, "gone"}} {
		if step.call != nil {
			if err := step.call(ctx, storageIn("shop-obj", "OLD")); err != nil {
				t.Fatal(err)
			}
		}
		if got := state(); got != step.want {
			t.Fatalf("the key is %q, want %q", got, step.want)
		}
	}
	if want := []string{"UpdateAccessKey shop-obj OLD Inactive", "DeleteAccessKey shop-obj OLD"}; !slices.Equal(f.changes, want) {
		t.Fatalf("sent %v, want %v", f.changes, want)
	}
}

// TestStorageKeyOfAnotherUser: no call of the three works on a user that is not
// one of an object store, and a key that another user holds is not "gone".
func TestStorageKeyOfAnotherUser(t *testing.T) {
	f, ctx := newUserFake(), context.Background()
	p := f.serve(t)
	read := func(ctx context.Context, in providers.StorageKeyInput) error {
		_, err := p.ReadStorageKeys(ctx, in)
		return err
	}
	unsuitable := func(err error) bool {
		var said *providers.OwnKeyError
		return errors.As(err, &said) && said.Kind == providers.OwnKeyUnsuitable
	}
	for _, user := range []string{"", "person", "-obj"} {
		for name, call := range map[string]func(context.Context, providers.StorageKeyInput) error{
			"read": read, "switch off": p.DisableStorageKey, "end": p.EndStorageKey} {
			if err := call(ctx, storageIn(user, "OTHER")); !unsuitable(err) {
				t.Errorf("%s of the user %q: %v", name, user, err)
			}
		}
	}
	if err := read(ctx, storageIn("shop-obj", "OTHER")); !unsuitable(err) {
		t.Errorf("a key of another user: %v", err)
	}
	if err := p.EndStorageKey(ctx, storageIn("shop-obj", "fixture-access")); err == nil {
		t.Error("the key that signs the call was ended")
	}
	if len(f.changes) != 0 {
		t.Errorf("sent %v", f.changes)
	}
}

// TestStorageKeyGone: "not allowed" says that a key is gone only when the same
// question was answered for another key of the user.
func TestStorageKeyGone(t *testing.T) {
	for name, tc := range map[string]struct {
		missing string
		keys    map[string]string
		gone    bool
	}{
		"no such key":                  {"NoSuchEntity", nil, true},
		"not allowed, the right shown": {"AccessDenied", map[string]string{"NEW": keyActive}, true},
		"not allowed, nothing shown":   {"AccessDenied", nil, false},
		"a rate limit":                 {"Throttling", map[string]string{"NEW": keyActive}, false},
	} {
		f := newUserFake()
		f.missing, f.keys["shop-obj"] = tc.missing, tc.keys
		if _, err := f.serve(t).ReadStorageKeys(context.Background(), storageIn("shop-obj", "OLD")); (err == nil) != tc.gone {
			t.Errorf("%s: %v", name, err)
		}
	}
}
