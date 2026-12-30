package cloudkey

import (
	"strings"
	"testing"
)

const pack = "somecloud"

func key() map[string]string {
	return map[string]string{"access_key": "AK-FIXTURE", "secret_key": "sk-fixture", "project_id": "p1"}
}

func TestOneKeyHasOneFingerprint(t *testing.T) {
	want := Fingerprint(pack, key())
	if len(want) != 64 || strings.Contains(want, "AK-FIXTURE") {
		t.Fatalf("fingerprint %q", want)
	}
	for name, change := range map[string]func(map[string]string){
		"another project":     func(k map[string]string) { k["project_id"] = "p2" },
		"a region beside it":  func(k map[string]string) { k["region"] = "r1" },
		"an object store key": func(k map[string]string) { k["object_storage_access_key"] = "x" },
		"spaces around it":    func(k map[string]string) { k["access_key"] = " AK-FIXTURE\n" },
		"an empty field":      func(k map[string]string) { k["session_token"] = "" },
	} {
		k := key()
		change(k)
		if got := Fingerprint(pack, k); got != want {
			t.Errorf("%s: the fingerprint changed", name)
		}
	}
	other := key()
	other["secret_key"] = "sk-other"
	if Fingerprint(pack, other) == want || Fingerprint("othercloud", key()) == want {
		t.Error("another key, or another pack, has the same fingerprint")
	}
	otherID := key()
	otherID["access_key"] = "AK-OTHER"
	if Fingerprint(pack, otherID) == want {
		t.Error("another key id has the same fingerprint")
	}
	if Fingerprint(pack, map[string]string{"cloud_token": "t-fixture"}) == "" {
		t.Error("a key without an id has no fingerprint")
	}
	if Fingerprint("", key()) != "" || Fingerprint(pack, map[string]string{"project_id": "p1", "access_key": "AK-FIXTURE"}) != "" {
		t.Error("a key that cannot be told apart has a fingerprint")
	}
}

func TestAloneOnlyForTheKeyTheMarkSpeaksOf(t *testing.T) {
	fp := Fingerprint(pack, key())
	other := key()
	other["access_key"] = "AK-OTHER"
	for name, c := range map[string]struct {
		mark, fp string
		creds    map[string]string
		want     bool
	}{
		"said and proven":        {"false", fp, key(), true},
		"marked shared":          {"true", fp, key(), false},
		"no mark":                {"", fp, key(), false},
		"an unreadable mark":     {"no", fp, key(), false},
		"no fingerprint":         {"false", "", key(), false},
		"another key":            {"false", fp, other, false},
		"nothing identifies it":  {"false", "", map[string]string{"project_id": "p1"}, false},
		"the mark of an old key": {"false", Fingerprint(pack, other), key(), false},
	} {
		if got := Alone(c.mark, c.fp, pack, c.creds); got != c.want {
			t.Errorf("%s: alone %v, want %v", name, got, c.want)
		}
	}
}
