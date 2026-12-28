package releasebuild

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestBuildListsTheCapabilitiesOfAnImage: release.yaml names, beside an image
// that only a capability runs, the variables that switch it on, and names none
// beside an image that the base runs too.
func TestBuildListsTheCapabilitiesOfAnImage(t *testing.T) {
	repo, sha := fixtureRepo(t)
	charts := t.TempDir()
	if err := copyTree(filepath.Join(fixture, "charts"), charts, ""); err != nil {
		t.Fatal(err)
	}
	// The first chart runs one image for each capability, one for either, one
	// only when both are on, and one that it also runs with none.
	template := `kind: Pod
apiVersion: v1
metadata: {name: capabilities}
spec:
  containers:
    - {name: main, image: "docker.io/fixture/alpha:1.2.3"}
    {{- if .Values.embeddings }}
    - {name: e, image: "docker.io/fixture/embeddings:1"}
    - {name: b, image: "docker.io/fixture/alpha:1.2.3"}
    {{- end }}
    {{- if .Values.transcription }}
    - {name: t, image: "docker.io/fixture/transcription:1"}
    {{- end }}
    {{- if or .Values.embeddings .Values.transcription }}
    - {name: either, image: "docker.io/fixture/either:1"}
    {{- end }}
    {{- if and .Values.embeddings .Values.transcription }}
    - {name: both, image: "docker.io/fixture/both:1"}
    {{- end }}
`
	if err := os.WriteFile(filepath.Join(charts, "bp-alpha-1.0.0", "templates", "capabilities.yaml"), []byte(template), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := registry()
	for i, name := range []string{"embeddings", "transcription", "either", "both"} {
		reg["docker.io/fixture/"+name+":1"] = dg(string("def0"[i]))
	}
	out := filepath.Join(t.TempDir(), "out")
	if _, err := runBuild(t, repo, sha, out, testDeps(reg, charts)); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range readRelease(t, out).Artifacts {
		if len(a.Capabilities) != 0 {
			got[a.Path] = strings.Join(a.Capabilities, " ")
		}
	}
	const e, tr = "MODEL_PLANE_EMBEDDINGS", "MODEL_PLANE_TRANSCRIPTION"
	want := map[string]string{"proxy-dockerhub/fixture/embeddings": e, "proxy-dockerhub/fixture/transcription": tr,
		"proxy-dockerhub/fixture/either": e + " " + tr, "proxy-dockerhub/fixture/both": e + " " + tr}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("capabilities:\n got %v\nwant %v", got, want)
	}
}

// TestCapabilitySets: a set that only switches variables on is one of
// capabilities, and one more set is rendered for each of several; a set that
// changes anything else is of the base.
func TestCapabilitySets(t *testing.T) {
	sets, only := capabilitySets([]map[string]string{
		{"FQDN": "a", "OFF": "false"},
		{"FQDN": "a", "OFF": "true", "NEW": "true"},
		{"FQDN": "a", "OFF": "true"},
		{"FQDN": "b", "OFF": "true"},
		{"FQDN": "a", "OFF": "false", "ROLE": "secondary"},
	})
	if want := map[int]string{1: "NEW OFF", 2: "OFF", 5: "NEW", 6: "OFF"}; !reflect.DeepEqual(only, want) {
		t.Errorf("capability sets %v, want %v", only, want)
	}
	if want := map[string]string{"FQDN": "a", "OFF": "false", "NEW": "true"}; len(sets) != 7 || !reflect.DeepEqual(sets[5], want) {
		t.Errorf("sets %v", sets)
	}
}
