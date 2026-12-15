package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// SOV-810: a mothership with a variables document of its own (the ConfigMap
// flux-system/sovereign-variables, contract C5) serves its children from its
// own registry and installs the OpenTofu providers of a run from its own
// mirror. A parent without one keeps today's values.

// The tests of this package run as a parent without a document, the reader
// both binaries wire on a cluster without the ConfigMap; a test that needs
// another reader sets it with withOwnVariables.
func init() { OwnVariables = noDocument }

const (
	ownRegistry    = "registry.t07.omani.works"
	parentRegistry = "registry.t06.omani.works"
	ownAPIURL      = "https://console.t07.omani.works/sovereign"
)

// ownDocument is the variables document of the parent t07.omani.works with
// the mode mode, before its cutover (SOVEREIGN_CONSUME origin): it consumes
// from the registry of its own parent, parentRegistry (REGISTRY_HOST and
// ORIGIN_REGISTRY_HOST), and its own registry, the one it serves to a child,
// is ownRegistry (LOCAL_REGISTRY_HOST). The two differ, so a test sees which
// of them a value names. Its charts path and one proxy project differ from the
// values legacyOwnVariables names, so a test sees which of the two a child
// received.
func ownDocument(t *testing.T, mode string) upstream.Variables {
	t.Helper()
	_, legacy, err := legacyOwnVariables("https://console.t06.omani.works/sovereign")
	if err != nil {
		t.Fatal(err)
	}
	legacy.LocalRegistryHost = parentRegistry
	v := upstream.Served("t06.omani.works", legacy)
	v.Mode = mode
	v.LocalRegistryHost = ownRegistry
	v.K3sVersion = moduleK3sVersion
	v.MailMode = "local"
	v.CloudCredentialMode = "supplied"
	v.PathCharts = "charts-t07"
	v.ProxyProjects["registry.k8s.io"] = "k8s-mirror"
	got, err := upstream.FromMap(v.ToMap())
	if err != nil {
		t.Fatalf("the document of the parent breaks contract C5: %v", err)
	}
	if got.Consume != "origin" || got.RegistryHost != parentRegistry || got.LocalRegistryHost != ownRegistry {
		t.Fatalf("the document of the parent: SOVEREIGN_CONSUME %q, REGISTRY_HOST %q, LOCAL_REGISTRY_HOST %q", got.Consume, got.RegistryHost, got.LocalRegistryHost)
	}
	return got
}

