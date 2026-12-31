package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest"
	"github.com/openova-io/openova/core/controllers/pkg/upstreamwatch/upstreamwatchtest/running"
)

// TestReconcile_TheRegistrySwitchSurvivesARestartWithoutTheDocument runs the
// writer over an API server: the document switches, is removed, and the writer
// starts again. No release goes back to the origin's registry, neither of an
// Organization that exists nor of a new one, and no status changes, from the
// first pass of the new process on.
func TestReconcile_TheRegistrySwitchSurvivesARestartWithoutTheDocument(t *testing.T) {
	const writer = "organization-controller"
	srv := upstreamwatchtest.Serve(t,
		map[string]string{"SOVEREIGN_CONSUME": "origin", "LOCAL_REGISTRY_HOST": localRegistry},
		map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": localRegistry})
	second := sampleOrg()
	second.Name, second.UID, second.Spec.Slug = "beta", "00000000-0000-0000-0000-000000000002", "beta"
	r, gs, _ := makeReconciler(t, sampleOrg())
	r.VClusterImageRegistry = originRegistry
	host := func(want string) func(string, error) bool {
		return func(got string, err error) bool { return err == nil && got == want }
	}
	acme := func() (map[string]string, orgapi.OrganizationStatus) {
		t.Helper()
		var org orgapi.Organization
		if err := r.Get(context.Background(), client.ObjectKey{Name: "acme"}, &org); err != nil {
			t.Fatal(err)
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		files := map[string]string{}
		for key, f := range gs.files {
			files[key] = string(f.content)
		}
		return files, org.Status
	}

	src, run, stop := running.Start(t, srv, writer, originRegistry)
	r.Registry = src
	run()
	untilRegistry(t, src, "before the switch", host(originRegistry))
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	if f, _ := committedFile(gs, vclusterFile); !strings.Contains(string(f.content), "registry: "+originRegistry) {
		t.Fatalf("before the switch the release must name %s:\n%s", originRegistry, f.content)
	}
	if n := srv.Leases(); n != 0 {
		t.Fatalf("a region that has not switched has %d Leases", n)
	}
	srv.Switch()
	untilRegistry(t, src, "after the switch", host(localRegistry))
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	files, status := acme()
	if !strings.Contains(files[vclusterFile], "registry: "+localRegistry) {
		t.Fatalf("after the switch the release must name %s:\n%s", localRegistry, files[vclusterFile])
	}
	stop()

	srv.Remove()
	src, run, _ = running.Start(t, srv, writer, originRegistry)
	r.Registry = src
	unchanged := func(when string) {
		t.Helper()
		if _, err := reconcileAcmeOnce(r); err == nil {
			t.Fatalf("%s: the pass must fail, so that the queue tries it again", when)
		}
		gotFiles, gotStatus := acme()
		if !reflect.DeepEqual(gotFiles, files) {
			t.Fatalf("%s: the files have changed; the release is\n%s", when, gotFiles[vclusterFile])
		}
		if !reflect.DeepEqual(gotStatus, status) {
			t.Fatalf("%s: the status is\n%+v\nwant\n%+v", when, gotStatus, status)
		}
	}
	unchanged("before the document is read")
	run()
	untilRegistry(t, src, "the document is missing", func(_ string, err error) bool {
		return err != nil && !strings.Contains(err.Error(), upstreamwatch.ErrNotSynced.Error())
	})
	unchanged("the document is missing")

	if err := r.Create(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "beta"}})
	for key, body := range gs.files {
		if strings.Contains(string(body.content), originRegistry) {
			t.Errorf("%s names the origin's registry", key)
		}
	}

	srv.Restore()
	untilRegistry(t, src, "the document is back", host(localRegistry))
	if _, err := reconcileAcmeOnce(r); err != nil {
		t.Fatal(err)
	}
	if got, _ := acme(); got[vclusterFile] != files[vclusterFile] {
		t.Fatalf("the document is back and the release has changed:\n%s", got[vclusterFile])
	}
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
