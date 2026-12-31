package handler

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// useImageRegistryDocument points imageRegistryOf at a cluster that holds a
// valid variables document with the keys of with; newClientErr makes the
// cluster unreachable instead.
func useImageRegistryDocument(t *testing.T, with map[string]string, newClientErr error) {
	t.Helper()
	data := map[string]string{
		"ORIGIN_PARENT_FQDN":   "origin.example.org",
		"REGISTRY_HOST":        "registry.sovereign.example",
		"REGISTRY_PATH_CHARTS": "openova-io",
		"MAIL_MODE":            "local",
	}
	for k, v := range with {
		data[k] = v
	}
	cs := fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "flux-system", Name: "sovereign-variables"},
		Data:       data,
	})
	r := sovvars.NewOf(slog.New(slog.NewTextHandler(io.Discard, nil)), func() (kubernetes.Interface, error) {
		return cs, newClientErr
	})
	prev := imageRegistryOf
	imageRegistryOf = r.ImageRegistry
	t.Cleanup(func() { imageRegistryOf = prev })
}

// TestRenderOrganizationOverlay_ImageRegistryFollowsTheCutover: the chart sets
// CATALYST_VCLUSTER_IMAGE_REGISTRY to the origin's host for the life of the
// installation. After the switch an Organization's first Applications name the
// Sovereign's own registry, and a registry that cannot be known renders none.
func TestRenderOrganizationOverlay_ImageRegistryFollowsTheCutover(t *testing.T) {
	t.Setenv("CATALYST_VCLUSTER_IMAGE_REGISTRY", "origin.example.org")
	rec := store.OrganizationProvisionRecord{
		OrganizationID: "t-acme", Subdomain: "acme", ParentDomain: "sovereign.example",
		DomainMode: store.OrganizationDomainFreeSubdomain, AdminEmail: "admin@acme.test", CompanyName: "ACME",
		OTECHFQDN: "sovereign.example", VClusterName: "vc-acme", TenantNamespace: "org-t-acme",
	}
	local := map[string]string{"SOVEREIGN_CONSUME": "local", "LOCAL_REGISTRY_HOST": "registry.sovereign.example"}
	for _, tc := range []struct {
		name string
		with map[string]string
		want string
	}{
		{"before the switch", map[string]string{"SOVEREIGN_CONSUME": "origin"}, "origin.example.org"},
		{"after the switch", local, "registry.sovereign.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useImageRegistryDocument(t, tc.with, nil)
			files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{})
			if err != nil {
				t.Fatal(err)
			}
			if body := files["bp-wordpress-tenant.yaml"]; !strings.Contains(body, `imageRegistry: "`+tc.want+`/proxy-dockerhub"`) {
				t.Fatalf("the release does not name %s:\n%s", tc.want, body)
			}
			if tc.want != "origin.example.org" {
				for name, body := range files {
					if strings.Contains(body, "origin.example.org") {
						t.Errorf("%s names the origin's registry after the switch", name)
					}
				}
			}
		})
	}

	t.Run("a cluster that cannot be read", func(t *testing.T) {
		useImageRegistryDocument(t, local, errors.New("no cluster"))
		if files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{}); !errors.Is(err, sovvars.ErrUnknown) || files != nil {
			t.Fatalf("rendered %d files, %v; want none and ErrUnknown", len(files), err)
		}
	})
	t.Run("a switched document without a host", func(t *testing.T) {
		useImageRegistryDocument(t, map[string]string{"SOVEREIGN_CONSUME": "local"}, nil)
		if files, err := renderOrganizationOverlay(rec, OrganizationChartVersions{}); err == nil || files != nil {
			t.Fatalf("rendered %d files, %v; want none and an error", len(files), err)
		}
	})
}
