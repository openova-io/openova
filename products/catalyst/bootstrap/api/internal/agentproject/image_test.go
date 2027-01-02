package agentproject

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const (
	hexDigits = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	someSHA   = "@sha256:" + hexDigits
	ownImage  = "registry.example.test/acme/web" + someSHA
)

// foreignImages are the spellings of an image that is not one of Organization
// acme in the registry registry.example.test, each with what is wrong with it.
var foreignImages = map[string]string{
	"a public registry":                       "docker.io/library/nginx" + someSHA,
	"a public registry, the Organization's":   "docker.io/acme/web" + someSHA,
	"an unknown registry":                     "evil.example.com/miner/x" + someSHA,
	"an unknown registry, a path of ours":     "evil.example.com/acme/web" + someSHA,
	"a proxy path elsewhere":                  "evil.example.com/proxy-x/y" + someSHA,
	"a proxy path here":                       "registry.example.test/proxy-x/library/nginx" + someSHA,
	"another Organization":                    "registry.example.test/globex/web" + someSHA,
	"a project that begins alike":             "registry.example.test/acme-evil/web" + someSHA,
	"a project that begins alike, no hyphen":  "registry.example.test/acmeevil/web" + someSHA,
	"a project that begins alike, a dot":      "registry.example.test/acme.evil/web" + someSHA,
	"the Organization further down":           "registry.example.test/globex/acme/web" + someSHA,
	"the project without a repository":        "registry.example.test/acme" + someSHA,
	"a port that ours has not":                "registry.example.test:5000/acme/web" + someSHA,
	"an empty port":                           "registry.example.test:/acme/web" + someSHA,
	"a dot after the host":                    "registry.example.test./acme/web" + someSHA,
	"a host that begins alike":                "registry.example.test.evil.example.com/acme/web" + someSHA,
	"a host that ends alike":                  "evil-registry.example.test/acme/web" + someSHA,
	"the host in capitals":                    "Registry.Example.Test/acme/web" + someSHA,
	"the Organization in capitals":            "registry.example.test/ACME/web" + someSHA,
	"the repository in capitals":              "registry.example.test/acme/Web" + someSHA,
	"a user before the host":                  "registry.example.test@evil.example.com/acme/web" + someSHA,
	"an at sign in the path":                  "registry.example.test/acme/web@evil/x" + someSHA,
	"two digests":                             ownImage + someSHA,
	"a step up":                               "registry.example.test/acme/../globex/web" + someSHA,
	"an escaped step up":                      "registry.example.test/acme/%2e%2e/globex/web" + someSHA,
	"an empty segment":                        "registry.example.test//acme/web" + someSHA,
	"an empty segment below the Organization": "registry.example.test/acme//web" + someSHA,
	"a slash at the end":                      "registry.example.test/acme/" + someSHA,
	"a scheme":                                "https://registry.example.test/acme/web" + someSHA,
	"no registry":                             "acme/web" + someSHA,
	"a name alone":                            "web" + someSHA,
	"a tag and no digest":                     "registry.example.test/acme/web:1.2",
	"no tag and no digest":                    "registry.example.test/acme/web",
	"a tag on the Organization":               "registry.example.test/acme:1/web" + someSHA,
	"an empty tag":                            "registry.example.test/acme/web:" + someSHA,
	"a short digest":                          "registry.example.test/acme/web@sha256:0123",
	"a digest in capitals":                    "registry.example.test/acme/web@sha256:" + strings.ToUpper(hexDigits),
	"another digest":                          "registry.example.test/acme/web@sha512:" + hexDigits,
	"a blank before":                          " " + ownImage,
	"a blank after":                           ownImage + " ",
	"a line after":                            ownImage + "\ndocker.io/library/nginx" + someSHA,
	"a letter that looks alike":               "registry.example.test/\u0430cme/web" + someSHA,
	"nothing":                                 "",
}

// ownImages are images of the Organization in the registry of the installation.
var ownImages = []string{
	ownImage,
	"registry.example.test/acme/web:1.2" + someSHA,
	"registry.example.test/acme/shop/web_front/v-1.x" + someSHA,
}

