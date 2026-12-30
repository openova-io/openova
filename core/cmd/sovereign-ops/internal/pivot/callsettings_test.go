package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
)

// callFix are the settings a call to the fixture's first cloud needs, as its
// bootstrap run holds them: the cloud's own name of the region is not the code
// of the Sovereign's region.
var callFix = map[string]string{settingRegion: "cloud-region-1", settingAPIDomain: "cloud.example.test", settingInsecureTLS: "true"}

// onlyKey is the key of a probe's standard input. A probe of the huawei cloud
// must bring its call settings beside the key, one of another cloud must not.
func onlyKey(t *testing.T, provider string, stdin []byte) map[string]string {
	t.Helper()
	var in struct{ Credentials map[string]string }
	must(t, json.Unmarshal(stdin, &in))
	for name, want := range callFix {
		got, given := in.Credentials[name]
		if provider == "huawei" && got != want {
			t.Errorf("the probe of a huawei key gets %s %q, want %q", name, got, want)
		}
		if provider != "huawei" && given {
			t.Errorf("the probe of a key of %s gets the setting %s", provider, name)
		}
		delete(in.Credentials, name)
	}
	return in.Credentials
}

// realProbe is the provider-identity of this tree, run as the step runs it.
func realProbe(t *testing.T) runner {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "provider-identity")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/provider-identity") // #nosec G204 -- the program of this repository
	cmd.Dir = filepath.Join(repoRoot, "products", "catalyst", "bootstrap", "api")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build provider-identity: %v\n%s", err, out)
	}
	return execRunner{bin: bin}
}

// silentCloud are the variables of a bootstrap run on the huawei cloud at an
// address that answers nothing; without leaves the names out.
func silentCloud(t *testing.T, without ...string) []byte {
	t.Helper()
	vars := map[string]interface{}{"huawei_access_key": bootKey["access_key"], "huawei_secret_key": bootKey["secret_key"],
		"huawei_project_id": bootKey["project_id"], settingAPIDomain: "cloud.invalid", settingInsecureTLS: "false",
		"regions": []map[string]interface{}{{"code": selfFix, "cloud_region": "cloud-region-1", "role": "primary"}}}
	for _, name := range without {
		delete(vars, name)
	}
	b, err := json.Marshal(vars)
	must(t, err)
	return b
}

// packVariables are the names of the variables the repository's pack declares.
func packVariables(t *testing.T, provider string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "infra", "providers", provider, "variables.tf")) // #nosec G304 -- a file of this repository
	must(t, err)
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^variable\s+"([^"]+)"`).FindAllSubmatch(raw, -1) {
		names = append(names, string(m[1]))
	}
	return names
}

// The real provider-identity and the real pack of the huawei cloud: with the
// settings of its bootstrap run the probe sends its request, and a cloud that
// does not answer has refused nothing. Without them it is refused before any
// request, which is no verdict on the key either.
func TestTheRealProbeGetsAsFarAsTheRequest(t *testing.T) {
	probe := realProbe(t)
	pack := filepath.Join(repoRoot, "infra", "providers", "huawei")
	fields, err := packSecretKeys(pack, "huawei")
	must(t, err)
	if got := sortedKeys(fields); !slices.Equal(got, sortedKeys(bootKey)) {
		t.Fatalf("the pack's key has the fields %v, the fixture's %v", got, sortedKeys(bootKey))
	}
	for _, c := range []struct {
		name string
		vars []byte
		want string
	}{
		{"with the settings", silentCloud(t), "no answer"},
		{"without them", silentCloud(t, settingAPIDomain, settingInsecureTLS, "regions"), "no cloud region"},
	} {
		look := func(t *testing.T, err error) {
			t.Helper()
			var refused *ownerwait.KeyRefused
			if !errors.Is(err, ops.ErrTransient) || errors.As(err, &refused) || refusal(err) != "" || !strings.Contains(err.Error(), c.want) {
				t.Errorf("the probe ends with %v, want a transient fault that says %q", err, c.want)
			}
			for _, cut := range append(values(bootKey), "cloud.invalid", "cloud-region-1") {
				if strings.Contains(err.Error(), cut) {
					t.Error("the fault holds a value of the key or a setting of the call")
				}
			}
		}
		t.Run("first cloud, "+c.name, func(t *testing.T) {
			w := newWorld(t, "huawei", "supplied")
			w.addCustody(map[string][]byte{varsName: c.vars})
			_, err := w.runWith(deps{cluster: w, tofu: tofuFake{w}, identity: probe, git: w.git, peer: w.peerLogin, bringUp: w.upRegions(&w.upLog),
				login: func(context.Context) (store, string, error) { return w, baoTokenFix, nil }})
			look(t, err)
			if w.kv[w.ownPath()] != nil || w.status()[ownerwait.KeyRequest] != "" {
				t.Error("a cloud that does not answer has a key stored or asked for")
			}
		})
		t.Run("further cloud, "+c.name, func(t *testing.T) {
			w := newWorld(t, "aws", "supplied")
			p := &pivot{kv: w, red: &redactor{}, d: deps{identity: probe}, work: t.TempDir()}
			p.kit.provider = "aws"
			g := CloudGroup{Name: "r1", Provider: "huawei"}
			boot, own, held, err := p.groupKey(context.Background(), g, pack, c.vars)
			must(t, err)
			_, _, _, err = p.workingKey(context.Background(), g, c.vars, boot, own, held)
			look(t, err)
			if !maps.Equal(own, bootKey) {
				t.Errorf("the key has the fields %v after the probe", sortedKeys(own))
			}
		})
	}
}

// Only the pack whose installation document gives its API address declares it.
// The variables of the other clouds name a region too, and their probes get
// nothing but the key.
func TestOnlyACloudWithItsOwnAddressGetsSettings(t *testing.T) {
	for provider, key := range map[string]map[string]string{"huawei": bootKey, "aws": awsKeyFix, "hetzner": {"hcloud_token": "HCLOUDFIXTURE"}} {
		declared := packVariables(t, provider)
		vars := map[string]interface{}{"region": "elsewhere"}
		for name, v := range map[string]interface{}{settingAPIDomain: callFix[settingAPIDomain], settingInsecureTLS: callFix[settingInsecureTLS],
			"regions": []map[string]string{{"code": selfFix, "cloud_region": callFix[settingRegion]}, {"code": peerID, "cloud_region": "cloud-region-2"}}} {
			if slices.Contains(declared, name) {
				vars[name] = v
			}
		}
		if vars["regions"] == nil {
			t.Fatalf("the pack %s declares no regions", provider)
		}
		raw, err := json.Marshal(vars)
		must(t, err)
		before := maps.Clone(key)
		in, err := ProbeInput(raw, key)
		must(t, err)
		if got := onlyKey(t, provider, in); !maps.Equal(got, key) || !maps.Equal(before, key) {
			t.Errorf("%s: the probe gets the fields %v beside its settings, the key has %v", provider, sortedKeys(got), sortedKeys(key))
		}
	}
	if _, err := ProbeInput([]byte("no JSON"), bootKey); err == nil {
		t.Error("variables that are none are taken")
	}
}
