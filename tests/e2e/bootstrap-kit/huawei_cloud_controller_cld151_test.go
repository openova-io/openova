package bootstrapkit

// CLD-151: the chart bp-huawei-cloud-controller refuses to render without the
// values its template passes to `required`, so the release of slot 55c sets
// each one, on a Sovereign first booted before CLD-162 as on a new one: the
// cloud domain from a substitute of the huawei pack
// (infra/providers/huawei/provider-substitutes.yaml.tftpl) with the key it
// had before CLD-162 as its fallback, never a literal default; the region and
// the credentials from a key that the cloud-credentials block of
// infra/providers/huawei/main.tf writes into Secret
// flux-system/cloud-credentials on every Huawei Sovereign, never optional.
// The release is the HelmRelease huawei-cloud-controller, switches the chart
// on (its default renders nothing) and installs into kube-system, where the
// objects lived in bp-cilium and where the network policy of kube-system
// selects them.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	hccTemplate = "platform/huawei-cloud-controller/chart/templates/vpc-podcidr-route-reconciler.yaml"
	hccRelease  = ppKit + "/55c-bp-huawei-cloud-controller.yaml"
	hccSubsts   = "infra/providers/huawei/provider-substitutes.yaml.tftpl"
	hccMainTF   = "infra/providers/huawei/main.tf"
)

var (
	hccRequired = regexp.MustCompile(`required "[^"]*" \.Values\.([A-Za-z0-9_]+)`)
	hccSubstKey = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*):`)
	// hccSecretBlock is the heredoc of main.tf that becomes Secret
	// flux-system/cloud-credentials; hccSecretKey reads the keys inside it
	// only, so a key written into another heredoc does not count.
	hccSecretBlock = regexp.MustCompile(`(?s)cloud_credentials_secret_yaml_huawei\s*=\s*<<-EOT\n(.*?)\n[ \t]*EOT\n`)
	hccSecretKey   = regexp.MustCompile(`(?m)^\s+(huawei-[a-z0-9-]+):`)
	// hccFallback is the one form a value of spec.values takes: a substitute
	// of the pack with the key it had before CLD-162 as its fallback.
	hccFallback = regexp.MustCompile(`^\$\{([A-Z][A-Z0-9_]*):=\$\{([A-Z][A-Z0-9_]*)\}\}$`)
	// hccVarRef is one substitution without a nested one, as Flux's
	// post-build substitution reads it: ${NAME} or ${NAME:=default}.
	hccVarRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::=([^${}]*))?\}`)
	// hccSource pins which source feeds which required value: the fallback
	// form for spec.values, a key of cloud-credentials for valuesFrom. A value
	// read from the wrong source (the access and secret keys swapped, the
	// region and the project id swapped) renders and stays Ready while the job
	// writes no route, so only the pin sees it.
	hccSource = map[string]string{
		"cloud":           "${CLOUD_API_DOMAIN:=${HUAWEI_CLOUD_DOMAIN}}",
		"huaweiRegion":    "huawei-region",
		"huaweiAccessKey": "huawei-ak",
		"huaweiSecretKey": "huawei-sk",
		"huaweiProjectId": "huawei-project-id",
	}
	// hccCLD162 is the five substitutes CLD-162 (2c89d25cae) added to the
	// pack, each with the key a Sovereign first booted before it holds the
	// same value under, or "" where it holds none. Such a Sovereign keeps its
	// substitutes: they are written at first boot only.
	hccCLD162 = map[string]string{
		"CLOUD_API_DOMAIN":       "HUAWEI_CLOUD_DOMAIN",
		"CLOUD_AUTH_URL":         "HUAWEI_AUTH_URL",
		"CLOUD_REGION":           "",
		"CLOUD_API_INSECURE_TLS": "",
		"CLOUD_INSTALLATION":     "",
	}
)

// hccValuesFrom is one entry of spec.valuesFrom.
type hccValuesFrom struct {
	Kind       string `yaml:"kind"`
	Name       string `yaml:"name"`
	ValuesKey  string `yaml:"valuesKey"`
	TargetPath string `yaml:"targetPath"`
	Optional   bool   `yaml:"optional"`
}

// hccReleaseDoc is the part of the release the rules read.
type hccReleaseDoc struct {
	Kind string `yaml:"kind"`
	Spec struct {
		ReleaseName     string          `yaml:"releaseName"`
		TargetNamespace string          `yaml:"targetNamespace"`
		Values          map[string]any  `yaml:"values"`
		ValuesFrom      []hccValuesFrom `yaml:"valuesFrom"`
	} `yaml:"spec"`
}

