package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

// example is the example document of contract C5: every contract key, no kit key.
func example() map[string]string {
	return map[string]string{
		"SOVEREIGN_MODE":                     "sovereign",
		"SOVEREIGN_CONSUME":                  "origin",
		"HANDOVER_AUTO":                      "true",
		"HANDOVER_HOLD_SECONDS":              "600",
		"REGISTRY_HOST":                      "registry.parent.example.net",
		"REGISTRY_SCHEME":                    "https",
		"LOCAL_REGISTRY_HOST":                "registry.alpha.example.org",
		"ORIGIN_REGISTRY_HOST":               "registry.parent.example.net",
		"ORIGIN_REGISTRY_SCHEME":             "https",
		"ORIGIN_REGISTRY_CA_B64":             "",
		"ORIGIN_PROXY_ENDPOINTS_JSON":        "{}",
		"REGISTRY_PULL_SECRET":               "ghcr-pull",
		"REGISTRY_PATH_CHARTS":               "openova-io",
		"REGISTRY_PATH_RELEASE":              "openova-io/release",
		"REGISTRY_PATH_PROVIDER_PACKS":       "openova-io/provider-packs",
		"REGISTRY_PATH_XPKG":                 "proxy-xpkg",
		"REGISTRY_PATH_TOFU_PROVIDERS":       "openova-io/tofu-providers-2",
		"REGISTRY_PATH_NODE_ARTIFACTS":       "node-artifacts",
		"REGISTRY_PATH_VULN_DB":              "proxy-vulndb/aquasecurity/trivy-db",
		"REGISTRY_PROXY_PROJECTS_JSON":       `{"docker.io":"proxy-dockerhub","gcr.io":"proxy-gcr","ghcr.io":"proxy-ghcr","public.ecr.aws":"proxy-ecr","quay.io":"proxy-quay","registry-1.docker.io":"proxy-dockerhub","registry.k8s.io":"proxy-k8s","xpkg.upbound.io":"proxy-xpkg"}`,
		"RELEASE_PUBLIC_KEY_B64":             "LS0tLS1CRUdJTiBQVUJMSUMgS0VZLS0tLS0K",
		"RELEASE_CHANNEL":                    "stable",
		"RELEASE_VERSION":                    "",
		"RELEASE_AUTO":                       "false",
		"RELEASE_SYNC_SCHEDULE":              "0 3 * * *",
		"ORIGIN_PARENT_FQDN":                 "parent.example.net",
		"ORIGIN_PARENT_API_URL":              "https://console.parent.example.net/sovereign",
		"ORIGIN_PARENT_MODEL_URL":            "https://models.parent.example.net",
		"ORIGIN_PARENT_MODEL_UPSTREAM":       "true",
		"ORIGIN_PARENT_NOTIFY_URL":           "https://notification.parent.example.net",
		"DNS_MODE":                           "delegated",
		"DNS_UPSTREAM_API_URL":               "",
		"MAIL_MODE":                          "local",
		"MAIL_RELAY_HOST":                    "",
		"MAIL_RELAY_PORT":                    "587",
		"MAIL_FROM":                          "",
		"MAIL_RELAY_SECRET":                  "",
		"K3S_VERSION":                        "v1.32.9+k3s1",
		"K3S_UPGRADE_CONCURRENCY":            "1",
		"CLOUD_CREDENTIAL_MODE":              "minted",
		"CLOUD_CREDENTIAL_ROTATION_SCHEDULE": "0 2 1 * *",
		"CLOUD_CREDENTIAL_ROTATION_NONCE":    "",
		"CLOUD_CREDENTIAL_SHARED":            "true",
		"CLOUD_CREDENTIAL_FINGERPRINT":       "",
		"GITOPS_REPO_URL":                    "http://gitea-http.gitea.svc.cluster.local:3000/openova/provider-pack",
		"SOVEREIGN_TIME_ZONE":                "Asia/Muscat",
		"KURED_START_TIME":                   "01:00",
		"KURED_END_TIME":                     "05:00",
		"KURED_TIME_ZONE":                    "",
		"CLOUD_KEY_QUIET_HOURS":              "24",
		"CLOUD_KEY_DISABLED_DAYS":            "7",
		"CLOUD_ACCESS_KEYS_URL":              "",
		"CLOUD_CONSOLE_SIGN_IN_URL":          "",
		"RINGS_DISABLED_JSON":                `["ai","commerce"]`,
	}
}

