package bootstrapkit

// CLD-172: the CLI configuration tofu init reads for a Workspace.
// provider-opentofu v1.1.11 writes each credential of the Workspace's provider
// config into its folder under the base name of its filename, a Filesystem
// source read from the pod's files (internal/controller/namespaced/workspace/
// workspace.go lines 304 to 312), and runs init with TF_CLI_CONFIG_FILE=./.tofurc
// (internal/opentofu/opentofu.go line 187), which overrides the pod's setting
// (spike CLD-050, E5). The test renders the two Flux paths as Flux does (the
// kustomize API of the pinned Flux, then the post-build substitution with
// tests/fixtures/variables/today.env), builds the pod's files from the
// ConfigMap volumes of provider-opentofu's runtime config, and judges the
// .tofurc in the folder of every Workspace and provider config of the render:
// one provider_installation, one method, an oci_mirror for
// registry.opentofu.org/*/*. Known limit: it judges the text without its # and
// // comments; it does not parse HCL.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// The Flux paths of the Kustomizations infrastructure-providers and
// infrastructure-config.
var cldPaths = []string{"clusters/_template/infrastructure/providers", "clusters/_template/infrastructure"}

const (
	cldPodNamespace = "crossplane-system" // where the provider pod runs
	cldContainer    = "package-runtime"   // the provider's container in its runtime config
	cldCloud        = "ClusterProviderConfig <nil>/cloud"
)

var (
	cldVariable = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(:?[=-](.*))?$`)
	cldComment  = regexp.MustCompile(`(?m)(#|//).*$`)
	cldTemplate = regexp.MustCompile(`\brepository_template\s*=\s*"[^"$]+/\$\{namespace\}/\$\{type\}"`)
	cldInclude  = regexp.MustCompile(`\binclude\s*=\s*\[\s*"registry\.opentofu\.org/\*/\*"\s*\]`)
	cldMethods  = []string{"provider_installation", "oci_mirror", "direct", "network_mirror", "filesystem_mirror", "dev_overrides"}
)

// cldObject is one object of a Flux path: as kustomize built it, and as Flux
// applies it after the post-build substitution.
type cldObject struct{ built, applied map[string]any }

// cldRender builds the Flux paths and substitutes each object as Flux does.
func cldRender(t *testing.T, root string) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, o := range cldObjects(t, root, cldPaths, cldToday(t, root)) {
		docs = append(docs, o.applied)
	}
	return docs
}

// cldToday reads the variables of tests/fixtures/variables/today.env.
func cldToday(t *testing.T, root string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(root, "tests", "fixtures", "variables", "today.env")))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
			vars[k] = v
		}
	}
	return vars
}

// cldObjects builds paths and substitutes vars in each object as Flux does.
func cldObjects(t *testing.T, root string, paths []string, vars map[string]string) []cldObject {
	t.Helper()
	opts := krusty.MakeDefaultOptions()
	opts.LoadRestrictions = types.LoadRestrictionsNone
	opts.PluginConfig = types.DisabledPluginConfig()
	var objects []cldObject
	for _, p := range paths {
		m, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), filepath.Join(root, p))
		if err != nil {
			t.Fatalf("kustomize build %s: %v", p, err)
		}
		for _, r := range m.Resources() {
			text, err := r.AsYAML()
			if err != nil {
				t.Fatal(err)
			}
			var o cldObject
			if err := yaml.Unmarshal(text, &o.built); err != nil {
				t.Fatalf("%s: %v", r.CurId(), err)
			}
			if r.GetAnnotations()["kustomize.toolkit.fluxcd.io/substitute"] != "disabled" {
				s, err := cldSubstitute(string(text), vars)
				if err != nil {
					t.Fatalf("%s: %v", r.CurId(), err)
				}
				text = []byte(s)
			}
			if err := yaml.Unmarshal(text, &o.applied); err != nil {
				t.Fatalf("%s: %v", r.CurId(), err)
			}
			objects = append(objects, o)
		}
	}
	return objects
}

