package pivot

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

// refusingStatus is the world's cluster whose status ConfigMap refuses a
// write.
type refusingStatus struct{ *world }

func (refusingStatus) patchConfigMap(context.Context, string, string, map[string]string) error {
	return errors.New("PATCH: HTTP 409 the object has been modified")
}

// TestBootKeysRecorded: a run of Secret mode records in the status the keys of
// the bootstrap Secret it read the bootstrap key from, as packSecretKeys maps
// them for the pack; BootstrapSecretKeys reads that record back for the
// release, and refuses no record or a record that is not such a mapping. A run
// of folder mode reads no Secret and records nothing.
func TestBootKeysRecorded(t *testing.T) {
	secrets := func(w *world) {
		gone := filepath.Join(t.TempDir(), "not-mounted")
		w.cfg.bootstrapCreds, w.cfg.bucketCreds = gone, gone
		w.cfg.bootstrapSecret, w.cfg.bucketSecret = "flux-system/cloud-credentials", "flux-system/object-storage"
		w.secrets = map[string]map[string]string{
			"flux-system/cloud-credentials": {"huawei-ak": bootKey["access_key"], "huawei-sk": bootKey["secret_key"], "huawei-project-id": bootKey["project_id"]},
			"flux-system/object-storage":    {"s3-access-key": bucketKey["access-key"], "s3-secret-key": bucketKey["secret-key"]},
		}
	}
	w := newWorld(t, "huawei", "supplied")
	secrets(w)
	w.setOwnKey(ownKeyFix)
	_, err := w.run()
	must(t, err)
	got, err := BootstrapSecretKeys(w.status())
	if want := map[string]string{"access_key": "huawei-ak", "secret_key": "huawei-sk", "project_id": "huawei-project-id"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the Huawei run recorded %v (%v), want %v", got, err, want)
	}

	w = newWorld(t, "local", "minted")
	secrets(w)
	delete(w.secrets, "flux-system/cloud-credentials")
	_, err = w.run()
	must(t, err)
	if got, err := BootstrapSecretKeys(w.status()); err != nil || got == nil || len(got) != 0 {
		t.Errorf("the local pack declares no bootstrap key, the run recorded %v (%v)", got, err)
	}

	w = newWorld(t, "huawei", "supplied")
	w.setOwnKey(ownKeyFix)
	_, err = w.run()
	must(t, err)
	if v, ok := w.status()[KeyBootstrapSecretKeys]; ok {
		t.Errorf("a run of folder mode recorded the keys %q", v)
	}

	ctx := context.Background()
	hetzner := map[string]string{"hcloud_token": "hcloud-token"}
	err = recordBootKeys(ctx, refusingStatus{w}, w.cfg, map[string]string{}, hetzner)
	wantErr(t, err, "record the keys of the bootstrap Secret in the status ConfigMap catalyst/self-sovereign-cutover-status: PATCH: HTTP 409")
	held := map[string]string{KeyBootstrapSecretKeys: `{"hcloud_token":"hcloud-token"}`}
	must(t, recordBootKeys(ctx, refusingStatus{w}, w.cfg, held, hetzner))
	if got, err := BootstrapSecretKeys(held); err != nil || !reflect.DeepEqual(got, hetzner) {
		t.Errorf("the Hetzner record reads %v (%v)", got, err)
	}

	for _, raw := range []string{"", "null", "[]", "x", `{"access_key":""}`, `{"":"huawei-ak"}`} {
		st := map[string]string{KeyBootstrapSecretKeys: raw}
		if got, err := BootstrapSecretKeys(st); err == nil {
			t.Errorf("the record %q reads %v, want a refusal", raw, got)
		}
	}
	_, err = BootstrapSecretKeys(map[string]string{})
	wantErr(t, err, "the status holds no pivot.bootstrapSecretKeys: the ownership pivot has not recorded the keys of the bootstrap Secret")
}
