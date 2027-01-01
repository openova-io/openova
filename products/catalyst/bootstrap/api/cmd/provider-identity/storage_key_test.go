package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const (
	storeKey = "STOREKEYOLD0001OLD1"
	cloudKey = "CLOUDKEYSIGN0003SIG3"
)

// store is a pack whose installation makes the key of its object store. With
// refuse the cloud quotes the ids and the secret in its answer to a change.
type store struct {
	bare
	refuse  bool
	changes *int
}

func (s store) ReadStorageKeys(context.Context, providers.StorageKeyInput) (providers.OwnKeys, error) {
	return providers.OwnKeys{User: "shop-obj", Keys: []providers.OwnKey{{ID: storeKey, Active: true}, {ID: "STOREKEYNEW0002NEW2", Active: true}}}, nil
}

func (s store) IdentityAddress(providers.ProviderCreds) (string, error) {
	return "https://identity.example.test", nil
}

func (s store) DisableStorageKey(_ context.Context, in providers.StorageKeyInput) error {
	*s.changes++
	if s.refuse {
		return &providers.OwnKeyError{Kind: providers.OwnKeyRightMissing, Said: fmt.Sprintf("%s with %q may not change %s", cloudKey, in.Creds.Get("secret_key"), in.KeyID)}
	}
	return nil
}

func (s store) EndStorageKey(ctx context.Context, in providers.StorageKeyInput) error {
	return s.DisableStorageKey(ctx, in)
}

func TestStorageKeyVerbs(t *testing.T) {
	const measured = `, measured: {version: 2, pack: store, address: "https://identity.example.test", calls: [identity, machines, storage], day: "2026-12-01", caller: true, offAnswer: 403 Off, deletedAnswer: 403 Gone, lastUseDelaySeconds: 1, lastUseRoundingSeconds: 1}`
	elsewhere := strings.Replace(measured, "https://identity.example.test", "https://identity.other.test", 1)
	in := func(more string) string {
		return `{"credentials":{"access_key":"` + cloudKey + `","secret_key":` + jsonString(inSecret) + `},"identity":"shop-obj","keyId":"` + storeKey + `"` + more + `}`
	}
	for name, tc := range map[string]struct {
		verb, source, measured, stdin string
		refuse                        bool
		code, changes                 int
		says                          string
	}{
		"read":               {"inspect", "installation", "", in(""), false, 0, 0, `"state":"active"`},
		"switch off":         {"disable", "installation", measured, in(`,"shared":false`), false, 0, 1, `"state":"off","changed":true`},
		"no mark":            {"disable", "installation", measured, in(""), false, 11, 0, "no mark"},
		"shared":             {"disable", "installation", measured, in(`,"shared":true`), false, 11, 0, "shared"},
		"not measured":       {"disable", "installation", "", in(`,"shared":false`), false, 11, 0, "not measured"},
		"measured elsewhere": {"disable", "installation", elsewhere, in(`,"shared":false`), false, 11, 0, "another one"},
		"end before off":     {"delete", "installation", measured, in(`,"shared":false`), false, 11, 0, "switched off first"},
		"the cloud refuses":  {"disable", "installation", measured, in(`,"shared":false`), true, 5, 1, "right-missing"},
		"an owner's key":     {"delete", "owner", measured, in(`,"shared":false`), false, 4, 0, "only the owner"},
		"the cloud key":      {"inspect", "cloud-key", measured, in(""), false, 4, 0, "no separate key"},
		"an unknown key":     {"disable", "installation", measured, in(`,"force":true`), false, 1, 0, "does not take"},
		"no key id":          {"disable", "installation", measured, `{"credentials":{"access_key":"another-access"},"shared":false}`, false, 1, 0, "keyId"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, changes := t.TempDir(), 0
			doc := "metadata: {name: store}\nspec: {identity: {mode: supplied, ownKey: {api: caller, keyIdField: access_key" + tc.measured + "}, objectStorageKey: {source: " + tc.source + "}}}\n"
			if err := os.WriteFile(filepath.Join(dir, "profile.yaml"), []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			get := func(name string) (providers.CloudProvider, error) {
				return store{bare{name}, tc.refuse, &changes}, nil
			}
			r := runWith(get, tc.stdin, "storage-key-"+tc.verb, "--provider", "store", "--pack", dir)
			if r.code != tc.code || changes != tc.changes || !strings.Contains(r.stdout+r.stderr, tc.says) {
				t.Fatalf("exit %d with %d changes, stdout %q, stderr %q", r.code, changes, r.stdout, r.stderr)
			}
			if (r.stdout == "") != (r.code != 0) || r.code == 0 && !json.Valid([]byte(r.stdout)) {
				t.Errorf("stdout %q on exit %d", r.stdout, r.code)
			}
			noSecretIn(t, r.stdout+r.stderr)
			for _, id := range []string{storeKey, cloudKey} {
				if strings.Contains(r.stdout+r.stderr, id) {
					t.Errorf("a whole key id is in %q", r.stdout+r.stderr)
				}
			}
			if other := runWith(get, tc.stdin, "storage-key-"+tc.verb, "--provider", "another", "--pack", dir); other.code != 1 {
				t.Errorf("the profile of another pack was taken: exit %d", other.code)
			}
			if none := runWith(get, tc.stdin, "storage-key-"+tc.verb, "--provider", "store"); none.code != 1 {
				t.Errorf("without a profile: exit %d", none.code)
			}
		})
	}
}
