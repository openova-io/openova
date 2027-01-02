package controller

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// withPublicEndpoint gives bp an endpoint the Organization's domain resolves.
func withPublicEndpoint(bp *unstructured.Unstructured) *unstructured.Unstructured {
	bp.Object["spec"].(map[string]interface{})["endpoints"] = []interface{}{map[string]interface{}{
		"name": "web", "hostnameTemplate": "site.{OrgDomain}", "port": int64(443), "protocol": "https", "tls": true,
	}}
	return bp
}

// ownValueWorld commits the releases of one Application with params through
// path p, in an Organization with a realm and a domain, and returns the values
// of each release. The Blueprint names the two objects the controller writes
// into, so its schema takes any value there.
func ownValueWorld(t *testing.T, p renderPath, params map[string]interface{}) (*Reconciler, []map[string]interface{}) {
	t.Helper()
	env := makeEnv("acme-prod", "acme", "prod")
	if len(p.regions) > 1 {
		env = makeMultiRegionEnv("acme-prod", "acme", "prod")
	}
	org := makeOrg("acme")
	org.Object["spec"].(map[string]interface{})["tenantPublic"] = map[string]interface{}{"parentDomain": "omani.homes"}
	org.Object["status"] = map[string]interface{}{"perOrgRealm": map[string]interface{}{"state": "Ready", "realmName": "acme"}}
	bp := p.bp()
	_ = unstructured.SetNestedField(bp.Object, validate.VisibilityListed, "spec", "visibility")
	_ = unstructured.SetNestedMap(bp.Object, map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"openova": map[string]interface{}{"type": "object", "additionalProperties": true},
		"global":  map[string]interface{}{"type": "object", "additionalProperties": true},
	}}, "spec", "configSchema")
	app := makeApp("acme", "site", "acme-prod", "bp-db", "1.0.0", p.mode, p.regions, params)
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, app, env, org, withPublicEndpoint(bp))
	r.Cfg.OpenBaoListenerStage = "both-clients-tls"
	r.Cfg.SovereignFQDN = dnsTestFQDN
	// The Application is a commit by hand: nothing of it is recorded.
	dropConfigMap(t, r, validate.RecordName("acme", "site"))
	reconcileFromCluster(t, r, "acme", "site")
	if phase, reason, msg := readPhaseAndReason(t, readApp(t, r, "acme", "site")); phase == PhaseFailed || phase == PhaseDegraded {
		t.Fatalf("%s: phase=%q reason=%q message=%q", p.name, phase, reason, msg)
	}
	var out []map[string]interface{}
	for _, region := range []string{testRegionA, testRegionB} {
		for _, o := range regionFileObjs(t, fg, "acme", region, "site") {
			if o.GetKind() == "HelmRelease" {
				values, _, _ := unstructured.NestedMap(o.Object, "spec", "values")
				out = append(out, values)
			}
		}
	}
	if len(out) != p.releases {
		t.Fatalf("%s: %d releases, want %d", p.name, len(out), p.releases)
	}
	return r, out
}

