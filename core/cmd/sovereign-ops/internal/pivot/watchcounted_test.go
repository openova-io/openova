package pivot

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// countedFile lists, for each pack, which attributes of its resources the watch
// compares with the provider version its lock file pins.
var countedFile = filepath.Join("testdata", "watch-counted.json")

type countedPack struct {
	Provider string `json:"provider"`
	Version  string `json:"version"`
	// Types are the resource types of the module.
	Types map[string]countedType `json:"types"`
}

type countedType struct {
	// Counted are the attributes a module can set, one in a block as block.name.
	Counted spacedNames `json:"counted"`
	// Cloud are the attributes only the cloud sets, which a pack may add.
	Cloud spacedNames `json:"cloud"`
}

// spacedNames stand in the file as one line with spaces.
type spacedNames []string

func (n spacedNames) MarshalText() ([]byte, error) { return []byte(strings.Join(n, " ")), nil }

func (n *spacedNames) UnmarshalText(b []byte) error {
	*n = strings.Fields(string(b))
	return nil
}

func countedOf(b block, in string) countedType {
	out := countedType{}
	for name, a := range b.Attributes {
		if a.Optional || a.Required {
			out.Counted = append(out.Counted, in+name)
		} else if in == "" {
			out.Cloud = append(out.Cloud, name)
		}
	}
	for name, inner := range b.Blocks {
		out.Counted = append(out.Counted, countedOf(inner.Block, in+name+".").Counted...)
	}
	slices.Sort(out.Counted)
	slices.Sort(out.Cloud)
	return out
}

var (
	resourceType = regexp.MustCompile(`(?m)^resource "([a-z0-9_]+)"`)
	lockedAt     = regexp.MustCompile(`(?m)^provider "([^"]+)" \{\n\s+version\s+= "([^"]+)"`)
)

// Another version of a provider may move an attribute from what only the cloud
// sets to what a module can set, or the other way, and the watch would then
// compare something else without a word. So the list is held here: after a new
// lock file, write each pack's `tofu providers schema -json` to <dir>/<pack>.json,
// run this test with WATCH_SCHEMAS=<dir>, and read what changed in the list.
func TestWhatCountsIsKnownForEachLockedProvider(t *testing.T) {
	packs := map[string]string{"aws": "hashicorp/aws", "huawei": "huaweicloud/huaweicloud", "hetzner": "hetznercloud/hcloud"}
	held := map[string]countedPack{}
	dir := os.Getenv("WATCH_SCHEMAS")
	if dir == "" {
		raw, err := os.ReadFile(countedFile) // #nosec G304 -- a file of this repository
		must(t, err)
		must(t, json.Unmarshal(raw, &held))
	}
	for pack, provider := range packs {
		provider = "registry.opentofu.org/" + provider
		root := filepath.Join(repoRoot, "infra", "providers", pack)
		lock, err := os.ReadFile(filepath.Join(root, ".terraform.lock.hcl")) // #nosec G304 -- a file of this repository
		must(t, err)
		version := ""
		for _, m := range lockedAt.FindAllStringSubmatch(string(lock), -1) {
			if m[1] == provider {
				version = m[2]
			}
		}
		if version == "" {
			t.Fatalf("%s: the lock file pins no %s", pack, provider)
		}
		prefix := strings.SplitN(filepath.Base(provider), "/", 2)[0] + "_"
		files, err := filepath.Glob(filepath.Join(root, "*.tf"))
		must(t, err)
		used := map[string]bool{}
		for _, f := range files {
			raw, err := os.ReadFile(f) // #nosec G304 -- a file of this repository
			must(t, err)
			for _, m := range resourceType.FindAllStringSubmatch(string(raw), -1) {
				if strings.HasPrefix(m[1], prefix) {
					used[m[1]] = true
				}
			}
		}
		if len(used) == 0 {
			t.Fatalf("%s: no resource type found", pack)
		}
		if dir != "" {
			raw, err := os.ReadFile(filepath.Join(dir, pack+".json")) // #nosec G304 -- the folder the developer names
			must(t, err)
			kinds, err := parseSchemas(raw)
			must(t, err)
			types := map[string]countedType{}
			for kind := range used {
				types[kind] = countedOf(kinds[kind], "")
			}
			held[pack] = countedPack{Provider: provider, Version: version, Types: types}
		}
		got := held[pack]
		if got.Provider != provider || got.Version != version {
			t.Errorf("%s: the lock file pins %s %s and %s lists %s %s: make the list anew and read what changed", pack, provider, version, countedFile, got.Provider, got.Version)
		}
		if have, want := slices.Sorted(maps.Keys(got.Types)), slices.Sorted(maps.Keys(used)); !slices.Equal(have, want) {
			t.Errorf("%s: %s lists the types %v, the module has %v", pack, countedFile, have, want)
		}
		rules, err := packRules(root)
		must(t, err)
		for kind, names := range rules.AlsoCompared {
			for _, name := range names {
				if !slices.Contains(got.Types[kind].Cloud, name) {
					t.Errorf("%s: alsoCompared names %s.%s, which is no attribute that only the cloud sets", pack, kind, name)
				}
			}
		}
		for kind, names := range rules.MovesByItself {
			for name := range names {
				if !slices.ContainsFunc(got.Types[kind].Counted, func(c string) bool { return c == name || strings.HasPrefix(c, name+".") }) {
					t.Errorf("%s: movesByItself names %s.%s, which is no attribute a module can set", pack, kind, name)
				}
			}
		}
	}
	if dir != "" {
		b, err := json.MarshalIndent(held, "", " ")
		must(t, err)
		must(t, os.WriteFile(countedFile, append(b, '\n'), 0o600))
	}
}

