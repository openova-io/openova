package agentadmission

import (
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	imagePath      = "organization-image-path"
	imagePathLabel = "catalyst.openova.io/image-path"
	stageRegistry  = "registry.example.test"
)

var (
	sha        = "@sha256:" + strings.Repeat("0123456789abcdef", 4)
	ownImage   = stageRegistry + "/acme/web" + sha
	otherImage = stageRegistry + "/acme/web@sha256:" + strings.Repeat("a", 64)
	foreign    = "docker.io/library/nginx" + sha
)

// stagingPod is a Pod of a staging in the namespace of Organization acme.
func stagingPod(t *testing.T, images ...string) *unstructured.Unstructured {
	t.Helper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Labels: map[string]string{imagePathLabel: "organization"}}}
	for i, image := range images {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "c" + string(rune('0'+i)), Image: image})
	}
	return toUnstructured(t, "Pod", p)
}

// also adds a container with image to the list key.
func also(o *unstructured.Unstructured, key, image string) *unstructured.Unstructured {
	c := o.DeepCopy()
	list, _, _ := unstructured.NestedSlice(c.Object, "spec", key)
	_ = unstructured.SetNestedSlice(c.Object, append(list, map[string]any{"name": "more", "image": image}), "spec", key)
	return c
}

func unlabelled(o *unstructured.Unstructured) *unstructured.Unstructured {
	c := o.DeepCopy()
	c.SetLabels(nil)
	return c
}

func in(o *unstructured.Unstructured, namespace string) *unstructured.Unstructured {
	c := o.DeepCopy()
	c.SetNamespace(namespace)
	return c
}

func imagePathTable(t *testing.T) []request {
	t.Helper()
	own := stagingPod(t, ownImage)
	table := []request{
		{"an image of the Organization", flux, own, nil, admitted},
		{"with a tag beside the digest", flux, stagingPod(t, stageRegistry+"/acme/web:1.2"+sha), nil, admitted},
		{"deeper", flux, stagingPod(t, stageRegistry+"/acme/shop/web_front"+sha), nil, admitted},
		{"a second container", flux, stagingPod(t, ownImage, foreign), nil, 0},
		{"an init container", flux, also(own, "initContainers", foreign), nil, 0},
		// judge sends these two by the subresource a debug container arrives by.
		{"an ephemeral container", flux, also(own, "ephemeralContainers", foreign), own, 0},
		{"an ephemeral container of the Organization", flux, also(own, "ephemeralContainers", otherImage), own, admitted},
		{"no image", flux, stagingPod(t, ""), nil, 0},
		{"changed to another of the Organization", flux, stagingPod(t, otherImage), own, admitted},
		{"changed to a foreign one", flux, stagingPod(t, foreign), own, 0},
		{"changed to a foreign one, the label taken off", flux, unlabelled(stagingPod(t, foreign)), own, 0},
		{"changed to a foreign one while it is being deleted", flux, deleting(stagingPod(t, foreign)), deleting(own), 0},
		{"a finalizer taken from a Pod of another registry name", flux, stagingPod(t, foreign), deleting(stagingPod(t, foreign)), admitted},
		{"in a namespace of no Organization", flux, in(own, "app-prod"), nil, 0},
		{"in the namespace of another Organization", flux, in(own, "globex"), nil, 0},
		{"an Organization called like a project of the platform", flux, in(stagingPod(t, stageRegistry+"/nvidia/tritonserver"+sha), "nvidia"), nil, 0},
		{"an Organization called like a proxy project", flux, in(stagingPod(t, stageRegistry+"/proxy-ghcr/a/b"+sha), "proxy-ghcr"), nil, 0},
		{"a Pod that is no staging", flux, unlabelled(stagingPod(t, foreign)), nil, notJudged},
		{"a Pod that is no staging, changed", flux, unlabelled(stagingPod(t, foreign)), unlabelled(own), notJudged},
	}
	for _, who := range []string{syncer, "someone@example.test", kubeSys + "replicaset-controller"} {
		table = append(table, request{"a foreign image by " + who, who, stagingPod(t, foreign), nil, 0})
	}
	for name, ref := range map[string]string{
		"an unknown registry":         "evil.example.com/miner/x" + sha,
		"an unknown registry's proxy": "evil.example.com/proxy-x/y" + sha,
		"an unknown registry's acme":  "evil.example.com/acme/web" + sha,
		"no registry":                 "acme/web" + sha,
		"a proxy path here":           stageRegistry + "/proxy-x/library/nginx" + sha,
		"another Organization":        stageRegistry + "/globex/web" + sha,
		"a path that begins alike":    stageRegistry + "/acme-evil/web" + sha,
		"the Organization second":     stageRegistry + "/globex/acme/web" + sha,
		"the path alone":              stageRegistry + "/acme" + sha,
		"another port":                stageRegistry + ":5000/acme/web" + sha,
		"a dot after the host":        stageRegistry + "./acme/web" + sha,
		"the host in capitals":        "Registry.example.test/acme/web" + sha,
		"the path in capitals":        stageRegistry + "/acme/Web" + sha,
		"an at sign in the path":      stageRegistry + "/acme/web@evil/x" + sha,
		"two digests":                 ownImage + sha,
		"a step up":                   stageRegistry + "/acme/../globex/web" + sha,
		"an empty segment":            stageRegistry + "/acme//web" + sha,
		"a tag alone":                 stageRegistry + "/acme/web:1.2",
		"a line after":                ownImage + "\n" + foreign,
	} {
		table = append(table, request{name, flux, stagingPod(t, ref), nil, 0})
	}
	return table
}