// withOwnVariables makes read the OwnVariables of the test, and the folder of
// the secrets area a new folder, holding the pull credential file when pull
// is true. It returns that folder.
func withOwnVariables(t *testing.T, read func(context.Context) (upstream.Variables, bool, error), pull bool) string {
	t.Helper()
	was, wasDir := OwnVariables, CloudCredentialsDir()
	t.Cleanup(func() {
		OwnVariables = was
		SetCloudCredentialsDir(wasDir)
	})
	OwnVariables = read
	dir := t.TempDir()
	SetCloudCredentialsDir(dir)
	if pull {
		if err := os.WriteFile(filepath.Join(dir, RegistryPullConfigFile), []byte(`{"auths":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// document is an OwnVariables that reads the document v.
func document(v upstream.Variables) func(context.Context) (upstream.Variables, bool, error) {
	return func(context.Context) (upstream.Variables, bool, error) { return v, true, nil }
}

// noDocument is the OwnVariables of a parent without the ConfigMap.
func noDocument(context.Context) (upstream.Variables, bool, error) {
	return upstream.Variables{}, false, nil
}

func unreadable(context.Context) (upstream.Variables, bool, error) {
	return upstream.Variables{}, false, errors.New("the API server is not reachable")
}

// counted is an OwnVariables that counts its reads in reads: the first read
// gives what first gives, every later one what then gives.
func counted(reads *int, first, then func(context.Context) (upstream.Variables, bool, error)) func(context.Context) (upstream.Variables, bool, error) {
	return func(ctx context.Context) (upstream.Variables, bool, error) {
		*reads++
		if *reads == 1 {
			return first(ctx)
		}
		return then(ctx)
	}
}

// endpointsOf is ORIGIN_PROXY_ENDPOINTS_JSON of doc.
func endpointsOf(t *testing.T, doc map[string]string) map[string]string {
	t.Helper()
	var endpoints map[string]string
	if err := json.Unmarshal([]byte(doc["ORIGIN_PROXY_ENDPOINTS_JSON"]), &endpoints); err != nil {
		t.Fatalf("ORIGIN_PROXY_ENDPOINTS_JSON: %v", err)
	}
	return endpoints
}

// configOf is the value of TF_CLI_CONFIG_FILE in the environment file env.
func configOf(env []byte) string {
	var config string
	for _, line := range strings.Split(string(env), "\n") {
		if value, ok := strings.CutPrefix(line, "TF_CLI_CONFIG_FILE="); ok {
			config = value
		}
	}
	return config
}

// A mothership with a document of its own serves its own registry, paths and
// proxy projects to a child, whatever origin address its provider names.
func TestMothershipMode_ChildVariablesFromOwnDocument(t *testing.T) {
	withOwnVariables(t, document(ownDocument(t, "mothership")), false)
	OriginRegistryByProvider["nearcloud"] = "http://registry.nearcloud.example:5000"
	t.Cleanup(func() { delete(OriginRegistryByProvider, "nearcloud") })

	req := Request{SovereignFQDN: "t31.omani.works", Provider: "nearcloud"}
	doc, err := childVariables(req, ownAPIURL)
	if err != nil {
		t.Fatalf("childVariables: %v", err)
	}
	checkVariablesDocument(t, "the child of a mothership with a document", doc, req.SovereignFQDN)
	for key, want := range map[string]string{
		"SOVEREIGN_CONSUME":      "origin",
		"REGISTRY_HOST":          ownRegistry,
		"ORIGIN_REGISTRY_HOST":   ownRegistry,
		"ORIGIN_REGISTRY_SCHEME": "https",
		"LOCAL_REGISTRY_HOST":    "registry.t31.omani.works",
		"REGISTRY_PATH_CHARTS":   "charts-t07",
		"ORIGIN_PARENT_FQDN":     "t07.omani.works",
		"ORIGIN_PARENT_API_URL":  ownAPIURL,
	} {
		if doc[key] != want {
			t.Errorf("%s = %q, want %q", key, doc[key], want)
		}
	}
	var projects map[string]string
	if err := json.Unmarshal([]byte(doc["REGISTRY_PROXY_PROJECTS_JSON"]), &projects); err != nil {
		t.Fatal(err)
	}
	if projects["registry.k8s.io"] != "k8s-mirror" {
		t.Errorf("REGISTRY_PROXY_PROJECTS_JSON = %v, want the parent's project k8s-mirror for registry.k8s.io", projects)
	}
	want := map[string]string{}
	for name := range projects {
		want[name] = "https://" + ownRegistry
	}
	want["xpkg.upbound.io"] = "https://xpkg.upbound.io"
	if endpoints := endpointsOf(t, doc); !reflect.DeepEqual(endpoints, want) {
		t.Errorf("ORIGIN_PROXY_ENDPOINTS_JSON = %v, want %v", endpoints, want)
	}
}

// A parent without a document (every mothership installed before contract
// C5) serves what it serves today, exactly; a parent whose document says
// another mode provisions nothing; a reader not wired, or a document that
// cannot be read, refuses the create with the cause.
func TestMothershipMode_ChildVariablesWithoutADocument(t *testing.T) {
	req := Request{SovereignFQDN: "t31.omani.works", Provider: "nearcloud"}
	withOwnVariables(t, nil, false)
	if _, err := childVariables(req, ownAPIURL); !errors.Is(err, ErrOwnVariablesNotWired) {
		t.Errorf("a reader not wired: err %v, want ErrOwnVariablesNotWired", err)
	}

	OwnVariables = noDocument
	doc, err := childVariables(req, ownAPIURL)
	if err != nil {
		t.Fatalf("an absent ConfigMap: %v", err)
	}
	if doc["REGISTRY_HOST"] != "ghcr.io" {
		t.Errorf("REGISTRY_HOST = %q, want today's ghcr.io", doc["REGISTRY_HOST"])
	}
	// Today's ORIGIN_PROXY_ENDPOINTS_JSON, name by name: every proxy name from
	// harbor.openova.io, xpkg.upbound.io from itself.
	const harbor = "https://harbor.openova.io"
	want := map[string]string{
		"docker.io":            harbor,
		"registry-1.docker.io": harbor,
		"quay.io":              harbor,
		"gcr.io":               harbor,
		"registry.k8s.io":      harbor,
		"ghcr.io":              harbor,
		"harbor.openova.io":    harbor,
		"xpkg.upbound.io":      "https://xpkg.upbound.io",
	}
	if endpoints := endpointsOf(t, doc); !reflect.DeepEqual(endpoints, want) {
		t.Errorf("ORIGIN_PROXY_ENDPOINTS_JSON = %v, want today's %v", endpoints, want)
	}

	OwnVariables = document(ownDocument(t, "sovereign"))
	if _, err := childVariables(req, ownAPIURL); !errors.Is(err, ErrNotAMothership) || !strings.Contains(err.Error(), `SOVEREIGN_MODE is "sovereign"`) {
		t.Errorf("a parent in mode sovereign: err %v, want ErrNotAMothership naming SOVEREIGN_MODE and its value", err)
	}
	OwnVariables = unreadable
	if _, err := childVariables(req, ownAPIURL); err == nil || !strings.Contains(err.Error(), "the API server is not reachable") {
		t.Errorf("an unreadable document: err %v, want the create refused with the cause", err)
	}
}

// The CLI configuration installs every provider of registry.opentofu.org from
// the mirror of the registry the parent consumes from (REGISTRY_HOST: its own
// parent's before its cutover, its own after it), with the pull credential of
// the file it names.
func TestMothershipMode_TofuCLIConfig(t *testing.T) {
	own := ownDocument(t, "mothership")
	own.PathTofuProviders = "/tofu-providers/"
	if after := tofuCLIConfig(own.Flipped(), "/p"); !strings.Contains(after, `"`+ownRegistry+`/tofu-providers/${namespace}/${type}"`) {
		t.Errorf("tofuCLIConfig after the cutover names another registry than %s:\n%s", ownRegistry, after)
	}
	got := tofuCLIConfig(own, "/var/run/secrets/openova/registry-pull-config.json")
	want := `provider_installation {
  oci_mirror {
    repository_template = "registry.t06.omani.works/tofu-providers/${namespace}/${type}"
    include             = ["registry.opentofu.org/*/*"]
  }
}

oci_default_credentials {
  docker_style_config_files = ["/var/run/secrets/openova/registry-pull-config.json"]
}
`
	if got != want {
		t.Errorf("tofuCLIConfig:\n%s\nwant:\n%s", got, want)
	}
	file, diags := hclsyntax.ParseConfig([]byte(got), tofuCLIConfigFile, hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("not HCL: %v", diags)
	}
	var blocks []string
	for _, b := range file.Body.(*hclsyntax.Body).Blocks {
		blocks = append(blocks, b.Type)
	}
	if !reflect.DeepEqual(blocks, []string{"provider_installation", "oci_default_credentials"}) {
		t.Errorf("blocks %v", blocks)
	}
}

// tofuCLIConfigEnv writes the configuration into the folder of the run, or
// returns nothing without a document, and refuses a run it cannot point at the
// parent's own mirror.
func TestMothershipMode_TofuCLIConfigEnv(t *testing.T) {
	// The folder of the run and the secrets area are given as relative paths:
	// tofu runs in the folder of the run, so the entry and the credential file
	// the configuration names must be absolute.
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	own := ownDocument(t, "mothership")
	withOwnVariables(t, document(own), false)
	for _, folder := range []string{"secrets", "run"} {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join("secrets", RegistryPullConfigFile), []byte(`{"auths":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	SetCloudCredentialsDir("secrets")
	entry, err := tofuCLIConfigEnv(own, true, "run")
	path := filepath.Join(wd, "run", tofuCLIConfigFile)
	if err != nil || entry != "TF_CLI_CONFIG_FILE="+path {
		t.Fatalf("entry %q, err %v, want TF_CLI_CONFIG_FILE=%s", entry, err, path)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the configuration file: %v, %v", info, err)
	}
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil || string(text) != tofuCLIConfig(own, filepath.Join(wd, "secrets", RegistryPullConfigFile)) {
		t.Errorf("the configuration file holds\n%s\nerr %v", text, err)
	}

	// Only a document of mode mothership turns the configuration on: without
	// one, or with a Sovereign's, the image's configuration stays. A host of
	// spaces is no host, and a path of slashes and spaces is no path.
	spaces, noPath, slashes := own, own, own
	spaces.RegistryHost = "   "
	noPath.PathTofuProviders = ""
	slashes.PathTofuProviders = " /// "
	for name, tc := range map[string]struct {
		own       upstream.Variables
		found     bool
		pull      bool
		written   bool
		wantError string
	}{
		"no document":                {found: false, pull: true},
		"no pull credential":         {own: own, found: true, wantError: "the pull credential of " + parentRegistry},
		"a document with no host":    {own: upstream.Variables{Mode: "mothership", LocalRegistryHost: ownRegistry}, found: true, pull: true, wantError: "names no REGISTRY_HOST"},
		"a host of spaces":           {own: spaces, found: true, pull: true, wantError: "names no REGISTRY_HOST"},
		"no providers path":          {own: noPath, found: true, pull: true, wantError: "names no REGISTRY_PATH_TOFU_PROVIDERS"},
		"a providers path of /":      {own: slashes, found: true, pull: true, wantError: "names no REGISTRY_PATH_TOFU_PROVIDERS"},
		"a document of a Sovereign":  {own: ownDocument(t, "sovereign"), found: true, pull: true},
		"a document of a mothership": {own: own, found: true, pull: true, written: true},
	} {
		t.Run(name, func(t *testing.T) {
			withOwnVariables(t, noDocument, tc.pull)
			dir := t.TempDir()
			entry, err := tofuCLIConfigEnv(tc.own, tc.found, dir)
			_, statErr := os.Stat(filepath.Join(dir, tofuCLIConfigFile))
			switch {
			case tc.wantError != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || entry != "" || statErr == nil {
					t.Errorf("entry %q, err %v, file written %t: want an error naming %q and no file", entry, err, statErr == nil, tc.wantError)
				}
			case tc.written:
				if err != nil || entry != "TF_CLI_CONFIG_FILE="+filepath.Join(dir, tofuCLIConfigFile) || statErr != nil {
					t.Errorf("entry %q, err %v, file: %v: want the entry and the file", entry, err, statErr)
				}
			default:
				if err != nil || entry != "" || statErr == nil {
					t.Errorf("entry %q, err %v, file written %t: want no entry and no file", entry, err, statErr == nil)
				}
			}
		})
	}
}

// runTofu gives tofu the parent's configuration in place of the image's, keeps
// the image's without a document, and runs no tofu when it cannot point the run
// at the parent's own mirror. After the parent's cutover (the flipped
// document) the configuration names its own registry.
func TestMothershipMode_RunTofuUsesTheOwnMirror(t *testing.T) {
	bin := t.TempDir()
	seen := filepath.Join(bin, "seen")
	copied := filepath.Join(bin, "config")
	writeScript(t, filepath.Join(bin, "tofu"), "#!/bin/sh\nprintf '%s' \"$TF_CLI_CONFIG_FILE\" > '"+seen+"'\n"+
		"[ -f \"$TF_CLI_CONFIG_FILE\" ] && cp \"$TF_CLI_CONFIG_FILE\" '"+copied+"'\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const image = "/etc/opentofu/cli/.tofurc"
	t.Setenv("TF_CLI_CONFIG_FILE", image)
	emit := func(string, string, string) {}
	flipped := ownDocument(t, "mothership").Flipped()

	for name, tc := range map[string]struct {
		own     upstream.Variables
		found   bool
		pull    bool
		want    string // "" = tofu does not run
		wantErr string
	}{
		"a mothership with a document":       {ownDocument(t, "mothership"), true, true, tofuCLIConfigFile, ""},
		"a mothership after its cutover":     {flipped, true, true, tofuCLIConfigFile, ""},
		"a mothership without its pull file": {ownDocument(t, "mothership"), true, false, "", "the pull credential of " + parentRegistry},
		"a parent without a document":        {upstream.Variables{}, false, true, image, ""},
		"a Sovereign's document":             {ownDocument(t, "sovereign"), true, true, image, ""},
	} {
		t.Run(name, func(t *testing.T) {
			secrets := withOwnVariables(t, noDocument, tc.pull)
			for _, f := range []string{seen, copied} {
				if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			p := &Provisioner{ownDoc: tc.own, ownDocFound: tc.found}
			err := p.runTofu(context.Background(), dir, []string{"init"}, emit)
			got, readErr := os.ReadFile(filepath.Clean(seen))
			switch tc.want {
			case "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || readErr == nil {
					t.Errorf("err %v, tofu ran %t: want no tofu and an error naming %q", err, readErr == nil, tc.wantErr)
				}
			case image:
				if err != nil || readErr != nil || string(got) != image {
					t.Errorf("err %v, TF_CLI_CONFIG_FILE %q, want the image's %s", err, got, image)
				}
			default:
				if err != nil || readErr != nil || string(got) != filepath.Join(dir, tofuCLIConfigFile) {
					t.Errorf("err %v, TF_CLI_CONFIG_FILE %q, want the configuration of the run in %s", err, got, dir)
				}
				text, err := os.ReadFile(filepath.Clean(copied))
				if err != nil || string(text) != tofuCLIConfig(tc.own, filepath.Join(secrets, RegistryPullConfigFile)) {
					t.Errorf("the configuration tofu read: err %v\n%s", err, text)
				}
				if strings.Contains(name, "cutover") && !strings.Contains(string(text), `"`+ownRegistry+`/`) {
					t.Errorf("after the cutover the configuration names another registry than %s:\n%s", ownRegistry, text)
				}
			}
		})
	}
}

// A create on a mothership with a document of its own reads it once: tofu
// init, plan, apply and output run with the configuration of the mirror of the
// registry the parent consumes from, the file in the folder of the run, and
// the child's variables name the parent's own registry. Every later read fails,
// so a second read anywhere in the run would fail it; a create that passes on
// the handler's read reads nothing.
func TestMothershipMode_ProvisionOneReadInstallsFromTheOwnMirror(t *testing.T) {
	tofu := fakeTofuEnv(t)
	writeScript(t, filepath.Join(tofu, "tofu"), "#!/bin/sh\nenv > '"+tofu+"'/env.$1\n"+
		"[ -f \"$TF_CLI_CONFIG_FILE\" ] && cp \"$TF_CLI_CONFIG_FILE\" '"+tofu+"'/config.$1\n[ \"$1\" = output ] && echo '{}'\nexit 0\n")
	own := ownDocument(t, "mothership")
	t.Setenv("CATALYST_API_PUBLIC_URL", ownAPIURL)
	t.Setenv("TF_CLI_CONFIG_FILE", "/etc/opentofu/cli/.tofurc")

	for name, passedOn := range map[string]bool{"a retry reads once": false, "a create passes on the handler's read": true} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			secrets := withOwnVariables(t, counted(&reads, document(own), unreadable), true)
			req := mintedRequest()
			req.CloudCredentialMode = CredentialModeSupplied
			want := 1
			if passedOn {
				req.OwnDoc, want = &OwnDocResult{Own: own, Found: true}, 0
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			p := &Provisioner{WorkDir: t.TempDir(), ModulePath: filepath.Join(ProvidersDir, "hetzner"), IdentityRun: (&fakeIdentity{}).run}
			_, err := p.Provision(ctx, req, make(chan Event, 4096))
			if err != nil {
				t.Fatalf("Provision: %v", err)
			}
			if reads != want {
				t.Errorf("Provision read the document %d times, want %d", reads, want)
			}
			config := filepath.Join(p.WorkDir, req.workdirKey(), tofuCLIConfigFile)
			for _, verb := range []string{"init", "plan", "apply", "output"} {
				env, err := os.ReadFile(filepath.Clean(filepath.Join(tofu, "env."+verb)))
				if err != nil {
					t.Fatalf("tofu %s did not run: %v", verb, err)
				}
				if got := configOf(env); got != config {
					t.Errorf("tofu %s ran with TF_CLI_CONFIG_FILE=%q, want %s", verb, got, config)
				}
				text, err := os.ReadFile(filepath.Clean(filepath.Join(tofu, "config."+verb)))
				if err != nil || string(text) != tofuCLIConfig(own, filepath.Join(secrets, RegistryPullConfigFile)) {
					t.Errorf("the configuration of tofu %s: err %v\n%s", verb, err, text)
				}
				if err := os.Remove(filepath.Join(tofu, "config."+verb)); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := os.ReadFile(filepath.Clean(filepath.Join(p.WorkDir, req.workdirKey(), "tofu.auto.tfvars.json")))
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				Variables map[string]string `json:"variables"`
			}
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatalf("the variables: %v\n%s", err, raw)
			}
			if parsed.Variables["REGISTRY_HOST"] != ownRegistry || parsed.Variables["ORIGIN_PARENT_FQDN"] != "t07.omani.works" {
				t.Errorf("REGISTRY_HOST %q, ORIGIN_PARENT_FQDN %q", parsed.Variables["REGISTRY_HOST"], parsed.Variables["ORIGIN_PARENT_FQDN"])
			}
		})
	}

	// The create of a parent whose document cannot be read runs no tofu.
	withOwnVariables(t, unreadable, true)
	if err := os.Remove(filepath.Join(tofu, "env.init")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := provision(t, mintedRequest(), &fakeIdentity{}); err == nil || !strings.Contains(err.Error(), "the API server is not reachable") {
		t.Errorf("Provision with an unreadable document: err %v, want the cause", err)
	}
	if _, err := os.Stat(filepath.Join(tofu, "env.init")); err == nil {
		t.Error("Provision with an unreadable document ran tofu init")
	}
}

// A destroy reads the document once, before anything else: an unreadable one
// destroys nothing, and tofu init and destroy run with the one configuration.
func TestMothershipMode_DestroyOneRead(t *testing.T) {
	t.Setenv("CATALYST_MODEL_GATEWAY_URL", "")
	withParent(t, "", testInstallation)
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "tofu"), "#!/bin/sh\necho \"$1\" >> '"+bin+"'/verbs\n"+
		"[ -f \"$TF_CLI_CONFIG_FILE\" ] && cp \"$TF_CLI_CONFIG_FILE\" '"+bin+"'/config.$1\nexit 0\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	module, err := filepath.Abs(filepath.Join(ProvidersDir, "huawei"))
	if err != nil {
		t.Fatal(err)
	}
	own := ownDocument(t, "mothership")
	kept := func(t *testing.T) (string, Request) {
		req := huaweiValidBase()
		req.Regions, req.DeploymentID = nil, "0123456789abcdef"
		work := t.TempDir()
		dir := filepath.Join(work, req.workdirKey())
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body := `{"catalyst_api_url":"https://console.parent.example.test/sovereign","regions":[{"code":"a","cloud_region":"region-1","availability_zone":""}],"variables":{}}`
		if err := os.WriteFile(filepath.Join(dir, "tofu.auto.tfvars.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return work, req
	}

	t.Run("an unreadable document destroys nothing", func(t *testing.T) {
		withOwnVariables(t, unreadable, true)
		work, req := kept(t)
		err := (&Provisioner{WorkDir: work, ModulePath: module}).Destroy(context.Background(), req, make(chan Event, 256))
		if err == nil || !strings.Contains(err.Error(), "the API server is not reachable") {
			t.Errorf("Destroy = %v, want the cause", err)
		}
		if _, err := os.Stat(filepath.Join(bin, "verbs")); err == nil {
			t.Error("Destroy with an unreadable document ran tofu")
		}
	})
	t.Run("no workdir", func(t *testing.T) {
		reads := 0
		withOwnVariables(t, counted(&reads, document(own), unreadable), true)
		req := huaweiValidBase()
		req.DeploymentID = "0123456789abcdef"
		if err := (&Provisioner{WorkDir: t.TempDir(), ModulePath: module}).Destroy(context.Background(), req, make(chan Event, 256)); err != nil || reads != 1 {
			t.Errorf("Destroy = %v after %d reads, want nil after 1", err, reads)
		}
	})
	t.Run("a kept workdir", func(t *testing.T) {
		reads := 0
		secrets := withOwnVariables(t, counted(&reads, document(own), unreadable), true)
		work, req := kept(t)
		if err := (&Provisioner{WorkDir: work, ModulePath: module}).Destroy(context.Background(), req, make(chan Event, 256)); err != nil {
			t.Fatalf("Destroy: %v", err)
		}
		if reads != 1 {
			t.Errorf("Destroy read the document %d times, want 1", reads)
		}
		want := tofuCLIConfig(own, filepath.Join(secrets, RegistryPullConfigFile))
		for _, verb := range []string{"init", "destroy"} {
			if text, err := os.ReadFile(filepath.Clean(filepath.Join(bin, "config."+verb))); err != nil || string(text) != want {
				t.Errorf("the configuration of tofu %s: err %v\n%s", verb, err, text)
			}
		}
	})
}

// ReadOwnVariables reads the ConfigMap flux-system/sovereign-variables: an
// absent ConfigMap is no document; no client, a failed read or a document
// that breaks the contract is an error.
func TestMothershipMode_ReadOwnVariables(t *testing.T) {
	own := ownDocument(t, "mothership")
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name},
		Data:       own.ToMap(),
	}
	got, ok, err := ReadOwnVariables(fake.NewSimpleClientset(cm))(context.Background())
	if err != nil || !ok || !reflect.DeepEqual(got.ToMap(), own.ToMap()) {
		t.Errorf("a ConfigMap: found %t, err %v, document %v", ok, err, got.ToMap())
	}
	if _, ok, err := ReadOwnVariables(fake.NewSimpleClientset())(context.Background()); ok || err != nil {
		t.Errorf("no ConfigMap: found %t, err %v, want no document and no error", ok, err)
	}
	if _, ok, err := ReadOwnVariables(nil)(context.Background()); ok || err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("no client: found %t, err %v, want an error", ok, err)
	}
	var typed *fake.Clientset
	if _, ok, err := ReadOwnVariables(typed)(context.Background()); ok || err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("typed nil client: found %t, err %v, want an error", ok, err)
	}
	failing := fake.NewSimpleClientset(cm)
	failing.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	if _, ok, err := ReadOwnVariables(failing)(context.Background()); ok || err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("a failed read: found %t, err %v, want the error", ok, err)
	}
	bad := cm.DeepCopy()
	bad.Data["SOVEREIGN_MODE"] = "bogus"
	if _, ok, err := ReadOwnVariables(fake.NewSimpleClientset(bad))(context.Background()); ok || err == nil || !strings.Contains(err.Error(), "SOVEREIGN_MODE") {
		t.Errorf("a document that breaks the contract: found %t, err %v, want an error naming SOVEREIGN_MODE", ok, err)
	}
}

