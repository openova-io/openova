package givenserver

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// The state of an owner's server names no account: the pack makes random values alone.
const ownersState = `{"lineage":"l","resources":[{"mode":"managed","type":"random_password","instances":[{"attributes":{"id":"none"}}]}]}`

// A wipe of an installation on an owner's server is not refused for the account
// a server does not have; one that names the server of another owner is.
func TestWipeOfAnOwnersServer_IsRefusedOnlyForAnotherServer(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte(ownersState), 0o600))
	recorded := owner(t)
	req := provisioner.Request{Provider: Name, Credentials: recorded}
	for _, c := range []struct {
		name, field, other string
	}{
		{name: "the recorded server"},
		{"another address", fieldAddress, "203.0.113.99:22"},
		{"another host key", fieldHostKey, "SHA256:" + strings.Repeat("b", 43)},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := map[string]string{fieldKey: recorded[fieldKey]}
			if c.field != "" {
				body[c.field] = c.other
			}
			call := providergroup.Call{Group: provisioner.ProviderGroup{Provider: Name}, Request: req, Dir: dir}
			call.Creds, call.Err = providergroup.CallCredentials(&Provider{}, Name, body, req, dir)
			fe := providergroup.Refused([]providergroup.Call{call}, false)
			if fe == nil {
				fe = providergroup.CheckWipe(context.Background(), "dep-1", true, false, []providergroup.Call{call})
			}
			if c.field == "" {
				if fe != nil {
					t.Fatalf("the owner cannot take the cluster off his server: %v", fe)
				}
				return
			}
			if fe == nil || !strings.HasSuffix(fe.Field, c.field) || !strings.Contains(fe.Message, "Nothing was removed") || strings.Contains(fe.Message, c.other) {
				t.Errorf("got %v; want a refusal on %s without its value", fe, c.field)
			}
		})
	}
}

func TestMatchAccount(t *testing.T) {
	given := owner(t)
	with := func(field, value string) map[string]string {
		out := maps.Clone(given)
		out[field] = value
		return out
	}
	for _, c := range []struct {
		name  string
		creds map[string]string
		made  map[string]string
		field string
	}{
		{"nothing was kept", given, nil, ""},
		{"the same server", given, given, ""},
		{"the same server, another key of the owner", with(fieldKey, "another"), given, ""},
		{"another address", with(fieldAddress, "203.0.113.99:22"), given, fieldAddress},
		{"another host key", with(fieldHostKey, "SHA256:other"), given, fieldHostKey},
		{"no address", with(fieldAddress, " "), nil, fieldAddress},
		{"no host key", with(fieldHostKey, ""), nil, fieldHostKey},
	} {
		err := (&Provider{}).MatchAccount(context.Background(), providers.ProviderCreds{Raw: c.creds}, providers.Made{Access: c.made})
		var fe *providers.FieldError
		if c.field == "" && err != nil || c.field != "" && (!errors.As(err, &fe) || fe.Field != c.field) {
			t.Errorf("%s: %v, want a refusal on %q", c.name, err, c.field)
		}
		if err != nil && strings.Contains(err.Error(), "203.0.113") {
			t.Errorf("%s: the refusal carries a value: %v", c.name, err)
		}
	}
}
