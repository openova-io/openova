package releasebuild

import (
	"context"
	"maps"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// TestParseRefAndPath: a reference is read as containerd names it and maps
// to the path of the node registry rule (contract 4.2).
func TestParseRefAndPath(t *testing.T) {
	m, err := newMapper(`{"docker.io":"proxy-dockerhub","ghcr.io":"proxy-ghcr","quay.io":"proxy-quay","xpkg.upbound.io":""}`)
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string][2]string{
		"busybox":                                {"docker.io/library/busybox:latest", "proxy-dockerhub/library/busybox"},
		"bitnami/redis:7.2@" + dg("1"):           {"docker.io/bitnami/redis:7.2@" + dg("1"), "proxy-dockerhub/bitnami/redis"},
		"quay.io/cilium/cilium:v1.19.3":          {"quay.io/cilium/cilium:v1.19.3", "proxy-quay/cilium/cilium"},
		"ghcr.io/openova-io/openova/api:abc":     {"ghcr.io/openova-io/openova/api:abc", "openova-io/openova/api"},
		"ghcr.io/openova-io/other:1":             {"ghcr.io/openova-io/other:1", "proxy-ghcr/openova-io/other"},
		"ghcr.io/openova-io/openova-ui:1":        {"ghcr.io/openova-io/openova-ui:1", "proxy-ghcr/openova-io/openova-ui"},
		"ghcr.io/cloudnative-pg/cnpg:1.25":       {"ghcr.io/cloudnative-pg/cnpg:1.25", "proxy-ghcr/cloudnative-pg/cnpg"},
		"xpkg.upbound.io/upbound/p:v1":           {"xpkg.upbound.io/upbound/p:v1", "upbound/p"},
		"harbor.openova.io/proxy-quay/x/y:2":     {"harbor.openova.io/proxy-quay/x/y:2", "proxy-quay/x/y"},
		"localhost/a:1":                          {"localhost/a:1", "a"},
		"registry.example.org:5000/team/app:1.0": {"registry.example.org:5000/team/app:1.0", "team/app"},
	} {
		r, err := parseRef(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		p, err := m.path(r)
		if r.String() != want[0] || p != want[1] || err != nil {
			t.Errorf("%s: %s -> %s (%v), want %s -> %s", in, r, p, err, want[0], want[1])
		}
	}
	for _, bad := range []string{"", "${REGISTRY_HOST}/x:1", "{{ .Values.image }}", "ghcr.io/Upper/x:1", "x:1@sha256:abc", "a b"} {
		if r, err := parseRef(bad); err == nil {
			t.Errorf("%q parses as %s", bad, r)
		}
	}
	if _, err := newMapper(`{}`); err == nil {
		t.Error("an empty proxy map is accepted")
	}
}

// TestResolveAllRecordsTheSource: an image of a registry without a project is
// listed with the host its path drops, and no other: the closure copy of a
// Sovereign has no other word for where to read it.
func TestResolveAllRecordsTheSource(t *testing.T) {
	m, err := newMapper(`{"quay.io":"proxy-quay","xpkg.upbound.io":""}`)
	if err != nil {
		t.Fatal(err)
	}
	d := deps{resolve: func(context.Context, ref) (string, error) { return dg("1"), nil }}
	list := []found{{value: "registry.example.org/team/app:1"}, {value: "mirror.example.org/team/app:2"},
		{value: "quay.io/cilium/cilium:3"}, {value: "xpkg.upbound.io/upbound/p:v1"}}
	arts, problems := resolveAll(context.Background(), d, list, m.path, m.source, release.KindImage, nil, nil)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	got := map[string]string{}
	for _, a := range dedupe(arts) {
		got[a.Path] = a.Source
	}
	want := map[string]string{"team/app": "mirror.example.org", "proxy-quay/cilium/cilium": "", "upbound/p": ""}
	if !maps.Equal(got, want) {
		t.Errorf("sources %v, want %v", got, want)
	}
}

// TestHostedRewritesAreTheModuleRules: the hosted rewrites of the builder
// are the rules the provider module renders.
func TestHostedRewritesAreTheModuleRules(t *testing.T) {
	b, err := os.ReadFile("../../../../../infra/providers/huawei/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)node_registry_hosted_rewrites = \{\n    "ghcr.io" = \{\n(.*?)\n    \}`).FindSubmatch(b)
	if block == nil {
		t.Fatal("main.tf holds no node_registry_hosted_rewrites block for ghcr.io")
	}
	rules := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^ +"(.+)" += "(.+)"$`).FindAllSubmatch(block[1], -1) {
		rules[string(m[1])] = string(m[2])
	}
	if len(rules) != len(hostedRewrites["ghcr.io"]) || len(hostedRewrites) != 1 {
		t.Fatalf("main.tf has %d rules for ghcr.io, the builder %d (and %d hosts)", len(rules), len(hostedRewrites["ghcr.io"]), len(hostedRewrites))
	}
	for p, to := range hostedRewrites["ghcr.io"] {
		if rules[p] != to {
			t.Errorf("the rule %s is %q in the builder and %q in main.tf", p, to, rules[p])
		}
	}
}

// TestSubstitute: the forms of Flux's substitution the kit uses.
func TestSubstitute(t *testing.T) {
	vars := map[string]string{"A": "a", "E": ""}
	for in, want := range map[string]string{
		"${A}": "a", "${U}": "", "${A:=d}": "a", "${E:=d}": "d", "${E=d}": "", "${U-d}": "d",
		"${U:-${A}x}": "ax", "$$A": "$A", "$A": "$A", "x${A}y": "xay",
	} {
		if got, err := substitute(in, vars); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"${A", "${1A}", "${A/x/y}"} {
		if _, err := substitute(bad, vars); err == nil {
			t.Errorf("%s substitutes", bad)
		}
	}
	for doc, want := range map[string]bool{
		"metadata:\n  annotations:\n    kustomize.toolkit.fluxcd.io/substitute: disabled\n": true,
		"metadata:\n  labels:\n    kustomize.toolkit.fluxcd.io/substitute: disabled\n":      true,
		"metadata:\n  annotations:\n    kustomize.toolkit.fluxcd.io/substitute: enabled\n":  false,
		"data:\n  kustomize.toolkit.fluxcd.io/substitute: disabled\n":                       false,
	} {
		if got := substitutionDisabled([]byte(doc)); got != want {
			t.Errorf("%q: substitution disabled %v, want %v", doc, got, want)
		}
	}
}

// TestHandedImages: a first-party image that a container gets in an argument
// or an environment variable is an image of the release; a repository without
// tag and digest, an image of another publisher and any other word are not.
func TestHandedImages(t *testing.T) {
	const own = "ghcr.io/openova-io/openova/"
	text := `kind: Deployment
spec:
  template:
    spec:
      containers:
      - name: c
        image: a/controller:1
        command:
        - /controller
        - --runner-image=` + own + `runner:abc@` + dg("1") + `
        - --prefix=` + own + `
        - --repository=` + own + `bare
        - --other=quay.io/x/y:1
        args:
        - --image
        - ` + own + `two-words:1
        - --note=see ` + own + `sentence:1 there
        - 7
        env:
        - {name: WORKER_IMAGE, value: "` + own + `worker@` + dg("2") + `"}
        - {name: URL, value: "https://` + own + `page:1"}
        - {name: FROM, valueFrom: {fieldRef: {fieldPath: spec.nodeName}}}
`
	want := []string{"a/controller:1", own + "runner:abc@" + dg("1"), own + "two-words:1", own + "worker@" + dg("2")}
	got, err := imagesIn([]byte(text))
	sort.Strings(got)
	if err != nil || strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%q, %v; want %q", got, err, want)
	}
}

// TestPlanImages: an image of a Plan without tag and digest is the one the
// system-upgrade-controller runs, with spec.version as its tag. The same words
// in another object stay as they are.
func TestPlanImages(t *testing.T) {
	const plan = "apiVersion: upgrade.cattle.io/v1\nkind: Plan\nmetadata:\n  name: k3s\nspec:\n"
	for _, c := range []struct{ name, text, want, fail string }{
		{"both steps", plan + "  version: v1.33.4+k3s1\n  prepare:\n    image: r.example:5000/u/k3s-upgrade\n  upgrade:\n    image: rancher/k3s-upgrade\n",
			"r.example:5000/u/k3s-upgrade:v1.33.4-k3s1 rancher/k3s-upgrade:v1.33.4-k3s1", ""},
		{"a tag and a digest stay", plan + "  version: v2\n  prepare:\n    image: a/b:v1\n  upgrade:\n    image: a/c@" + dg("1") + "\n", "a/b:v1 a/c@" + dg("1"), ""},
		{"no version", plan + "  channel: https://c.example/stable\n  upgrade:\n    image: rancher/k3s-upgrade\n", "",
			"document 1: the Plan k3s: spec.upgrade.image rancher/k3s-upgrade has no tag and the Plan no spec.version"},
		{"a Plan of another group", strings.Replace(plan, "upgrade.cattle.io", "x.example", 1) + "  version: v2\n  upgrade:\n    image: a/b\n", "a/b", ""},
	} {
		got, err := imagesIn([]byte(c.text))
		if c.fail != "" {
			if err == nil || err.Error() != c.fail {
				t.Errorf("%s: %q, %v; want the error %q", c.name, got, err, c.fail)
			}
			continue
		}
		sort.Strings(got)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}
