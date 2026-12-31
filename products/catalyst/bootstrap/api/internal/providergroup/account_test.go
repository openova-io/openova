package providergroup

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// asked is a fake adapter that answers MatchAccount with err and keeps what it was asked.
type asked struct {
	providers.CloudProvider
	err  error
	made []providers.Made
}

func (a *asked) MatchAccount(_ context.Context, _ providers.ProviderCreds, made providers.Made) error {
	a.made = append(a.made, made)
	return a.err
}

func (a *asked) TfVars(spec providers.ProvisionSpec, _ *cloudprofile.Profile) (map[string]any, error) {
	return map[string]any{"the_key": spec.Creds.Get("key")}, nil
}

type mute struct{ providers.CloudProvider }

const (
	made    = `{"lineage":"l","resources":[{"mode":"data","type":"d","instances":[{"attributes":{"id":"0"}}]},{"mode":"managed","type":"m","instances":[{"attributes":{"id":"1"}}]}]}`
	emptied = `{"lineage":"l","resources":[]}`
)

func workFolder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMadeResources(t *testing.T) {
	for _, c := range []struct {
		name     string
		files    map[string]string
		ids      int
		recorded bool
	}{
		{"no state", nil, 0, false},
		{"a file no apply wrote", map[string]string{"terraform.tfstate": `{"a":1}`}, 0, false},
		{"a state", map[string]string{"terraform.tfstate": made}, 1, true},
		{"a state a destroy emptied", map[string]string{"terraform.tfstate": emptied, "terraform.tfstate.backup": made}, 1, true},
		{"an emptied state alone", map[string]string{"terraform.tfstate": emptied}, 0, true},
		{"a state that cannot be read", map[string]string{"terraform.tfstate": "{"}, 0, true},
		{"only the backup", map[string]string{"terraform.tfstate.backup": made}, 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := workFolder(t, c.files)
			got, recorded := madeResources(dir)
			if len(got) != c.ids || recorded != c.recorded || (c.ids == 1 && (got[0].Type != "m" || got[0].Attribute("id") != "1")) {
				t.Errorf("got %v, recorded %v; want %d, %v", got, recorded, c.ids, c.recorded)
			}
			if Unrecorded([]Call{{Dir: dir}}) == c.recorded {
				t.Errorf("Unrecorded = %v", !c.recorded)
			}
		})
	}
}

func TestCheckAccounts(t *testing.T) {
	const a, b, c = "s666-a", "s666-b", "s666-mute"
	first, second := &asked{}, &asked{}
	providers.RegisterProvider(a, first)
	providers.RegisterProvider(b, second)
	providers.RegisterProvider(c, mute{})
	call := func(provider, state string) Call {
		files := map[string]string{"tofu.auto.tfvars.json": `{"the_key":"KEPT-VALUE"}`}
		if state != "" {
			files["terraform.tfstate"] = state
		}
		return Call{Group: provisioner.ProviderGroup{Provider: provider}, Dir: workFolder(t, files), Creds: map[string]string{"key": "GIVEN-VALUE"}}
	}
	other := &providers.FieldError{Field: "key", Message: "another account"}
	for _, tc := range []struct {
		name        string
		firstErr    error
		secondErr   error
		calls       []Call
		field, says string
	}{
		{"both fit", nil, nil, []Call{call(a, made), call(b, made)}, "", ""},
		{"the first cloud", other, nil, []Call{call(a, made), call(b, made)}, "credentials.key", `"s666-a" is not that of the account`},
		{"the second cloud", nil, other, []Call{call(a, made), call(b, made)}, "credentialsByProvider.s666-b.key", `"s666-b" is not that of the account`},
		{"a cloud that says nothing", errors.New("it answered with status 503"), nil, []Call{call(a, made)}, "provider", "status 503"},
		{"no answer, the address stays out", &url.Error{Op: "Get", URL: "https://cloud.test/PROJECT-VALUE", Err: errors.New("refused")}, nil, []Call{call(a, made)}, "provider", "did not answer"},
		{"nothing was ever made", other, nil, []Call{call(a, "")}, "", ""},
		{"an adapter that cannot tell", nil, nil, []Call{call(c, made)}, "provider", "cannot read the account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first.err, second.err = tc.firstErr, tc.secondErr
			fe := CheckAccounts(context.Background(), tc.calls)
			if tc.field == "" {
				if fe != nil {
					t.Fatalf("refused: %v", fe)
				}
				return
			}
			if fe == nil || fe.Field != tc.field || !strings.Contains(fe.Message, tc.says) || !strings.Contains(fe.Message, "Nothing was removed") {
				t.Fatalf("got %v; want a refusal on %s that says %q", fe, tc.field, tc.says)
			}
			if strings.Contains(fe.Message, "-VALUE") {
				t.Errorf("the refusal carries a value: %s", fe.Message)
			}
		})
	}
	if len(first.made) == 0 || first.made[0].Access["key"] != "KEPT-VALUE" || len(first.made[0].Resources) != 1 {
		t.Errorf("the adapter was asked with %+v; want the kept access and the one managed resource", first.made)
	}
}

func TestRefusedNamesTheCloud(t *testing.T) {
	err := &providers.FieldError{Field: "installation", Message: "no document"}
	fe := Refused([]Call{{Group: provisioner.ProviderGroup{Provider: "s666-a"}, Err: err}}, false)
	if fe == nil || fe.Field != "installation" || fe.Message != `the access to the cloud "s666-a" cannot be used: no document. Nothing was removed` {
		t.Errorf("got %v", fe)
	}
}