// TestImageRefusal: one row for each spelling. The registry comes from the
// configuration, and a port counts as part of it.
func TestImageRefusal(t *testing.T) {
	for name, image := range foreignImages {
		if imageRefusal(image, "registry.example.test", "acme") == "" {
			t.Errorf("%s passes: %q", name, image)
		}
	}
	for _, image := range ownImages {
		if refused := imageRefusal(image, "registry.example.test", "acme"); refused != "" {
			t.Errorf("%q: %s", image, refused)
		}
	}
	if refused := imageRefusal("registry.example.test:8443/acme/web"+someSHA, "registry.example.test:8443", "acme"); refused != "" {
		t.Errorf("a registry with its port: %s", refused)
	}
	for name, c := range map[string]struct {
		image         any
		registry, org string
	}{
		"the registry without the port ours has": {ownImage, "registry.example.test:8443", "acme"},
		"no registry of its own":                 {ownImage, "", "acme"},
		"no registry and none named":             {"/acme/web" + someSHA, "", "acme"},
		"no Organization":                        {ownImage, "registry.example.test", ""},
		"an old Organization called nvidia":      {"registry.example.test/nvidia/tritonserver" + someSHA, "registry.example.test", "nvidia"},
		"one called node-artifacts":              {"registry.example.test/node-artifacts/k3s" + someSHA, "registry.example.test", "node-artifacts"},
		"one called like a proxy project":        {"registry.example.test/proxy-ghcr/a/b" + someSHA, "registry.example.test", "proxy-ghcr"},
		"a number":                               {json.Number("7"), "registry.example.test", "acme"},
		"a tree":                                 {map[string]any{"repository": ownImage}, "registry.example.test", "acme"},
		"null":                                   {nil, "registry.example.test", "acme"},
	} {
		if imageRefusal(c.image, c.registry, c.org) == "" {
			t.Errorf("%s passes", name)
		}
	}
}

// parametersOf is a body member for the image.
func parametersOf(t *testing.T, image string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"image": image})
	if err != nil {
		t.Fatal(err)
	}
	return `"parameters":` + string(raw)
}

// TestAStagingRunsAnImageOfItsOrganization: neither a create nor a change
// brings another image to the route, whatever its spelling; the refusal is a
// 403 with a sentence, and nothing is recorded or written.
func TestAStagingRunsAnImageOfItsOrganization(t *testing.T) {
	stage := listedStage(t)
	try := func(method, image string) (int, map[string]string, *rig) {
		r := newRig(t)
		r.offer(stage)
		path, body := installPath, installOf(stageBlueprint, "web", ","+parametersOf(t, image))
		if method == http.MethodPut {
			mine := staging("web", byShop, shopMark)
			r.put(t, mine, mine)
			r.live["helmrelease/acme/web"] = release("web", "web", "web")
			path, body = webPath, "{"+parametersOf(t, image)+"}"
		}
		code, out := r.call(agentFor("shop"), method, path, body)
		return code, out, r
	}
	for _, method := range []string{http.MethodPost, http.MethodPut} {
		for name, image := range foreignImages {
			code, out, r := try(method, image)
			// The pattern of the schema refuses some of them before the image is judged.
			if code != http.StatusForbidden || out["error"] != "image-refused" && out["error"] != "parameter-refused" || out["detail"] == "" || r.calls != 0 || len(r.bus.List("", nil, 0)) != 0 {
				t.Errorf("%s of %s: %d %v, the route ran %d times; want 403 and no run", method, name, code, out, r.calls)
			}
		}
		for _, image := range ownImages {
			if code, out, r := try(method, image); code != http.StatusOK || r.calls != 1 || !strings.Contains(r.body, image) {
				t.Errorf("%s of %s: %d %v, %d runs; want it to reach the route", method, image, code, out, r.calls)
			}
		}
	}
	for _, image := range []string{"docker.io/library/nginx" + someSHA, "registry.example.test/acme-evil/web" + someSHA} {
		if _, out, _ := try(http.MethodPost, image); out["error"] != "image-refused" || !strings.Contains(out["detail"], "registry.example.test/acme/<path>@sha256:<digest>") {
			t.Errorf("%s: %v, want image-refused that says what passes", image, out)
		}
	}
}

// TestAStagingWithoutAKnownRegistry: with no registry of its own, or one that
// cannot be read, no image is staged.
func TestAStagingWithoutAKnownRegistry(t *testing.T) {
	for name, c := range map[string]struct {
		registry Registry
		status   int
		code     string
	}{
		"nobody names one":  {nil, http.StatusForbidden, "image-refused"},
		"there is none":     {func() (string, error) { return "", nil }, http.StatusForbidden, "image-refused"},
		"it cannot be read": {func() (string, error) { return "registry.example.test", errors.New("no answer") }, http.StatusServiceUnavailable, "registry-unknown"},
	} {
		r := newRig(t)
		r.offer(listedStage(t))
		r.registry = c.registry
		code, out := r.call(agentFor("shop"), http.MethodPost, installPath, installOf(stageBlueprint, "web", ","+parametersOf(t, ownImage)))
		if code != c.status || out["error"] != c.code || r.calls != 0 {
			t.Errorf("%s: %d %v, %d runs; want %d %s", name, code, out, r.calls, c.status, c.code)
		}
	}
}

