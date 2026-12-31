package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/core/controllers/pkg/upstream/switched"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest/running"
)

const (
	originRegistry = "origin.example.org"
	localRegistry  = "registry.sovereign.example"
)

// variablesDocument is a Source over the data of the variables document.
type variablesDocument struct {
	data map[string]string
	err  error
}

func (d *variablesDocument) ImageRegistry() (upstream.ImageRegistry, error) {
	if d.err != nil {
		return upstream.ImageRegistry{}, d.err
	}
	return upstream.ImageRegistryOf(d.data, originRegistry)
}

// flip writes what the cutover step upstream-flip writes.
func (d *variablesDocument) flip() {
	d.data = map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": localRegistry}
}

// registryFixture is an Application made before the cutover: its parameters
// and its Blueprint's values name the origin's registry.
func registryFixture(t *testing.T, targets bool) (*Reconciler, *fakeGitea, *variablesDocument) {
	t.Helper()
	bp := makeBlueprintNoTopology("bp-grafana", "1.0.6", "primary+standby")
	manifests := bp.Object["spec"].(map[string]interface{})["manifests"].(map[string]interface{})
	manifests["values"] = map[string]interface{}{
		"sidecar": map[string]interface{}{"image": originRegistry + "/proxy-ghcr/side/car:1"},
	}
	app := makeApp("acme", "obs", "acme-prod", "bp-grafana", "1.0.6",
		"single-region", []string{"hetzner-fsn-rtz-prod"},
		map[string]interface{}{
			"global": map[string]interface{}{"imageRegistry": originRegistry + "/proxy-dockerhub"},
			"title":  "kept",
		})
	env := makeEnv("acme-prod", "acme", "prod")
	if targets {
		env = makeMultiRegionEnv("acme-prod", "acme", "prod")
		app.Object["spec"].(map[string]interface{})["placement"] = map[string]interface{}{
			"mode": "singleton",
			"targets": []interface{}{
				map[string]interface{}{"region": "fsn", "cluster": "mgmt-A", "vcluster": "mgmt", "role": "Primary"},
			},
		}
	}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, makeOrg("acme"), bp)
	doc := &variablesDocument{data: map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": localRegistry}}
	r.Registry = doc
	return r, fg, doc
}

// releaseValues is spec.values of the one release of the fixture.
func releaseValues(t *testing.T, r *Reconciler) (map[string]interface{}, string) {
	t.Helper()
	hrs, err := r.Dynamic.Resource(FluxHelmReleaseGVR).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hrs.Items) != 1 {
		t.Fatalf("%d releases, want 1", len(hrs.Items))
	}
	values, _, _ := unstructured.NestedMap(hrs.Items[0].Object, "spec", "values")
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return values, string(raw)
}

func bothPaths(t *testing.T, f func(t *testing.T, targets bool)) {
	t.Run("one release per region", func(t *testing.T) { f(t, false) })
	t.Run("one release per target", func(t *testing.T) { f(t, true) })
}

// TestReconcile_ExistingApplicationFollowsTheRegistrySwitch: the release of an
// Application made before the cutover names the origin's registry; the next
// pass after the switch writes it with the Sovereign's own, and nothing in its
// values names the origin's any more.
func TestReconcile_ExistingApplicationFollowsTheRegistrySwitch(t *testing.T) {
	bothPaths(t, func(t *testing.T, targets bool) {
		r, fg, doc := registryFixture(t, targets)
		reconcileAndApplyAll(t, r, fg, "acme", "obs")
		_, before := releaseValues(t, r)
		if strings.Count(before, originRegistry) != 2 || strings.Contains(before, localRegistry) {
			t.Fatalf("before the switch the values must name %s twice: %s", originRegistry, before)
		}

		doc.flip()
		reconcileAndApplyAll(t, r, fg, "acme", "obs")
		values, after := releaseValues(t, r)
		if after != strings.ReplaceAll(before, originRegistry, localRegistry) {
			t.Fatalf("after the switch the values are %s, want those of before with %s: %s", after, localRegistry, before)
		}
		if got, _, _ := unstructured.NestedString(values, "global", "imageRegistry"); got != localRegistry+"/proxy-dockerhub" {
			t.Fatalf("global.imageRegistry = %q", got)
		}
		// The Application is its owner's: only the release is rewritten.
		got, _, _ := unstructured.NestedString(readApp(t, r, "acme", "obs").Object, "spec", "parameters", "global", "imageRegistry")
		if got != originRegistry+"/proxy-dockerhub" {
			t.Fatalf("the Application's own parameter was changed to %q", got)
		}
	})
}