// hccDecode returns the first document of the file that has a kind.
func hccDecode(text string) (hccReleaseDoc, error) {
	dec := yaml.NewDecoder(bytes.NewReader([]byte(text)))
	for {
		var d hccReleaseDoc
		if err := dec.Decode(&d); err != nil {
			if errors.Is(err, io.EOF) {
				return d, errors.New("the release file holds no document with a kind")
			}
			return d, fmt.Errorf("the release file does not parse: %w", err)
		}
		if d.Kind != "" {
			return d, nil
		}
	}
}

// hccSubstitute replaces the substitutions of a text as Flux's post-build
// substitution does, the inner one of ${A:=${B}} first: a name that is unset
// or empty is its default, or the empty text.
func hccSubstitute(text string, vars map[string]string) (string, error) {
	for strings.Contains(text, "${") {
		next := hccVarRef.ReplaceAllStringFunc(text, func(s string) string {
			m := hccVarRef.FindStringSubmatch(s)
			if v := vars[m[1]]; v != "" {
				return v
			}
			return m[2]
		})
		if next == text {
			return "", fmt.Errorf("a substitution form the test does not know is left: %.80s", text[strings.Index(text, "${"):])
		}
		text = next
	}
	return text, nil
}

// hccProblems judges the release against the template, the substitutes of the
// huawei pack and the keys main.tf writes into cloud-credentials, then renders
// it with the substitutes of a Sovereign first booted before CLD-162 and with
// those of a new one.
func hccProblems(template, release, substs, mainTF string) []string {
	var problems []string
	bad := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	var required []string
	seen := map[string]bool{}
	for _, m := range hccRequired.FindAllStringSubmatch(template, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			required = append(required, m[1])
		}
	}
	sort.Strings(required)
	if len(required) == 0 {
		bad("the template requires no value: the rules prove nothing")
	}
	substKeys, secretKeys := map[string]bool{}, map[string]bool{}
	for _, m := range hccSubstKey.FindAllStringSubmatch(substs, -1) {
		substKeys[m[1]] = true
	}
	if b := hccSecretBlock.FindStringSubmatch(mainTF); b == nil {
		bad("main.tf holds no cloud_credentials_secret_yaml_huawei block: no key is written into cloud-credentials")
	} else {
		for _, m := range hccSecretKey.FindAllStringSubmatch(b[1], -1) {
			secretKeys[m[1]] = true
		}
	}
	hr, err := hccDecode(release)
	if err != nil {
		return append(problems, err.Error())
	}
	if hr.Kind != "HelmRelease" {
		bad("the document is a %s; want a HelmRelease", hr.Kind)
	}
	if n := hr.Spec.ReleaseName; n != "huawei-cloud-controller" {
		bad("spec.releaseName is %q; want \"huawei-cloud-controller\"", n)
	}
	if v := hr.Spec.Values["enabled"]; v != true {
		bad("spec.values.enabled is %v: the chart renders nothing unless the release sets it true", v)
	}
	if ns := hr.Spec.TargetNamespace; ns != "kube-system" {
		bad("spec.targetNamespace is %q: the objects stay in kube-system", ns)
	}
	for _, f := range hr.Spec.ValuesFrom {
		if !seen[f.TargetPath] {
			bad("valuesFrom sets %s, which the template does not require", f.TargetPath)
		}
	}
	for _, key := range required {
		var froms []hccValuesFrom
		for _, f := range hr.Spec.ValuesFrom {
			if f.TargetPath == key {
				froms = append(froms, f)
			}
		}
		want, pinned := hccSource[key]
		if !pinned {
			bad("%s, a required value of the chart, has no pinned source in this test", key)
		}
		v, inValues := hr.Spec.Values[key]
		switch {
		case inValues && len(froms) == 0:
			s, _ := v.(string)
			m := hccFallback.FindStringSubmatch(s)
			switch {
			case m == nil:
				bad("spec.values.%s is %v: a substitute with its former key as the fallback, never a plain substitute or a literal default", key, v)
			case !substKeys[m[1]]:
				bad("spec.values.%s reads ${%s}, which the huawei pack does not substitute", key, m[1])
			case hccCLD162[m[1]] == "":
				bad("spec.values.%s reads ${%s}, which no Sovereign older than CLD-162 holds under a former key", key, m[1])
			case hccCLD162[m[1]] != m[2]:
				bad("spec.values.%s falls back to ${%s}; the former key of ${%s} is ${%s}", key, m[2], m[1], hccCLD162[m[1]])
			case pinned && s != want:
				bad("spec.values.%s is %s; want %s", key, s, want)
			}
		case !inValues && len(froms) == 1:
			f := froms[0]
			if f.Kind != "Secret" || f.Name != "cloud-credentials" {
				bad("%s comes from %s %s: the region and the credentials come from Secret cloud-credentials", key, f.Kind, f.Name)
			}
			if f.Optional {
				bad("%s is optional: a missing key fails the release by its name", key)
			}
			if !secretKeys[f.ValuesKey] {
				bad("%s reads key %s, which main.tf does not write into cloud-credentials", key, f.ValuesKey)
			} else if pinned && f.ValuesKey != want {
				bad("%s reads key %s; want %s", key, f.ValuesKey, want)
			}
		default:
			bad("%s, a required value of the chart, is set %d times by spec.values and %d times by spec.valuesFrom; want once", key, map[bool]int{true: 1}[inValues], len(froms))
		}
	}

	// The two renders: every substitute of the pack today, and the
	// substitutes of a Sovereign first booted before CLD-162 (without the
	// five keys it added, with the former keys).
	newVars, oldVars := map[string]string{}, map[string]string{}
	for k := range substKeys {
		newVars[k] = "v-" + k
		if _, added := hccCLD162[k]; !added {
			oldVars[k] = "v-" + k
		}
	}
	for k, former := range hccCLD162 {
		if !substKeys[k] {
			bad("the huawei pack no longer substitutes %s: the render of an older Sovereign proves nothing", k)
		}
		if former != "" {
			oldVars[former] = "v-" + former
		}
	}
	for _, r := range []struct {
		name string
		vars map[string]string
	}{{"a new Sovereign", newVars}, {"a Sovereign older than CLD-162", oldVars}} {
		text, err := hccSubstitute(release, r.vars)
		if err != nil {
			bad("on %s: %v", r.name, err)
			continue
		}
		d, err := hccDecode(text)
		if err != nil {
			bad("on %s: %v", r.name, err)
			continue
		}
		for _, key := range required {
			if v, ok := d.Spec.Values[key]; ok {
				if s, _ := v.(string); s == "" {
					bad("on %s, spec.values.%s renders empty", r.name, key)
				}
			}
		}
		for _, f := range d.Spec.ValuesFrom {
			if f.ValuesKey == "" || !secretKeys[f.ValuesKey] {
				bad("on %s, %s reads key %q, which cloud-credentials does not hold", r.name, f.TargetPath, f.ValuesKey)
			}
		}
	}
	return problems
}

