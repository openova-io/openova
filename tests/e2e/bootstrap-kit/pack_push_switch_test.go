package bootstrapkit

// The CronJob pack-push fills the repository openova/provider-pack, from which
// the Workspaces of a cloud take their OpenTofu module (admission rule
// workspace-module: git::<repository>//infra/providers/<pack>/day2/<unit>). The
// pack of given machines has no such module, so nobody reads the repository
// there, and a run could only fail or write what nobody reads: the pack
// switches the CronJob off. A pack with a module keeps it on.

import (
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

const packPushSwitchKey = "PACK_PUSH_SUSPEND"

// packModuleReaders are the files of a pack's overlay that name a module in the
// repository of the provider packs.
func packModuleReaders(tree fstest.MapFS, pack string) []string {
	var readers []string
	for name, f := range tree {
		if strings.HasPrefix(name, path.Join(ppProviders, pack)+"/") && strings.Contains(string(f.Data), "git::${GITOPS_REPO_URL}//infra/providers/") {
			readers = append(readers, name)
		}
	}
	return readers
}

func TestPackPushSwitch_OnlyThePackWithoutAModuleSwitchesItOff(t *testing.T) {
	tree := ppRead(t)
	withModule := 0
	for _, name := range stPacks(tree) {
		readers := packModuleReaders(tree, name)
		_, err := os.Stat(filepath.Join(repoRoot(t), "infra", "providers", name, "day2"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		hasModule := err == nil
		if hasModule {
			withModule++
		}
		if len(readers) > 0 && !hasModule {
			t.Errorf("%s: %v name a module, infra/providers/%s has no folder day2", name, readers, name)
		}
		value, set := porRead(t, name).data[packPushSwitchKey]
		if set != (name == "given-server") || set && value != "true" {
			t.Errorf("%s: %s is %q (set: %t), want \"true\" in the pack given-server and no key elsewhere", name, packPushSwitchKey, value, set)
		}
		if set && (hasModule || len(readers) > 0) {
			t.Errorf("%s: %s is set, but the pack has a module (day2: %t, readers: %v)", name, packPushSwitchKey, hasModule, readers)
		}
	}
	if withModule == 0 {
		t.Error("no pack has a folder day2: the rule compares nothing")
	}
}

func TestPackPushSwitch_WhatTheCronJobAndItsSlotRead(t *testing.T) {
	tree := ppRead(t)
	const file = ppTree + "/release-sync/pack-push.yaml"
	docs, err := ppReadDocs(tree, file)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || stID(docs[0]) != "CronJob catalyst/pack-push" {
		t.Fatalf("%s: %d documents, want the CronJob catalyst/pack-push alone", file, len(docs))
	}
	if got, want := ppGet(docs[0], "spec", "suspend"), "${"+packPushSwitchKey+":=${SECONDARY_HR_SUSPEND:=false}}"; got != want {
		t.Errorf("%s: spec.suspend is %v, want %s: without the key it runs in the writer region", file, got, want)
	}

	docs, err = ppReadDocs(tree, ppKit+"/06c-release-sync.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 {
		t.Fatalf("slot 06c: %d documents, want 1", len(docs))
	}
	var got []string
	sources, _ := ppGet(docs[0], "spec", "postBuild", "substituteFrom").([]any)
	for _, s := range sources {
		source, _ := s.(map[string]any)
		name, _ := source["name"].(string)
		if optional, _ := source["optional"].(bool); optional {
			name += " (optional)"
		}
		got = append(got, name)
	}
	// The pack's constants first: a later source wins.
	want := []string{"provider-variables", "sovereign-variables", "sovereign-release (optional)", "sovereign-writer (optional)"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("slot 06c substitutes from %v, want %v", got, want)
	}
}
