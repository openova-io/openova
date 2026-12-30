// org_intake_legacy_test.go — CTL-207: the WordPress the earlier pipeline
// installed is plain files of the Organization's repository (vcluster/apps
// and vcluster/host-apps, package orgintake legacy_application.go). An
// Organization holding them runs WordPress: the day-2 uninstall removes every
// one of those files in one commit, the day-2 install is refused (409) and
// commits nothing, and the Organization's Applications show "wordpress" once.
// "absent" is answered only when neither those files nor the Application's
// own file are there. Each test seeds the files as the earlier pipeline left
// them, through the real routes.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
)

// The files of the earlier pipeline's WordPress.
const (
	legacyAppFile        = "vcluster/apps/app-wordpress.yaml"
	legacyDBFile         = "vcluster/apps/db-mysql.yaml"
	legacyAppsIndexFile  = "vcluster/apps/kustomization.yaml"
	legacyRouteFile      = "vcluster/host-apps/app-wordpress-hostroute.yaml"
	legacyRouteIndexFile = "vcluster/host-apps/kustomization.yaml"
)

// seedLegacyWordPress puts the earlier pipeline's WordPress into the
// repository of Organization slug as that pipeline left it, without a commit.
// Each index also lists a file that is not WordPress's; others are more apps
// the apps index lists.
func seedLegacyWordPress(w *fluxSim, slug string, others ...string) {
	repo := intent.TenantRepo(slug)
	apps := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- namespace.yaml\n- app-wordpress.yaml\n- db-mysql.yaml\n"
	for _, o := range others {
		apps += "- " + o + "\n"
	}
	w.Put(repo, legacyAppFile, []byte("kind: Deployment\nmetadata:\n  name: wordpress\n"))
	w.Put(repo, legacyDBFile, []byte("kind: StatefulSet\nmetadata:\n  name: mysql\n"))
	w.Put(repo, legacyAppsIndexFile, []byte(apps))
	w.Put(repo, legacyRouteFile, []byte("kind: HTTPRoute\nmetadata:\n  name: app-wordpress-hostroute\n"))
	w.Put(repo, legacyRouteIndexFile, []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- app-openclaw-hostroute.yaml\n- app-wordpress-hostroute.yaml\n"))
}

// repoFile reads one file of the Organization's repository: its content and
// whether it is there.
func repoFile(t *testing.T, w *fluxSim, slug, p string) (string, bool) {
	t.Helper()
	b, _, err := w.Read(context.Background(), gitwrite.OrgRendered(), intent.TenantRepo(slug), p)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read %s of %s: %v", p, slug, err)
	}
	return string(b), true
}

// legacyOrder is an intake fixture whose Organization zeta was ordered; with
// newForm false its Application wordpress-tenant was then uninstalled, so only
// the earlier pipeline's files, seeded next, are left.
func legacyOrder(t *testing.T, newForm bool, others ...string) *intakeFixture {
	t.Helper()
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	if !newForm {
		if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusAccepted {
			t.Fatalf("the uninstall of the order's wordpress-tenant: %d %v", code, ans)
		}
	}
	seedLegacyWordPress(f.app, "zeta", others...)
	return f
}

