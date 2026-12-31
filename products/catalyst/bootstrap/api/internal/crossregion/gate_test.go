package crossregion

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

// gateRig is a two-region deployment for the gate: a kubeconfig file per
// region whose CONTENTS name the region, and a fake cluster per region that
// both the gate's Lists and its watchers read.
type gateRig struct {
	gate     Gate
	landed   *Signal
	primary  dynamic.Interface
	follower dynamic.Interface
	mu       sync.Mutex
	events   []string
	census   map[string]int
}

func newGateRig(t *testing.T, primaryObjs, followerObjs []*unstructured.Unstructured) *gateRig {
	t.Helper()
	dir := t.TempDir()
	primaryPath, followerPath := filepath.Join(dir, "dep.yaml"), filepath.Join(dir, "dep-"+testRegion+".yaml")
	for path, content := range map[string]string{primaryPath: "primary", followerPath: "follower"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	r := &gateRig{landed: &Signal{}, primary: fakeRegion(t, primaryObjs...), follower: fakeRegion(t, followerObjs...), census: map[string]int{}}
	byPath := map[string]dynamic.Interface{primaryPath: r.primary, followerPath: r.follower}
	byContent := map[string]dynamic.Interface{"primary": r.primary, "follower": r.follower}
	r.gate = Gate{
		PrimaryLabel: "fsn1",
		PrimaryPath:  primaryPath,
		Followers:    map[string]string{testRegion: followerPath},
		Budget:       20 * time.Second,
		Landed:       r.landed.Done(),
		Dynamic:      func(path string) (dynamic.Interface, error) { return byPath[path], nil },
		WatchConfig: func(kubeconfig string) helmwatch.Config {
			return helmwatch.Config{
				KubeconfigYAML:         kubeconfig,
				DynamicFactory:         func(y string) (dynamic.Interface, error) { return byContent[y], nil },
				FirstSeenTimeout:       30 * time.Second,
				MinBootstrapKitHRs:     1,
				RecensusInterval:       30 * time.Millisecond,
				LatePollTimeout:        100 * time.Millisecond,
				LatePollInterval:       20 * time.Millisecond,
				ReadySentinelComponent: "catalyst-platform",
			}
		},
		Emit: func(level, message string) {
			r.mu.Lock()
			r.events = append(r.events, level+": "+message)
			r.mu.Unlock()
		},
		OnCensus: func(region string, _ []helmwatch.ComponentSnapshot) {
			r.mu.Lock()
			r.census[region]++
			r.mu.Unlock()
		},
		CallTimeout: testTimeout,
		Respin:      20 * time.Millisecond,
	}
	return r
}

// overlayObject is the overlay Kustomization provider-pack of a region:
// ready "" leaves out the Ready condition; observed is the generation
// kustomize-controller has observed (generation 2).
func overlayObject(ready string, observed int64) *unstructured.Unstructured {
	ks := kitKustomizationObject()
	ks.SetName(overlayKustomization)
	ks.SetGeneration(2)
	_ = unstructured.SetNestedField(ks.Object, observed, "status", "observedGeneration")
	if ready != "" {
		_ = unstructured.SetNestedSlice(ks.Object, []any{cond("Ready", ready, "Reason"+ready, time.Now())}, "status", "conditions")
	}
	return ks
}

// appliedOverlay is a region's provider-pack that has applied its overlay.
func appliedOverlay() *unstructured.Unstructured { return overlayObject("True", 2) }

// compositionsObject is a region's provider-compositions; ready as in
// overlayObject.
func compositionsObject(ready string) *unstructured.Unstructured {
	ks := overlayObject(ready, 2)
	ks.SetName(compositionsKustomization)
	return ks
}

func primaryReleases() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{appliedOverlay(), readyRelease("bp-cilium"), readyRelease("bp-catalyst-platform")}
}