// The list is what the controller writes, both ways: a release of an
// Application without parameters holds no value outside the list, but for one
// leg's own, and one below each path of it, and a value an Application holds at each path reaches no
// release.
func TestOwnValuePaths(t *testing.T) {
	for _, p := range renderPaths() {
		r, releases := ownValueWorld(t, p, nil)
		own := r.ownValuePaths(nil)
		for _, values := range releases {
			seen := map[string]bool{}
			for _, leaf := range validate.Leaves("bp-db", values) {
				if !atOrBelowAny(leaf.Path, own) && inAll(releases, leaf.Path) {
					t.Errorf("%s: the controller writes %s, which ownValuePaths does not name", p.name, leaf.Path)
				}
				for _, path := range own {
					seen[path] = seen[path] || validate.AtOrBelow(leaf.Path, path)
				}
			}
			for _, path := range own {
				if !seen[path] {
					t.Errorf("%s: ownValuePaths names %s, which the controller does not write", p.name, path)
				}
			}
		}

		foreign := map[string]interface{}{
			"openova": map[string]interface{}{
				"topology": map[string]interface{}{"mode": "foreign"}, "application": map[string]interface{}{"name": "foreign"},
				"identity": map[string]interface{}{"realm": "foreign"}, "endpoints": []interface{}{map[string]interface{}{"hostname": "foreign"}},
			},
			"global": map[string]interface{}{"openbaoListenerStage": "foreign"},
		}
		for _, path := range own {
			if _, ok := validate.AtPath(foreign, path); !ok {
				t.Fatalf("this test holds no foreign value at %s", path)
			}
		}
		_, releases = ownValueWorld(t, p, foreign)
		for _, values := range releases {
			for _, leaf := range validate.Leaves("bp-db", values) {
				if v, _ := validate.AtPath(values, leaf.Path); fmt.Sprint(v) == "foreign" {
					t.Errorf("%s: the Application's own value of %s reached the release", p.name, leaf.Path)
				}
			}
		}
	}
}

// inAll reports whether every release holds a value at path. A value of one
// leg alone, the mark of the standby and its replicas 0, leaves what an
// Application says there to the other leg, so it is judged.
func inAll(releases []map[string]interface{}, path string) bool {
	for _, values := range releases {
		if _, ok := validate.AtPath(values, path); !ok {
			return false
		}
	}
	return true
}

// A path of the list holds only while the controller writes it: without a
// stage and without a backup the value is the Application's and is judged.
func TestOwnValuePaths_OnlyWhatIsWritten(t *testing.T) {
	r := &Reconciler{}
	stage, store := "global.openbaoListenerStage", "backup.objectStore.bucket"
	if own := r.ownValuePaths(nil); atOrBelowAny(stage, own) || atOrBelowAny(store, own) {
		t.Errorf("without a stage and a backup: %v", own)
	}
	r.Cfg.OpenBaoListenerStage = "both-clients-tls"
	own := r.ownValuePaths(backupParameters(shopBackupPath))
	if !atOrBelowAny(stage, own) || !atOrBelowAny(store, own) {
		t.Errorf("with a stage and a backup: %v", own)
	}
	for _, path := range []string{"global", "global.imageRegistry", "backup.region", "backup.objectStoreOther", "openova", "openova.other"} {
		if atOrBelowAny(path, own) {
			t.Errorf("%s counts as the controller's own", path)
		}
	}
}

// A standing database keeps taking changes when the installation moves to
// another stage of the secret store: its file may hold the stage of before,
// which the controller replaces, and nobody recorded it.
func TestOrigin_TheListenerStageOfBeforeIsNotJudged(t *testing.T) {
	bp := loadBlueprintFile(t, "platform/postgres/blueprint.yaml")
	app := funnelApplication("acme", "web", bp, []string{testRegionA})
	if err := unstructured.SetNestedField(app.Object, "both-clients-plain", "spec", "parameters", "global", "openbaoListenerStage"); err != nil {
		t.Fatal(err)
	}
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	r := newReconciler(t, fg, makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"), bp, app)
	r.Cfg.OpenBaoListenerStage = "both-clients-tls"
	// What the platform recorded of it knows no stage.
	recorded := app.DeepCopy()
	unstructured.RemoveNestedField(recorded.Object, "spec", "parameters", "global")
	dropRecord(t, r)
	createConfigMap(t, r, recordOf(recorded))

	wantTaken(t, r, fg)
	for _, o := range regionFileObjs(t, fg, "acme", testRegionA, "web") {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		if got, _, _ := unstructured.NestedString(o.Object, "spec", "values", "global", "openbaoListenerStage"); got != "both-clients-tls" {
			t.Errorf("the release holds the stage %q", got)
		}
	}
	r.Cfg.OpenBaoListenerStage = ""
	wantRefused(t, r, ReasonPlatformParameter, "global.openbaoListenerStage")
}
