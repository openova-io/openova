package pivot

import (
	"reflect"
	"testing"
)

// TestSharesKey: one identifying part in common is enough, the project is none.
// Whoever ends the one key would end that part of the other too.
func TestSharesKey(t *testing.T) {
	for name, c := range map[string]struct {
		own  map[string]string
		want bool
	}{
		"the same key":                        {bootKey, true},
		"another key of the same project":     {ownKeyFix, false},
		"the whole key under another project": {map[string]string{"access_key": bootKey["access_key"], "secret_key": bootKey["secret_key"], "project_id": "another"}, true},
		"the access key only":                 {map[string]string{"access_key": bootKey["access_key"], "secret_key": ownKeyFix["secret_key"]}, true},
		"the secret key only":                 {map[string]string{"access_key": ownKeyFix["access_key"], "secret_key": bootKey["secret_key"]}, true},
	} {
		if got := SharesKey(c.own, bootKey); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// TestAMintedKeyIsNeverTheFirstOne: the hand-over of mode minted ends the first
// key, so a stored key that shares a part of it stops the run there.
func TestAMintedKeyIsNeverTheFirstOne(t *testing.T) {
	w := newWorld(t, "local", "minted")
	w.setOwnKey(map[string]string{"access_key": bootKey["access_key"], "secret_key": ownKeyFix["secret_key"], "project_id": "another"})
	_, err := w.run()
	wantErr(t, err, "is the bootstrap key, which the parent holds")
	if len(w.beyondFetch()) != 0 {
		t.Errorf("a plan ran with it: %v", w.tofuArgs)
	}
}

// TestAddToListKeepsEveryOtherField: the list has more than one writer.
func TestAddToListKeepsEveryOtherField(t *testing.T) {
	held := map[string]interface{}{"fingerprints": []interface{}{"a"}, "replaced": []interface{}{"a"}}
	got, err := AddToList(held, "huawei", bootKey)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got["replaced"], held["replaced"]) || !Listed(got, "huawei", bootKey) || Listed(held, "huawei", bootKey) {
		t.Errorf("added %v to %v", got, held)
	}
}