func with(m map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func mustFromMap(t *testing.T, m map[string]string) Variables {
	t.Helper()
	v, err := FromMap(m)
	if err != nil {
		t.Fatalf("FromMap: %v", err)
	}
	return v
}

// The copies under contract/ are byte for byte the published contract files.
func TestContractCopiesMatch(t *testing.T) {
	for _, name := range []string{"c5-upstream-variables.schema.json", "c5-kit-keys.txt"} {
		published, err := os.ReadFile(filepath.Clean("../../../../docs/contracts/" + name))
		if err != nil {
			t.Fatalf("read the published contract file: %v", err)
		}
		copied, err := os.ReadFile(filepath.Clean("contract/" + name))
		if err != nil {
			t.Fatalf("read the copy: %v", err)
		}
		if !bytes.Equal(published, copied) {
			t.Errorf("contract/%s differs from docs/contracts/%s; copy the published file", name, name)
		}
	}
	if len(KitKeys()) == 0 {
		t.Errorf("no kit keys loaded")
	}
}

func TestRoundTrip(t *testing.T) {
	m := example()
	v := mustFromMap(t, m)
	if got := v.ToMap(); !reflect.DeepEqual(got, m) {
		t.Errorf("ToMap(FromMap(example)) differs from the example:\n got %v\nwant %v", got, m)
	}
	again := mustFromMap(t, v.ToMap())
	if !reflect.DeepEqual(again, v) {
		t.Errorf("FromMap(ToMap(v)) != v:\n got %+v\nwant %+v", again, v)
	}
	alone := example()
	alone["CLOUD_CREDENTIAL_SHARED"], alone["CLOUD_CREDENTIAL_FINGERPRINT"] = "false", strings.Repeat("0a", 32)
	if got := mustFromMap(t, alone).ToMap(); !reflect.DeepEqual(got, alone) {
		t.Errorf("the mark of a key that serves one Sovereign alone is lost: %v", got)
	}
	// A key that has a default may be left out; ToMap renders it.
	short := example()
	delete(short, "ORIGIN_PROXY_ENDPOINTS_JSON")
	delete(short, "MAIL_RELAY_PORT")
	delete(short, "REGISTRY_PATH_VULN_DB")
	got := mustFromMap(t, short).ToMap()
	if got["REGISTRY_PATH_VULN_DB"] != "proxy-vulndb/aquasecurity/trivy-db" {
		t.Errorf("the default of REGISTRY_PATH_VULN_DB is not rendered: %q", got["REGISTRY_PATH_VULN_DB"])
	}
	if got["ORIGIN_PROXY_ENDPOINTS_JSON"] != "{}" || got["MAIL_RELAY_PORT"] != "587" {
		t.Errorf("defaults not rendered: %q %q", got["ORIGIN_PROXY_ENDPOINTS_JSON"], got["MAIL_RELAY_PORT"])
	}
	if len(got) != 54 {
		t.Errorf("ToMap renders %d keys, want the 54 contract keys", len(got))
	}
}

// TestPullUserIsWrittenOnlyWhenSet: a document without a login of its own is
// byte for byte the one before the key existed.
func TestPullUserIsWrittenOnlyWhenSet(t *testing.T) {
	for _, m := range []map[string]string{example(), with(example(), PullUserKey, "")} {
		if _, there := mustFromMap(t, m).ToMap()[PullUserKey]; there {
			t.Errorf("%s is written while it is empty", PullUserKey)
		}
	}
	const user = "robot$t42-pull"
	if got := mustFromMap(t, with(example(), PullUserKey, user)).ToMap()[PullUserKey]; got != user {
		t.Errorf("%s = %q, want %q", PullUserKey, got, user)
	}
	if _, err := FromMap(with(example(), PullUserKey, "robot\n\"x\": y")); err == nil {
		t.Errorf("%s takes a value that breaks the document it is written into", PullUserKey)
	}
}

// The hours before the parent lets go stand in a document only when they are
// not 0, so the document of an installation without them is unchanged.
func TestParentReleaseAfterHoursIsWrittenOnlyWhenNotZero(t *testing.T) {
	const key = ParentReleaseAfterHoursKey
	if _, ok := mustFromMap(t, example()).ToMap()[key]; ok {
		t.Errorf("ToMap writes %s for a document without it", key)
	}
	if v := mustFromMap(t, with(example(), key, "0")); v.ParentReleaseAfterHours != 0 {
		t.Errorf("%s=0 reads as %d", key, v.ParentReleaseAfterHours)
	} else if _, ok := v.ToMap()[key]; ok {
		t.Errorf("ToMap writes %s for 0", key)
	}
	for value, want := range map[string]int{"1": 1, "10": 10, "24": 24} {
		m := with(example(), key, value)
		v := mustFromMap(t, m)
		if v.ParentReleaseAfterHours != want {
			t.Errorf("%s=%s reads as %d", key, value, v.ParentReleaseAfterHours)
		}
		if got := v.ToMap(); !reflect.DeepEqual(got, m) {
			t.Errorf("ToMap(FromMap) with %s=%s differs: %v", key, value, got)
		}
		if got := v.Flipped().ToMap()[key]; got != value {
			t.Errorf("the flip changes %s to %q", key, got)
		}
		if _, ok := Served("parent.example.net", v).ToMap()[key]; ok {
			t.Errorf("a parent's own %s is served to its child", key)
		}
	}
	for _, value := range []string{"", "-1", "25", "1.5", "x", "01", "100"} {
		if _, err := FromMap(with(example(), key, value)); err == nil {
			t.Errorf("%s=%q was accepted", key, value)
		}
	}
}

// A document written when the default was a former one reads as the default,
// and so does the document a parent with it hands to a child; another value stays.
func TestFormerTofuProvidersPathReadsAsTheDefault(t *testing.T) {
	const key = "REGISTRY_PATH_TOFU_PROVIDERS"
	for value, want := range map[string]string{
		"tofu-providers":              "openova-io/tofu-providers-2",
		"openova-io/tofu-providers":   "openova-io/tofu-providers-2",
		"openova-io/tofu-providers-2": "openova-io/tofu-providers-2",
		"mirror/tofu-providers":       "mirror/tofu-providers",
	} {
		v := mustFromMap(t, with(example(), key, value))
		if got := v.ToMap()[key]; got != want {
			t.Errorf("%s=%s reads as %q, want %q", key, value, got, want)
		}
		if got := Served("parent.example.net", v).PathTofuProviders; got != want {
			t.Errorf("%s=%s is served to a child as %q, want %q", key, value, got, want)
		}
	}
}

// SOV-153: first boot writes no key of the drop map of the control-plane
// template whose value equals that map's value. Each value is the key's
// contract default, no such key is required, and the document without
// them reads as the full one.
func TestSparseDocumentEqualsTheFullOne(t *testing.T) {
	tpl, err := os.ReadFile(filepath.Clean("../../../../infra/providers/_shared/cloudinit-control-plane.tftpl"))
	if err != nil {
		t.Fatalf("read the control-plane template: %v", err)
	}
	start := bytes.Index(tpl, []byte("if lookup({"))
	end := bytes.Index(tpl, []byte("}, k, null) != v"))
	if start < 0 || end < start {
		t.Fatalf("the drop map of /var/lib/catalyst/variables.env is not in the template")
	}
	pairs := regexp.MustCompile(`([A-Z0-9_]+) = "([^"]*)"`).FindAllStringSubmatch(string(tpl[start:end]), -1)
	if len(pairs) != 28 {
		t.Fatalf("the drop map holds %d keys, want 28", len(pairs))
	}
	raw, err := os.ReadFile(filepath.Clean("contract/c5-upstream-variables.schema.json"))
	if err != nil {
		t.Fatalf("read the contract: %v", err)
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Default *string `json:"default"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parse the contract: %v", err)
	}
	required := map[string]bool{}
	for _, k := range schema.Required {
		required[k] = true
	}
	full, sparse := example(), example()
	for _, p := range pairs {
		k, v := p[1], p[2]
		if d := schema.Properties[k].Default; d == nil || *d != v {
			t.Errorf("%s: the template leaves out the value %q, which is not the contract default", k, v)
		}
		if required[k] {
			t.Errorf("%s: the contract requires the key, so a document without it fails", k)
		}
		if full[k] != v {
			t.Fatalf("%s: the example holds %q, not the default %q", k, full[k], v)
		}
		delete(sparse, k)
	}
	if got, want := mustFromMap(t, sparse), mustFromMap(t, full); !reflect.DeepEqual(got, want) {
		t.Errorf("the sparse document reads differently from the full one:\n got %+v\nwant %+v", got, want)
	}
	if got := mustFromMap(t, sparse).ToMap(); !reflect.DeepEqual(got, full) {
		t.Errorf("ToMap of the sparse document is not the full document:\n got %v\nwant %v", got, full)
	}
}

func TestFromMapRejectsUnknownKey(t *testing.T) {
	if _, err := FromMap(with(example(), "NOT_A_CONTRACT_KEY", "x")); err == nil || !strings.Contains(err.Error(), "NOT_A_CONTRACT_KEY") {
		t.Errorf("an unknown key must fail and be named, got %v", err)
	}
	// Every kit key is accepted and ignored.
	m := example()
	for _, k := range KitKeys() {
		m[k] = "kit-value"
	}
	if got := mustFromMap(t, m).ToMap(); !reflect.DeepEqual(got, example()) {
		t.Errorf("kit keys changed the contract keys")
	}
	cases := map[string]map[string]string{
		"a required key is missing":   func() map[string]string { m := example(); delete(m, "LOCAL_REGISTRY_HOST"); return m }(),
		"a value outside its enum":    with(example(), "SOVEREIGN_CONSUME", "elsewhere"),
		"a quiet time below 24 hours": with(example(), "CLOUD_KEY_QUIET_HOURS", "23"),
		"no quiet time":               with(example(), "CLOUD_KEY_QUIET_HOURS", "0"),
		"a key off for under 7 days":  with(example(), "CLOUD_KEY_DISABLED_DAYS", "6"),
		"a key page without TLS":      with(example(), "CLOUD_ACCESS_KEYS_URL", "http://console.example.test/"),
		"a value outside its pattern": with(example(), "K3S_VERSION", "1.32"),
		"a map that is not JSON":      with(example(), "REGISTRY_PROXY_PROJECTS_JSON", "quay.io=proxy-quay"),
	}
	for name, m := range cases {
		if _, err := FromMap(m); err == nil {
			t.Errorf("%s: FromMap accepted it", name)
		}
	}
}

// TestValidateRules has one case per cross-field rule. Rule 5 is a rule on
// key names, so FromMap enforces it.
func TestValidateRules(t *testing.T) {
	const own = "alpha.example.org"
	if errs := mustFromMap(t, example()).Validate(own); len(errs) != 0 {
		t.Fatalf("the example must pass, got %v", errs)
	}
	cases := []struct {
		rule string
		data map[string]string
	}{
		{"rule 1:", with(example(), "SOVEREIGN_CONSUME", "local")},
		{"rule 2:", with(example(), "REGISTRY_HOST", "registry.alpha.example.org")},
		{"rule 3:", with(example(), "MAIL_MODE", "relay")},
		{"rule 4:", with(example(), "DNS_MODE", "upstream-managed")},
		{"rule 5:", with(example(), "DNS_API_TOKEN", "x")},
		{"rule 6:", with(example(), "HANDOVER_HOLD_SECONDS", "3601")},
		{"rule 7:", with(example(), "ORIGIN_PARENT_API_URL", "https://console.alpha.example.org/sovereign")},
	}
	for _, c := range cases {
		v, err := FromMap(c.data)
		var got []string
		if err != nil {
			got = append(got, err.Error())
		} else {
			for _, e := range v.Validate(own) {
				got = append(got, e.Error())
			}
		}
		if len(got) != 1 || !strings.HasPrefix(got[0], c.rule) {
			t.Errorf("%s case: want exactly one error of that rule, got %v", c.rule, got)
		}
	}
	// The passing side of each rule.
	local := mustFromMap(t, with(example(), "SOVEREIGN_CONSUME", "local", "REGISTRY_HOST", "registry.alpha.example.org", "ORIGIN_REGISTRY_HOST", ""))
	relay := mustFromMap(t, with(example(), "MAIL_MODE", "relay", "MAIL_RELAY_HOST", "smtp.example.net", "MAIL_FROM", "noreply@alpha.example.org", "MAIL_RELAY_SECRET", "mail-relay"))
	dns := mustFromMap(t, with(example(), "DNS_MODE", "upstream-managed", "DNS_UPSTREAM_API_URL", "https://dns.parent.example.net"))
	hold := mustFromMap(t, with(example(), "HANDOVER_HOLD_SECONDS", "30"))
	key := mustFromMap(t, with(example(), "SOVEREIGN_REGION_KEY", "fsn1"))
	for i, v := range []Variables{local, relay, dns, hold, key} {
		if errs := v.Validate(own); len(errs) != 0 {
			t.Errorf("passing case %d: got %v", i, errs)
		}
	}
	if errs := mustFromMap(t, with(example(), "HANDOVER_HOLD_SECONDS", "29")).Validate(own); len(errs) != 1 {
		t.Errorf("29 seconds must fail rule 6, got %v", errs)
	}
	proxied := mustFromMap(t, with(example(), "ORIGIN_PROXY_ENDPOINTS_JSON", `{"quay.io":"http://registry.alpha.example.org:5000"}`))
	if errs := proxied.Validate(own); len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "rule 7:") {
		t.Errorf("a proxy endpoint under the own name must fail rule 7, got %v", errs)
	}
	if errs := proxied.Validate(""); len(errs) != 0 {
		t.Errorf("without an own FQDN rule 7 is not judged, got %v", errs)
	}
}

// The back end upstream of the model gateway is switched on only with the
// parent's model address and the parent's name: every combination of the
// three inputs of rule 4's second part, one cell each.
func TestParentModelUpstreamRule(t *testing.T) {
	const own = "alpha.example.org"
	const url, parent = "https://models.parent.example.net", "parent.example.net"
	for _, tc := range []struct {
		upstream, url, fqdn string
		pass                bool
	}{
		{"false", "", "", true},
		{"false", "", parent, true},
		{"false", url, "", true},
		{"false", url, parent, true},
		{"true", "", "", false},
		{"true", "", parent, false},
		{"true", url, "", false},
		{"true", url, parent, true},
	} {
		v := mustFromMap(t, with(example(), "ORIGIN_PARENT_MODEL_UPSTREAM", tc.upstream, "ORIGIN_PARENT_MODEL_URL", tc.url, "ORIGIN_PARENT_FQDN", tc.fqdn))
		errs := v.Validate(own)
		switch {
		case tc.pass && len(errs) != 0:
			t.Errorf("upstream %s url %q parent %q: want a pass, got %v", tc.upstream, tc.url, tc.fqdn, errs)
		case !tc.pass && (len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "rule 4: ORIGIN_PARENT_MODEL_UPSTREAM is true")):
			t.Errorf("upstream %s url %q parent %q: want exactly the rule 4 error of the model upstream, got %v", tc.upstream, tc.url, tc.fqdn, errs)
		}
	}
	// The address is https://<host> only: the form the chart of the gateway accepts.
	for value, ok := range map[string]bool{
		"": true, url: true, "https://models.parent-1.example.net": true,
		"http://models.parent.example.net": false, "https://models.parent.example.net:443": false,
		"https://models.parent.example.net/v1": false, "https://Models.parent.example.net": false,
		"https://models": false, "models.parent.example.net": false,
	} {
		if _, err := FromMap(with(example(), "ORIGIN_PARENT_MODEL_URL", value)); (err == nil) != ok {
			t.Errorf("ORIGIN_PARENT_MODEL_URL %q: FromMap error %v, want accepted %v", value, err, ok)
		}
	}
	// The address of the parent's model gateway never names the child itself.
	self := mustFromMap(t, with(example(), "ORIGIN_PARENT_MODEL_URL", "https://models.alpha.example.org"))
	if errs := self.Validate(own); len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "rule 7: ORIGIN_PARENT_MODEL_URL") {
		t.Errorf("a model address under the own name must fail rule 7, got %v", errs)
	}
}

func TestServedNeverCopiesOrigin(t *testing.T) {
	parent := mustFromMap(t, with(example(),
		"SOVEREIGN_MODE", "mothership",
		"LOCAL_REGISTRY_HOST", "registry.parent.example.net",
		"REGISTRY_HOST", "registry.grand.example.com",
		"ORIGIN_REGISTRY_HOST", "registry.grand.example.com",
		"ORIGIN_REGISTRY_SCHEME", "http",
		"REGISTRY_SCHEME", "http",
		"ORIGIN_REGISTRY_CA_B64", "Q0EtT0YtVEhFLUdSQU5E",
		"ORIGIN_PROXY_ENDPOINTS_JSON", `{"quay.io":"http://registry.grand.example.com:5002"}`,
		"ORIGIN_PARENT_FQDN", "grand.example.com",
		"ORIGIN_PARENT_API_URL", "https://console.grand.example.com/sovereign",
		"ORIGIN_PARENT_MODEL_URL", "https://models.grand.example.com",
		"ORIGIN_PARENT_NOTIFY_URL", "https://notification.grand.example.com",
		"RELEASE_CHANNEL", "candidate",
		"REGISTRY_PATH_CHARTS", "charts-path",
	))
	child := Served("parent.example.net", parent)
	m := child.ToMap()
	for k, v := range m {
		for _, own := range []string{"grand.example.com", "Q0EtT0YtVEhFLUdSQU5E", "5002"} {
			if strings.Contains(v, own) {
				t.Errorf("%s = %q copies the parent's own origin value %q", k, v, own)
			}
		}
	}
	want := map[string]string{
		"SOVEREIGN_MODE":               "sovereign",
		"SOVEREIGN_CONSUME":            "origin",
		"REGISTRY_HOST":                "registry.parent.example.net",
		"REGISTRY_SCHEME":              "https",
		"ORIGIN_REGISTRY_HOST":         "registry.parent.example.net",
		"ORIGIN_REGISTRY_SCHEME":       "https",
		"ORIGIN_REGISTRY_CA_B64":       "",
		"ORIGIN_PROXY_ENDPOINTS_JSON":  "{}",
		"ORIGIN_PARENT_FQDN":           "parent.example.net",
		"ORIGIN_PARENT_API_URL":        "https://console.parent.example.net/sovereign",
		"ORIGIN_PARENT_MODEL_URL":      "",
		"ORIGIN_PARENT_MODEL_UPSTREAM": "false",
		"ORIGIN_PARENT_NOTIFY_URL":     "",
		"RELEASE_CHANNEL":              "candidate",
		"REGISTRY_PATH_CHARTS":         "charts-path",
		"REGISTRY_PATH_VULN_DB":        "proxy-vulndb/proxy-vulndb/aquasecurity/trivy-db",
		"REGISTRY_PROXY_PROJECTS_JSON": example()["REGISTRY_PROXY_PROJECTS_JSON"],
		"RELEASE_PUBLIC_KEY_B64":       "LS0tLS1CRUdJTiBQVUJMSUMgS0VZLS0tLS0K",
		"LOCAL_REGISTRY_HOST":          "",
		"K3S_VERSION":                  "",
		"MAIL_MODE":                    "",
	}
	for k, w := range want {
		if m[k] != w {
			t.Errorf("Served: %s = %q, want %q", k, m[k], w)
		}
	}
	// The caller fills the per-child keys; the result is then a valid document for the child.
	filled := with(m, "LOCAL_REGISTRY_HOST", "registry.alpha.example.org", "K3S_VERSION", "v1.32.9+k3s1", "MAIL_MODE", "local", "CLOUD_CREDENTIAL_MODE", "minted")
	v := mustFromMap(t, filled)
	if errs := v.Validate("alpha.example.org"); len(errs) != 0 {
		t.Errorf("the served document, filled, must pass: %v", errs)
	}
	// Served does not share the parent's map.
	child.ProxyProjects["quay.io"] = "changed"
	if parent.ProxyProjects["quay.io"] != "proxy-quay" {
		t.Errorf("Served shares the parent's proxy project map")
	}
}

// A child reads the vulnerability database through its own proxy project: its
// path is that project followed by the parent's path. A parent without a path
// leaves the default, which the flip does not change.
func TestServedVulnDBPath(t *testing.T) {
	parent := mustFromMap(t, with(example(), "REGISTRY_PATH_VULN_DB", "aquasec/trivy-db"))
	if got := Served("parent.example.net", parent).PathVulnDB; got != "proxy-vulndb/aquasec/trivy-db" {
		t.Errorf("Served: PathVulnDB = %q, want %q", got, "proxy-vulndb/aquasec/trivy-db")
	}
	parent.PathVulnDB = ""
	child := Served("parent.example.net", parent)
	if child.PathVulnDB != "proxy-vulndb/aquasecurity/trivy-db" {
		t.Errorf("Served with an empty parent path: PathVulnDB = %q, want the default %q", child.PathVulnDB, "proxy-vulndb/aquasecurity/trivy-db")
	}
	if got := child.Flipped().PathVulnDB; got != child.PathVulnDB {
		t.Errorf("Flipped changed PathVulnDB to %q", got)
	}
}

func TestFlippedChangesThreeKeys(t *testing.T) {
	// The origin of this document is served over http, so all three keys differ after the flip.
	v := mustFromMap(t, with(example(), "REGISTRY_SCHEME", "http", "ORIGIN_REGISTRY_SCHEME", "http"))
	if errs := v.Validate("alpha.example.org"); len(errs) != 0 {
		t.Fatalf("the document must pass before the flip: %v", errs)
	}
	before, after := v.ToMap(), v.Flipped().ToMap()
	var changed []string
	for k := range before {
		if before[k] != after[k] {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	if want := []string{"REGISTRY_HOST", "REGISTRY_SCHEME", "SOVEREIGN_CONSUME"}; !reflect.DeepEqual(changed, want) {
		t.Errorf("Flipped changed %v, want exactly %v", changed, want)
	}
	if after["SOVEREIGN_CONSUME"] != "local" || after["REGISTRY_HOST"] != "registry.alpha.example.org" || after["REGISTRY_SCHEME"] != "https" {
		t.Errorf("Flipped values: %q %q %q", after["SOVEREIGN_CONSUME"], after["REGISTRY_HOST"], after["REGISTRY_SCHEME"])
	}
	if errs := v.Flipped().Validate("alpha.example.org"); len(errs) != 0 {
		t.Errorf("the flipped example must pass: %v", errs)
	}
	if v.ToMap()["SOVEREIGN_CONSUME"] != "origin" {
		t.Errorf("Flipped changed its receiver")
	}
}

func TestRegistriesYAMLTwoEndpointsThenOne(t *testing.T) {
	type mirror struct {
		Endpoint []string          `json:"endpoint"`
		Rewrite  map[string]string `json:"rewrite"`
	}
	parse := func(b []byte) map[string]mirror {
		t.Helper()
		var f struct {
			Mirrors map[string]mirror `json:"mirrors"`
		}
		if err := yaml.UnmarshalStrict(b, &f); err != nil {
			t.Fatalf("not a registries file: %v\n%s", err, b)
		}
		return f.Mirrors
	}
	v := mustFromMap(t, with(example(), "ORIGIN_PROXY_ENDPOINTS_JSON", `{"docker.io":"http://registry.parent.example.net:5002"}`))
	hosted := []byte("ghcr.io:\n  \"^openova-io/openova/(.*)\": \"openova-io/openova/$1\"\n")
	b, err := v.RegistriesYAML("", hosted)
	if err != nil {
		t.Fatal(err)
	}
	before := parse(b)
	local, origin := "https://registry.alpha.example.org", "https://registry.parent.example.net"
	if got := before["quay.io"]; !reflect.DeepEqual(got.Endpoint, []string{origin, local}) || got.Rewrite["(.*)"] != "proxy-quay/$1" {
		t.Errorf("quay.io before the flip: %+v", got)
	}
	if got := before["docker.io"].Endpoint; !reflect.DeepEqual(got, []string{"http://registry.parent.example.net:5002", local}) {
		t.Errorf("docker.io must use its proxy endpoint: %v", got)
	}
	if got := before["ghcr.io"].Rewrite; !reflect.DeepEqual(got, map[string]string{"^openova-io/openova/(.*)": "openova-io/openova/$1"}) {
		t.Errorf("ghcr.io must take the hosted rewrite: %v", got)
	}
	if got := before["registry.parent.example.net"].Endpoint; !reflect.DeepEqual(got, []string{origin, local}) {
		t.Errorf("origin host entry: %v", got)
	}
	if got := before["registry.alpha.example.org"].Endpoint; !reflect.DeepEqual(got, []string{local}) {
		t.Errorf("local host entry: %v", got)
	}
	if got := before["*"]; !reflect.DeepEqual(got.Endpoint, []string{local}) || got.Rewrite != nil {
		t.Errorf("wildcard entry: %+v", got)
	}
	if len(before) != 8+3 {
		t.Errorf("before the flip: %d entries, want 11", len(before))
	}

	b, err = v.Flipped().RegistriesYAML("", hosted)
	if err != nil {
		t.Fatal(err)
	}
	after := parse(b)
	for n, m := range after {
		if !reflect.DeepEqual(m.Endpoint, []string{local}) {
			t.Errorf("after the flip %s has %v, want only the local registry", n, m.Endpoint)
		}
	}
	if _, ok := after["registry.parent.example.net"]; ok || len(after) != 8+2 {
		t.Errorf("after the flip the origin host entry must be gone; %d entries", len(after))
	}

	b, err = v.RegistriesYAML("http://127.0.0.1:65001", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := parse(b)["quay.io"].Endpoint; !reflect.DeepEqual(got, []string{"http://127.0.0.1:65001", origin, local}) {
		t.Errorf("with the node-local proxy: %v", got)
	}
	if _, err := v.RegistriesYAML("", []byte("not-a-proxied-name.example:\n  a: b\n")); err == nil {
		t.Errorf("a hosted rewrite for an unknown name must fail")
	}
}

// The block of a running node's hosts.toml carries the rules RegistriesYAML
// writes for the same name, in the form k3s writes them, and no origin.
func TestHostedHostsCarriesTheRulesOfRegistriesYAML(t *testing.T) {
	v := mustFromMap(t, example())
	hosted := []byte(`{"ghcr.io":{"^openova-io/openova/(.*)":"openova-io/openova/$1","^([^o]\\.).*":"proxy-ghcr/$0"}}`)
	got, err := v.HostedHosts(hosted)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[host."https://registry.alpha.example.org/v2"]
  capabilities = ["pull", "resolve"]
  skip_verify = true
  [host."https://registry.alpha.example.org/v2".rewrite]
    "^([^o]\\.).*" = "proxy-ghcr/$0"
    "^openova-io/openova/(.*)" = "openova-io/openova/$1"
`
	if len(got) != 1 || string(got["ghcr.io"]) != want {
		t.Errorf("blocks %q, want one for ghcr.io:\n%s", got, want)
	}
	if got, err := v.HostedHosts(nil); err != nil || len(got) != 0 {
		t.Errorf("without hosted rewrites: %q, %v", got, err)
	}
	if _, err := v.HostedHosts([]byte(`{"not-a-proxied-name.example":{"a":"b"}}`)); err == nil {
		t.Error("a hosted rewrite for an unknown name must fail")
	}
	v.LocalRegistryHost = ""
	if _, err := v.HostedHosts(hosted); err == nil {
		t.Error("no local registry must fail")
	}
}

func TestLoad(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: Name}, Data: example()}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	v, err := Load(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if v.LocalRegistryHost != "registry.alpha.example.org" {
		t.Errorf("Load: %+v", v)
	}
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	if _, err := Load(context.Background(), empty); err == nil {
		t.Errorf("Load without the ConfigMap must fail")
	}
}

// The node maintenance window: four optional keys. Left out, a document gets
// the night span 01:00 to 05:00 in the Sovereign's own time zone, UTC when
// none is named. A child never takes them from its parent.
func TestMaintenanceWindowKeys(t *testing.T) {
	short := example()
	for _, k := range []string{"SOVEREIGN_TIME_ZONE", "KURED_START_TIME", "KURED_END_TIME", "KURED_TIME_ZONE"} {
		delete(short, k)
	}
	got := mustFromMap(t, short).ToMap()
	want := map[string]string{"SOVEREIGN_TIME_ZONE": "UTC", "KURED_START_TIME": "01:00", "KURED_END_TIME": "05:00", "KURED_TIME_ZONE": ""}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("left out, %s renders %q, want %q", k, got[k], w)
		}
	}
	for _, ok := range []map[string]string{
		with(example(), "KURED_START_TIME", "22:30", "KURED_END_TIME", "03:15"),
		with(example(), "KURED_TIME_ZONE", "America/Argentina/Buenos_Aires"),
		with(example(), "SOVEREIGN_TIME_ZONE", "Etc/GMT+4"),
	} {
		mustFromMap(t, ok)
	}
	for name, m := range map[string]map[string]string{
		"an hour past 23":             with(example(), "KURED_START_TIME", "24:00"),
		"a time without its zero":     with(example(), "KURED_END_TIME", "5:00"),
		"a zone with a space":         with(example(), "KURED_TIME_ZONE", "Asia Muscat"),
		"an empty Sovereign zone":     with(example(), "SOVEREIGN_TIME_ZONE", ""),
		"a zone that starts with a /": with(example(), "SOVEREIGN_TIME_ZONE", "/Asia/Muscat"),
		// The shape of a zone is not a zone: the IANA database has neither.
		"an unknown kured zone":     with(example(), "KURED_TIME_ZONE", "Asia/Nowhere"),
		"an unknown Sovereign zone": with(example(), "SOVEREIGN_TIME_ZONE", "Europe/Atlantis"),
		"the machine's own zone":    with(example(), "SOVEREIGN_TIME_ZONE", "Local"),
	} {
		if _, err := FromMap(m); err == nil {
			t.Errorf("%s: FromMap accepted it", name)
		}
	}
	parent := mustFromMap(t, with(example(), "SOVEREIGN_TIME_ZONE", "Europe/Berlin", "KURED_START_TIME", "10:00", "KURED_END_TIME", "18:00", "KURED_TIME_ZONE", "Europe/Paris"))
	child := Served("parent.example.net", parent).ToMap()
	for k, w := range want {
		if child[k] != w {
			t.Errorf("Served: %s = %q, want the default %q", k, child[k], w)
		}
	}
}

