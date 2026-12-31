package main

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/ownerkey"
)

// TestTheCloudOfTheKey: the variables document names the cloud, its profile the
// fields that every key has; a profile of another cloud names none.
func TestTheCloudOfTheKey(t *testing.T) {
	profile := &cloudprofile.Profile{Metadata: cloudprofile.Metadata{Name: "site-1"}}
	profile.Spec.Extends = "pack-a"
	profile.Spec.Credentials.Fields = []cloudprofile.CredentialField{{Key: "id", Required: true}, {Key: "note"}, {Key: "key", Required: true}}
	for name, tc := range map[string]struct {
		vars       map[string]string
		profileErr error
		want       ownerkey.Cloud
	}{
		"supplied":      {map[string]string{"PROVIDER": "pack-a", "CLOUD_CREDENTIAL_MODE": "supplied"}, nil, ownerkey.Cloud{Provider: "pack-a", Fields: []string{"id", "key"}}},
		"minted":        {map[string]string{"PROVIDER": "pack-a", "CLOUD_CREDENTIAL_MODE": "minted"}, nil, ownerkey.Cloud{Provider: "pack-a", Fields: []string{"id", "key"}, Minted: true}},
		"another cloud": {map[string]string{"PROVIDER": "pack-b"}, nil, ownerkey.Cloud{Provider: "pack-b"}},
		"no profile":    {map[string]string{"PROVIDER": "pack-a"}, errors.New("x"), ownerkey.Cloud{Provider: "pack-a"}},
	} {
		got, err := cloudOfKey(context.Background(), func(key string) (string, bool, error) { v, ok := tc.vars[key]; return v, ok, nil },
			func(context.Context) (*cloudprofile.Profile, error) { return profile, tc.profileErr })
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, tc.want)
		}
	}
	if _, err := cloudOfKey(context.Background(), func(string) (string, bool, error) { return "", false, errors.New("x") }, nil); err == nil {
		t.Error("a document that cannot be read is no error")
	}
}

// TestWhereTheOwnerMakesAKey: the variables document wins over the profile, a
// profile of another cloud says nothing, and no source is an error.
func TestWhereTheOwnerMakesAKey(t *testing.T) {
	profile := &cloudprofile.Profile{Metadata: cloudprofile.Metadata{Name: "site-1"}}
	profile.Spec.Extends = "pack-a"
	profile.Spec.Identity.Console = &cloudprofile.IdentityConsole{AccessKeysURL: "https://pack.example.test/", Steps: []string{"one"}}
	for name, tc := range map[string]struct {
		provider   string
		vars       map[string]string
		varErr     error
		profileErr error
		want       ownerkey.Pages
	}{
		"the profile":  {"pack-a", nil, nil, nil, ownerkey.Pages{AccessKeys: "https://pack.example.test/", Steps: []string{"one"}}},
		"empty values": {"pack-a", map[string]string{"CLOUD_ACCESS_KEYS_URL": ""}, nil, nil, ownerkey.Pages{AccessKeys: "https://pack.example.test/", Steps: []string{"one"}}},
		"the document": {"pack-a", map[string]string{"CLOUD_ACCESS_KEYS_URL": "https://site.example.test/", "CLOUD_CONSOLE_SIGN_IN_URL": "https://sso.example.test/"}, nil, nil,
			ownerkey.Pages{AccessKeys: "https://site.example.test/", SignIn: "https://sso.example.test/", Steps: []string{"one"}}},
		"another cloud":  {"pack-b", nil, nil, nil, ownerkey.Pages{}},
		"nobody answers": {"pack-a", nil, errors.New("x"), errors.New("x"), ownerkey.Pages{}},
	} {
		got := cloudKeyPages(context.Background(), slog.New(slog.DiscardHandler), tc.provider,
			func(key string) (string, bool, error) { v, ok := tc.vars[key]; return v, ok, tc.varErr },
			func(context.Context) (*cloudprofile.Profile, error) { return profile, tc.profileErr })
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}