// TestAStagingRunsImagesOfItsOrganization: with the registry of the
// installation, with one that has a port, and with none, where nothing passes.
func TestAStagingRunsImagesOfItsOrganization(t *testing.T) {
	for host, table := range map[string][]request{
		stageRegistry: imagePathTable(t),
		"Registry.example.test:8443": {
			{"its port", flux, stagingPod(t, stageRegistry+":8443/acme/web"+sha), nil, admitted},
			{"without its port", flux, stagingPod(t, ownImage), nil, 0},
		},
		"": {
			{"the Organization's", flux, stagingPod(t, ownImage), nil, 0},
			{"no registry", flux, stagingPod(t, "/acme/web"+sha), nil, 0},
			{"one that stands", flux, stagingPod(t, ownImage), stagingPod(t, ownImage), admitted},
			{"no staging", flux, unlabelled(stagingPod(t, foreign)), nil, notJudged},
		},
	} {
		pol, bind := render(t, imagePath, "--set-string", "imageVerification.localRegistryHost="+host)
		if bind.Spec.PolicyName != imagePath || !slices.Equal(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
			t.Errorf("the binding is %+v", bind.Spec)
		}
		c := compile(pol, true)
		if len(c.errs) != 0 {
			t.Fatalf("does not compile: %v", c.errs)
		}
		for _, line := range wrong(c, table) {
			t.Errorf("registry %q: %s", host, line)
		}
	}
}

// TestEveryPartOfTheImagePathIsNeeded: the table turns red when a part of the
// policy goes.
func TestEveryPartOfTheImagePathIsNeeded(t *testing.T) {
	pol, _ := render(t, imagePath, "--set-string", "imageVerification.localRegistryHost="+stageRegistry)
	table := imagePathTable(t)
	variable := func(name string) *string {
		i := slices.IndexFunc(pol.Spec.Variables, func(v admissionregistrationv1.Variable) bool { return v.Name == name })
		return &pol.Spec.Variables[i].Expression
	}
	rule := &pol.Spec.Validations[0].Expression
	for _, m := range []struct {
		at       *string
		old, new string
	}{
		{rule, "i.startsWith(variables.path)", "true"},
		{rule, "@sha256:[a-f0-9]{64}$", ""},
		{rule, "i in variables.stood ||", ""},
		{rule, "variables.images.all(", "variables.images.exists("},
		{variable("path"), "+ '/'", "+ ''"},
		{variable("organization"), "namespaceObject.metadata.?labels[?'openova.io/organization'].orValue('')", "'acme'"},
		{rule, "!variables.platformProject &&", ""},
		{variable("platformProject"), "'nvidia', ", ""},
		{variable("platformProject"), "startsWith('proxy-')", "startsWith('none-')"},
		{variable("images"), "initContainers", "nothing"},
		{variable("images"), "ephemeralContainers", "nothing"},
		{&pol.Spec.MatchConditions[0].Expression, "(oldObject != null", "(false && oldObject != null"},
	} {
		was := *m.at
		if strings.HasSuffix(was, m.old) {
			*m.at = strings.TrimSuffix(was, m.old) + m.new
		} else {
			*m.at = strings.Replace(was, m.old, m.new, 1)
		}
		if *m.at == was {
			t.Errorf("%q is not in the policy", m.old)
			continue
		}
		c := compile(pol, true)
		if len(c.errs) != 0 {
			t.Errorf("without %q: %v", m.old, c.errs)
		} else if len(wrong(c, table)) == 0 {
			t.Errorf("no request of the table needs %q", m.old)
		}
		*m.at = was
	}
}
