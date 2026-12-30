package upstream

import (
	"reflect"
	"strings"
	"testing"
)

const (
	testOrigin = "origin.example.org"
	testLocal  = "registry.sovereign.example"
)

// switched is the document after the cutover step upstream-flip, in the shape
// an installation holds: the origin's registry for charts is a public one,
// whose images the Sovereign serves through a proxy project, and the parent's
// own registry is a name served at its root.
func switched(with map[string]string) map[string]string {
	data := map[string]string{
		"SOVEREIGN_CONSUME":            "local",
		"LOCAL_REGISTRY_HOST":          testLocal,
		"REGISTRY_HOST":                testLocal,
		"ORIGIN_REGISTRY_HOST":         "ghcr.io",
		"ORIGIN_PROXY_ENDPOINTS_JSON":  `{"docker.io":"https://proxy.example.org","ghcr.io":"https://proxy.example.org","quay.io":"https://quay.io"}`,
		"REGISTRY_PROXY_PROJECTS_JSON": `{"docker.io":"proxy-dockerhub","ghcr.io":"proxy-ghcr","quay.io":"proxy-quay","` + testOrigin + `":""}`,
	}
	for k, v := range with {
		data[k] = v
	}
	return data
}

func TestImageRegistryOf(t *testing.T) {
	for _, tc := range []struct {
		name       string
		data       map[string]string
		configured string
		want       string
		local      bool
	}{
		{"no document", nil, testOrigin, testOrigin, false},
		{"no SOVEREIGN_CONSUME", map[string]string{"LOCAL_REGISTRY_HOST": testLocal}, testOrigin, testOrigin, false},
		{"origin", switched(map[string]string{"SOVEREIGN_CONSUME": "origin"}), testOrigin, testOrigin, false},
		{"local", switched(nil), testOrigin, testLocal, true},
		{"local in a region added after the cutover, without origin keys", switched(map[string]string{"ORIGIN_REGISTRY_HOST": "", "ORIGIN_PROXY_ENDPOINTS_JSON": ""}), testOrigin, testLocal, true},
		{"local over another configured host", switched(nil), "mirror.example.org", testLocal, true},
		{"local with nothing configured", switched(nil), "", testLocal, true},
		{"nothing configured before the switch", nil, " ", "", false},
		{"configured with spaces", nil, " " + testOrigin + "\n", testOrigin, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ImageRegistryOf(tc.data, tc.configured)
			if err != nil || got.Host != tc.want || got.Local != tc.local {
				t.Fatalf("ImageRegistryOf = %+v, %v; want host %s, local %v", got, err, tc.want, tc.local)
			}
		})
	}
}

// TestImageRegistryOfRefuses: an answer that would be a guess is an error.
func TestImageRegistryOfRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		data       map[string]string
		configured string
	}{
		"an unknown SOVEREIGN_CONSUME": {switched(map[string]string{"SOVEREIGN_CONSUME": "Local"}), testOrigin},
		"local without a host":         {switched(map[string]string{"LOCAL_REGISTRY_HOST": ""}), testOrigin},
		"local with an address":        {switched(map[string]string{"LOCAL_REGISTRY_HOST": "https://" + testLocal}), testOrigin},
		"local with a second line":     {switched(map[string]string{"LOCAL_REGISTRY_HOST": testLocal + "\n  evil: true"}), testOrigin},
		"proxies that do not decode":   {switched(map[string]string{"ORIGIN_PROXY_ENDPOINTS_JSON": "{"}), testOrigin},
		"projects that do not decode":  {switched(map[string]string{"REGISTRY_PROXY_PROJECTS_JSON": "{"}), testOrigin},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := ImageRegistryOf(tc.data, tc.configured); err == nil {
				t.Fatalf("ImageRegistryOf = %+v, want an error", got)
			}
		})
	}
}

