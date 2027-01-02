package cloudkeyuse

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/cloudkey"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

func TestMain(m *testing.M) {
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	os.Exit(m.Run())
}

func aws(id string) map[string]string {
	return map[string]string{"aws_access_key": id, "aws_secret_key": "secret-of-" + id}
}

func huawei(id string) map[string]string {
	return map[string]string{"access_key": id, "secret_key": "secret-of-" + id, "project_id": "project"}
}

// pair is a request of two clouds, the first cloud's key in Credentials.
func pair(first, second string) provisioner.Request {
	return provisioner.Request{SovereignFQDN: "a.example.org", Provider: "huawei",
		Regions:     []provisioner.RegionSpec{{Provider: "huawei", CloudRegion: "r1"}, {Provider: "aws", CloudRegion: "r2"}},
		Credentials: huawei(first), CredentialsByProvider: map[string]map[string]string{"aws": aws(second)}}
}

func noOperator(string) (map[string]map[string]string, error) { return nil, nil }

func mark(v bool) *bool { return &v }

func holder(status string, shared *bool, provider string, creds map[string]string) Holder {
	return Holder{ID: "held-id", FQDN: "held.example.org", Owner: "owner@example.org", Status: status, Shared: shared,
		Keys: map[string]string{provider: cloudkey.Fingerprint(provider, creds)}}
}