// TestGate_WaitsForEveryStepThenConverges drives the gate through each
// thing it waits for, one at a time, and ends on the first moment all hold.
func TestGate_WaitsForEveryStepThenConverges(t *testing.T) {
	ctx := context.Background()
	ks := kitKustomizationObject()
	ks.SetAnnotations(map[string]string{helmwatch.AnnotationReconcileRequestedAt: "2026-11-15T06:23:10Z"})
	rig := newGateRig(t, primaryReleases(), []*unstructured.Unstructured{
		ks,
		readyRelease("bp-cilium"),
		release("bp-keycloak", cond("Ready", "Unknown", "Progressing", time.Now())),
	})

	var verdict *Verdict
	done := make(chan struct{})
	go func() {
		verdict = rig.gate.Await(ctx)
		close(done)
	}()
	stillWaiting := func(why string) {
		t.Helper()
		select {
		case <-done:
			t.Fatalf("the gate ended (%+v) while %s", verdict, why)
		case <-time.After(300 * time.Millisecond):
		}
	}

	// 1. The cross-region work has not landed: every release may still be
	// rendered again by the database-pair switch.
	stillWaiting("the cross-region work had not landed")
	rig.landed.Set()

	// 2. The follower's kit Kustomization has a reconcile request (the one
	// the switch stamps) that kustomize-controller has not handled.
	stillWaiting("the follower's kit Kustomization had not applied the switch")
	cur, err := rig.follower.Resource(kustomizationGVR).Namespace(helmwatch.FluxNamespace).Get(ctx, kitKustomization, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Kustomization: %v", err)
	}
	_ = unstructured.SetNestedField(cur.Object, "2026-11-15T06:23:10Z", "status", "lastHandledReconcileAt")
	if _, err := rig.follower.Resource(kustomizationGVR).Namespace(helmwatch.FluxNamespace).Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update Kustomization: %v", err)
	}

	// 3. A follower release is still installing.
	stillWaiting("a follower release was installing")
	hr := getRelease(t, rig.follower, "bp-keycloak")
	_ = unstructured.SetNestedSlice(hr.Object, []any{cond("Ready", "True", "InstallSucceeded", time.Now())}, "status", "conditions")
	updateRelease(t, rig.follower, hr)

	// 4. The follower has no overlay Kustomization: the releases only its
	// cloud runs are not applied. Then it has one that is not Ready yet.
	stillWaiting("the follower's overlay Kustomization was absent")
	overlays := rig.follower.Resource(kustomizationGVR).Namespace(helmwatch.FluxNamespace)
	if _, err := overlays.Create(ctx, overlayObject("False", 2), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create the overlay Kustomization: %v", err)
	}
	stillWaiting("the follower's overlay Kustomization was not Ready")
	if _, err := overlays.Update(ctx, appliedOverlay(), metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update the overlay Kustomization: %v", err)
	}

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("the gate did not end although every region is installed and settled")
	}
	if verdict == nil || !verdict.Converged || !verdict.CrossRegionLanded {
		t.Fatalf("verdict = %+v, want converged", verdict)
	}
	if got := verdict.States[testRegion]["keycloak"]; got != helmwatch.StateInstalled {
		t.Errorf("verdict.States[%s][keycloak] = %q, want installed: the record's census is built from it", testRegion, got)
	}
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if rig.census[""] == 0 || rig.census[testRegion] == 0 {
		t.Errorf("census callbacks = %v, want both regions (the caller writes its job rows from them)", rig.census)
	}
}

