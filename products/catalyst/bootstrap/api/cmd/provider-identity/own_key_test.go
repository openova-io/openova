package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// owner is a pack that works on the keys of the caller. err is what every
// call answers; its text quotes the secret of the input.
type owner struct {
	prober
	err  func(secret string) error
	sent *[]string
}

func (o owner) did(what string, creds providers.ProviderCreds) error {
	*o.sent = append(*o.sent, what)
	if o.err == nil {
		return nil
	}
	return o.err(creds.Get("secret_key"))
}

func (o owner) InspectOwnKeys(_ context.Context, creds providers.ProviderCreds) (providers.OwnKeys, error) {
	at := time.Date(2025, 12, 1, 9, 0, 0, 0, time.FixedZone("x", 3600))
	return providers.OwnKeys{User: "u", Keys: []providers.OwnKey{{ID: "key-1", Active: true, CreatedAt: at, LastUsedAt: at}, {ID: "key-2"}}}, o.did("inspect", creds)
}

func (o owner) IdentityAddress(creds providers.ProviderCreds) (string, error) {
	return "https://identity.example.test", o.did("address", creds)
}

func (o owner) AnswerToCall(_ context.Context, creds providers.ProviderCreds, call string) (bool, string, error) {
	return true, "200", o.did("answer "+call, creds)
}

func (o owner) AnswerToKey(_ context.Context, creds providers.ProviderCreds) (bool, string, error) {
	return false, "403 Off", o.did("answer", creds)
}

func (o owner) MakeOwnKey(_ context.Context, creds providers.ProviderCreds) (providers.IdentityOutput, error) {
	out := providers.IdentityOutput{Identity: "u", KeyID: "key-2", Creds: providers.ProviderCreds{Raw: map[string]string{"access_key": "key-2", "secret_key": outSecret}}}
	if err := o.did("make", creds); err != nil {
		return out, fmt.Errorf("%w; the half-made key %s", err, outSecret)
	}
	return out, nil
}

func (o owner) DisableOwnKey(_ context.Context, creds providers.ProviderCreds, id string) error {
	return o.did("disable "+id, creds)
}

func (o owner) EnableOwnKey(_ context.Context, creds providers.ProviderCreds, id string) error {
	return o.did("enable "+id, creds)
}

func (o owner) DeleteOwnKey(_ context.Context, creds providers.ProviderCreds, id string) error {
	return o.did("delete "+id, creds)
}

var ownKeyVerbs = []string{"own-key-address", "own-key-inspect", "own-key-answer", "own-key-make", "own-key-disable", "own-key-enable", "own-key-delete"}

func ownKeyInput(verb string) string {
	in := `{"credentials":{"access_key":"key-1","secret_key":` + jsonString(inSecret) + `}`
	if !strings.Contains("own-key-address own-key-inspect own-key-answer own-key-route own-key-make", verb) {
		in += `,"keyId":"key-0"`
	}
	return in + "}"
}

func ownerPack(err func(string) error) (func(string) (providers.CloudProvider, error), *[]string) {
	sent := &[]string{}
	return func(name string) (providers.CloudProvider, error) {
		return owner{prober{bare{name}, done}, err, sent}, nil
	}, sent
}

// TestOwnKeyVerbs: each verb calls its own method, once, with the key id of
// the request, and answers what the reader needs.
func TestOwnKeyVerbs(t *testing.T) {
	want := map[string][2]string{
		"own-key-address": {"address", `{"address":"https://identity.example.test"}`},
		"own-key-inspect": {"inspect", `{"user":"u","keys":[{"keyId":"key-1","active":true,"createdAt":"2025-12-01T08:00:00Z","lastUsedAt":"2025-12-01T08:00:00Z"},` +
			`{"keyId":"key-2","active":false,"lastUsedUnread":"the cloud answered no time"}]}`},
		"own-key-answer":  {"answer", `{"accepted":false,"answer":"403 Off"}`},
		"own-key-make":    {"make", `{"identity":"u","keyId":"key-2","credentials":{"access_key":"key-2","secret_key":` + jsonString(outSecret) + `}}`},
		"own-key-disable": {"disable key-0", "{}"},
		"own-key-enable":  {"enable key-0", "{}"},
		"own-key-delete":  {"delete key-0", "{}"},
	}
	for _, verb := range ownKeyVerbs {
		get, sent := ownerPack(nil)
		r := runWith(get, ownKeyInput(verb), verb, "--provider", "owns")
		var got, exp any
		if r.code != 0 || r.stderr != "" || json.Unmarshal([]byte(r.stdout), &got) != nil || json.Unmarshal([]byte(want[verb][1]), &exp) != nil {
			t.Fatalf("%s: exit %d, stdout %q, stderr %q", verb, r.code, r.stdout, r.stderr)
		}
		if fmt.Sprint(got) != fmt.Sprint(exp) || strings.Join(*sent, ",") != want[verb][0] {
			t.Errorf("%s: answered %s after %v", verb, r.stdout, *sent)
		}
		// A pack without the verbs changes nothing; one that mints does not
		// have them for that.
		if r := runWith(packs(done), ownKeyInput(verb), verb, "--provider", "mints"); r.code != 4 || r.stdout != "" {
			t.Errorf("%s on a pack that has no own-key verbs: exit %d, stdout %q", verb, r.code, r.stdout)
		}
	}
	for _, verb := range ownKeyVerbs[4:] {
		get, sent := ownerPack(nil)
		if r := runWith(get, ownKeyInput("own-key-make"), verb, "--provider", "owns"); r.code != 1 || len(*sent) != 0 {
			t.Errorf("%s without a key id: exit %d, sent %v", verb, r.code, *sent)
		}
	}
}