// WireOwnVariables wires the reader of the client it is given, the in-cluster
// client of the binary: with a fake client holding the ConfigMap the wired
// reader reads the document; a nil client or a typed nil one is refused and
// leaves the reader unwired.
func TestMothershipMode_WireOwnVariables(t *testing.T) {
	own := ownDocument(t, "mothership")
	withOwnVariables(t, noDocument, false)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: upstream.Namespace, Name: upstream.Name},
		Data:       own.ToMap(),
	}
	if err := WireOwnVariables(fake.NewSimpleClientset(cm)); err != nil {
		t.Fatalf("WireOwnVariables: %v", err)
	}
	got, found, err := ReadParentDocument(context.Background())
	if err != nil || !found || !reflect.DeepEqual(got.ToMap(), own.ToMap()) {
		t.Errorf("the wired reader: found %t, err %v, document %v", found, err, got.ToMap())
	}
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrOwnVariablesNotWired) || !strings.Contains(err.Error(), upstream.Namespace+"/"+upstream.Name) || OwnVariables != nil {
			t.Errorf("%s: err %v, reader wired %t: want ErrOwnVariablesNotWired naming the ConfigMap and no reader", name, err, OwnVariables != nil)
		}
	}
	OwnVariables = noDocument
	refused("a nil client", WireOwnVariables(nil))
	OwnVariables = noDocument
	var typed *fake.Clientset
	refused("a typed nil client", WireOwnVariables(typed))
}