// TestInternalOrgApplications_LegacyWordPress — the day-2 route on an
// Organization that runs only the earlier pipeline's WordPress: an install is
// refused with the one sentence and commits nothing (no second copy); an
// uninstall removes the workload, its database, its host route and their
// index entries in ONE commit (202), every other index entry kept; then
// nothing is left (200 absent), and an install commits the Application.
func TestInternalOrgApplications_LegacyWordPress(t *testing.T) {
	f := legacyOrder(t, false)
	appFile := func() bool {
		_, ok := repoFile(t, f.app, "zeta", intent.ApplicationPath("wordpress-tenant"))
		return ok
	}
	n := f.appCommits("zeta")

	code, ans := f.day2(t, http.MethodPost, "zeta", "wordpress", provisioningBearer, nil)
	if code != http.StatusConflict || ans["error"] != "legacy-application" || ans["detail"] != orgintake.LegacyInstallRefusal || f.appCommits("zeta") != n || appFile() {
		t.Fatalf("the install over the earlier WordPress: %d %v, %d commits, Application file %v; want 409 legacy-application %q, none, no file",
			code, ans, f.appCommits("zeta")-n, appFile(), orgintake.LegacyInstallRefusal)
	}

	code, ans = f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil)
	commits := f.app.Commits()
	if code != http.StatusAccepted || f.appCommits("zeta") != n+1 {
		t.Fatalf("the uninstall of the earlier WordPress: %d %v, %d commits; want 202 and one", code, ans, f.appCommits("zeta")-n)
	}
	paths := slices.Clone(commits[len(commits)-1].Paths)
	slices.Sort(paths)
	want := []string{legacyAppFile, legacyDBFile, legacyAppsIndexFile, legacyRouteIndexFile, legacyRouteFile}
	slices.Sort(want)
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("the one commit changed %v; want %v", paths, want)
	}
	for _, p := range []string{legacyAppFile, legacyDBFile, legacyRouteFile} {
		if _, ok := repoFile(t, f.app, "zeta", p); ok {
			t.Errorf("%s is still there after the uninstall", p)
		}
	}
	apps, _ := repoFile(t, f.app, "zeta", legacyAppsIndexFile)
	if !strings.Contains(apps, "- namespace.yaml") || strings.Contains(apps, "app-wordpress") || strings.Contains(apps, "db-mysql") {
		t.Errorf("the apps index after the uninstall:\n%s\nwant namespace.yaml kept and the WordPress entries gone", apps)
	}
	routes, _ := repoFile(t, f.app, "zeta", legacyRouteIndexFile)
	if !strings.Contains(routes, "- app-openclaw-hostroute.yaml") || strings.Contains(routes, "app-wordpress") {
		t.Errorf("the host route index after the uninstall:\n%s\nwant openclaw's entry kept and WordPress's gone", routes)
	}

	n = f.appCommits("zeta")
	if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusOK || ans["status"] != "absent" || f.appCommits("zeta") != n {
		t.Fatalf("a second uninstall: %d %v, %d commits; want 200 absent and none", code, ans, f.appCommits("zeta")-n)
	}
	if code, ans := f.day2(t, http.MethodPost, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusCreated || f.appCommits("zeta") != n+1 || !appFile() {
		t.Fatalf("the install once the earlier WordPress is gone: %d %v, %d commits, file %v; want 201, one commit, the file", code, ans, f.appCommits("zeta")-n, appFile())
	}
}

// TestInternalOrgApplications_LegacyWordPressKeepsASharedDatabase — the
// database file of the earlier pipeline is shared by every MySQL app of the
// Organization: while the apps index lists another app, the uninstall of
// WordPress keeps the database file and its entry.
func TestInternalOrgApplications_LegacyWordPressKeepsASharedDatabase(t *testing.T) {
	f := legacyOrder(t, false, "app-ghost.yaml")
	if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusAccepted {
		t.Fatalf("the uninstall: %d %v", code, ans)
	}
	commits := f.app.Commits()
	if last := commits[len(commits)-1].Paths; slices.Contains(last, legacyDBFile) {
		t.Errorf("the commit changed the shared database file: %v", last)
	}
	if _, ok := repoFile(t, f.app, "zeta", legacyDBFile); !ok {
		t.Error("the shared database file was deleted")
	}
	if apps, _ := repoFile(t, f.app, "zeta", legacyAppsIndexFile); !strings.Contains(apps, "- db-mysql.yaml") || !strings.Contains(apps, "- app-ghost.yaml") || strings.Contains(apps, "app-wordpress") {
		t.Errorf("the apps index after the uninstall:\n%s\nwant db-mysql and app-ghost kept, WordPress gone", apps)
	}
}

