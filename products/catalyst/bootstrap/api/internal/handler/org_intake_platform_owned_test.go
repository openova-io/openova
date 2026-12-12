package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// TestInternalOrgApplications_PlatformOwnedBeforeItIsLive — the 409
// platform-owned applies from the commit of the Application's file on: an
// Application the platform owns whose file is committed and not yet applied
// (no object in the cluster) is refused as the live one is, nothing is
// committed and its file stays as it was.
func TestInternalOrgApplications_PlatformOwnedBeforeItIsLive(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	ctx := context.Background()
	file := f.app.fileOf(t, "zeta", "agenity")
	labels := file.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[intent.BootstrapOwnedLabel] = "true"
	file.SetLabels(labels)
	owned, err := yaml.Marshal(file.Object)
	if err != nil {
		t.Fatal(err)
	}
	// The committed file is the platform's; the cluster has not applied it.
	f.app.Put(intent.TenantRepo("zeta"), intent.ApplicationPath("agenity"), owned)
	if err := f.dyn.Resource(ApplicationGVR()).Namespace("zeta").Delete(ctx, "agenity", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	n := f.appCommits("zeta")
	code, ans := f.day2(t, http.MethodDelete, "zeta", "agenity", provisioningBearer, nil)
	if code != http.StatusConflict || ans["error"] != "platform-owned" || f.appCommits("zeta") != n {
		t.Fatalf("the uninstall of the platform's agenity before it is live: %d %v, %d commits; want 409 platform-owned and none", code, ans, f.appCommits("zeta")-n)
	}
	if detail, _ := ans["detail"].(string); !strings.Contains(detail, "from the commit of its file on") {
		t.Errorf("the 409 does not say from when it applies: %q", detail)
	}
	b, _, err := f.app.Read(ctx, gitwrite.OrgIntent("zeta"), intent.TenantRepo("zeta"), intent.ApplicationPath("agenity"))
	if err != nil || string(b) != string(owned) {
		t.Fatalf("the platform's file was touched: %v", err)
	}
}
