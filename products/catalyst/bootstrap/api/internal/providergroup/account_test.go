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
		known    bool // a state names a resource: the account can be told
	}{
		{"no state", nil, 0, false, false},
		{"a file no apply wrote", map[string]string{"terraform.tfstate": `{"a":1}`}, 0, false, false},
		{"a state", map[string]string{"terraform.tfstate": made}, 1, true, true},
		{"a state a destroy emptied", map[string]string{"terraform.tfstate": emptied, "terraform.tfstate.backup": made}, 1, true, true},
		{"an emptied state alone, as a destroy in an empty folder writes it", map[string]string{"terraform.tfstate": emptied}, 0, true, false},
		{"a state that cannot be read", map[string]string{"terraform.tfstate": "{"}, 0, true, true},
		{"only the backup", map[string]string{"terraform.tfstate.backup": made}, 1, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := workFolder(t, c.files)
			got, recorded := madeResources(dir)
			if len(got) != c.ids || recorded != c.recorded || (c.ids == 1 && (got[0].Type != "m" || got[0].Attribute("id") != "1")) {
				t.Errorf("got %v, recorded %v; want %d, %v", got, recorded, c.ids, c.recorded)
			}
			if Unrecorded([]Call{{Dir: dir}}) == c.known {
				t.Errorf("Unrecorded = %v", c.known)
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
	in := func(region string) Call {
		c := call(a, "")
		c.Request.Regions, c.Creds["region"] = []provisioner.RegionSpec{{CloudRegion: "ra-1"}}, region
		return c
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
		{"a cloud without an adapter", nil, nil, []Call{call("s734-none", "")}, "provider", "no adapter"},
		{"the region of the record", nil, nil, []Call{in("ra")}, "", ""},
		{"another region, also of one never recorded", nil, nil, []Call{in("rb")}, "credentials.region", "is not one that the installation's record names"},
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

// A wipe of an installation whose account nothing tells runs once and keeps the
// record; asked again it is refused with the one step that closes the record.
func TestCheckWipe(t *testing.T) {
	const cloud = "s666-check"
	fake := &asked{}
	providers.RegisterProvider(cloud, fake)
	call := func(files map[string]string) Call {
		return Call{Group: provisioner.ProviderGroup{Provider: cloud}, Dir: workFolder(t, files), Creds: map[string]string{"key": "GIVEN-VALUE"}}
	}
	state := func(body string) map[string]string { return map[string]string{stateFile: body} }
	spent := map[string]string{stateFile: emptied, stateBackup: made}
	other := &providers.FieldError{Field: "key", Message: "another account"}
	const byHand = "DELETE /api/v1/deployments/dep-1"
	for _, tc := range []struct {
		name             string
		installed, asked bool
		err              error
		calls            []Call
		says             []string // empty: the wipe may start
	}{
		{"the first wipe of an unknown account", true, false, nil, []Call{call(nil)}, nil},
		{"the second one", true, true, nil, []Call{call(nil)}, []string{"cannot tell which account", "a wipe was asked before", "Nothing was removed", "record stays", byHand}},
		{"the second one, after the first wrote an empty state", true, true, nil, []Call{call(state(emptied))}, []string{"cannot tell which account", byHand}},
		{"an empty state and an access that does not fit", true, false, other, []Call{call(state(emptied))}, []string{"another account", "cannot tell which account", byHand}},
		{"never made, asked again", false, true, nil, []Call{call(nil)}, nil},
		{"a known account, asked again", true, true, nil, []Call{call(spent)}, nil},
		{"a known account, another access", true, true, other, []Call{call(state(made))}, []string{"another account", "ask for the wipe again"}},
		{"a state whose account nothing tells", true, false, errors.Join(other, providers.ErrAccountNotRecorded), []Call{call(state(made))}, []string{"another account", "Nothing was removed", byHand, ConfirmFQDNHeader}},
		{"one cloud unknown, the state of the other still names a resource", true, true, nil, []Call{call(nil), call(state(made))}, nil},
		{"one cloud unknown, the other destroyed", true, true, nil, []Call{call(nil), call(spent)}, []string{"cannot tell which account", byHand}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.err = tc.err
			fe := CheckWipe(context.Background(), "dep-1", tc.installed, tc.asked, tc.calls)
			if (fe != nil) != (len(tc.says) > 0) {
				t.Fatalf("got %v; want a refusal: %v", fe, len(tc.says) > 0)
			}
			for _, want := range tc.says {
				if !strings.Contains(fe.Message, want) {
					t.Errorf("the refusal does not say %q: %s", want, fe.Message)
				}
			}
			if fe != nil && strings.Contains(fe.Message, "-VALUE") {
				t.Errorf("the refusal carries a value: %s", fe.Message)
			}
		})
	}
}

// The record of an installation is closed without a wipe only when no group of
// it can be wiped any more.
func TestCheckClose(t *testing.T) {
	const cloud, second = "s739-check", "s739-second"
	fake, beside := &asked{}, &asked{}
	providers.RegisterProvider(cloud, fake)
	providers.RegisterProvider(second, beside)
	call := func(provider string, files map[string]string) Call {
		return Call{Group: provisioner.ProviderGroup{Provider: provider}, Dir: workFolder(t, files)}
	}
	standing, spent := map[string]string{stateFile: made}, map[string]string{stateFile: emptied, stateBackup: made}
	untold := errors.Join(&providers.FieldError{Field: "key", Message: "another account"}, providers.ErrAccountNotRecorded)
	for _, tc := range []struct {
		name   string
		err    error
		calls  []Call
		closes bool
	}{
		{"nothing was kept", nil, []Call{call(cloud, nil)}, true},
		{"a state whose account nothing tells", untold, []Call{call(cloud, standing)}, true},
		{"a destroyed one whose account nothing tells", untold, []Call{call(cloud, spent)}, true},
		{"the access fits", nil, []Call{call(cloud, standing)}, false},
		{"another account, and the own one is recorded", &providers.FieldError{Field: "key", Message: "another account"}, []Call{call(cloud, standing)}, false},
		{"the cloud does not answer", errors.New("it answered with status 503"), []Call{call(cloud, standing)}, false},
		{"a destroyed one alone", nil, []Call{call(cloud, spent)}, false},
		{"nothing was kept of one cloud, the other still stands", nil, []Call{call(second, nil), call(cloud, standing)}, false},
		{"nothing was kept of one cloud, the other is destroyed", nil, []Call{call(second, nil), call(cloud, spent)}, true},
		{"no group at all", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.err = tc.err
			if fe := CheckClose(context.Background(), tc.calls); (fe == nil) != tc.closes {
				t.Errorf("got %v, want it closed: %v", fe, tc.closes)
			}
		})
	}
}

func TestAnotherRegion(t *testing.T) {
	two := provisioner.Request{Regions: []provisioner.RegionSpec{{CloudRegion: "me-1-a"}, {CloudRegion: "ra", Code: "rz"}}}
	for given, refused := range map[string]bool{"": false, "me-1": false, "me-1-a": false, "ra": false, "rz": false, " ra ": false, "me": false, "rb": true, "me-1-b": true} {
		if fe := anotherRegion(nil, map[string]string{"region": given}, two, ""); (fe != nil) != refused {
			t.Errorf("%q: %v, want it refused: %v", given, fe, refused)
		}
	}
	if fe := anotherRegion(nil, map[string]string{"region": "rb"}, provisioner.Request{}, ""); fe != nil {
		t.Errorf("a record without a region: %v", fe)
	}
}

func TestRefusedNamesTheCloud(t *testing.T) {
	err := &providers.FieldError{Field: "installation", Message: "no document"}
	fe := Refused([]Call{{Group: provisioner.ProviderGroup{Provider: "s666-a"}, Err: err}}, false)
	if fe == nil || fe.Field != "installation" || fe.Message != `the access to the cloud "s666-a" cannot be used: no document. Nothing was removed` {
		t.Errorf("got %v", fe)
	}
}