// TestInspectSaysNoUse: noUse stands only where the cloud said it, so a failed
// reading is never taken for an unused key.
func TestInspectSaysNoUse(t *testing.T) {
	for unread, want := range map[string]bool{providers.NoUseReported: true, "throttled": false, "": false} {
		out, err := json.Marshal(inspectAnswer(providers.OwnKeys{Keys: []providers.OwnKey{{ID: "key-1", LastUsedUnread: unread}}}))
		if err != nil || strings.Contains(string(out), `"noUse":true`) != want {
			t.Errorf("%q: %s, %v", unread, out, err)
		}
	}
}

// TestAnswerToCall: each kind of call is asked for by its name, and a kind that is
// not known, or one for another verb, is refused before the pack is asked.
func TestAnswerToCall(t *testing.T) {
	for _, kind := range []string{"identity", "machines", "storage"} {
		get, sent := ownerPack(nil)
		r := runWith(get, ownKeyInput("own-key-answer"), "own-key-answer", "--provider", "owns", "--call", kind)
		if r.code != 0 || strings.TrimSpace(r.stdout) != `{"accepted":true,"answer":"200"}` || strings.Join(*sent, ",") != "answer "+kind {
			t.Errorf("%s: exit %d, %s, sent %v", kind, r.code, r.stdout, *sent)
		}
	}
	for _, args := range [][]string{{"own-key-answer", "--call", "database"}, {"own-key-delete", "--call", "identity"}, {"probe", "--call", "storage"}} {
		get, sent := ownerPack(nil)
		if r := runWith(get, ownKeyInput(args[0]), append(args, "--provider", "owns")...); r.code != 1 || r.stdout != "" || len(*sent) != 0 {
			t.Errorf("%v: exit %d, sent %v", args, r.code, *sent)
		}
	}
}

// unproven is a pack whose own-key calls nobody ran on its cloud.
type unproven struct {
	prober
	owner owner
}

func (u unproven) OwnKeyCandidate() providers.OwnKeyManager { return u.owner }
func (u unproven) OwnKeysPublished(_ context.Context, creds providers.ProviderCreds) (bool, string, error) {
	return true, "200", u.owner.did("route", creds)
}

// TestCandidate: the unproven calls of a pack run only when they are asked for
// by name, and own-key-route runs only on such a pack.
func TestCandidate(t *testing.T) {
	sent := &[]string{}
	get := func(name string) (providers.CloudProvider, error) {
		p := prober{bare{name}, done}
		return unproven{p, owner{p, nil, sent}}, nil
	}
	for _, verb := range ownKeyVerbs {
		if r := runWith(get, ownKeyInput(verb), verb, "--provider", "unproven"); r.code != 4 || r.stdout != "" || len(*sent) != 0 {
			t.Errorf("%s: exit %d, sent %v", verb, r.code, *sent)
		}
		if r := runWith(get, ownKeyInput(verb), verb, "--provider", "unproven", "--candidate"); r.code != 0 || len(*sent) != 1 {
			t.Errorf("%s --candidate: exit %d, %s, sent %v", verb, r.code, r.stderr, *sent)
		}
		*sent = nil
	}
	r := runWith(get, ownKeyInput("own-key-route"), "own-key-route", "--provider", "unproven")
	if r.code != 0 || strings.TrimSpace(r.stdout) != `{"published":true,"answer":"200"}` {
		t.Errorf("own-key-route: exit %d, %s, %s", r.code, r.stdout, r.stderr)
	}
	owns, did := ownerPack(nil)
	for _, args := range [][]string{{"own-key-route"}, {"own-key-route", "--candidate"}, {"own-key-delete", "--candidate"}} {
		if r := runWith(owns, ownKeyInput(args[0]), append(args, "--provider", "owns")...); r.code != 4 || len(*did) != 0 {
			t.Errorf("%v on a pack with own-key verbs: exit %d, sent %v", args, r.code, *did)
		}
	}
}

// TestOwnKeyExitCodes: an answer that says "nothing was changed" is told from
// every other failure by the exit code alone, and no output holds a secret.
func TestOwnKeyExitCodes(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		err  func(string) error
	}{
		"right":     {5, func(s string) error { return &providers.OwnKeyError{Kind: providers.OwnKeyRightMissing, Said: s} }},
		"limit":     {6, func(s string) error { return &providers.OwnKeyError{Kind: providers.OwnKeyLimitReached, Said: s} }},
		"unsuited":  {7, func(s string) error { return &providers.OwnKeyError{Kind: providers.OwnKeyUnsuitable, Said: s} }},
		"refused":   {8, func(s string) error { return &providers.OwnKeyError{Kind: providers.OwnKeyRefused, Said: s} }},
		"gone":      {9, func(s string) error { return &providers.OwnKeyError{Kind: providers.OwnKeyGone, Said: s} }},
		"nothing":   {10, func(s string) error { return &providers.OwnKeyError{Kind: providers.OwnKeyNothingDone, Said: s} }},
		"no kind":   {1, func(s string) error { return &providers.OwnKeyError{Kind: "new", Said: s} }},
		"no answer": {1, func(s string) error { return errors.New("timeout with " + s) }},
	} {
		for _, verb := range ownKeyVerbs {
			get, sent := ownerPack(tc.err)
			r := runWith(get, ownKeyInput(verb), verb, "--provider", "owns")
			if r.code != tc.code || r.stdout != "" || strings.Count(r.stderr, "\n") != 1 || len(*sent) != 1 {
				t.Errorf("%s/%s: exit %d, want %d; stdout %q, stderr %q, sent %v", verb, name, r.code, tc.code, r.stdout, r.stderr, *sent)
			}
			noSecretIn(t, r.stderr)
		}
	}
}
