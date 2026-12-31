package regionfile

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestPlatformLayout(t *testing.T) {
	l := PlatformLayout("hw307.omani.works")
	if got := l.AppPath("hw-a", "cnpg-pair"); got != "clusters/hw307.omani.works/regions/hw-a/platform/cnpg-pair.yaml" {
		t.Fatal(got)
	}
	// The lease is outside every region's applied path
	// (clusters/<fqdn>/regions/<r>/) — no Flux ever applies it.
	if got := l.LeasePath("cnpg--dr-cnpg-pair"); got != "clusters/hw307.omani.works/continuum/transitions/cnpg--dr-cnpg-pair.yaml" {
		t.Fatal(got)
	}
	if OrgLayout.AppPath("hw-a", "wp") != AppPath("hw-a", "wp") || OrgLayout.LeasePath("g") != LeasePath("g") {
		t.Fatal("OrgLayout must be the historical layout")
	}
}

func TestConfigMapCarrier_RoundTrip(t *testing.T) {
	cm, err := TopologyValuesConfigMap("bp-cnpg-pair-topology", "flux-system", map[string]string{"catalyst.openova.io/app": "cnpg-pair"},
		map[string]interface{}{"openova": map[string]interface{}{"topology": map[string]interface{}{
			"mode": "active-hot-standby", "self": "hw-a", "primary": "hw-b", "peers": []interface{}{"hw-b"},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	// A ConfigMap WITHOUT the carrier label is never a carrier.
	other := cm.DeepCopy()
	other.SetLabels(map[string]string{})
	other.SetName("unrelated")
	objs := []*unstructured.Unstructured{cm, other}
	f, ok, err := ReadTransitionFields(objs)
	if err != nil || !ok || f.Primary != "hw-b" {
		t.Fatalf("read: %+v %v %v", f, ok, err)
	}
	n, err := SetTransitionFields(objs, TransitionFields{Primary: "hw-a", PromotionToken: "TOK"})
	if err != nil || n != 1 {
		t.Fatalf("set: %d %v (the unlabelled ConfigMap must be untouched)", n, err)
	}
	raw, _, _ := unstructured.NestedString(cm.Object, "data", TopologyValuesKey)
	if !strings.Contains(raw, "promotionToken: TOK") || !strings.Contains(raw, "primary: hw-a") || !strings.Contains(raw, "self: hw-a") {
		t.Fatalf("values not written:\n%s", raw)
	}
	out, _ := Marshal(objs)
	again, _ := Parse(out)
	out2, _ := Marshal(again)
	if string(out) != string(out2) {
		t.Fatal("marshal is not byte-stable")
	}
	if _, err := SetTransitionFields(again, TransitionFields{Primary: "hw-a"}); err != nil {
		t.Fatal(err)
	}
	f, _, _ = ReadTransitionFields(again)
	if f.PromotionToken != "" || f.Primary != "hw-a" {
		t.Fatalf("empty token must remove the key: %+v", f)
	}
}

const sample = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: wp
  namespace: acme
spec:
  values:
    openova:
      topology:
        mode: active-hot-standby
        self: hw-a
        primary: hw-a
        peers: [hw-b]
---
apiVersion: dr.openova.io/v1
kind: Continuum
metadata:
  name: dr-wp
  namespace: acme
spec:
  applicationRef: acme/wp
`

func TestTransitionFields_RoundTrip(t *testing.T) {
	objs, err := Parse([]byte(sample))
	if err != nil || len(objs) != 2 {
		t.Fatalf("parse: %v (%d)", err, len(objs))
	}
	f, ok, err := ReadTransitionFields(objs)
	if err != nil || !ok || f.Primary != "hw-a" || f.PromotionToken != "" {
		t.Fatalf("read: %+v %v %v", f, ok, err)
	}
	n, err := SetTransitionFields(objs, TransitionFields{Primary: "hw-b", PromotionToken: "TOK"})
	if err != nil || n != 1 {
		t.Fatalf("set: %d %v", n, err)
	}
	out, err := Marshal(objs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "promotionToken: TOK") || !strings.Contains(string(out), "primary: hw-b") {
		t.Fatalf("fields not written:\n%s", out)
	}
	if !strings.Contains(string(out), "kind: Continuum") {
		t.Fatalf("non-HelmRelease document dropped:\n%s", out)
	}
	// Byte-stable: parse + marshal again is identical.
	again, _ := Parse(out)
	out2, _ := Marshal(again)
	if string(out) != string(out2) {
		t.Fatalf("marshal is not byte-stable")
	}
	// Clearing the token removes the key.
	if _, err := SetTransitionFields(again, TransitionFields{Primary: "hw-b"}); err != nil {
		t.Fatal(err)
	}
	out3, _ := Marshal(again)
	if strings.Contains(string(out3), "promotionToken") {
		t.Fatalf("empty token must remove the key:\n%s", out3)
	}
}

func TestTransitionFields_PeerStandby(t *testing.T) {
	objs, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	want := TransitionFields{Primary: "hw-a", PeerStandby: true}
	if n, err := SetTransitionFields(objs, want); err != nil || n != 1 {
		t.Fatalf("set: %d %v", n, err)
	}
	if n, err := SetTransitionFields(objs, want); err != nil || n != 0 {
		t.Fatalf("a second set must change nothing: %d %v", n, err)
	}
	out, _ := Marshal(objs)
	if !strings.Contains(string(out), "peerStandby: true") {
		t.Fatalf("field not written:\n%s", out)
	}
	again, _ := Parse(out)
	if f, ok, err := ReadTransitionFields(again); err != nil || !ok || f != want {
		t.Fatalf("read back: %+v %v %v", f, ok, err)
	}
	if n, err := SetTransitionFields(again, TransitionFields{Primary: "hw-a"}); err != nil || n != 1 {
		t.Fatalf("clear: %d %v", n, err)
	}
	if out, _ = Marshal(again); strings.Contains(string(out), "peerStandby") {
		t.Fatalf("false must remove the key:\n%s", out)
	}
}

func TestPaths(t *testing.T) {
	if AppPath("hw-a", "wp") != "regions/hw-a/apps/wp.yaml" {
		t.Fatal(AppPath("hw-a", "wp"))
	}
	if !strings.HasPrefix(LeasePath("g"), "continuum/") {
		t.Fatal("lease file must live outside regions/ so no Flux applies it")
	}
}

func TestApplicationOwner_StampsEveryHelmReleaseAndReadsItBack(t *testing.T) {
	hr := func(name string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{}
		o.SetKind("HelmRelease")
		o.SetName(name)
		return o
	}
	cm := &unstructured.Unstructured{}
	cm.SetKind("ConfigMap")
	cm.SetName("carrier")
	labelled := hr("obs-mgmt-a")
	labelled.SetLabels(map[string]string{"catalyst.openova.io/app": "obs"})
	objs := []*unstructured.Unstructured{labelled, hr("obs-mgmt-b"), cm}

	if n := SetApplicationOwner(objs, "obs", "acme"); n != 2 {
		t.Fatalf("stamped %d objects, want the 2 HelmReleases", n)
	}
	for _, o := range objs[:2] {
		ns, name, ok := ApplicationOwner(o)
		if !ok || ns != "acme" || name != "obs" {
			t.Errorf("%s: owner = %q/%q ok=%v, want acme/obs", o.GetName(), ns, name, ok)
		}
	}
	if got := labelled.GetLabels()["catalyst.openova.io/app"]; got != "obs" {
		t.Errorf("an existing label was lost: %q", got)
	}
	if len(cm.GetLabels()) != 0 {
		t.Errorf("a ConfigMap was stamped: %v", cm.GetLabels())
	}
	// The labels survive the file format.
	data, err := Marshal(objs)
	if err != nil {
		t.Fatal(err)
	}
	back, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if ns, name, ok := ApplicationOwner(back[1]); !ok || ns != "acme" || name != "obs" {
		t.Errorf("after Marshal and Parse: %q/%q ok=%v", ns, name, ok)
	}
}

func TestApplicationOwner_BothLabelsRequired(t *testing.T) {
	for _, labels := range []map[string]string{
		nil,
		{ApplicationLabel: "obs"},
		{ApplicationNamespaceLabel: "acme"},
		{ApplicationLabel: "", ApplicationNamespaceLabel: "acme"},
		{"catalyst.openova.io/app": "obs"},
	} {
		o := &unstructured.Unstructured{}
		o.SetKind("HelmRelease")
		o.SetLabels(labels)
		if ns, name, ok := ApplicationOwner(o); ok {
			t.Errorf("labels %v: owner %q/%q, want none", labels, ns, name)
		}
	}
}