// A read of the document is bounded by exactly ownVariablesTimeout from the
// clock, under the caller's ctx: a value of the caller reaches the reader, a
// cancel of the caller cancels the read, and a reader not wired is an error.
func TestMothershipMode_ReadOwnVariablesIsBounded(t *testing.T) {
	fixed := time.Date(2100, 1, 1, 9, 0, 0, 0, time.UTC)
	was := ownVariablesNow
	t.Cleanup(func() { ownVariablesNow = was })
	ownVariablesNow = func() time.Time { return fixed }
	type ctxKey struct{}
	var deadline time.Time
	var bounded bool
	var value any
	var cause error
	withOwnVariables(t, func(ctx context.Context) (upstream.Variables, bool, error) {
		deadline, bounded = ctx.Deadline()
		value, cause = ctx.Value(ctxKey{}), ctx.Err()
		return upstream.Variables{}, false, nil
	}, false)

	caller := context.WithValue(context.Background(), ctxKey{}, "the caller")
	if _, _, err := ReadParentDocument(caller); err != nil || !bounded || !deadline.Equal(fixed.Add(10*time.Second)) {
		t.Errorf("err %v, bounded %t, deadline %s: want %s", err, bounded, deadline, fixed.Add(10*time.Second))
	}
	if value != "the caller" {
		t.Errorf("the reader's ctx holds %v, want the caller's value", value)
	}
	canceled, cancel := context.WithCancel(caller)
	cancel()
	if _, _, err := ReadParentDocument(canceled); err != nil || !errors.Is(cause, context.Canceled) {
		t.Errorf("a canceled caller: err %v, the reader's ctx %v, want context.Canceled", err, cause)
	}
	OwnVariables = nil
	if _, found, err := ReadParentDocument(caller); !errors.Is(err, ErrOwnVariablesNotWired) || found {
		t.Errorf("a reader not wired: found %t, err %v, want ErrOwnVariablesNotWired", found, err)
	}
}

