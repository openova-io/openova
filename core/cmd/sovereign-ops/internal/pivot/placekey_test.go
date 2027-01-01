package pivot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// The variables a parent that keeps no key in its work folder leaves out.
var noKeyNames = []string{"access_key", "secret_key", "project_id", "huawei_access_key", "huawei_secret_key", "huawei_project_id", "aws_access_key", "aws_secret_key",
	"hcloud_token", "object_storage_access_key", "object_storage_secret_key"}

// keylessArchive takes every cloud key out of the variables of every bootstrap
// run in the custody bundle, and gives the second cloud, when there is one, what
// the repository's aws pack gives it: the Secret its first boot wrote its key to.
func keylessArchive(w *world) {
	w.t.Helper()
	var enc map[string]string
	must(w.t, json.Unmarshal([]byte(w.kv[custodyPath]["files"].(string)), &enc))
	taken := 0
	files := map[string][]byte{}
	for name, body := range enc {
		if filepath.Base(name) != varsName {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(body)
		must(w.t, err)
		var doc map[string]interface{}
		must(w.t, json.Unmarshal(raw, &doc))
		for _, k := range noKeyNames {
			if _, ok := doc[k]; ok {
				taken++
				delete(doc, k)
			}
		}
		files[name], _ = json.Marshal(doc)
	}
	if taken == 0 {
		w.t.Fatal("the archive of the fixture held no key, so the test proves nothing")
	}
	w.addCustody(files)
	awsRegion(w)
}

// awsRegion makes the second cloud's pack the repository's own, with a unit that
// takes the key, and its region hold the key the cloud was created with.
func awsRegion(w *world) {
	if w.packs["aws"] == nil {
		return
	}
	w.packs["aws"]["main.tf"] = packFile(w.t, "aws", "main.tf")
	w.packs["aws"]["day2/edge/variables.tf"] = "variable \"aws_access_key\" {\n  type = string\n}\n\nvariable \"aws_secret_key\" {\n  type = string\n}\n"
	w.up[peerID].data[bringUpSecret] = map[string]string{"aws-access-key-id": awsKeyFix["aws_access_key"], "aws-secret-access-key": awsKeyFix["aws_secret_key"]}
}

// changeID is the id of a commit's change, which every run makes anew.
var changeID = regexp.MustCompile(`\b01[0-9A-HJKMNP-TV-Z]{24}\b`)

// kept is everything a run leaves behind: the store without the archive, the
// Git files, the store of the peer region and the variables of each plan.
func kept(t *testing.T, w *world) map[string]interface{} {
	t.Helper()
	out := map[string]interface{}{"status": w.status(), "peer": w.peer}
	kv := maps.Clone(w.kv)
	delete(kv, custodyPath)
	out["store"] = kv
	for key, p := range w.plans {
		out["plan "+key] = asJSON(t, string(p.vars))
	}
	for _, c := range w.repo.Commits() {
		for _, path := range c.Paths {
			out["git "+path] = changeID.ReplaceAllString(string(w.gitFile(strings.TrimPrefix(path, rootFix))), "<change>")
		}
	}
	// The variables of a run are compared as JSON: a file is written as it came.
	for path, rec := range kv {
		if v, ok := rec["variables"].(string); ok {
			rec = maps.Clone(rec)
			rec["variables"] = asJSON(t, v)
			kv[path] = rec
		}
	}
	return out
}

// A Sovereign becomes independent in the same way from an archive that holds
// the key of its clouds and from one that holds none: the same plans, the same
// store, the same commits, and the bootstrap key in none of them.
func TestTheCutoverNeedsNoKeyInTheArchive(t *testing.T) {
	for name, make := range map[string]func(t *testing.T) *world{
		"one cloud with a unit": unitWorld,
		"the aws pack": func(t *testing.T) *world {
			w, own := awsWorld(t)
			w.setOwnKey(own)
			return w
		},
		"two clouds": func(t *testing.T) *world {
			w := twoClouds(t)
			awsRegion(w)
			return w
		},
		"two clouds, the second with a key of its owner": func(t *testing.T) *world {
			w := twoClouds(t)
			awsRegion(w)
			setAwsKey(w, awsOwnFix)
			return w
		},
		"two clouds, the second refuses the key of its owner": func(t *testing.T) *world {
			w := twoClouds(t)
			awsRegion(w)
			setAwsKey(w, awsOwnFix)
			w.refuse = map[string]bool{awsOwnFix["aws_access_key"]: true}
			return w
		},
	} {
		t.Run(name, func(t *testing.T) {
			with, without := make(t), make(t)
			keylessArchive(without)
			var got []map[string]interface{}
			for _, w := range []*world{with, without} {
				ev, err := w.run()
				must(t, err)
				st, _ := json.Marshal(w.status())
				w.noSecret(string(st)+strings.Join(ev, "\n"), "the status or the evidence")
				vars := string(w.plans[stateKey].vars)
				if !strings.Contains(vars, ownKeyFix["access_key"]) || strings.Contains(vars, bootKey["access_key"]) {
					t.Errorf("the plan of the first cloud does not run with the own key alone")
				}
				got = append(got, kept(t, w))
			}
			for k, want := range got[0] {
				if !reflect.DeepEqual(got[1][k], want) {
					t.Errorf("%s differs between the two archives", k)
				}
			}
			if len(got[0]) != len(got[1]) {
				t.Errorf("%d results with the key in the archive and %d without", len(got[0]), len(got[1]))
			}
		})
	}
}

// When neither the archive nor the region holds the key a further cloud was
// created with, the key at the Sovereign's own path is enough.
func TestTheOwnKeyOfAFurtherCloudIsEnough(t *testing.T) {
	w := twoClouds(t)
	keylessArchive(w)
	w.up[peerID].data[bringUpSecret] = map[string]string{"aws-region": "cloud-region-2"}
	setAwsKey(w, awsOwnFix)
	_, err := w.run()
	must(t, err)
	awsKeyIs(t, w, awsOwnFix)
	if vars := string(w.plans[awsKeyName].vars); !strings.Contains(vars, awsOwnFix["aws_access_key"]) {
		t.Error("the plan did not run with the key at the Sovereign's own path")
	}
}

// A module that takes the object storage's key pair as a variable gets, when
// the archive of a further cloud holds none, the pair of that cloud's region.
func TestAFurtherCloudTakesItsBucketPairFromItsRegion(t *testing.T) {
	w := twoClouds(t)
	keylessArchive(w)
	w.packs["aws"]["bucket.tf"] = "variable \"object_storage_access_key\" {\n  type = string\n}\n\nvariable \"object_storage_secret_key\" {\n  type = string\n}\n"
	_, err := w.run()
	must(t, err)
	var got map[string]interface{}
	must(t, json.Unmarshal(w.plans[awsKeyName].vars, &got))
	if got["object_storage_access_key"] != peerAccessFix || got["object_storage_secret_key"] != peerSecretFix {
		t.Error("the plan of the second cloud does not hold its own region's bucket pair")
	}
}

// placeKey goes by the names of the variables, in the repository's own packs.
func TestPlaceKey(t *testing.T) {
	huawei := map[string]string{"huawei_access_key": ownKeyFix["access_key"], "huawei_secret_key": ownKeyFix["secret_key"], "huawei_project_id": ownKeyFix["project_id"]}
	awsBoot := map[string]string{"object_storage_access_key": awsKeyFix["aws_access_key"], "object_storage_secret_key": awsKeyFix["aws_secret_key"]}
	awsOwn := map[string]string{"object_storage_access_key": awsOwnFix["aws_access_key"], "object_storage_secret_key": awsOwnFix["aws_secret_key"]}
	pair := map[string]string{"object_storage_access_key": bucketKey["access-key"], "object_storage_secret_key": bucketKey["secret-key"]}
	other := map[string]string{"object_storage_access_key": "OTHERBUCKETAK FIXTURE", "object_storage_secret_key": "other-bucket-sk-fixture"}
	empty := map[string]string{"object_storage_access_key": "", "object_storage_secret_key": ""}
	hBoot, hOwn := map[string]string{"hcloud_token": "boot-token-fixture"}, map[string]string{"hcloud_token": "own-token-fixture"}
	join := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			maps.Copy(out, m)
		}
		return out
	}
	for _, c := range []struct {
		name, provider string
		in             map[string]string
		boot, own      map[string]string
		want           map[string]string
		refused        string
	}{
		{"no key", "huawei", nil, bootKey, ownKeyFix, huawei, ""},
		{"empty keys", "huawei", map[string]string{"huawei_access_key": "", "huawei_secret_key": ""}, bootKey, ownKeyFix, huawei, ""},
		{"the bootstrap key", "huawei", map[string]string{"huawei_access_key": bootKey["access_key"], "huawei_secret_key": bootKey["secret_key"]}, bootKey, ownKeyFix, huawei, ""},
		{"a key of another time", "huawei", map[string]string{"huawei_access_key": "OLDAK", "huawei_secret_key": "old-sk"}, bootKey, ownKeyFix, huawei, ""},
		{"the storage takes the cloud key", "huawei", map[string]string{"object_storage_access_key": bootKey["access_key"], "object_storage_secret_key": bootKey["secret_key"]}, bootKey, ownKeyFix,
			join(huawei, map[string]string{"object_storage_access_key": ownKeyFix["access_key"], "object_storage_secret_key": ownKeyFix["secret_key"]}), ""},
		{"in another variable", "huawei", map[string]string{"note": bootKey["secret_key"]}, bootKey, ownKeyFix, nil, "secret_key"},
		{"inside a longer value", "huawei", map[string]string{"url": "https://x/?sk=" + bootKey["secret_key"]}, bootKey, ownKeyFix, nil, "secret_key"},
		{"no key, a bucket of its own", "aws", empty, awsKeyFix, awsOwnFix, join(awsOwnFix, empty), ""},
		{"a pair equal to the account's key", "aws", awsBoot, awsKeyFix, awsOwnFix, join(awsOwnFix, awsOwn), ""},
		{"no key, no pair", "hetzner", nil, hBoot, hOwn, join(hOwn, pair), ""},
		{"no key, an empty pair", "hetzner", empty, hBoot, hOwn, join(hOwn, pair), ""},
		{"a pair in the file", "hetzner", join(hBoot, other), hBoot, hOwn, join(hOwn, other), ""},
		{"a pack without a cloud key", "local", nil, nil, map[string]string{}, pair, ""},
	} {
		t.Run(c.provider+": "+c.name, func(t *testing.T) {
			pack := filepath.Join(repoRoot, "infra", "providers", c.provider)
			at := keyPlace{provider: c.provider, pack: pack, module: pack, bucket: func(context.Context) (map[string]string, error) { return bucketKey, nil }}
			if c.provider == "huawei" || c.provider == "aws" {
				at.bucket = func(context.Context) (map[string]string, error) { return nil, errors.New("the bucket's pair was read") }
			}
			raw, _ := json.Marshal(join(map[string]string{"dynadot_key": dynadotFix}, c.in))
			out, err := placeKey(context.Background(), at, raw, c.boot, c.own)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), "the bootstrap credential "+c.refused) || strings.Contains(err.Error(), c.boot[c.refused]) {
					t.Fatalf("want a refusal that names %s alone, got %v", c.refused, err)
				}
				return
			}
			must(t, err)
			var got map[string]string
			must(t, json.Unmarshal(out, &got))
			if want := join(map[string]string{"dynadot_key": dynadotFix}, c.want); !maps.Equal(got, want) {
				t.Errorf("the variables are %v, want %v", got, want)
			}
		})
	}
}
