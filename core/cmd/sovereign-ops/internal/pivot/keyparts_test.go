package pivot

import (
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func packCredentials(t *testing.T, provider string) []keyField {
	t.Helper()
	fields, err := profileCredentials(filepath.Join(repoRoot, "infra", "providers", provider))
	must(t, err)
	return fields
}

// Of every pack in the repository, each field its profile requires is asked for
// by its name when the variables hold the others: absent, empty and only spaces
// are the same, and a key of another provider is none of them.
func TestEveryRequiredPartOfAKeyIsAskedFor(t *testing.T) {
	for provider, whole := range standIns {
		fields := packCredentials(t, provider)
		asDoc := func(key map[string]string) map[string]interface{} {
			doc := map[string]interface{}{"region": "elsewhere"}
			for k, v := range key {
				doc[keyVariables(provider, k)[1]] = v
			}
			return doc
		}
		if held, err := heldParts(provider, fields, asDoc(whole)); err != nil || !maps.Equal(held, whole) {
			t.Errorf("%s: a whole key gives the parts %v and %v", provider, sortedKeys(held), err)
		}
		required := 0
		for _, f := range fields {
			for how, v := range map[string]string{"absent": "", "empty": "", "spaces": " \t\n"} {
				half := maps.Clone(whole)
				half[f.Key] = v
				if how == "absent" {
					delete(half, f.Key)
				}
				_, err := heldParts(provider, fields, asDoc(half))
				if !f.Required {
					if err != nil {
						t.Errorf("%s: without the optional %s: %v", provider, f.Key, err)
					}
					continue
				}
				required++
				if !storagePart(f.Key) && len(missingParts(fields, half)) != 1 {
					t.Errorf("%s: a key with %s %s counts as whole", provider, f.Key, how)
				}
				if err == nil || !strings.Contains(err.Error(), "of the "+provider+" pack and not "+f.Key+" ("+f.Label+"):") {
					t.Errorf("%s: %s %s gives %v", provider, f.Key, how, err)
				} else if strings.Contains(err.Error(), "stand-in") {
					t.Errorf("%s: the error for %s holds a value", provider, f.Key)
				}
			}
		}
		if required == 0 {
			t.Errorf("the pack %s requires no field, so the test proves nothing", provider)
		}
		// What says only where a key works is no part of a key.
		places := map[string]string{}
		for k, v := range whole {
			if placeField(k) {
				places[k] = v
			}
		}
		if held, err := heldParts(provider, fields, asDoc(places)); err != nil || !maps.Equal(held, places) {
			t.Errorf("%s: variables with no key give %v and %v", provider, sortedKeys(held), err)
		}
		for other, key := range standIns {
			if other != provider && len(missingParts(fields, key)) == 0 {
				t.Errorf("a key of %s counts as a whole key of %s", other, provider)
			}
		}
	}
}

// The key pair of the object storage lies in a Secret of its own, so a key
// without the pair is whole and one with a half of it is not.
func TestTheStoragePairIsThereAsAPairOrNot(t *testing.T) {
	fields := packCredentials(t, "hetzner")
	key := maps.Clone(standIns["hetzner"])
	delete(key, "object_storage_access_key")
	if got := missingParts(fields, key); !reflect.DeepEqual(got, []string{"object_storage_access_key (Object Storage access key)"}) {
		t.Errorf("half a pair lacks %q", got)
	}
	delete(key, "object_storage_secret_key")
	if got := missingParts(fields, key); got != nil {
		t.Errorf("a key without the pair lacks %q", got)
	}
}