// TestHuaweiCloudController_ReleaseSetsEveryRequiredValue: the release of
// slot 55c keeps every rule, and each rule fails on a file changed the wrong
// way.
func TestHuaweiCloudController_ReleaseSetsEveryRequiredValue(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // a file of this repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	tmpl, rel, subst, tf := read(hccTemplate), read(hccRelease), read(hccSubsts), read(hccMainTF)
	if p := hccProblems(tmpl, rel, subst, tf); len(p) != 0 {
		t.Errorf("the release of this repository: %q", p)
	}
	if n := len(hccRequired.FindAllString(tmpl, -1)); n != 5 {
		t.Errorf("the template passes %d values to required; want the five of the chart's README", n)
	}
	edit := func(s, from, to string) string {
		if !strings.Contains(s, from) {
			t.Fatalf("the text %q of a changed file is not in the file", from)
		}
		return strings.Replace(s, from, to, 1)
	}
	const (
		cloud     = "${CLOUD_API_DOMAIN:=${HUAWEI_CLOUD_DOMAIN}}"
		region    = "    - kind: Secret\n      name: cloud-credentials\n      valuesKey: huawei-region\n      targetPath: huaweiRegion\n"
		regionKey = "      huawei-region: \"${local.cloud_region}\"\n"
		extra     = "    - kind: Secret\n      name: cloud-credentials\n      valuesKey: huawei-ak\n      targetPath: huaweiEndpoint\n"
	)
	for name, c := range map[string]struct{ tmpl, rel, tf, want string }{
		"the region not set":                 {tmpl, edit(rel, region, ""), tf, "huaweiRegion, a required value of the chart, is set 0 times"},
		"the cloud domain a literal default": {tmpl, edit(rel, cloud, "cloud.example.test"), tf, "spec.values.cloud is cloud.example.test: a substitute with its former key"},
		"the fallback removed":               {tmpl, edit(rel, cloud, "${CLOUD_API_DOMAIN}"), tf, "on a Sovereign older than CLD-162, spec.values.cloud renders empty"},
		"a substitute the pack does not set": {tmpl, edit(rel, cloud, "${NO_SUCH_KEY:=${HUAWEI_CLOUD_DOMAIN}}"), tf, "reads ${NO_SUCH_KEY}, which the huawei pack does not substitute"},
		"another former key":                 {tmpl, edit(rel, cloud, "${CLOUD_API_DOMAIN:=${HUAWEI_AUTH_URL}}"), tf, "falls back to ${HUAWEI_AUTH_URL}; the former key of ${CLOUD_API_DOMAIN} is ${HUAWEI_CLOUD_DOMAIN}"},
		"the cloud domain from the IAM URL":  {tmpl, edit(rel, cloud, "${CLOUD_AUTH_URL:=${HUAWEI_AUTH_URL}}"), tf, "spec.values.cloud is ${CLOUD_AUTH_URL:=${HUAWEI_AUTH_URL}}; want " + cloud},
		"the region from a substitute again": {tmpl, edit(edit(rel, region, ""), "    enabled: true\n", "    enabled: true\n    huaweiRegion: \"${CLOUD_REGION}\"\n"), tf,
			"on a Sovereign older than CLD-162, spec.values.huaweiRegion renders empty"},
		"the region with a fallback no older Sovereign has": {tmpl, edit(edit(rel, region, ""), "    enabled: true\n", "    enabled: true\n    huaweiRegion: ${CLOUD_REGION:=${HUAWEI_REGION}}\n"), tf,
			"reads ${CLOUD_REGION}, which no Sovereign older than CLD-162 holds under a former key"},
		"the access key optional":         {tmpl, edit(rel, "      targetPath: huaweiAccessKey\n", "      targetPath: huaweiAccessKey\n      optional: true\n"), tf, "huaweiAccessKey is optional"},
		"the project from another Secret": {tmpl, edit(rel, "name: cloud-credentials\n      valuesKey: huawei-project-id", "name: other-credentials\n      valuesKey: huawei-project-id"), tf, "huaweiProjectId comes from Secret other-credentials"},
		"a key main.tf does not write":    {tmpl, edit(rel, "valuesKey: huawei-sk\n", "valuesKey: huawei-sk-x\n"), tf, "reads key huawei-sk-x, which main.tf does not write"},
		"the region key outside the block": {tmpl, rel, edit(tf, regionKey, "") + "\nlocals {\n  other_yaml = <<-EOT\n" + regionKey + "  EOT\n}\n",
			"huaweiRegion reads key huawei-region, which main.tf does not write into cloud-credentials"},
		"no cloud-credentials block":          {tmpl, rel, strings.ReplaceAll(tf, "cloud_credentials_secret_yaml_huawei", "cloud_credentials_secret_yaml_other"), "main.tf holds no cloud_credentials_secret_yaml_huawei block"},
		"the chart left switched off":         {tmpl, edit(rel, "    enabled: true\n", ""), tf, "spec.values.enabled is <nil>"},
		"another namespace":                   {tmpl, edit(rel, "targetNamespace: kube-system", "targetNamespace: openova-system"), tf, "spec.targetNamespace is \"openova-system\""},
		"another kind":                        {tmpl, edit(rel, "kind: HelmRelease", "kind: Kustomization"), tf, "the document is a Kustomization; want a HelmRelease"},
		"another release name":                {tmpl, edit(rel, "releaseName: huawei-cloud-controller", "releaseName: vpc-routes"), tf, "spec.releaseName is \"vpc-routes\""},
		"an extra valuesFrom target":          {tmpl, rel + extra, tf, "valuesFrom sets huaweiEndpoint, which the template does not require"},
		"a required value the release misses": {tmpl + "\n{{ required \"x\" .Values.huaweiEndpoint }}\n", rel, tf, "huaweiEndpoint, a required value of the chart, is set 0 times"},
		"a template without required":         {hccRequired.ReplaceAllString(tmpl, ".Values.$1"), rel, tf, "the template requires no value"},
		"the access and secret keys swapped": {tmpl, edit(edit(rel,
			"valuesKey: huawei-ak\n      targetPath: huaweiAccessKey", "valuesKey: huawei-sk\n      targetPath: huaweiAccessKey"),
			"valuesKey: huawei-sk\n      targetPath: huaweiSecretKey", "valuesKey: huawei-ak\n      targetPath: huaweiSecretKey"), tf,
			"huaweiAccessKey reads key huawei-sk; want huawei-ak"},
		"the region and the project id swapped": {tmpl, edit(edit(rel,
			"valuesKey: huawei-region\n      targetPath: huaweiRegion", "valuesKey: huawei-project-id\n      targetPath: huaweiRegion"),
			"valuesKey: huawei-project-id\n      targetPath: huaweiProjectId", "valuesKey: huawei-region\n      targetPath: huaweiProjectId"), tf,
			"huaweiRegion reads key huawei-project-id; want huawei-region"},
		"a required value without a pin": {tmpl + "\n{{ required \"x\" .Values.huaweiEndpoint }}\n",
			edit(rel, "    enabled: true\n", "    enabled: true\n    huaweiEndpoint: ${CLOUD_AUTH_URL:=${HUAWEI_AUTH_URL}}\n"), tf,
			"huaweiEndpoint, a required value of the chart, has no pinned source"},
	} {
		p := hccProblems(c.tmpl, c.rel, subst, c.tf)
		if !strings.Contains(strings.Join(p, "\n"), c.want) {
			t.Errorf("%s: the rules find %q; want one with %q", name, p, c.want)
		}
	}
}
