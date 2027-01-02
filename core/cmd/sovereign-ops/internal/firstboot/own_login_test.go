package firstboot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// addedAfterTheHandOver is a layout's values as the base Workspace renders them
// for a region added after the hand-over, as the ownership-pivot step leaves
// them: SOVEREIGN_CONSUME is local, nothing of the parent is there, and the
// registry login is the one the Sovereign made, its user in the variables.
func addedAfterTheHandOver(t *testing.T, name string) Values {
	t.Helper()
	v := maps.Clone(loadLayout(t, name))
	afterTheHandOver(t, v)
	return v
}

func afterTheHandOver(t *testing.T, v Values) {
	t.Helper()
	raw, err := json.Marshal(v["variables"])
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]any{}
	if err := json.Unmarshal(raw, &vars); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ORIGIN_REGISTRY_HOST", "ORIGIN_PARENT_FQDN", "ORIGIN_PARENT_API_URL", "ORIGIN_PARENT_MODEL_URL", "ORIGIN_PARENT_NOTIFY_URL", "CATALOG_URL"} {
		if vars[k] != nil {
			vars[k] = ""
		}
	}
	vars["SOVEREIGN_CONSUME"], vars["REGISTRY_HOST"], vars["ORIGIN_PROXY_ENDPOINTS_JSON"] = "local", vars["LOCAL_REGISTRY_HOST"], "{}"
	vars["REGISTRY_PULL_USER"] = "robot$own-pull"
	v["variables"] = vars
	v["registry_pull_password"], v["ghcr_pull_user"], v["ghcr_pull_token"] = "SECRET-OWN", "example-bot", "SECRET-OWN"
	v["catalyst_api_url"], v["kubeconfig_bearer_token"], v["kubeconfig_put_block"] = "", "", ""
}

// ownBoot is a fake node of a region added after the hand-over, with the seed
// file the staging step leaves.
func ownBoot(t *testing.T) (*boot, *fakeRunner, *bytes.Buffer) {
	t.Helper()
	b, f, log := newTestBoot(t, "", func(v Values) { afterTheHandOver(t, v) })
	v, err := LoadValues(b.values)
	if err != nil {
		t.Fatal(err)
	}
	seed, _, err := withLogin([]byte("HARBOR_ROBOT_TOKEN=U0VDUkVU\n"), v)
	if err != nil {
		t.Fatal(err)
	}
	put(t, b.root, catalystDir+"/"+seedName, string(seed))
	return b, f, log
}

var address = regexp.MustCompile(`https?://([^/:"' ]+)`)

// The whole first boot of an added region: every file comes through the
// fetcher with no other address to fall back to, no command names a host
// outside the Sovereign, the pull Secret stands before the kit is asked for,
// and no login reaches an argument, the environment or the log.
func TestAnAddedRegionBootsFromItsOwnRegistryAlone(t *testing.T) {
	b, f, log := ownBoot(t)
	// The node has no Flux yet, so the boot fetches its manifests too.
	f.fail = map[string]int{"get crd helmreleases.helm.toolkit.fluxcd.io": 1}
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	var fetched []string
	secret, source := -1, -1
	for i, c := range append(f.cmds, f.started...) {
		line := c.Name + " " + strings.Join(append(c.Args, c.Env...), " ")
		for _, m := range address.FindAllStringSubmatch(line, -1) {
			t.Errorf("a command asks %s: %s %s", m[1], c.Name, strings.Join(c.Args, " "))
		}
		if strings.Contains(line, "SECRET-OWN") || strings.Contains(line, "robot$own-pull") {
			t.Errorf("the login is in the line of %s", c.Name)
		}
		if c.Name == "sh" && len(c.Args) > 1 && strings.HasSuffix(c.Args[0], "/oci_fetch") {
			if len(c.Args) != 4 {
				t.Errorf("oci_fetch got %d arguments, want name, tag and file alone", len(c.Args)-1)
			}
			fetched = append(fetched, c.Args[1]+":"+c.Args[2])
		}
		if bytes.Contains(c.Stdin, []byte("name: ghcr-pull\n")) {
			secret = i
			login := regexp.MustCompile(`\.dockerconfigjson: "([^"]+)"`).FindSubmatch(c.Stdin)
			if login == nil {
				t.Fatal("the pull Secret holds no login")
			}
			doc, _ := base64.StdEncoding.DecodeString(string(login[1]))
			own := b.v.Vars()["LOCAL_REGISTRY_HOST"]
			for _, host := range []string{own, "ghcr.io/openova-io/openova"} {
				if !strings.Contains(string(doc), `"`+host+`":{"auth":`) {
					t.Errorf("the pull Secret has no login for %s", host)
				}
			}
			if strings.Contains(string(doc), `"ghcr.io":`) {
				t.Error("the own login is given to another registry")
			}
		}
		if strings.HasSuffix(line, "/flux-bootstrap.yaml") && source < 0 {
			source = i
		}
	}
	k3s := strings.ReplaceAll(b.v.Str("k3s_version"), "+", "-")
	want := []string{"k3s:" + k3s, "k3s-install:" + k3s, "gateway-api-experimental-install:v1.6.1", "helm:v3.18.4", "cilium-chart:1.20.4", "flux-install:v2.8.8"}
	slices.Sort(fetched)
	slices.Sort(want)
	if !slices.Equal(fetched, want) {
		t.Errorf("fetched %v, want %v", fetched, want)
	}
	if secret < 0 || source < 0 || secret > source {
		t.Errorf("the pull Secret is command %d, the kit's source command %d", secret, source)
	}
	if strings.Contains(log.String(), "SECRET-OWN") || strings.Contains(log.String(), "robot$own-pull") {
		t.Error("the login is in the log")
	}
}