// The parent names the fields of a key from the pack's profile, the Sovereign
// by their names. For a complete credential of every pack both give one value.
func TestBothSidesNameTheKeyOfEveryPackAlike(t *testing.T) {
	profiles, err := cloudprofile.Load(provisioner.ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range profiles {
		creds := map[string]string{}
		for _, f := range p.Spec.Credentials.Fields {
			creds[f.Key] = "value-of-" + f.Key
		}
		own := p.Spec.Identity.OwnKey
		if own.KeySecretField == "" {
			if got := fingerprint(name, creds); got != "" {
				t.Errorf("%s has no key of its own, fingerprint %q", name, got)
			}
			continue
		}
		if got, want := fingerprint(name, creds), cloudkey.Fingerprint(name, creds); got == "" || got != want {
			t.Errorf("%s: the parent computes %q, the Sovereign %q", name, got, want)
		}
	}
}

func TestAtCreate(t *testing.T) {
	refuse := errors.New("not readable")
	for _, row := range []struct {
		name     string
		mark     *bool
		holders  []Holder
		operator Operator
		refused  bool
		want     *bool
	}{
		{"alone, nobody has it", mark(false), nil, noOperator, false, mark(false)},
		{"no mark stays no mark", nil, nil, noOperator, false, nil},
		{"shared stays shared", mark(true), nil, noOperator, false, mark(true)},
		{"another key does not count", mark(false), []Holder{holder("ready", mark(false), "aws", aws("other"))}, noOperator, false, mark(false)},
		{"the parent's own key", mark(false), nil, func(p string) (map[string]map[string]string, error) {
			return map[string]map[string]map[string]string{"aws": {"": aws("second")}}[p], nil
		}, false, mark(true)},
		{"the parent's own key cannot be read", mark(false), nil, func(string) (map[string]map[string]string, error) { return nil, refuse }, false, mark(true)},
		{"another Sovereign shares it", mark(false), []Holder{holder("ready", mark(true), "aws", aws("second"))}, noOperator, false, mark(true)},
		{"another Sovereign without a mark has it", mark(false), []Holder{holder("ready", nil, "huawei", huawei("first"))}, noOperator, false, mark(true)},
		{"another key cannot be read", mark(false), []Holder{{ID: "x", Status: "ready", Keys: map[string]string{"aws": ""}}}, noOperator, false, mark(true)},
		{"it belongs to one Sovereign alone", mark(false), []Holder{holder("ready", mark(false), "aws", aws("second"))}, noOperator, true, nil},
		{"whatever the request says", mark(true), []Holder{holder("ready", mark(false), "huawei", huawei("first"))}, noOperator, true, nil},
		{"also without a mark", nil, []Holder{holder("failed", mark(false), "huawei", huawei("first"))}, noOperator, true, nil},
		{"of a released one", mark(true), []Holder{holder(store.StatusReleased, mark(false), "aws", aws("second"))}, noOperator, true, nil},
		{"of a deleted record", mark(true), []Holder{holder(StatusDeleted, mark(false), "aws", aws("second"))}, noOperator, true, nil},
		{"a wiped one frees it", mark(false), []Holder{holder("wiped", mark(false), "aws", aws("second"))}, noOperator, false, mark(false)},
	} {
		t.Run(row.name, func(t *testing.T) {
			req := pair("first", "second")
			req.CloudCredentialShared = row.mark
			req.CloudCredentialFingerprint = map[string]string{"aws": "forged"}
			got := AtCreate(&req, row.holders, row.operator, nil)
			if (got != nil) != row.refused {
				t.Fatalf("refusal %+v, want one: %t", got, row.refused)
			}
			if row.refused {
				if got.Error != "cloud-key-in-use" || strings.Contains(got.Detail, "held") {
					t.Errorf("the refusal names the other Sovereign to somebody who may not read it: %+v", got)
				}
				named := AtCreate(&req, row.holders, row.operator, func(owner string) bool { return owner == "owner@example.org" })
				if !strings.Contains(named.Detail, "held.example.org") || !strings.Contains(named.Detail, "held-id") {
					t.Errorf("the refusal does not name the Sovereign to its reader: %+v", named)
				}
				return
			}
			if g := req.CloudCredentialShared; (g == nil) != (row.want == nil) || g != nil && *g != *row.want {
				t.Errorf("mark %v, want %v", g, row.want)
			}
			want := map[string]string{"aws": cloudkey.Fingerprint("aws", aws("second")), "huawei": cloudkey.Fingerprint("huawei", huawei("first"))}
			if !maps.Equal(req.CloudCredentialFingerprint, want) {
				t.Errorf("fingerprints %v, want %v", req.CloudCredentialFingerprint, want)
			}
		})
	}
}

// A key the request leaves out is the parent's own: it is never called alone.
func TestAKeyTheParentFillsIsShared(t *testing.T) {
	req := pair("first", "second")
	req.CredentialsByProvider, req.CloudCredentialShared = nil, mark(false)
	if got := AtCreate(&req, nil, func(p string) (map[string]map[string]string, error) {
		return map[string]map[string]map[string]string{"aws": {"": aws("parent")}}[p], nil
	}, nil); got != nil || !*req.CloudCredentialShared || req.CloudCredentialFingerprint["aws"] != cloudkey.Fingerprint("aws", aws("parent")) {
		t.Errorf("%+v %+v", got, req.CloudCredentialFingerprint)
	}
}

func TestCompare(t *testing.T) {
	operator := func(p string) (map[string]map[string]string, error) {
		return map[string]map[string]map[string]string{"huawei": {"": huawei("first")}}[p], nil
	}
	holders := []Holder{
		{ID: "me", Status: "ready", Keys: Fingerprints("me", pair("first", "second"), "")},
		holder(store.StatusReleased, mark(true), "aws", aws("second")),
	}
	same, elsewhere, prints := Compare("me", pair("first", "second"), "", holders, operator)
	if !maps.Equal(same, map[string]bool{"huawei": true, "aws": false}) || !maps.Equal(elsewhere, map[string]bool{"huawei": false, "aws": true}) || len(prints) != 2 {
		t.Errorf("same %v, elsewhere %v, prints %v", same, elsewhere, prints)
	}
	holders = []Holder{holder("wiped", mark(true), "aws", aws("second"))}
	if _, elsewhere, _ = Compare("me", pair("first", "second"), "", holders, operator); elsewhere["aws"] {
		t.Error("a wiped deployment still counts as knowing the key")
	}
	// Nothing left to compare with: both findings are true.
	gone := pair("", "")
	gone.Credentials, gone.CredentialsByProvider = nil, nil
	same, elsewhere, prints = Compare("me", gone, t.TempDir(), nil, noOperator)
	all := map[string]bool{"huawei": true, "aws": true}
	if !maps.Equal(same, all) || !maps.Equal(elsewhere, all) || len(prints) != 0 {
		t.Errorf("not comparable: same %v, elsewhere %v, prints %v", same, elsewhere, prints)
	}
	same, _, _ = Compare("me", pair("first", "second"), "", nil, func(string) (map[string]map[string]string, error) { return nil, errors.New("x") })
	if !maps.Equal(same, all) {
		t.Errorf("the parent's own key cannot be read: same %v", same)
	}
}

// A record of an older release holds no fingerprint and the redacted key: the
// variables file of each cloud's working directory still has it.
func TestFingerprintsOfAnOldRecordComeFromItsWorkingDirectories(t *testing.T) {
	root := t.TempDir()
	write := func(dir, body string) {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "tofu.auto.tfvars.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := pair(provisioner.RedactedMarker, "")
	old.Credentials["secret_key"], old.CredentialsByProvider = provisioner.RedactedMarker, nil
	if got := Fingerprints("old", old, root); len(got) != 0 {
		t.Errorf("no trace of a key: %v", got)
	}
	write("old~r1", `{"aws_access_key":"second","aws_secret_key":"secret-of-second"}`)
	write("old", `{"region":"r1"}`)
	got := Fingerprints("old", old, root)
	if v, there := got["huawei"]; !there || v != "" {
		t.Errorf("a file without the key must read as a key that cannot be read: %v", got)
	}
	if got["aws"] != cloudkey.Fingerprint("aws", aws("second")) {
		t.Errorf("the second cloud's key: %v", got)
	}
}

// What is kept of a deleted record holds the key's fingerprint, its mark and
// whose it was, and nothing else; a wiped Sovereign leaves nothing.
func TestDeletedRecord(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := holder("failed", mark(false), "aws", aws("second"))
	rec, ok := DeletedRecord(h, nil)
	if !ok {
		t.Fatal("nothing kept of a deployment that was not wiped")
	}
	if err := st.KeepDeleted(rec); err != nil {
		t.Fatal(err)
	}
	if all, err := st.LoadAll(nil); err != nil || len(all) != 0 {
		t.Errorf("a kept record is loaded as a deployment: %v %v", all, err)
	}
	kept := Kept(st)
	if len(kept) != 1 || kept[0].Status != StatusDeleted || *kept[0].Shared || !maps.Equal(kept[0].Keys, h.Keys) || kept[0].Owner != h.Owner {
		t.Errorf("kept: %+v", kept)
	}
	if err := os.WriteFile(filepath.Join(st.Dir(), "deleted", "torn.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := pair("first", "third")
	req.CloudCredentialShared = mark(false)
	if refused := AtCreate(&req, Kept(st), noOperator, nil); refused != nil || !*req.CloudCredentialShared {
		t.Errorf("a kept record that cannot be read: refused %+v, shared %t", refused, *req.CloudCredentialShared)
	}
	if _, ok := DeletedRecord(Holder{ID: "no-key", Status: "failed"}, nil); ok {
		t.Error("a record without a trace of a key is kept")
	}
	h.Status = "wiped"
	if _, ok := DeletedRecord(h, nil); ok {
		t.Error("a wiped Sovereign's key is kept from the next one")
	}
}

// A key that could not be read counts as shared while its record lives, and
// goes on counting so after the record is deleted.
func TestAnUnreadableKeyIsKept(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := DeletedRecord(Holder{ID: "held-id", Status: "failed", Shared: mark(false), Keys: map[string]string{"aws": ""}}, nil)
	if !ok {
		t.Fatal("nothing is kept of a key that cannot be read")
	}
	if err := st.KeepDeleted(rec); err != nil {
		t.Fatal(err)
	}
	req := pair("first", "second")
	req.CloudCredentialShared = mark(false)
	if refused := AtCreate(&req, Kept(st), noOperator, nil); refused != nil || !*req.CloudCredentialShared {
		t.Errorf("a later key of that cloud: refused %+v, shared %t", refused, *req.CloudCredentialShared)
	}
}
