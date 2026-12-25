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

// TestPivotReadsBootFromRecord: once the hand-over wrote the own key into the
// bootstrap Secret, the bootstrap key is the one recorded in the store. A run
// that read it from the Secret would count the own key as the bootstrap key:
// credential-install would refuse the own key (mode supplied) and the plan
// would replace the own key by itself. With the record, the run passes as on
// the first day, and it records the pack's bring-up readers.
func TestPivotReadsBootFromRecord(t *testing.T) {
	w := newWorld(t, "huawei", "supplied")
	gone := filepath.Join(t.TempDir(), "not-mounted")
	w.cfg.bootstrapCreds, w.cfg.bucketCreds = gone, gone
	w.cfg.bootstrapSecret, w.cfg.bucketSecret = "flux-system/cloud-credentials", "flux-system/object-storage"
	w.secrets = map[string]map[string]string{
		"flux-system/cloud-credentials": {"huawei-ak": ownKeyFix["access_key"], "huawei-sk": ownKeyFix["secret_key"], "huawei-project-id": ownKeyFix["project_id"]},
		"flux-system/object-storage":    {"s3-access-key": bucketKey["access-key"], "s3-secret-key": bucketKey["secret-key"]},
	}
	w.setOwnKey(ownKeyFix)
	// Without the record the own key is taken for the bootstrap key.
	if _, err := w.run(); err == nil {
		t.Fatal("a run that read the own key as the bootstrap key passed")
	}
	w = newWorld(t, "huawei", "supplied")
	w.cfg.bootstrapCreds, w.cfg.bucketCreds = gone, gone
	w.cfg.bootstrapSecret, w.cfg.bucketSecret = "flux-system/cloud-credentials", "flux-system/object-storage"
	w.secrets = map[string]map[string]string{
		"flux-system/cloud-credentials": {"huawei-ak": ownKeyFix["access_key"], "huawei-sk": ownKeyFix["secret_key"], "huawei-project-id": ownKeyFix["project_id"]},
		"flux-system/object-storage":    {"s3-access-key": bucketKey["access-key"], "s3-secret-key": bucketKey["secret-key"]},
	}
	w.setOwnKey(ownKeyFix)
	must(t, w.put(context.Background(), BootRecordPath("huawei"), map[string]interface{}{"credentials": map[string]interface{}{
		"access_key": bootKey["access_key"], "secret_key": bootKey["secret_key"], "project_id": bootKey["project_id"]}, "state": "stored"}))
	ev, err := w.run()
	if err != nil || len(ev) != 5 {
		t.Fatalf("a run with the bootstrap key recorded: %v %q", err, ev)
	}
	if f, err := ObjectStorageFields(w.status()); err != nil || f["access-key"] != "access_key" {
		t.Errorf("the record of the object storage's key pair: %v %v", f, err)
	}
	readers, err := BringUpReaders(w.status())
	if err != nil || len(readers) != 2 {
		t.Fatalf("the run recorded the bring-up readers %v (%v)", readers, err)
	}
	if _, err := BringUpReaders(map[string]string{}); err == nil {
		t.Fatal("no record of the bring-up readers was read as a list")
	}
	if r, err := BringUpReaders(map[string]string{KeyBringUpReaders: "[]"}); err != nil || r != nil {
		t.Fatalf("a pack without readers: %v %v", r, err)
	}
	// A pack that declares a bootstrap key and lists no reader is refused:
	// the hand-over would wait for the bootstrap Secret alone. A pack that
	// declares none records an empty list.
	empty, st := t.TempDir(), map[string]string{}
	err = recordReaders(context.Background(), w, w.cfg, st, map[string]string{"hcloud_token": "hcloud-token"}, empty)
	wantErr(t, err, "the pack declares a bootstrap key and lists no bring-up reader in workspaces/bring-up-readers.yaml")
	if _, ok := st[KeyBringUpReaders]; ok {
		t.Fatalf("the refused pack's readers were recorded: %v", st)
	}
	must(t, recordReaders(context.Background(), w, w.cfg, st, map[string]string{}, empty))
	if st[KeyBringUpReaders] != "[]" {
		t.Fatalf("a pack without a bootstrap key recorded %q", st[KeyBringUpReaders])
	}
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