// TestGate_WaitsForTheCompositionsOfEveryRegion: every release of both
// regions is installed, and the Compositions of the follower's cloud are held
// back. The gate stays closed with the region's name and what is missing, and
// opens when they are applied.
func TestGate_WaitsForTheCompositionsOfEveryRegion(t *testing.T) {
	rig := newGateRig(t,
		append(primaryReleases(), compositionsObject("True")),
		[]*unstructured.Unstructured{appliedOverlay(), compositionsObject("False"), readyRelease("bp-cilium")})
	budget := rig.gate.Budget
	rig.gate.Budget = 400 * time.Millisecond
	rig.landed.Set()

	v := rig.gate.Await(context.Background())
	if v.Converged {
		t.Fatalf("converged although the Compositions of region %s are not applied", testRegion)
	}
	want := "region " + testRegion + " has 1 not installed: kustomization/provider-compositions (not applied: Ready=False"
	if !strings.Contains(v.Summary(), want) {
		t.Errorf("summary = %q, want it to contain %q", v.Summary(), want)
	}
	if len(v.Pending["fsn1"]) != 0 {
		t.Errorf("the primary region is reported short: %v", v.Pending["fsn1"])
	}

	rig.gate.Budget = budget
	done := make(chan *Verdict, 1)
	go func() { done <- rig.gate.Await(context.Background()) }()
	select {
	case v := <-done:
		t.Fatalf("the gate ended (%+v) while the Compositions were held back", v)
	case <-time.After(300 * time.Millisecond):
	}
	ks := rig.follower.Resource(kustomizationGVR).Namespace(helmwatch.FluxNamespace)
	if _, err := ks.Update(context.Background(), compositionsObject("True"), metav1.UpdateOptions{}); err != nil {
		t.Fatalf("apply the Compositions: %v", err)
	}
	select {
	case v := <-done:
		if !v.Converged {
			t.Errorf("verdict = %+v, want converged once the Compositions are applied", v)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the gate did not end although the Compositions are applied")
	}
}

// TestGate_OpensForARegionOfAnOlderRelease: the follower's release has no
// Kustomization for the Compositions. The gate goes on without it.
func TestGate_OpensForARegionOfAnOlderRelease(t *testing.T) {
	rig := newGateRig(t,
		append(primaryReleases(), compositionsObject("True")),
		[]*unstructured.Unstructured{appliedOverlay(), readyRelease("bp-cilium")})
	rig.landed.Set()

	if v := rig.gate.Await(context.Background()); !v.Converged {
		t.Fatalf("verdict = %+v (%s), want converged", v, v.Summary())
	}
}

// TestRegionKustomizationsAreTheKitsOwn: every name the gate reads is the name
// of a Kustomization of first boot. An absent one can count as an older
// release, so a name that drifted from the kit's would open the gate unseen.
func TestRegionKustomizationsAreTheKitsOwn(t *testing.T) {
	root := os.DirFS(filepath.Join("..", "..", "..", "..", "..", "..", "clusters", "_template", "root", "base-primary"))
	for _, name := range regionKustomizations {
		raw, err := fs.ReadFile(root, name+".yaml")
		if err != nil {
			t.Errorf("the Kustomization %s of first boot: %v", name, err)
			continue
		}
		var obj map[string]any
		if err := yaml.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("parse %s.yaml: %v", name, err)
		}
		if u := (&unstructured.Unstructured{Object: obj}); u.GetKind() != "Kustomization" || u.GetName() != name || u.GetNamespace() != helmwatch.FluxNamespace {
			t.Errorf("%s.yaml holds %s %s/%s, want Kustomization %s/%s", name, u.GetKind(), u.GetNamespace(), u.GetName(), helmwatch.FluxNamespace, name)
		}
	}
}

// TestGate_EndsShortAndNamesTheRegion: a follower release that stays failed
// ends the gate at its budget with a verdict that names region and release.
func TestGate_EndsShortAndNamesTheRegion(t *testing.T) {
	rig := newGateRig(t, primaryReleases(), []*unstructured.Unstructured{
		readyRelease("bp-cilium"),
		release("bp-keycloak", cond("Ready", "False", "InstallFailed", time.Now()), cond("Stalled", "True", "RetriesExceeded", time.Now())),
		release("bp-gitea", cond("Ready", "False", "DependencyNotReady", time.Now())),
	})
	rig.gate.Budget = 400 * time.Millisecond
	rig.landed.Set()

	v := rig.gate.Await(context.Background())
	if v.Converged {
		t.Fatalf("converged with a failed follower release")
	}
	if !v.CrossRegionLanded {
		t.Errorf("CrossRegionLanded = false although the signal was set")
	}
	summary := v.Summary()
	for _, want := range []string{"region " + testRegion, "bp-keycloak (failed)", "bp-gitea"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary does not name %q: %s", want, summary)
		}
	}
	if len(v.Pending["fsn1"]) != 0 {
		t.Errorf("the primary region is reported short: %v", v.Pending["fsn1"])
	}
	if v.Waited < rig.gate.Budget {
		t.Errorf("the gate gave up after %s, before its budget of %s", v.Waited, rig.gate.Budget)
	}
}