// cldSubstitute is Flux's post-build substitution: $$ is one $, ${NAME} its
// value or the empty text, ${NAME:=d}, ${NAME:-d}, ${NAME=d} and ${NAME-d}
// the value or else d.
func cldSubstitute(s string, vars map[string]string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], "$$"):
			b.WriteByte('$')
			i++
		case strings.HasPrefix(s[i:], "${"):
			// The } of this variable: its default may hold a further ${...}.
			end, inner := strings.IndexByte(s[i:], '}'), i+2
			for end >= 0 && strings.Count(s[inner:i+end], "${") > strings.Count(s[inner:i+end], "}") {
				next := strings.IndexByte(s[i+end+1:], '}')
				if next < 0 {
					end = -1
					break
				}
				end += next + 1
			}
			if end < 0 {
				return "", errors.New("a ${ without its }")
			}
			m := cldVariable.FindStringSubmatch(s[i+2 : i+end])
			if m == nil {
				return "", fmt.Errorf("%q is no variable", s[i:i+end+1])
			}
			if v, ok := vars[m[1]]; ok && (v != "" || m[2] == "") {
				b.WriteString(v)
			} else {
				fallback, err := cldSubstitute(m[3], vars)
				if err != nil {
					return "", err
				}
				b.WriteString(fallback)
			}
			i += end
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String(), nil
}

// cldPodFiles are the provider pod's files from Git: the keys of each
// ConfigMap volume the provider's container mounts, under its mount path.
func cldPodFiles(docs []map[string]any) (map[string]string, []string) {
	runtime := ""
	for _, d := range docs {
		if pkg, _ := mcGet(d, "spec.package"); d["kind"] == "Provider" && strings.Contains(fmt.Sprint(pkg), "/provider-opentofu@") {
			rc, _ := mcGet(d, "spec.runtimeConfigRef.name")
			runtime = fmt.Sprint(rc)
		}
	}
	drc := cldOne(docs, "DeploymentRuntimeConfig <nil>/"+runtime)
	if drc == nil {
		return nil, []string{fmt.Sprintf("the render holds no DeploymentRuntimeConfig %q that the Provider provider-opentofu names", runtime)}
	}
	volumes := map[string]map[string]any{}
	vs, _ := mcGet(drc, "spec.deploymentTemplate.spec.template.spec.volumes")
	for _, v := range cldList(vs) {
		volumes[fmt.Sprint(v["name"])] = v
	}
	files, problems := map[string]string{}, []string(nil)
	cs, _ := mcGet(drc, "spec.deploymentTemplate.spec.template.spec.containers")
	for _, c := range cldList(cs) {
		for _, mount := range cldList(c["volumeMounts"]) {
			cm, _ := volumes[fmt.Sprint(mount["name"])]["configMap"].(map[string]any)
			if c["name"] != cldContainer || cm == nil {
				continue
			}
			if mount["subPath"] != nil || cm["items"] != nil {
				problems = append(problems, fmt.Sprintf("volume %v: a subPath or items, which this test does not model", mount["name"]))
				continue
			}
			doc := cldOne(docs, fmt.Sprintf("ConfigMap %s/%v", cldPodNamespace, cm["name"]))
			if doc == nil && cm["optional"] == true {
				// Written in the cluster, not from Git (openbao-listener-ca, by
				// bp-openbao): the kubelet starts the pod without it, so it adds
				// no file here, and a credential that read one is still reported.
				continue
			}
			if doc == nil {
				problems = append(problems, fmt.Sprintf("volume %v names ConfigMap %v, which the render does not hold", mount["name"], cm["name"]))
				continue
			}
			data, _ := doc["data"].(map[string]any)
			for k, v := range data {
				files[path.Join(fmt.Sprint(mount["mountPath"]), k)] = fmt.Sprint(v)
			}
		}
	}
	return files, problems
}

// cldFolder is what provider-opentofu writes into a Workspace's folder for the
// credentials of its provider config (a Filesystem source from the pod's files).
// The one Secret source is the Git login .git-credentials (SOV-716), which only
// git reads; its value is not in the render, so the folder holds it empty.
func cldFolder(pc map[string]any, pod map[string]string) (map[string]string, []string) {
	folder, problems := map[string]string{}, []string(nil)
	creds, _ := mcGet(pc, "spec.credentials")
	for _, c := range cldList(creds) {
		name := filepath.Base(fmt.Sprint(c["filename"]))
		switch c["source"] {
		case "None":
			folder[name] = ""
		case "Filesystem":
			p, _ := mcGet(c, "fs.path")
			content, ok := pod[fmt.Sprint(p)]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: credential %s reads %v, which is no file of the provider pod", mcID(pc), name, p))
				continue
			}
			folder[name] = content
		default:
			if name == ".git-credentials" && c["source"] == "Secret" {
				folder[name] = ""
				continue
			}
			problems = append(problems, fmt.Sprintf("%s: credential %s has source %v; this test models only None, Filesystem and the Secret of .git-credentials", mcID(pc), name, c["source"]))
		}
	}
	return folder, problems
}