// B1: the decisions of a create come from the one read passed on in OwnDoc. No
// read passed on, or a read that failed, refuses the create; the retry with the
// document readable decides a delegated zone and local Organization names, and
// the two decisions agree. The decisions read nothing themselves.
func TestMothershipMode_DecideRefusesAFailedRead(t *testing.T) {
	t.Setenv("CATALYST_API_PUBLIC_URL", ownAPIURL)
	reads := 0
	own := ownDocument(t, "mothership")
	withOwnVariables(t, counted(&reads, unreadable, document(own)), false)
	req := Request{SovereignFQDN: "t31.omani.works", Region: "me-east-215",
		ParentDomains: []ParentDomain{{Name: "omani.homes", Role: ParentDomainRoleOrgPool}}}
	seeded := []string{"omani.homes"}
	if _, err := DecideZoneDelegation(req); err == nil || !strings.Contains(err.Error(), "Request.OwnDoc") {
		t.Errorf("DecideZoneDelegation with no read passed on: err %v, want it refused naming Request.OwnDoc", err)
	}
	if _, err := Decided(req, nil, seeded); err == nil || !strings.Contains(err.Error(), "Request.OwnDoc") {
		t.Errorf("Decided with no read passed on: err %v, want it refused naming Request.OwnDoc", err)
	}
	if reads != 0 {
		t.Fatalf("the decisions read the document %d times, want 0", reads)
	}
	if _, _, err := ReadParentDocument(context.Background()); err == nil || !strings.Contains(err.Error(), "the API server is not reachable") {
		t.Fatalf("the failed read: err %v, want the cause", err)
	}

	got, found, err := ReadParentDocument(context.Background())
	if err != nil || !found {
		t.Fatalf("the retry's read: found %t, err %v", found, err)
	}
	req.OwnDoc = &OwnDocResult{Own: got, Found: found}
	zd, err := DecideZoneDelegation(req)
	if err != nil || !zd.Delegated() {
		t.Fatalf("DecideZoneDelegation: %+v, err %v, want delegated", zd, err)
	}
	decided, err := Decided(req, nil, seeded)
	if err != nil {
		t.Fatalf("Decided: %v", err)
	}
	if !reflect.DeepEqual(decided.ZoneDelegation, zd) {
		t.Errorf("the two decisions disagree: %+v and %+v", decided.ZoneDelegation, zd)
	}
	if !decided.OrgNames.Local || !reflect.DeepEqual(decided.OrgNames.PoolZones, seeded) {
		t.Errorf("Organization names: %+v, want local with the pool zones %v", decided.OrgNames, seeded)
	}
	if reads != 2 {
		t.Errorf("%d reads, want the failed one and the retry's", reads)
	}

	req.OwnDoc = &OwnDocResult{Own: ownDocument(t, "sovereign"), Found: true}
	if _, err := Decided(req, nil, seeded); !errors.Is(err, ErrNotAMothership) {
		t.Errorf("Decided with a Sovereign's document: err %v, want ErrNotAMothership", err)
	}
}

