package upstream

import (
	"reflect"
	"testing"
)

const (
	testOrigin = "origin.example.org"
	testLocal  = "registry.sovereign.example"
)

// switched is the document after the cutover step upstream-flip.
func switched(with map[string]string) map[string]string {
	data := map[string]string{
		"SOVEREIGN_CONSUME":           "local",
		"LOCAL_REGISTRY_HOST":         testLocal,
		"REGISTRY_HOST":               testLocal,
		"ORIGIN_REGISTRY_HOST":        "charts.example.org",
		"ORIGIN_PROXY_ENDPOINTS_JSON": `{"proxy-dockerhub":"https://proxy.example.org/v2/proxy-dockerhub"}`,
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
		"nothing configured before the switch": {nil, " "},
		"an unknown SOVEREIGN_CONSUME":         {switched(map[string]string{"SOVEREIGN_CONSUME": "Local"}), testOrigin},
		"local without a host":                 {switched(map[string]string{"LOCAL_REGISTRY_HOST": ""}), testOrigin},
		"local with an address":                {switched(map[string]string{"LOCAL_REGISTRY_HOST": "https://" + testLocal}), testOrigin},
		"local with a second line":             {switched(map[string]string{"LOCAL_REGISTRY_HOST": testLocal + "\n  evil: true"}), testOrigin},
		"proxies that do not decode":           {switched(map[string]string{"ORIGIN_PROXY_ENDPOINTS_JSON": "{"}), testOrigin},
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
		"charts.example.org/openova-io/x:1":          testLocal + "/openova-io/x:1",
		"proxy.example.org/proxy-dockerhub/nginx":    testLocal + "/proxy-dockerhub/nginx",
		testLocal + "/proxy-dockerhub":               testLocal + "/proxy-dockerhub",
		"docker.io/library/nginx":                    "docker.io/library/nginx",
		"not" + testOrigin + "/x":                    "not" + testOrigin + "/x",
		"see " + testOrigin + "/x":                   "see " + testOrigin + "/x",
		"https://" + testOrigin + "/x":               "https://" + testOrigin + "/x",
		"":                                           "",
	} {
		if got := after.Rewrite(in); got != want {
			t.Errorf("Rewrite(%q) = %q, want %q", in, got, want)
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
	for _, k := range []string{"SOVEREIGN_CONSUME", "LOCAL_REGISTRY_HOST", "ORIGIN_REGISTRY_HOST", "ORIGIN_PROXY_ENDPOINTS_JSON"} {
		if SameImageRegistry(a, switched(map[string]string{k: "other"})) {
			t.Errorf("a change of %s is no change of the registry", k)
		}
	}
}