// TestInternalOrgApplications_LegacyAndNewWordPress — an Organization holding
// both the earlier pipeline's files and the Application: the uninstall
// removes both (one commit each, 202), then nothing is left (200 absent). An
// Application the platform owns is refused before anything is committed: the
// earlier pipeline's files stay too.
func TestInternalOrgApplications_LegacyAndNewWordPress(t *testing.T) {
	t.Run("both are removed", func(t *testing.T) {
		f := legacyOrder(t, true)
		n := f.appCommits("zeta")
		if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusAccepted || f.appCommits("zeta") != n+2 {
			t.Fatalf("the uninstall: %d %v, %d commits; want 202 and two", code, ans, f.appCommits("zeta")-n)
		}
		for _, p := range []string{legacyAppFile, legacyRouteFile, intent.ApplicationPath("wordpress-tenant")} {
			if _, ok := repoFile(t, f.app, "zeta", p); ok {
				t.Errorf("%s is still there after the uninstall", p)
			}
		}
		n = f.appCommits("zeta")
		if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusOK || ans["status"] != "absent" || f.appCommits("zeta") != n {
			t.Fatalf("a second uninstall: %d %v, %d commits; want 200 absent and none", code, ans, f.appCommits("zeta")-n)
		}
	})
	t.Run("the platform's own Application", func(t *testing.T) {
		f := legacyOrder(t, true)
		ctx := context.Background()
		apps := f.dyn.Resource(ApplicationGVR()).Namespace("zeta")
		live, err := apps.Get(ctx, "wordpress-tenant", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the order did not apply wordpress-tenant: %v", err)
		}
		labels := live.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels["apps.openova.io/bootstrap-owned"] = "true"
		live.SetLabels(labels)
		if _, err := apps.Update(ctx, live, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		n := f.appCommits("zeta")
		if code, ans := f.day2(t, http.MethodDelete, "zeta", "wordpress", provisioningBearer, nil); code != http.StatusConflict || ans["error"] != "platform-owned" || f.appCommits("zeta") != n {
			t.Fatalf("the uninstall: %d %v, %d commits; want 409 platform-owned and none", code, ans, f.appCommits("zeta")-n)
		}
		if _, ok := repoFile(t, f.app, "zeta", legacyAppFile); !ok {
			t.Error("the refused uninstall deleted the earlier pipeline's WordPress")
		}
	})
}

// TestOrgApplications_LegacyWordPressListedOnce — the Organization's
// Applications show the earlier pipeline's WordPress as one "wordpress" row,
// whether its host route is live or not yet; without those files there is
// no such row.
func TestOrgApplications_LegacyWordPressListedOnce(t *testing.T) {
	route := []runtime.Object{
		makeFunnelAppRoute("app-wordpress-hostroute", "acme256", "wordpress", "acme256", "per-org-app-hostroute",
			"wordpress.acme256.omani.homes", "wordpress-x-acme256-x-vcluster"),
		makeAppsKustomization("acme256", "True"),
	}
	for _, c := range []struct {
		name   string
		objs   []runtime.Object
		legacy bool
		want   int
	}{
		{"the files, no route yet", nil, true, 1},
		{"the files and their live route", route, true, 1},
		{"no files, no route", nil, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SOVEREIGN_FQDN", "hw256.omani.works")
			h := newSovereignHandler(t, nil, c.objs)
			h.SetTenantIndex(funnelOrgTestRegistry(t))
			sd, err := h.sovereignDepsFactory()
			if err != nil {
				t.Fatal(err)
			}
			sim := wireFluxSim(t, h, func() dynamic.Interface { return sd.dyn })
			if c.legacy {
				seedLegacyWordPress(sim, "acme256")
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/org/applications", nil)
			req.Header.Set("X-Tenant-Host", "console.acme256.omani.homes")
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Tier: orgScopedTier, Org: "acme256"}))
			rec := httptest.NewRecorder()
			h.HandleOrgApplications(rec, req)
			var resp struct {
				Apps []struct {
					ID string `json:"id"`
				} `json:"apps"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&resp); rec.Code != http.StatusOK || err != nil {
				t.Fatalf("the list: %d %v", rec.Code, err)
			}
			got := 0
			for _, a := range resp.Apps {
				if a.ID == orgintake.LegacyProduct {
					got++
				}
			}
			if got != c.want {
				t.Fatalf("%d rows %q in %v; want %d", got, orgintake.LegacyProduct, resp.Apps, c.want)
			}
		})
	}
}