// RINGS_DISABLED_JSON lists the rings switched off. Left out it is none, the
// list is written sorted, a ring the kit does not switch off is refused, and a
// child never takes its parent's list.
func TestRingsDisabledKey(t *testing.T) {
	short := example()
	delete(short, "RINGS_DISABLED_JSON")
	v := mustFromMap(t, short)
	if v.RingsDisabled != nil || v.ToMap()["RINGS_DISABLED_JSON"] != "[]" {
		t.Errorf("left out: RingsDisabled = %v, renders %q; want none and []", v.RingsDisabled, v.ToMap()["RINGS_DISABLED_JSON"])
	}
	v = mustFromMap(t, with(example(), "RINGS_DISABLED_JSON", `["operations","access"]`))
	if !reflect.DeepEqual(v.RingsDisabled, []string{"operations", "access"}) || v.ToMap()["RINGS_DISABLED_JSON"] != `["access","operations"]` {
		t.Errorf("RingsDisabled = %v, renders %q", v.RingsDisabled, v.ToMap()["RINGS_DISABLED_JSON"])
	}
	for name, raw := range map[string]string{
		"a required ring":  `["foundation"]`,
		"an unknown ring":  `["web"]`,
		"not a JSON list":  `ai`,
		"a ring named two": `["ai","ai"]`,
	} {
		if _, err := FromMap(with(example(), "RINGS_DISABLED_JSON", raw)); err == nil {
			t.Errorf("%s: FromMap accepted %s", name, raw)
		}
	}
	parent := mustFromMap(t, example())
	if child := Served("parent.example.net", parent); child.RingsDisabled != nil {
		t.Errorf("Served copied the parent's rings: %v", child.RingsDisabled)
	}
	flipped := parent.Flipped()
	flipped.RingsDisabled[0] = "operations"
	if parent.RingsDisabled[0] != "ai" {
		t.Errorf("Flipped shares the list of rings with its source")
	}
}

