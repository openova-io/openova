package accesssessionpods

import (
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// gateFixture is the session pod that the acceptance check ACC-G14 creates as
// the access controller.
const gateFixture = "../../../../tests/acceptance/sovereign/fixtures/access/g14/pod-session.yaml"

// TestGateCheckPodIsAdmitted: the policy admits the session pod of the gate
// check ACC-G14 when the access controller creates it, in guacamole (step 2 of
// the check) and in another namespace (step 4, where the mount alone may
// refuse it). A rule of the policy that the check's pod breaks turns this test
// red; without it the check fails on an installation.
func TestGateCheckPodIsAdmitted(t *testing.T) {
	pol, _ := render(t)
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatalf("the policy does not compile: %q", c.errs)
	}
	raw, err := os.ReadFile(filepath.Clean(gateFixture))
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{releaseNS, "acc-g14-example"} {
		t.Run(ns, func(t *testing.T) {
			vars := map[string]string{
				"NAMESPACE": ns, "NAME": "acc-g14-example-session", "UID": "00000000-0000-4000-8000-000000000014",
				"IMAGE_GUACD": guacdImage, "IMAGE_AGENT": agentImage,
			}
			text := os.Expand(string(raw), func(name string) string {
				v, ok := vars[name]
				if !ok {
					t.Errorf("the fixture reads ${%s}, which this test does not name", name)
				}
				return v
			})
			p := &corev1.Pod{}
			if err := utilyaml.Unmarshal([]byte(text), p); err != nil {
				t.Fatal(err)
			}
			got, err := refusals(t, c, create(controller, p))
			if err != nil {
				t.Fatal(err)
			}
			for _, say := range got {
				t.Errorf("the policy refuses the pod of the check: %s", say)
			}
		})
	}
}
