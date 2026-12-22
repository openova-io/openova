package bootstrapkit

// The Git login of the OpenTofu provider. A Remote Workspace takes its module
// from the private repository openova/provider-pack; provider-opentofu gives
// git the credential .git-credentials of the Workspace's provider config (spike
// CLD-050, E4). The provider reads every credential before every run, the state
// canary's included, so the file must exist before the login does. The test
// renders the two Flux paths as Flux does (cldRender) and lays the sources of
// the pod's volume over each other as the kubelet does.

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"testing"
)

const (
	tglFile   = ".git-credentials"
	tglSecret = "provider-pack-git" // #nosec G101 -- the name of a Secret object, not a credential
	tglLogin  = "http://reader:fixture@git.example.invalid:3000\n"
)

// tglContent is the content of file in the provider pod: "" and false when no
// projected volume of the container holds it. secrets are the Secrets that
// exist in the pod's namespace.
func tglContent(docs []map[string]any, file string, secrets map[string]map[string]string) (string, bool, error) {
	drc := cldOne(docs, "DeploymentRuntimeConfig <nil>/provider-opentofu")
	if drc == nil {
		return "", false, fmt.Errorf("no DeploymentRuntimeConfig provider-opentofu")
	}
	volumes := map[string]any{}
	vs, _ := mcGet(drc, "spec.deploymentTemplate.spec.template.spec.volumes")
	for _, v := range cldList(vs) {
		volumes[fmt.Sprint(v["name"])] = v["projected"]
	}
	content, found := "", false
	cs, _ := mcGet(drc, "spec.deploymentTemplate.spec.template.spec.containers")
	for _, c := range cldList(cs) {
		if c["name"] != cldContainer {
			continue
		}
		for _, mount := range cldList(c["volumeMounts"]) {
			projected, _ := volumes[fmt.Sprint(mount["name"])].(map[string]any)
			if projected == nil || path.Dir(file) != mount["mountPath"] {
				continue
			}
			for _, source := range cldList(projected["sources"]) {
				for kind, s := range source {
					ref, _ := s.(map[string]any)
					if ref["items"] != nil {
						return "", false, fmt.Errorf("source %s lists items", kind)
					}
					keys := map[string]string{}
					switch kind {
					case "configMap":
						cm := cldOne(docs, fmt.Sprintf("ConfigMap %s/%v", cldPodNamespace, ref["name"]))
						if cm == nil {
							return "", false, fmt.Errorf("ConfigMap %v is not in the render: the pod does not start", ref["name"])
						}
						data, _ := cm["data"].(map[string]any)
						for k, v := range data {
							keys[k] = fmt.Sprint(v)
						}
					case "secret":
						name := fmt.Sprint(ref["name"])
						if secrets[name] == nil && ref["optional"] != true {
							return "", false, fmt.Errorf("Secret %s is not optional: the pod does not start without it", name)
						}
						keys = secrets[name]
					}
					if v, ok := keys[path.Base(file)]; ok {
						content, found = v, true
					}
				}
			}
		}
	}
	return content, found, nil
}

// tglJudge lists what keeps the Git login from the Workspaces of the
// ClusterProviderConfig cloud.
func tglJudge(docs []map[string]any) []string {
	creds, _ := mcGet(cldOne(docs, cldCloud), "spec.credentials")
	file := ""
	for _, c := range cldList(creds) {
		if c["filename"] == tglFile && c["source"] == "Filesystem" {
			p, _ := mcGet(c, "fs.path")
			file = fmt.Sprint(p)
		}
	}
	if file == "" {
		return []string{cldCloud + " has no Filesystem credential " + tglFile + ": git has no login for the private repository of the modules"}
	}
	var problems []string
	for _, c := range []struct {
		name, want string
		secrets    map[string]map[string]string
	}{
		{"before the login exists", "", nil},
		{"once the login exists", tglLogin, map[string]map[string]string{tglSecret: {tglFile: tglLogin}}},
	} {
		got, ok, err := tglContent(docs, file, c.secrets)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", c.name, err))
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: the pod has no file %s, and every Workspace of the config fails", c.name, file))
		case got != c.want:
			problems = append(problems, fmt.Sprintf("%s: %s holds %q, want %q", c.name, file, got, c.want))
		}
	}
	return problems
}

func TestTofuGitLogin_ReachesTheWorkspacesOfCloud(t *testing.T) {
	for _, p := range tglJudge(cldRender(t, repoRoot(t))) {
		t.Error(p)
	}
}

func TestTofuGitLogin_EachRuleFails(t *testing.T) {
	base, err := json.Marshal(cldRender(t, repoRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	volume := func(docs []map[string]any) map[string]any {
		vs, _ := mcGet(cldOne(docs, "DeploymentRuntimeConfig <nil>/provider-opentofu"), "spec.deploymentTemplate.spec.template.spec.volumes")
		for _, v := range cldList(vs) {
			if v["name"] == "opentofu-git-login" {
				return v["projected"].(map[string]any)
			}
		}
		t.Fatal("no volume opentofu-git-login")
		return nil
	}
	for _, c := range []struct {
		name, want string
		change     func([]map[string]any)
	}{
		{"no credential", "has no Filesystem credential", func(docs []map[string]any) {
			delete(cldOne(docs, cldCloud)["spec"].(map[string]any), "credentials")
		}},
		{"no empty file", "before the login exists: the pod has no file", func(docs []map[string]any) {
			v := volume(docs)
			v["sources"] = v["sources"].([]any)[1:]
		}},
		{"the empty file over the login", "once the login exists: ", func(docs []map[string]any) {
			s := volume(docs)["sources"].([]any)
			s[0], s[1] = s[1], s[0]
		}},
		{"a login the pod waits for", "is not optional", func(docs []map[string]any) {
			delete(volume(docs)["sources"].([]any)[1].(map[string]any)["secret"].(map[string]any), "optional")
		}},
	} {
		var docs []map[string]any
		if err := json.Unmarshal(base, &docs); err != nil {
			t.Fatal(err)
		}
		c.change(docs)
		if got := strings.Join(tglJudge(docs), "\n"); !strings.Contains(got, c.want) {
			t.Errorf("%s: no problem names %q; the problems: %q", c.name, c.want, got)
		}
	}
}