// TestReconcile_ApplicationRegistryUnknownWritesNothing: a document that is
// not synced, or missing after the switch, is an error the queue retries, one that cannot be used is a
// condition on the Application, and neither writes a file.
func TestReconcile_ApplicationRegistryUnknownWritesNothing(t *testing.T) {
	bothPaths(t, func(t *testing.T, targets bool) {
		r, fg, doc := registryFixture(t, targets)
		commits := func() int {
			fg.mu.Lock()
			defer fg.mu.Unlock()
			return len(fg.commits)
		}
		before := readApp(t, r, "acme", "obs").Object["status"]
		for _, passing := range []error{upstreamwatch.ErrNotSynced, switched.ErrHeld} {
			doc.err = passing
			if err := r.Reconcile(context.Background(), readApp(t, r, "acme", "obs")); err == nil {
				t.Fatalf("%v: the pass must fail, so that the queue tries it again", passing)
			}
			if after := readApp(t, r, "acme", "obs").Object["status"]; !reflect.DeepEqual(after, before) {
				t.Fatalf("%v: the status is %v, want it as it was: %v", passing, after, before)
			}
		}
		doc.err = nil
		doc.data = map[string]string{"SOVEREIGN_CONSUME": "local"}
		reconcileFromCluster(t, r, "acme", "obs")
		if _, reason, _ := readPhaseAndReason(t, readApp(t, r, "acme", "obs")); reason != ReasonRegistryUnknown {
			t.Fatalf("reason = %q, want %s", reason, ReasonRegistryUnknown)
		}
		if n := commits(); n != 0 {
			t.Fatalf("an unknown registry made %d commits", n)
		}
		doc.flip()
		reconcileFromCluster(t, r, "acme", "obs")
		if commits() == 0 {
			t.Fatal("the known registry made no commit: the fixture proves nothing")
		}
	})
}

func TestEveryApplicationIsReadAgain(t *testing.T) {
	m := watchFixture(t)
	reqs, err := m.everyApplication(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	apps := &unstructured.UnstructuredList{}
	apps.SetGroupVersionKind(applicationGVK.GroupVersion().WithKind("ApplicationList"))
	if err := m.c.List(context.Background(), apps); err != nil {
		t.Fatal(err)
	}
	if len(reqs) == 0 || len(reqs) != len(apps.Items) {
		t.Fatalf("everyApplication = %v, want one request for each of the %d Applications", reqs, len(apps.Items))
	}
}

// TestReconcile_TheRegistrySwitchOfAnApplicationSurvivesARestart: the document
// switches, is removed, and the controller starts again: the release stays on
// the Sovereign's own registry and the Application's status as it is.
func TestReconcile_TheRegistrySwitchOfAnApplicationSurvivesARestart(t *testing.T) {
	bothPaths(t, func(t *testing.T, targets bool) {
		const writer = "application-controller"
		data := map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": localRegistry}
		srv := upstreamwatchtest.Serve(t, data, data)
		r, fg, _ := registryFixture(t, targets)
		src, run, stop := running.Start(t, srv, writer, originRegistry)
		r.Registry = src
		run()
		untilRegistry(t, src, "after the switch", func(host string, err error) bool { return err == nil && host == localRegistry })
		reconcileAndApplyAll(t, r, fg, "acme", "obs")
		_, release := releaseValues(t, r)
		if !strings.Contains(release, localRegistry) || strings.Contains(release, originRegistry) {
			t.Fatalf("after the switch the values must name %s alone: %s", localRegistry, release)
		}
		commits := func() int {
			fg.mu.Lock()
			defer fg.mu.Unlock()
			return len(fg.commits)
		}
		status, n := readApp(t, r, "acme", "obs").Object["status"], commits()
		stop()

		srv.Remove()
		src, run, _ = running.Start(t, srv, writer, originRegistry)
		r.Registry = src
		run()
		untilRegistry(t, src, "the document is missing", func(_ string, err error) bool { return errors.Is(err, switched.ErrHeld) })
		if err := r.Reconcile(context.Background(), readApp(t, r, "acme", "obs")); err == nil {
			t.Fatal("the pass must fail, so that the queue tries it again")
		}
		if got := commits(); got != n {
			t.Fatalf("%d commits while the document is missing", got-n)
		}
		if got := readApp(t, r, "acme", "obs").Object["status"]; !reflect.DeepEqual(got, status) {
			t.Fatalf("the status is %v, want %v", got, status)
		}
	})
}

// untilRegistry waits until src answers as ok wants it.
func untilRegistry(t *testing.T, src upstreamwatch.Source, what string, ok func(host string, err error) bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		reg, err := src.ImageRegistry()
		if ok(reg.Host, err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 20s, the last answer is %q, %v", what, reg.Host, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
