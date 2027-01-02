package agentproject

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/services/shared/orgslug"
)

// TestEveryProjectOfTheRegistryIsReserved reads the projects that the registry
// chart creates on a Sovereign from its values: no Organization may take the
// name of one, and no staging of an Organization that has it runs its images.
// Every text under registryProjects counts as the path of a project but for
// the keys named here, so a new key of the chart is held without a change.
func TestEveryProjectOfTheRegistryIsReserved(t *testing.T) {
	platform := filepath.Join("..", "..", "..", "..", "..", "..", "platform")
	raw, err := os.ReadFile(filepath.Join(platform, "harbor", "chart", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		RegistryProjects map[string]any `json:"registryProjects"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"enabled", "image", "proxyProjectsJSON", "origin"} {
		if _, ok := values.RegistryProjects[key]; !ok {
			t.Errorf("registryProjects.%s, which names no project, is not in the values", key)
		}
		delete(values.RegistryProjects, key)
	}
	var projects []string
	var read func(key string, v any)
	read = func(key string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				read(key+"."+k, e)
			}
		case []any:
			for _, e := range v {
				read(key, e)
			}
		case string:
			project, _, _ := strings.Cut(v, "/")
			projects = append(projects, project)
			if !orgslug.Reserved(project) || !orgslug.RegistryProject(project) {
				t.Errorf("%s: a new Organization may be called %q, and then the platform's images are its own; add it to registryProjects of orgslug", key, project)
			}
		default:
			t.Errorf("%s is %v, no path of a project", key, v)
		}
	}
	read("registryProjects", values.RegistryProjects)
	for _, known := range []string{"openova-io", "node-artifacts", "nvidia", "proxy-dockerhub", "proxy-xpkg", "proxy-vulndb"} {
		if !slices.Contains(projects, known) {
			t.Errorf("%q was not read from the values", known)
		}
	}

	policy, err := os.ReadFile(filepath.Join(platform, "kyverno-policies", "chart", "templates", "organization-image-path-admission.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`variables\.organization in \[([^\]]*)\] \|\|\s+variables\.organization\.startsWith\('proxy-'\)`).FindSubmatch(policy)
	if m == nil {
		t.Fatal("the admission policy organization-image-path names no project of the platform")
	}
	var held []string
	for _, w := range strings.Split(string(m[1]), ",") {
		held = append(held, strings.Trim(strings.TrimSpace(w), "'"))
	}
	var want []string
	for _, w := range orgslug.Words() {
		if orgslug.RegistryProject(w) {
			want = append(want, w)
		}
	}
	slices.Sort(held)
	slices.Sort(want)
	if !slices.Equal(held, want) {
		t.Errorf("the admission policy refuses the projects %q, orgslug %q", held, want)
	}
}