// A name in a pack that its provider does not have is no silence: the watch
// would else compare nothing where the pack says that it does.
func TestAWrongNameInAPackIsRefused(t *testing.T) {
	kinds, err := parseSchemas([]byte(`{"provider_schemas":{"p":{"resource_schemas":{"m":{"block":{"attributes":{"power":{"computed":true},"disks":{"optional":true}},"block_types":{"route":{"block":{}}}}}}}}}`))
	must(t, err)
	for name, c := range map[string]struct {
		rules watchRules
		want  string
	}{
		"right":          {watchRules{AlsoCompared: map[string][]string{"m": {"power"}}, MovesByItself: map[string]map[string]itemRule{"m": {"disks": nil, "route": nil}}}, ""},
		"wrong compared": {watchRules{AlsoCompared: map[string][]string{"m": {"powr"}}}, `"powr" of m`},
		"wrong moving":   {watchRules{MovesByItself: map[string]map[string]itemRule{"m": {"disk": nil}}}, `"disk" of m`},
	} {
		_, err := fingerprints(nil, kinds, c.rules, nil)
		if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The key of an instance may hold a secret variable. Neither what stood nor what
// changed says it.
func TestTheAddressOfADriftedResourceSaysNoSecret(t *testing.T) {
	const fix = "NODETOKEN0042FIXTURE"
	w := watchedWorld(t, twoClouds(t))
	path := GroupInputsPath("sovereign-base-r1")
	kept, _ := w.kv[path]["variables"].(string)
	w.kv[path]["variables"] = `{"join_token":"` + fix + `",` + kept[1:]
	for _, rules := range []string{`["22"]`, `["23"]`} {
		w.listDrift(map[string]string{awsKeyName: driftShow("aws_security_group.main["+fix+"]", `{"ingress":[]}`, `{"ingress":`+rules+`}`)})
		ev, err := w.watch()
		must(t, err)
		said := strings.Join(ev, " ") + w.cms["catalyst/cloud-watch"]["r1"]
		if strings.Contains(said, fix) {
			t.Fatalf("the run says the secret variable: %s", said)
		}
		if !strings.Contains(said, "aws_security_group.main[") {
			t.Fatalf("the resource is not named: %s", said)
		}
	}
}