// TestAnImageThatStandsIsJudgedToo: a person's change of a staging's file may
// name any image; no agent moves such a staging on. Of an Application that is
// no staging an image that stands is not the agent's.
func TestAnImageThatStandsIsJudgedToo(t *testing.T) {
	other := map[string]any{"image": foreignImages["a public registry"]}
	for name, c := range map[string]struct {
		blueprint, body string
		status          int
	}{
		"the version":             {stageBlueprint, `{"version":"1.0.0"}`, http.StatusForbidden},
		"another parameter":       {stageBlueprint, `{"parameters":{"image":"` + foreignImages["a public registry"] + `","replicas":2}}`, http.StatusForbidden},
		"away from it":            {stageBlueprint, "{" + parametersOf(t, ownImage) + "}", http.StatusOK},
		"of one that is no stage": {"bp-wordpress", `{"parameters":{"image":"` + foreignImages["a public registry"] + `","replicas":2}}`, http.StatusOK},
	} {
		r := newRig(t)
		r.offer(listedStage(t))
		mine := app("web", c.blueprint, shopMark, other)
		r.put(t, mine, mine)
		r.live["helmrelease/acme/web"] = release("web", "web", "web")
		code, out := r.call(agentFor("shop"), http.MethodPut, webPath, c.body)
		if code != c.status || code == http.StatusForbidden && out["error"] != "image-refused" {
			t.Errorf("a change of %s: %d %v, want %d", name, code, out, c.status)
		}
	}
}

// TestRemovableField: the Blueprint in the cluster alone says that its
// Applications are stagings. Without the field, or without the Blueprint, the
// same Application, its marks in place, is nobody's to remove by an agent.
func TestRemovableField(t *testing.T) {
	for name, c := range map[string]struct {
		field any // nil takes it off
		gone  bool
		want  int
	}{
		"true":                   {true, false, http.StatusOK},
		"false":                  {false, false, http.StatusForbidden},
		"no field":               {nil, false, http.StatusForbidden},
		"a text":                 {"true", false, http.StatusForbidden},
		"no Blueprint of it any": {true, true, http.StatusForbidden},
	} {
		r := newRig(t)
		bp := listedStage(t)
		if c.field == nil {
			unstructured.RemoveNestedField(bp.Object, "spec", RemovableField)
		} else {
			_ = unstructured.SetNestedField(bp.Object, c.field, "spec", RemovableField)
		}
		if !c.gone {
			r.offer(bp)
		}
		mine := staging("web", byShop, shopMark)
		r.put(t, mine, mine)
		r.live["helmrelease/acme/web"] = release("web", "web", "web")
		code, out := r.call(agentFor("shop"), http.MethodDelete, webPath, "")
		if code != c.want || code == http.StatusForbidden && (out["error"] != "not-staged" || r.calls != 0) {
			t.Errorf("%s: %d %v, %d runs; want %d", name, code, out, r.calls, c.want)
		}
	}
}

// TestRemovableBlueprints: the published Blueprints of stagings are named
// here. Each is one an agent installs, its catalog entry says the same, and
// its chart renders nothing that stores and marks its Pods for the admission
// policy of the images.
func TestRemovableBlueprints(t *testing.T) {
	seed, err := os.ReadFile(filepath.Clean(filepath.Join(repository, "products", "catalyst", "chart", "templates", "catalog-seed", "blueprints.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var marks []string
	for dir, bp := range publishedAll(t) {
		marked := markedRemovable(intent.Deps{Cache: cache{"blueprint//" + bp.GetName(): bp}, ClusterID: "c"}, bp.GetName())
		for _, doc := range strings.Split(string(seed), "\n---") {
			if strings.Contains(doc, "\n  name: "+bp.GetName()+"\n") && strings.Contains(doc, "\n  "+RemovableField+": true\n") != marked {
				t.Errorf("%s: the catalog seed and the Blueprint do not say the same of %s", bp.GetName(), RemovableField)
			}
		}
		if !marked {
			continue
		}
		marks = append(marks, bp.GetName())
		if !markedInstallable(bp) {
			t.Errorf("%s: no agent installs it, so none stages it", bp.GetName())
		}
		if stores, _, _ := unstructured.NestedSlice(bp.Object, "spec", "manifests", "databaseClusters"); len(stores) != 0 {
			t.Errorf("%s declares databases: %v", bp.GetName(), stores)
		}
		labelled := false
		templates, _ := filepath.Glob(filepath.Join(dir, "chart", "templates", "*"))
		for _, path := range templates {
			text, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				continue // a folder
			}
			labelled = labelled || strings.Contains(string(text), "catalyst.openova.io/image-path: organization")
			for _, kind := range []string{"PersistentVolumeClaim", "StatefulSet", "Secret", "ExternalSecret", "Cluster"} {
				if strings.Contains(string(text), "\nkind: "+kind+"\n") {
					t.Errorf("%s: %s renders a %s, which a removal would lose", bp.GetName(), path, kind)
				}
			}
		}
		if !labelled {
			t.Errorf("%s: its Pods lack the label that holds them to the images of the Organization", bp.GetName())
		}
	}
	if !slices.Equal(marks, []string{stageBlueprint}) {
		t.Errorf("marked are %v, want %s alone", marks, stageBlueprint)
	}
}