// Values that consume the own registry without its login are refused before the
// machine changes anything, and the message holds no value.
func TestAnAddedRegionWithoutALoginIsRefused(t *testing.T) {
	for name, drop := range map[string]func(Values){
		"no user":     func(v Values) { delete(v["variables"].(map[string]any), "REGISTRY_PULL_USER") },
		"no password": func(v Values) { v["registry_pull_password"] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			b, f, log := newTestBoot(t, "", func(v Values) { afterTheHandOver(t, v); drop(v) })
			_, err := runBoot(context.Background(), b, "v1")
			if err == nil || !strings.Contains(err.Error(), "variables.REGISTRY_PULL_USER") || strings.Contains(err.Error()+log.String(), "SECRET-OWN") {
				t.Errorf("the boot gave %v", err)
			}
			if len(f.cmds) != 0 {
				t.Errorf("%d commands ran", len(f.cmds))
			}
			if doc, err := renderRegistries(b.v); err != nil || strings.Contains(doc, "SECRET-OWN") {
				t.Errorf("a password without its user is written (%v)", err)
			}
		})
	}
}

// The own registry down: a fetch that fails stops the step, and the next try
// asks the same registry again.
func TestAnAddedRegionWaitsForItsOwnRegistry(t *testing.T) {
	b, f, log := ownBoot(t)
	f.fail["/usr/local/bin/k3s"] = 3
	if _, err := runBoot(context.Background(), b, "v1"); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	for _, c := range f.cmds {
		if line := c.Name + " " + strings.Join(c.Args, " "); address.MatchString(line) {
			t.Errorf("another address is asked: %s", line)
		}
	}
}

// The log names the document a machine booted: a release, a mode and a digest
// that differs with the document.
func TestTheLogNamesTheDocument(t *testing.T) {
	lines := map[string]bool{}
	for _, release := range []string{"1.4.0", "1.5.0"} {
		b, _, log := newTestBoot(t, "", func(v Values) { v["variables"].(map[string]any)["RELEASE_VERSION"] = release })
		data, err := os.ReadFile(b.values)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runBoot(context.Background(), b, "v1"); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("first-boot document: release %s, consume origin, sha256 %x", release, sha256.Sum256(data))
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
		lines[want] = true
	}
	if len(lines) != 2 {
		t.Error("two documents have one line")
	}
}

// The pull Secret the first boot makes is the one the kit makes.
func TestThePullSecretIsTheKits(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "clusters/_template/bootstrap-secrets/ghcr-pull.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kit, own map[string]any
	if err := yaml.Unmarshal(data, &kit); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(fmt.Sprintf(ownPullManifest, pullNamespaces, "x")), &own); err != nil {
		t.Fatal(err)
	}
	delete(kit, "data")
	delete(own, "data")
	if !reflect.DeepEqual(kit, own) {
		t.Errorf("the kit's Secret is\n%v\nthe first boot's\n%v", kit, own)
	}
}

// The first machine of a region added after the hand-over has a login for the
// Sovereign's own registry: in the node's registry file and in the kit's seed.
func TestAnAddedRegionHasALoginForItsOwnRegistry(t *testing.T) {
	for _, name := range layouts(t) {
		t.Run(name, func(t *testing.T) {
			v := addedAfterTheHandOver(t, name)
			own := v.Vars()["LOCAL_REGISTRY_HOST"]
			if own == "" {
				t.Fatal("the layout names no own registry")
			}
			doc, err := renderRegistries(v)
			if err != nil {
				t.Fatal(err)
			}
			var file struct {
				Configs map[string]any `json:"configs"`
			}
			if err := json.Unmarshal([]byte(doc), &file); err != nil {
				t.Fatal(err)
			}
			if file.Configs[own] == nil {
				t.Errorf("registries.yaml has %d logins, none for the own registry", len(file.Configs))
			}

			seed, _, err := withLogin(nil, v)
			if err != nil {
				t.Fatal(err)
			}
			config, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(seed)), loginVariable+"="))
			if err != nil {
				t.Fatal(err)
			}
			var login struct {
				Auths map[string]any `json:"auths"`
			}
			if err := json.Unmarshal(config, &login); err != nil {
				t.Fatal(err)
			}
			if login.Auths[own] == nil {
				t.Errorf("the seed's pull login has %d hosts, none is the own registry", len(login.Auths))
			}

			kit, err := renderFlux(v)
			if err != nil {
				t.Fatal(err)
			}
			source, _, _ := strings.Cut(kit, "\n---\n")
			if !strings.Contains(source, "oci://"+own+"/") {
				t.Error("the kit's source is not the own registry")
			}
			if !strings.Contains(source, "secretRef: {name: ghcr-pull}") && !strings.Contains(source, "\n  secretRef:") {
				t.Error("the kit's source names no login, and the own registry keeps the kit in a private project")
			}
		})
	}
}
