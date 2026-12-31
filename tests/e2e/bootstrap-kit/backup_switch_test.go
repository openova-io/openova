package bootstrapkit

// The backup of slot 34 writes to an object store outside the cluster and
// cannot be installed without one. Every cloud brings that store. The owner of
// one given server may have none: the pack leaves the release out then, instead
// of a release that fails for ever, and its module switches it on for an owner
// who names a store (infra/providers/given-server/tests).

import (
	"testing"
)

const backupSwitchKey = "BACKUP_HR_SUSPEND"

func TestBackupSwitch_OnlyThePackWithoutAStoreLeavesItOut(t *testing.T) {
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
		value, set := porRead(t, name).data[backupSwitchKey]
		if set != (name == "given-server") || set && value != "true" {
			t.Errorf("%s: %s is %q (set: %t), want \"true\" in the pack given-server and no key elsewhere", name, backupSwitchKey, value, set)
		}
	}
}