// The un-flipped parent document (before its cutover): the two registry hosts
// differ, the child sees the parent's own as its REGISTRY_HOST, and the parent
// serves from the registry it consumes from, not from its in-cloud provider.
func TestMothershipMode_UnflippedDocumentDistinguishesRegistryHosts(t *testing.T) {
	own := ownDocument(t, "mothership")
	if own.RegistryHost == own.LocalRegistryHost {
		t.Fatalf("the un-flipped document: REGISTRY_HOST %q = LOCAL_REGISTRY_HOST, want them to differ", own.RegistryHost)
	}
	withOwnVariables(t, document(own), false)
	req := Request{SovereignFQDN: "t31.omani.works", Provider: "huawei"}
	doc, err := childVariables(req, ownAPIURL)
	if err != nil {
		t.Fatalf("childVariables: %v", err)
	}
	if doc["REGISTRY_HOST"] != ownRegistry {
		t.Errorf("the child's REGISTRY_HOST %q, want the parent's own %s", doc["REGISTRY_HOST"], ownRegistry)
	}
	wantLocal := "registry.t31.omani.works"
	if doc["LOCAL_REGISTRY_HOST"] != wantLocal {
		t.Errorf("the child's LOCAL_REGISTRY_HOST %q, want %s", doc["LOCAL_REGISTRY_HOST"], wantLocal)
	}
}