// cldJudge judges the .tofurc in the folder of every Workspace of the render
// and of every provider config, and counts the Workspaces per provider config.
func cldJudge(docs []map[string]any) ([]string, map[string]int) {
	pod, problems := cldPodFiles(docs)
	judged := map[string]int{}
	judge := func(who string, pc map[string]any) {
		folder, p := cldFolder(pc, pod)
		problems = append(problems, p...)
		text, ok := folder[".tofurc"]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: no .tofurc in the folder of a Workspace of %s; init then installs from the public registry", who, mcID(pc)))
			return
		}
		for _, p := range cldCLIProblems(text) {
			problems = append(problems, fmt.Sprintf("%s: the .tofurc of %s %s", who, mcID(pc), p))
		}
	}
	for _, d := range docs {
		group := fmt.Sprint(d["apiVersion"])
		switch {
		case d["kind"] == "ProviderConfig" || d["kind"] == "ClusterProviderConfig":
			judge(mcID(d), d)
		case d["kind"] == "Workspace" && strings.HasPrefix(group, "opentofu."):
			kind, _ := mcGet(d, "spec.providerConfigRef.kind")
			if kind == nil {
				kind = map[bool]string{true: "ClusterProviderConfig", false: "ProviderConfig"}[strings.HasPrefix(group, "opentofu.m.")]
			}
			name, _ := mcGet(d, "spec.providerConfigRef.name")
			id := fmt.Sprintf("%v <nil>/%v", kind, name)
			if pc := cldOne(docs, id); pc != nil {
				judged[id]++
				judge(mcID(d), pc)
			} else {
				problems = append(problems, fmt.Sprintf("%s names %s, which the render does not hold", mcID(d), id))
			}
		}
	}
	return problems, judged
}

// cldCLIProblems judges a CLI configuration: one provider_installation, one
// method, an oci_mirror for registry.opentofu.org/*/* by namespace and type.
func cldCLIProblems(text string) []string {
	text = cldComment.ReplaceAllString(text, "")
	blocks := map[string]int{}
	for _, b := range cldMethods {
		if n := len(regexp.MustCompile(`(^|[^A-Za-z0-9_])`+b+`\s*\{`).FindAllString(text, -1)); n > 0 {
			blocks[b] = n
		}
	}
	var problems []string
	if blocks["provider_installation"] != 1 {
		problems = append(problems, fmt.Sprintf("has %d provider_installation blocks, want 1", blocks["provider_installation"]))
	}
	delete(blocks, "provider_installation")
	if !reflect.DeepEqual(blocks, map[string]int{"oci_mirror": 1}) {
		problems = append(problems, fmt.Sprintf("installs with %v, want exactly one oci_mirror and no direct, network_mirror, filesystem_mirror or dev_overrides", blocks))
	}
	if !cldTemplate.MatchString(text) {
		problems = append(problems, "has no repository_template <host and path>/${namespace}/${type}")
	}
	if !cldInclude.MatchString(text) || regexp.MustCompile(`\bexclude\s*=`).MatchString(text) {
		problems = append(problems, "does not include exactly [registry.opentofu.org/*/*], or excludes")
	}
	return problems
}

