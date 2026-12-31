package handlers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The organization-controller writes this service's right to Secrets into each
// Organization's tree. The tests read its text from the repository (the
// workflow's paths include both files).
var secretRightSources = map[string]string{
	"{{ .Slug }}": filepath.Join("..", "..", "..", "controllers", "organization", "internal", "gitops", "manifests.go"),
	"flux-system": filepath.Join("..", "..", "..", "controllers", "organization", "internal", "gitops", "region_local.go"),
}

var secretRightText = regexp.MustCompile(`resources: \["secrets"\]\n    resourceNames: \["(tenant-\{\{ \.Slug \}\}-kubeconfig)"\]\n    verbs: \["get"\]`)

// allowedSecretPaths are the GETs the Kubernetes API allows this service for
// the Organization slug: one Secret by name in each of two namespaces.
func allowedSecretPaths(t *testing.T, slug string) map[string]bool {
	t.Helper()
	allowed := map[string]bool{}
	for namespace, source := range secretRightSources {
		raw, err := os.ReadFile(source) // #nosec G304 -- one of the two files above
		if err != nil {
			t.Fatal(err)
		}
		names := secretRightText.FindAllStringSubmatch(string(raw), -1)
		if len(names) != 1 {
			t.Fatalf("%s gives this service %d rights to a Secret by name, want 1", source, len(names))
		}
		path := "/api/v1/namespaces/" + namespace + "/secrets/" + names[0][1]
		allowed[strings.ReplaceAll(path, "{{ .Slug }}", slug)] = true
	}
	return allowed
}

// The wait for the Organization's kubeconfig asks for nothing outside its
// right, and it needs the whole of it.
func TestWaitForKubeconfigHeld_StaysWithinItsRight(t *testing.T) {
	allowed := allowedSecretPaths(t, "acme")
	asked := map[string]bool{}
	get := func(path string) ([]byte, error) {
		asked[path] = true
		if !allowed[path] {
			t.Errorf("GET %s is outside the service's right", path)
			return nil, errors.New("k8s GET " + path + ": status 403")
		}
		return []byte(heldKubeconfig), nil
	}
	if err := waitForKubeconfigHeld(context.Background(), get, "acme", 50*time.Millisecond, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	for path := range allowed {
		if !asked[path] {
			t.Errorf("the right to GET %s is not used", path)
		}
	}
}

// While Flux has not applied the right in flux-system yet, the API refuses that
// one read; the wait goes on and returns once the right is there.
func TestWaitForKubeconfigHeld_WaitsForItsRight(t *testing.T) {
	allowed := allowedSecretPaths(t, "acme")
	refused := 0
	get := func(path string) ([]byte, error) {
		late := strings.Contains(path, "/flux-system/")
		if !allowed[path] || late && refused < 3 {
			refused++
			return nil, errors.New("k8s GET " + path + ": status 403")
		}
		return []byte(heldKubeconfig), nil
	}
	if err := waitForKubeconfigHeld(context.Background(), get, "acme", time.Minute, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if refused != 3 {
		t.Errorf("%d refusals, want 3", refused)
	}
}