// Nit 12: the Huawei in-cloud origin address (OriginRegistryByProvider, the
// projectRegistry of the Huawei adapter) is replaced by the parent's own
// registry when the parent has a document, so the child pulls every proxy
// name from that parent; without a document every proxy name keeps it.
// xpkg.upbound.io stays its own address in both.
func TestMothershipMode_InCloudOriginReplacedByOwnDocument(t *testing.T) {
	const inCloud = "http://in-cloud.registry.example:5000"
	was, had := OriginRegistryByProvider["huawei"]
	t.Cleanup(func() {
		if had {
			OriginRegistryByProvider["huawei"] = was
		} else {
			delete(OriginRegistryByProvider, "huawei")
		}
	})
	OriginRegistryByProvider["huawei"] = inCloud
	req := Request{SovereignFQDN: "t31.omani.works", Provider: "huawei"}

	for name, tc := range map[string]struct {
		read func(context.Context) (upstream.Variables, bool, error)
		want string
	}{
		"a parent with a document":    {document(ownDocument(t, "mothership")), "https://" + ownRegistry},
		"a parent without a document": {noDocument, inCloud},
	} {
		t.Run(name, func(t *testing.T) {
			withOwnVariables(t, tc.read, false)
			doc, err := childVariables(req, ownAPIURL)
			if err != nil {
				t.Fatalf("childVariables: %v", err)
			}
			endpoints := endpointsOf(t, doc)
			if len(endpoints) < 2 {
				t.Fatalf("ORIGIN_PROXY_ENDPOINTS_JSON = %v, want every proxy name", endpoints)
			}
			for proxy, got := range endpoints {
				want := tc.want
				if proxy == "xpkg.upbound.io" {
					want = "https://xpkg.upbound.io"
				}
				if got != want {
					t.Errorf("ORIGIN_PROXY_ENDPOINTS_JSON[%s] = %s, want %s", proxy, got, want)
				}
			}
		})
	}
}

