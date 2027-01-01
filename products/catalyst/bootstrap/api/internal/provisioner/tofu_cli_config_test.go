package provisioner

// CLD-172: the CLI configuration of every tofu run of the catalyst-api image
// (runTofu hands the environment to tofu). The tests read the Containerfile's
// runtime stage, assert the file TF_CLI_CONFIG_FILE names by value (one
// oci_mirror, no direct method, no second mirror, the credential only from the
// image's helper), and run the helper as OpenTofu runs a Docker credential
// helper (action get, the server on standard input), with the host's sh.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	cliConfigPath = "/etc/opentofu/cli/.tofurc"
	cliConfigSrc  = "products/catalyst/bootstrap/api/opentofu/tofurc"
	cliHelperPath = "/usr/local/bin/docker-credential-catalyst-ghcr"
	cliHelperSrc  = "products/catalyst/bootstrap/api/opentofu/docker-credential-catalyst-ghcr"
)

// cliRoot is the root of the repository: the tests run in
// products/catalyst/bootstrap/api/internal/provisioner.
var cliRoot = filepath.Join("..", "..", "..", "..", "..", "..")

// cliConfigLines is the configuration the image carries, without its comment
// and blank lines.
var cliConfigLines = []string{
	`provider_installation {`,
	`oci_mirror {`,
	`repository_template = "ghcr.io/openova-io/tofu-providers-2/${namespace}/${type}"`,
	`include             = ["registry.opentofu.org/*/*"]`,
	`}`, `}`,
	`oci_credentials "ghcr.io" {`,
	`docker_credentials_helper = "catalyst-ghcr"`,
	`}`,
	`oci_default_credentials {`,
	`discover_ambient_credentials = false`,
	`}`,
}

// cliLines returns the lines of a file of the repository, trimmed, without
// comment and blank lines.
func cliLines(t *testing.T, rel string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(cliRoot, rel)))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(string(b), "\\\n", " "), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func TestCLIConfigImageReadsTheMirrorConfiguration(t *testing.T) {
	// The runtime stage: what it sets TF_CLI_CONFIG_FILE to, and the sources it
	// copies from the build context to each path.
	var env []string
	copies := map[string][]string{}
	for _, l := range cliLines(t, "products/catalyst/bootstrap/api/Containerfile") {
		f := strings.Fields(l)
		switch strings.ToUpper(f[0]) {
		case "FROM":
			env, copies = nil, map[string][]string{}
		case "ENV":
			for _, kv := range f[1:] {
				if v, ok := strings.CutPrefix(kv, "TF_CLI_CONFIG_FILE="); ok {
					env = append(env, v)
				}
			}
		case "COPY", "ADD":
			if len(f) == 3 && !strings.HasPrefix(f[1], "--") {
				copies[f[2]] = append(copies[f[2]], f[1])
			}
		}
	}
	if !reflect.DeepEqual(env, []string{cliConfigPath}) {
		t.Errorf("the runtime stage sets TF_CLI_CONFIG_FILE to %q, want once %s", env, cliConfigPath)
	}
	for dst, src := range map[string]string{cliConfigPath: cliConfigSrc, cliHelperPath: cliHelperSrc} {
		if !reflect.DeepEqual(copies[dst], []string{src}) {
			t.Errorf("the runtime stage copies %q to %s, want once %s", copies[dst], dst, src)
		}
	}
	if got := cliLines(t, cliConfigSrc); !reflect.DeepEqual(got, cliConfigLines) {
		t.Errorf("%s holds\n%s\nwant\n%s", cliConfigSrc, strings.Join(got, "\n"), strings.Join(cliConfigLines, "\n"))
	}
	if info, err := os.Stat(filepath.Clean(filepath.Join(cliRoot, cliHelperSrc))); err != nil || info.Mode().Perm()&0o111 != 0o111 {
		t.Errorf("%s is not executable by every user: %v", cliHelperSrc, err)
	}
}

func TestCLIConfigHelperServesThePullToken(t *testing.T) {
	const refused = "docker-credential-catalyst-ghcr: CATALYST_GHCR_PULL_TOKEN is empty or not a token"
	cases := []struct {
		name, action, server, token, out string
		ok                               bool
	}{
		{"the address OpenTofu sends", "get", "https://ghcr.io", "ghp_Token_0.9-x", `{"ServerURL":"https://ghcr.io","Username":"openova-bot","Secret":"ghp_Token_0.9-x"}`, true},
		{"the bare host", "get", "ghcr.io", "ghp_abc", `{"ServerURL":"ghcr.io","Username":"openova-bot","Secret":"ghp_abc"}`, true},
		{"another registry", "get", "https://registry.opentofu.org", "ghp_abc", "credentials not found in native keychain", false},
		{"no token", "get", "https://ghcr.io", "", refused, false},
		{"a token that would break the reply", "get", "https://ghcr.io", `ghp_a"b`, refused, false},
		{"another action", "store", "https://ghcr.io", "ghp_abc", "docker-credential-catalyst-ghcr: only the action get is served", false},
	}
	for _, c := range cases {
		cmd := exec.Command("sh", filepath.Join(cliRoot, cliHelperSrc), c.action) // #nosec G204 -- the helper of the repository, arguments fixed by the test
		cmd.Stdin = strings.NewReader(c.server)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CATALYST_GHCR_PULL_TOKEN=" + c.token}
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		err := cmd.Run()
		if out := strings.TrimSpace(stdout.String()); (err == nil) != c.ok || out != c.out {
			t.Errorf("%s: exit error %v and reply %q, want success %v and %q", c.name, err, out, c.ok, c.out)
		}
		var reply struct{ ServerURL, Username, Secret string }
		if err := json.Unmarshal(stdout.Bytes(), &reply); c.ok && (err != nil || reply.Secret != c.token) {
			t.Errorf("%s: the reply is not the protocol's JSON with the token: %v", c.name, err)
		}
	}
}