// TestGate_EndsShortWhenTheCrossRegionWorkNeverLands: every release reads
// Ready, the regions are not meshed. Not ready, and the verdict says why.
func TestGate_EndsShortWhenTheCrossRegionWorkNeverLands(t *testing.T) {
	rig := newGateRig(t, primaryReleases(), []*unstructured.Unstructured{readyRelease("bp-cilium")})
	rig.gate.Budget = 300 * time.Millisecond

	v := rig.gate.Await(context.Background())
	if v.Converged || v.CrossRegionLanded {
		t.Fatalf("verdict = %+v, want not converged and not landed", v)
	}
	if !strings.Contains(v.Summary(), "not meshed yet or the cross-region database pair is not switched on") {
		t.Errorf("summary does not say what is missing: %s", v.Summary())
	}
}

// TestGate_StopsWhenTheDeploymentLeftItsWatch: a wipe during the wait ends
// the gate at its next step instead of at the budget.
func TestGate_StopsWhenTheDeploymentLeftItsWatch(t *testing.T) {
	rig := newGateRig(t, primaryReleases(), []*unstructured.Unstructured{
		appliedOverlay(),
		readyRelease("bp-cilium"),
		release("bp-keycloak", cond("Ready", "False", "InstallFailed", time.Now()), cond("Stalled", "True", "RetriesExceeded", time.Now())),
	})
	rig.gate.Budget = time.Minute
	rig.gate.Watching = func() bool { return false }
	rig.landed.Set()

	done := make(chan *Verdict, 1)
	go func() { done <- rig.gate.Await(context.Background()) }()
	select {
	case v := <-done:
		if v.Converged {
			t.Errorf("converged although a follower release is failed")
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the gate kept waiting for a deployment that left its watch")
	}
}

// TestReadCensus covers what counts as "settled with every release
// installed".
func TestReadCensus(t *testing.T) {
	ctx := context.Background()
	pending := func(t *testing.T, objs ...*unstructured.Unstructured) []string {
		t.Helper()
		c, err := ReadCensus(ctx, fakeRegion(t, objs...), testTimeout)
		if err != nil {
			t.Fatalf("ReadCensus: %v", err)
		}
		return c.Pending
	}

	t.Run("every release installed", func(t *testing.T) {
		if got := pending(t, appliedOverlay(), readyRelease("bp-a"), release("not-a-blueprint", cond("Ready", "False", "InstallFailed", time.Now()))); len(got) != 0 {
			t.Errorf("pending = %v, want none", got)
		}
	})
	t.Run("a suspended release does not hold a region back", func(t *testing.T) {
		suspended := release("bp-velero", cond("Ready", "False", "InstallFailed", time.Now()))
		_ = unstructured.SetNestedField(suspended.Object, true, "spec", "suspend")
		got := pending(t, appliedOverlay(), suspended, readyRelease("bp-a"))
		if len(got) != 0 {
			t.Errorf("pending = %v, want none", got)
		}
	})
	// CLD-144: a cloud's own release lives in that cloud's overlay only, so no
	// release is left out by its name: one that is not suspended and not
	// installed holds the region back, whatever cloud its name speaks of.
	t.Run("a release is never left out by its name", func(t *testing.T) {
		got := pending(t, appliedOverlay(), release("bp-hcloud-ccm", cond("Ready", "Unknown", "Progressing", time.Now())), readyRelease("bp-a"))
		if strings.Join(got, "|") != "bp-hcloud-ccm (installing)" {
			t.Errorf("pending = %v, want bp-hcloud-ccm (installing)", got)
		}
	})
	t.Run("installing, failed and stalled releases are named", func(t *testing.T) {
		got := pending(t, appliedOverlay(),
			release("bp-gitea", cond("Ready", "Unknown", "Progressing", time.Now())),
			release("bp-harbor", cond("Ready", "False", "InstallFailed", time.Now())),
			release("bp-keycloak", cond("Ready", "False", "RetriesExceeded", time.Now()), cond("Stalled", "True", "RetriesExceeded", time.Now())))
		want := "bp-gitea (installing)|bp-harbor (failed)|bp-keycloak (failed)"
		if strings.Join(got, "|") != want {
			t.Errorf("pending = %v, want %s", got, want)
		}
	})
	t.Run("a Ready release whose new generation is not observed is not installed", func(t *testing.T) {
		hr := readyRelease("bp-postgres-shared")
		hr.SetGeneration(3)
		_ = unstructured.SetNestedField(hr.Object, int64(2), "status", "observedGeneration")
		got := pending(t, appliedOverlay(), hr)
		if len(got) != 1 || !strings.Contains(got[0], "bp-postgres-shared") {
			t.Errorf("pending = %v, want the release whose new desired state is not applied", got)
		}
	})
	t.Run("the kit Kustomization must have applied its current desired state", func(t *testing.T) {
		ks := kitKustomizationObject()
		ks.SetGeneration(5)
		_ = unstructured.SetNestedField(ks.Object, int64(4), "status", "observedGeneration")
		got := pending(t, appliedOverlay(), ks, readyRelease("bp-a"))
		if len(got) != 1 || !strings.HasPrefix(got[0], "kustomization/"+kitKustomization) {
			t.Errorf("pending = %v, want the Kustomization", got)
		}
	})
	// CLD-144: the releases only the region's cloud runs come from the
	// overlay Kustomization provider-pack. A region that has every release
	// installed and no applied overlay is not settled.
	t.Run("a region whose overlay is missing is not settled", func(t *testing.T) {
		got := pending(t, readyRelease("bp-a"))
		if strings.Join(got, "|") != "kustomization/provider-pack (absent: the overlay of the provider pack is not applied)" {
			t.Errorf("pending = %v, want the absent overlay Kustomization", got)
		}
	})
	t.Run("a region whose overlay is not Ready is not settled", func(t *testing.T) {
		got := pending(t, overlayObject("False", 2), readyRelease("bp-a"))
		if len(got) != 1 || !strings.HasPrefix(got[0], "kustomization/provider-pack (not applied: Ready=False ReasonFalse") {
			t.Errorf("pending = %v, want the overlay Kustomization that is not Ready", got)
		}
	})
}

// TestKustomizationPending: every combination of the Kustomization (the kit,
// the overlay or the Compositions) and its state. The kit is pending only
// while its current desired state is not applied; the overlay also while it is
// absent or not Ready; the Compositions as the overlay, but not while they are
// absent. A suspended Kustomization is settled by the kit's rule, so the
// overlay's and the Compositions' then rest on their Ready condition.
func TestKustomizationPending(t *testing.T) {
	notFound := apierrors.NewNotFound(kustomizationGVR.GroupResource(), "x")
	states := map[string]func() (*unstructured.Unstructured, error){
		"absent":             func() (*unstructured.Unstructured, error) { return nil, notFound },
		"Ready":              func() (*unstructured.Unstructured, error) { return overlayObject("True", 2), nil },
		"not Ready":          func() (*unstructured.Unstructured, error) { return overlayObject("False", 2), nil },
		"Ready unknown":      func() (*unstructured.Unstructured, error) { return overlayObject("Unknown", 2), nil },
		"no Ready condition": func() (*unstructured.Unstructured, error) { return overlayObject("", 2), nil },
		"Ready, behind":      func() (*unstructured.Unstructured, error) { return overlayObject("True", 1), nil },
		"not Ready, behind":  func() (*unstructured.Unstructured, error) { return overlayObject("False", 1), nil },
		"Ready, request open": func() (*unstructured.Unstructured, error) {
			ks := overlayObject("True", 2)
			ks.SetAnnotations(map[string]string{helmwatch.AnnotationReconcileRequestedAt: "t1"})
			return ks, nil
		},
	}
	want := map[string]map[string]bool{ // name → state → pending
		kitKustomization:          {"absent": false, "Ready": false, "not Ready": false, "Ready unknown": false, "no Ready condition": false, "Ready, behind": true, "not Ready, behind": true, "Ready, request open": true},
		overlayKustomization:      {"absent": true, "Ready": false, "not Ready": true, "Ready unknown": true, "no Ready condition": true, "Ready, behind": true, "not Ready, behind": true, "Ready, request open": true},
		compositionsKustomization: {"absent": false, "Ready": false, "not Ready": true, "Ready unknown": true, "no Ready condition": true, "Ready, behind": true, "not Ready, behind": true, "Ready, request open": true},
	}
	for name, byState := range want {
		if len(byState) != len(states) {
			t.Fatalf("%s: %d expected states for %d states", name, len(byState), len(states))
		}
		for state, pend := range byState {
			ks, err := states[state]()
			if ks != nil {
				ks.SetName(name)
			}
			if got := kustomizationPending(name, ks, err); (got != "") != pend {
				t.Errorf("%s %s: pending %q; want pending %t", name, state, got, pend)
			}
		}
	}
}

func TestFollowerKubeconfigs(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return p
	}
	write("dep.yaml")
	inDir := write("dep-region-b.yaml")
	write("dep-cloudinit.log")
	write("dep-region-b.nodeip")
	write("other-region-b.yaml")
	elsewhere := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(elsewhere, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := FollowerKubeconfigs(dir, "dep", map[string]string{"region-c": elsewhere, "region-gone": filepath.Join(dir, "gone.yaml")})
	if len(got) != 2 || got["region-b"] != inDir || got["region-c"] != elsewhere {
		t.Errorf("FollowerKubeconfigs = %v, want region-b from the folder and region-c from the record, nothing else", got)
	}
	if got := FollowerKubeconfigs("", "dep", nil); len(got) != 0 {
		t.Errorf("FollowerKubeconfigs without a folder or a record = %v, want none", got)
	}
}

func TestSignal(t *testing.T) {
	var s Signal
	if s.IsSet() {
		t.Fatalf("a new Signal is set")
	}
	done := s.Done()
	s.Set()
	s.Set()
	select {
	case <-done:
	default:
		t.Fatalf("Done() taken before Set() is not closed after it")
	}
	if !s.IsSet() {
		t.Errorf("IsSet() = false after Set()")
	}
}

func TestBudget(t *testing.T) {
	if got := Budget(3 * time.Second); got != 3*time.Second {
		t.Errorf("Budget(override) = %s", got)
	}
	t.Setenv(BudgetEnv, "45m")
	if got := Budget(0); got != 45*time.Minute {
		t.Errorf("Budget from %s = %s, want 45m", BudgetEnv, got)
	}
	t.Setenv(BudgetEnv, "not-a-duration")
	if got := Budget(0); got != DefaultBudget {
		t.Errorf("Budget with a malformed value = %s, want the default %s", got, DefaultBudget)
	}
}

func TestShortfall(t *testing.T) {
	whole, short := fakeRegion(t, appliedOverlay(), readyRelease("bp-a")), fakeRegion(t, appliedOverlay(), release("bp-keycloak", cond("Ready", "False", "InstallFailed", time.Now())))
	dynFor := func(path string) (dynamic.Interface, error) {
		if path == "short" {
			return short, nil
		}
		return whole, nil
	}
	got := Shortfall(context.Background(), map[string]string{"region-b": "whole", "region-c": "short"}, dynFor, testTimeout)
	if len(got) != 1 || !strings.Contains(got["region-c"], "bp-keycloak (failed)") {
		t.Errorf("Shortfall = %v, want region-c with its failed release only", got)
	}
}

// TestShortfall_OverlayMissing: a follower with every release installed and
// no overlay Kustomization is short of it.
func TestShortfall_OverlayMissing(t *testing.T) {
	bare := fakeRegion(t, readyRelease("bp-a"))
	got := Shortfall(context.Background(), map[string]string{"region-b": "bare"}, func(string) (dynamic.Interface, error) { return bare, nil }, testTimeout)
	if !strings.Contains(got["region-b"], "kustomization/provider-pack (absent") {
		t.Errorf("Shortfall = %v, want region-b short of its overlay Kustomization", got)
	}
}

// TestAwaitKitApplied_WaitsForTheOverlay: the wait before a region is
// watched goes past an absent kit, never past an absent or not-Ready overlay
// Kustomization, and ends when the overlay is applied.
func TestAwaitKitApplied_WaitsForTheOverlay(t *testing.T) {
	g := Gate{CallTimeout: testTimeout, Respin: 20 * time.Millisecond}
	for name, objs := range map[string][]*unstructured.Unstructured{
		"no overlay":           nil,
		"an overlay not Ready": {overlayObject("False", 2)},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start := time.Now()
		g.awaitKitApplied(ctx, fakeRegion(t, objs...))
		cancel()
		if waited := time.Since(start); waited < 250*time.Millisecond {
			t.Errorf("%s: the wait ended after %s, before its context", name, waited)
		}
	}
	start := time.Now()
	g.awaitKitApplied(context.Background(), fakeRegion(t, appliedOverlay()))
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("an applied overlay and no kit: the wait took %s", waited)
	}
}