// ReadParentDocument reads through OwnVariables and has three results: the
// document, no document, or an error; a reader not wired is the error
// ErrOwnVariablesNotWired, never no document. WriteTfvars without a read
// passed on reads through it and stops on its error.
func TestMothershipMode_ReadParentDocumentUsesTheHook(t *testing.T) {
	own := ownDocument(t, "mothership")
	withOwnVariables(t, document(own), false)
	got, found, err := ReadParentDocument(context.Background())
	if err != nil || !found || got.LocalRegistryHost != own.LocalRegistryHost {
		t.Errorf("with a document: found %t, err %v, LOCAL_REGISTRY_HOST %q", found, err, got.LocalRegistryHost)
	}
	withOwnVariables(t, noDocument, false)
	if _, found, err := ReadParentDocument(context.Background()); err != nil || found {
		t.Errorf("without a document: found %t, err %v, want no document and no error", found, err)
	}
	withOwnVariables(t, unreadable, false)
	if _, found, err := ReadParentDocument(context.Background()); err == nil || found {
		t.Errorf("with an unreadable hook: found %t, err %v, want an error", found, err)
	}
	// WriteTfvars given no read reads once itself: an unreadable document is
	// its error, and no file is written.
	dir := t.TempDir()
	if err := WriteTfvars(context.Background(), dir, Request{}); err == nil || !strings.Contains(err.Error(), "the API server is not reachable") {
		t.Errorf("WriteTfvars with an unreadable hook: err %v, want the cause", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tofu.auto.tfvars.json")); !os.IsNotExist(err) {
		t.Errorf("WriteTfvars with an unreadable hook wrote its file: %v", err)
	}
	withOwnVariables(t, nil, false)
	if _, found, err := ReadParentDocument(context.Background()); !errors.Is(err, ErrOwnVariablesNotWired) || found {
		t.Errorf("with a nil hook: found %t, err %v, want ErrOwnVariablesNotWired", found, err)
	}
}

// The CLI configuration of a relative folder of the run resolves to an
// absolute path, the file in that folder: tofu runs in the deployment folder,
// so the entry must be absolute.
func TestMothershipMode_TofuCLIConfigEnvResolvesRelativePath(t *testing.T) {
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	own := ownDocument(t, "mothership")
	withOwnVariables(t, noDocument, true)
	if err := os.Mkdir("rel", 0o700); err != nil {
		t.Fatal(err)
	}
	entry, err := tofuCLIConfigEnv(own, true, "rel")
	if want := "TF_CLI_CONFIG_FILE=" + filepath.Join(wd, "rel", tofuCLIConfigFile); err != nil || entry != want {
		t.Errorf("entry %q, err %v, want %s", entry, err, want)
	}
}