// The release key's copy is the committed public half, and the key handed to
// a child is its base64.
func TestReleasePublicKeyIsTheCommittedKey(t *testing.T) {
	committed, err := os.ReadFile(filepath.Clean("../../../../keys/release-cosign.pub"))
	if err != nil {
		t.Fatalf("read keys/release-cosign.pub: %v", err)
	}
	if !bytes.Equal(committed, releasePublicKey) {
		t.Errorf("contract/release-cosign.pub differs from keys/release-cosign.pub; copy the committed key")
	}
	if got, err := base64.StdEncoding.DecodeString(ReleasePublicKeyB64()); err != nil || !bytes.Equal(got, committed) {
		t.Errorf("ReleasePublicKeyB64 does not decode to the committed key (%v)", err)
	}
}

// RELEASE_VERSION has two forms besides empty: the schema's pattern is their
// alternation, each value is read as exactly one of them, and no string is of
// both forms.
func TestReleaseVersionForms(t *testing.T) {
	var doc struct {
		Properties map[string]struct {
			Pattern string `json:"pattern"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schemaJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if want := "^$|" + releaseForm + "|" + candidateForm; doc.Properties["RELEASE_VERSION"].Pattern != want {
		t.Errorf("the schema's pattern of RELEASE_VERSION is %q, want %q", doc.Properties["RELEASE_VERSION"].Pattern, want)
	}
	for _, tc := range []struct {
		v                  string
		release, candidate bool
	}{
		{"2.2.0", true, false}, {"1.20261120.60000", true, false}, {"2.3.0-rc.1", true, false},
		{"20261120T060000Z-4be7a11", false, true},
		{"", false, false}, {"v2.2.0", false, false}, {"rc/20261120T060000Z-4be7a11", false, false},
		{"20261120T060000Z-4BE7A11", false, false}, {"20261120T060000Z-4be7a1", false, false}, {"2.2", false, false},
	} {
		if IsReleaseVersion(tc.v) != tc.release || IsCandidateID(tc.v) != tc.candidate {
			t.Errorf("%q: release %v candidate %v, want %v and %v", tc.v, IsReleaseVersion(tc.v), IsCandidateID(tc.v), tc.release, tc.candidate)
		}
		d := example()
		d["RELEASE_VERSION"] = tc.v
		if _, err := FromMap(d); (err == nil) != (tc.v == "" || tc.release || tc.candidate) {
			t.Errorf("FromMap with RELEASE_VERSION %q: %v", tc.v, err)
		}
	}
	// Every character a candidate id may hold, and none of them a dot, which a release version needs.
	if strings.ContainsAny("0123456789TZ-abcdef", ".") || !strings.Contains(releaseForm, `\.`) {
		t.Fatal("the argument that no string is of both forms no longer holds")
	}
	const alphabet = "0123456789.-TZabcdefA"
	seed := uint32(7)
	for i := 0; i < 200000; i++ {
		n := 5 + int(seed%25)
		b := make([]byte, n)
		for j := range b {
			seed = seed*1664525 + 1013904223
			b[j] = alphabet[seed%21]
		}
		if s := string(b); IsReleaseVersion(s) && IsCandidateID(s) {
			t.Fatalf("%q is of both forms", s)
		}
	}
}

// ADR-0044: MAIL_MODE parent hands the sign-in notices to the parent, so the
// document must name its notification service and its domain; the address is
// https://<host> only and never one under the Sovereign's own name.
func TestParentModeNeedsTheURL(t *testing.T) {
	const own, parent, url = "alpha.example.org", "parent.example.net", "https://notification.parent.example.net"
	for _, tc := range []struct {
		mode, url, fqdn string
		pass            bool
	}{
		{"parent", url, parent, true},
		{"parent", "", parent, false},
		{"parent", url, "", false},
		{"parent", "", "", false},
		{"local", "", "", true},
		{"local", url, parent, true},
		{"none", "", parent, true},
	} {
		v := mustFromMap(t, with(example(), "MAIL_MODE", tc.mode, "ORIGIN_PARENT_NOTIFY_URL", tc.url, "ORIGIN_PARENT_FQDN", tc.fqdn,
			"ORIGIN_PARENT_MODEL_UPSTREAM", "false"))
		errs := v.Validate(own)
		switch {
		case tc.pass && len(errs) != 0:
			t.Errorf("mode %s url %q parent %q: want a pass, got %v", tc.mode, tc.url, tc.fqdn, errs)
		case !tc.pass && (len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "rule 3: MAIL_MODE is parent")):
			t.Errorf("mode %s url %q parent %q: want exactly the rule 3 error of the parent mode, got %v", tc.mode, tc.url, tc.fqdn, errs)
		}
	}
	for value, ok := range map[string]bool{
		"": true, url: true,
		"http://notification.parent.example.net": false, "https://notification.parent.example.net:443": false,
		"https://notification.parent.example.net/v1": false, "https://notification": false, "notification.parent.example.net": false,
	} {
		if _, err := FromMap(with(example(), "ORIGIN_PARENT_NOTIFY_URL", value)); (err == nil) != ok {
			t.Errorf("ORIGIN_PARENT_NOTIFY_URL %q: FromMap error %v, want accepted %v", value, err, ok)
		}
	}
	self := mustFromMap(t, with(example(), "ORIGIN_PARENT_NOTIFY_URL", "https://notification.alpha.example.org"))
	if errs := self.Validate(own); len(errs) != 1 || !strings.HasPrefix(errs[0].Error(), "rule 7: ORIGIN_PARENT_NOTIFY_URL") {
		t.Errorf("a notification address under the own name must fail rule 7, got %v", errs)
	}
}
