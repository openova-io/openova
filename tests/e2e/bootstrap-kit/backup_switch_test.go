package bootstrapkit

// The backup of slot 34 writes to an object store outside the cluster and
// cannot be installed without one. Every cloud brings that store, so no pack of
// a cloud sets the key.

import (
	"testing"
)

const backupSwitchKey = "BACKUP_HR_SUSPEND"

func TestBackupSwitch_EveryCloudKeepsItsBackup(t *testing.T) {
	tree := ppRead(t)
	docs, err := ppReadDocs(tree, ppKit+"/34-velero.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var got any
	for _, d := range docs {
		if stID(d) == "HelmRelease flux-system/bp-velero" {
			got = ppGet(d, "spec", "suspend")
		}
	}
	if want := "${" + backupSwitchKey + ":=false}"; got != want {
		t.Fatalf("slot 34: spec.suspend is %v, want %s: a cloud without the key keeps its backup", got, want)
	}
	for _, name := range stPacks(tree) {
		if value, set := porRead(t, name).data[backupSwitchKey]; set {
			t.Errorf("%s: %s is %q, want no key: its cloud has an object store", name, backupSwitchKey, value)
		}
	}
}