func cldList(v any) []map[string]any {
	var out []map[string]any
	l, _ := v.([]any)
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func cldOne(docs []map[string]any, id string) map[string]any {
	for _, d := range docs {
		if mcID(d) == id {
			return d
		}
	}
	return nil
}

func TestCLD172_UnitWorkspaceInstallsProvidersOnlyFromTheMirror(t *testing.T) {
	problems, judged := cldJudge(cldRender(t, repoRoot(t)))
	for _, p := range problems {
		t.Error(p)
	}
	if judged[cldCloud] == 0 {
		t.Errorf("no Workspace of the render names %s: %v", cldCloud, judged)
	}
	t.Logf("Workspaces judged per provider config: %v", judged)
}

func TestCLD172_EachRuleFails(t *testing.T) {
	base, err := json.Marshal(cldRender(t, repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	cred := func(docs []map[string]any) map[string]any {
		creds, _ := mcGet(cldOne(docs, cldCloud), "spec.credentials")
		return cldList(creds)[0]
	}
	tofurc := func(old, new string) func([]map[string]any) {
		return func(docs []map[string]any) {
			data := cldOne(docs, "ConfigMap crossplane-system/opentofu-cli-config")["data"].(map[string]any)
			if !strings.Contains(fmt.Sprint(data[".tofurc"]), old) {
				t.Fatalf("the CLI configuration holds no %q", old)
			}
			data[".tofurc"] = strings.Replace(fmt.Sprint(data[".tofurc"]), old, new, 1)
		}
	}
	cases := []struct {
		name, want string
		change     func([]map[string]any)
	}{
		{"cloud has no credential", "Workspace catalyst-infra/state-canary: no .tofurc in the folder of a Workspace of " + cldCloud,
			func(docs []map[string]any) { delete(cldOne(docs, cldCloud)["spec"].(map[string]any), "credentials") }},
		{"another file name", "Workspace catalyst-infra/state-canary: no .tofurc in the folder of a Workspace of " + cldCloud,
			func(docs []map[string]any) { cred(docs)["filename"] = "tofurc" }},
		{"a path the pod does not mount", cldCloud + ": credential .tofurc reads /etc/opentofu/.tofurc, which is no file",
			func(docs []map[string]any) { cred(docs)["fs"] = map[string]any{"path": "/etc/opentofu/.tofurc"} }},
		{"a Secret source", cldCloud + ": credential .tofurc has source Secret",
			func(docs []map[string]any) { cred(docs)["source"] = "Secret" }},
		{"a second Secret source under another name", cldCloud + ": credential cloud.auto.tfvars has source Secret",
			func(docs []map[string]any) {
				creds, _ := mcGet(cldOne(docs, cldCloud), "spec.credentials")
				cldList(creds)[1]["filename"] = "cloud.auto.tfvars"
			}},
		{"the pod mounts no such ConfigMap", cldCloud + ": credential .tofurc reads /etc/opentofu/cli/.tofurc, which is no file",
			func(docs []map[string]any) {
				cldOne(docs, "ConfigMap crossplane-system/opentofu-cli-config")["metadata"] = map[string]any{"name": "x"}
			}},
		{"a ConfigMap Git does not hold, not optional", "volume openbao-listener-ca names ConfigMap openbao-listener-ca, which the render does not hold",
			func(docs []map[string]any) {
				for _, d := range docs {
					vs, _ := mcGet(d, "spec.deploymentTemplate.spec.template.spec.volumes")
					for _, v := range cldList(vs) {
						if cm, ok := v["configMap"].(map[string]any); ok && cm["name"] == "openbao-listener-ca" {
							delete(cm, "optional")
						}
					}
				}
			}},
		{"a direct method", cldCloud + " installs with map[direct:1 oci_mirror:1]", tofurc("  }\n}", "  }\n  direct {}\n}")},
		{"a second mirror", cldCloud + " installs with map[oci_mirror:2]", tofurc("  }\n}", "  }\n  oci_mirror {\n  }\n}")},
		{"a network mirror instead", cldCloud + " installs with map[network_mirror:1]", tofurc("oci_mirror {", "network_mirror {")},
		{"no provider_installation", cldCloud + " has 0 provider_installation blocks", tofurc("provider_installation {", "provider_installations {")},
		{"two provider_installation", cldCloud + " has 2 provider_installation blocks", tofurc("  }\n}", "  }\n}\nprovider_installation {\n}")},
		{"another include", cldCloud + " does not include exactly", tofurc(`"registry.opentofu.org/*/*"]`, `"registry.opentofu.org/*/*", "registry.terraform.io/*/*"]`)},
		{"an exclude", cldCloud + " does not include exactly", tofurc("include ", "exclude = []\n    include ")},
		{"a template without the type", cldCloud + " has no repository_template", tofurc("/${type}", "")},
	}
	for _, c := range cases {
		var docs []map[string]any
		if err := json.Unmarshal(base, &docs); err != nil {
			t.Fatal(err)
		}
		c.change(docs)
		problems, _ := cldJudge(docs)
		if !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: no problem names %q; the problems: %q", c.name, c.want, problems)
		}
	}
}