func TestRewrite(t *testing.T) {
	after, err := ImageRegistryOf(switched(nil), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		testOrigin:                                   testLocal,
		testOrigin + "/proxy-dockerhub":              testLocal + "/proxy-dockerhub",
		testOrigin + "/proxy-ghcr/a/b:1.2@sha256:00": testLocal + "/proxy-ghcr/a/b:1.2@sha256:00",
		testOrigin + ":443/a/b:1":                    testLocal + "/a/b:1",
		strings.ToUpper(testOrigin) + "/a/b:1":       testLocal + "/a/b:1",
		// The nodes redirect these names to the proxy project themselves; the
		// Sovereign's registry has nothing at the bare path.
		"ghcr.io/customer/app:1":         "ghcr.io/customer/app:1",
		"ghcr.io":                        "ghcr.io",
		"quay.io/customer/app@sha256:00": "quay.io/customer/app@sha256:00",
		// A head that is more than a host loses no text.
		"robot@" + testOrigin:                     "robot@" + testOrigin,
		"robot@" + testOrigin + "/a:1":            "robot@" + testOrigin + "/a:1",
		testOrigin + "?x=1":                       testOrigin + "?x=1",
		testOrigin + "#x":                         testOrigin + "#x",
		testOrigin + ":latest":                    testOrigin + ":latest",
		"proxy.example.org/proxy-dockerhub/nginx": testLocal + "/proxy-dockerhub/nginx",
		testLocal + "/proxy-dockerhub":            testLocal + "/proxy-dockerhub",
		"docker.io/library/nginx":                 "docker.io/library/nginx",
		"not" + testOrigin + "/x":                 "not" + testOrigin + "/x",
		"see " + testOrigin + "/x":                "see " + testOrigin + "/x",
		"https://" + testOrigin + "/x":            "https://" + testOrigin + "/x",
		"":                                        "",
	} {
		if got := after.Rewrite(in); got != want {
			t.Errorf("Rewrite(%q) = %q, want %q", in, got, want)
		}
	}
	// An origin without a proxy project is served at the same path, and the
	// configured host is the origin whatever the projects say.
	for _, tc := range []struct{ configured, origin string }{{testOrigin, "charts.example.org"}, {"ghcr.io", "ghcr.io"}} {
		reg, err := ImageRegistryOf(switched(map[string]string{"ORIGIN_REGISTRY_HOST": tc.origin}), tc.configured)
		if err != nil {
			t.Fatal(err)
		}
		if got := reg.Rewrite(tc.origin + "/openova-io/x:1"); got != testLocal+"/openova-io/x:1" {
			t.Errorf("origin %s, configured %s: Rewrite = %q, want the Sovereign's own host", tc.origin, tc.configured, got)
		}
	}
	before, err := ImageRegistryOf(nil, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if got := before.Rewrite(testOrigin + "/x"); got != testOrigin+"/x" {
		t.Errorf("before the switch Rewrite changed the value to %q", got)
	}
}

func TestRewriteValues(t *testing.T) {
	values := func(host string) map[string]interface{} {
		return map[string]interface{}{
			"global":   map[string]interface{}{"imageRegistry": host + "/proxy-dockerhub"},
			"images":   []interface{}{host + "/a:1", map[string]interface{}{"repository": host + "/b"}},
			"replicas": int64(2),
			"on":       true,
			"none":     nil,
		}
	}
	after, err := ImageRegistryOf(switched(nil), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	in := values(testOrigin)
	if got := after.RewriteValues(in); !reflect.DeepEqual(got, values(testLocal)) {
		t.Errorf("RewriteValues = %v, want %v", got, values(testLocal))
	}
	if !reflect.DeepEqual(in, values(testOrigin)) {
		t.Errorf("RewriteValues changed its input: %v", in)
	}
	if got := after.RewriteValues(nil); got != nil {
		t.Errorf("RewriteValues(nil) = %v, want nil", got)
	}
	if got := (ImageRegistry{}).RewriteValues(in); !reflect.DeepEqual(got, in) {
		t.Errorf("the zero ImageRegistry changed the values: %v", got)
	}
}

func TestSameImageRegistry(t *testing.T) {
	a := switched(nil)
	if !SameImageRegistry(a, switched(map[string]string{"MAIL_MODE": "relay"})) {
		t.Error("a change of another key is a change of the registry")
	}
	for _, k := range []string{"SOVEREIGN_CONSUME", "LOCAL_REGISTRY_HOST", "ORIGIN_REGISTRY_HOST", "ORIGIN_PROXY_ENDPOINTS_JSON", "REGISTRY_PROXY_PROJECTS_JSON"} {
		if SameImageRegistry(a, switched(map[string]string{k: "other"})) {
			t.Errorf("a change of %s is no change of the registry", k)
		}
	}
}
