// plan_storage_test.go — the storage of the Organization's namespace is
// counted against its plan (SVC-672): the rendered quota leaves exactly the
// plan's disk for what the customer orders, and every volume beside it is
// pinned to the source that creates it.
package gitops

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func planStorageInputs(plan string) Inputs {
	return Inputs{Slug: "acme", DisplayName: "Acme", Tier: "org", PlanSlug: plan,
		SovereignFQDN: "x.example", HostCluster: "hz", VClusterChartVersion: "0.33.*", OpenBaoListenerStage: "tls"}
}

func TestRender_NamespaceStorageIsCountedAgainstThePlan(t *testing.T) {
	t.Parallel()
	// 28Gi: the vCluster 5, Keycloak's database 8, the agent workspace 5 + 10.
	// 31Gi: the website's database 10, the mail server 20, its webmail 1.
	for _, c := range []struct {
		name string
		plan string
		edit func(*Inputs)
		want string
		term string
	}{
		{"s", "s", func(*Inputs) {}, "84Gi", "plan=25Gi platform=28Gi given=31Gi"},
		{"m", "m", func(*Inputs) {}, "109Gi", "plan=50Gi platform=28Gi given=31Gi"},
		{"l", "l", func(*Inputs) {}, "159Gi", "plan=100Gi platform=28Gi given=31Gi"},
		{"xl", "xl", func(*Inputs) {}, "309Gi", "plan=250Gi platform=28Gi given=31Gi"},
		{"m grows to the ceiling chosen", "m", func(in *Inputs) {
			in.OverageMode, in.GrowCeilingDisk = OverageModeGrow, "120Gi"
		}, "179Gi", "plan=120Gi platform=28Gi given=31Gi"},
		{"m growing, stopped at the spend limit", "m", func(in *Inputs) {
			in.OverageMode, in.GrowCeilingDisk, in.OverageStoppedUntil = OverageModeGrow, "120Gi", "2026-11-01T00:00:00Z"
		}, "109Gi", "plan=50Gi platform=28Gi given=31Gi"},
		{"a pair runs two further instances of the website's database", "s", func(in *Inputs) {
			in.PairedRegions = true
		}, "104Gi", "plan=25Gi platform=28Gi given=51Gi"},
		{"the copies of a larger website and of a second one are counted as they are", "s", func(in *Inputs) {
			in.PairedRegions, in.PlatformStandbys = true, mustQuantity("60Gi")
		}, "144Gi", "plan=25Gi platform=28Gi given=91Gi"},
		{"copies not readable: never below the live figure", "s", func(in *Inputs) {
			in.PairedRegions, in.StandbysUnknown = true, true
			in.LivePlanStorageHard = map[string]string{"requests.storage": "144Gi"}
		}, "144Gi", "plan=25Gi platform=28Gi given=51Gi held at the live figure"},
		{"copies not readable, the plan grew above the live figure", "l", func(in *Inputs) {
			in.PairedRegions, in.StandbysUnknown = true, true
			in.LivePlanStorageHard = map[string]string{"requests.storage": "144Gi"}
		}, "179Gi", "plan=100Gi platform=28Gi given=51Gi"},
		{"one region has no copies", "s", func(in *Inputs) {
			in.PlatformStandbys = mustQuantity("60Gi")
		}, "84Gi", "plan=25Gi platform=28Gi given=31Gi"},
		{"a release that still runs keeps the room of its volume", "s", func(in *Inputs) {
			in.RetiringReleases = []string{newapiRelease}
		}, "89Gi", "plan=25Gi platform=33Gi given=31Gi"},
		{"pods not listable: every optional release counts", "s", func(in *Inputs) {
			in.CreditUnknown = true
		}, "94Gi", "plan=25Gi platform=38Gi given=31Gi"},
	} {
		in := planStorageInputs(c.plan)
		c.edit(&in)
		out, err := Render(in)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		raw, ok := out["vcluster/"+planStorageQuotaDoc]
		if !ok {
			t.Fatalf("%s: no vcluster/%s rendered: the namespace's storage is not counted", c.name, planStorageQuotaDoc)
		}
		var d struct {
			storageQuotaDoc
			Spec struct {
				Hard          map[string]string `json:"hard"`
				ScopeSelector any               `json:"scopeSelector"`
				Scopes        any               `json:"scopes"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &d); err != nil {
			t.Fatalf("%s: %v\n%s", c.name, err, raw)
		}
		if d.Kind != "ResourceQuota" || d.Metadata.Name != PlanStorageQuotaName || d.Metadata.Namespace != "acme" {
			t.Errorf("%s: %s %s/%s, want ResourceQuota acme/%s", c.name, d.Kind, d.Metadata.Namespace, d.Metadata.Name, PlanStorageQuotaName)
		}
		if len(d.Spec.Hard) != 1 || d.Spec.Hard["requests.storage"] != c.want {
			t.Errorf("%s: hard = %v, want only requests.storage %s", c.name, d.Spec.Hard, c.want)
		}
		// Kubernetes refuses a storage term in a scoped quota.
		if d.Spec.ScopeSelector != nil || d.Spec.Scopes != nil {
			t.Errorf("%s: the storage quota has a scope", c.name)
		}
		if got := d.Metadata.Annotations["openova.io/storage-terms"]; got != c.term {
			t.Errorf("%s: terms %q, want %q", c.name, got, c.term)
		}
		var k struct {
			Resources []string `json:"resources"`
		}
		if err := yaml.Unmarshal(out["vcluster/kustomization.yaml"], &k); err != nil || !slices.Contains(k.Resources, planStorageQuotaDoc) {
			t.Errorf("%s: the boundary kustomization does not list %s (%v): Flux would not apply it", c.name, planStorageQuotaDoc, err)
		}
	}
}

// TestStackVolumes_PinnedToSources compares every volume the storage quota
// adds beside the plan with the chart that orders it.
func TestStackVolumes_PinnedToSources(t *testing.T) {
	t.Parallel()
	agenity := yamlFile(t, "products", "agenity", "chart", "values.yaml")
	website := yamlFile(t, "platform", "wordpress-tenant", "chart", "values.yaml")
	mail := yamlFile(t, "platform", "stalwart-tenant", "chart", "values.yaml")
	runtime := yamlFile(t, "platform", "kagent", "chart", "values.yaml")
	want := map[string][]string{
		wlKeycloakPG: {bundledPostgresVolume(t)},
		wlAgenity: {scalarAt(t, agenity, "persistence", "state", "size"),
			scalarAt(t, agenity, "persistence", "repo", "size")},
		wlWordPressDB:               {scalarAt(t, website, "database", "cluster", "storageSize")},
		wlStalwart:                  {scalarAt(t, mail, "persistence", "spool", "size")},
		wlWebmail:                   {scalarAt(t, mail, "webmail", "persistence", "size")},
		agentRuntimeDatabase + "-1": {scalarAt(t, runtime, "database", "cluster", "storage")},
		// Its chart is gone from the repository; the size is the last one it had.
		newapiRelease + "-newapi-pg-1": {"5Gi"},
	}
	stack, _ := modelledPlatform(optionalReleases())
	seen := 0
	for _, w := range append(stack, includedStack...) {
		if !slices.Equal(w.Volumes, want[w.Name]) {
			t.Errorf("%s: volumes %v, its source orders %v", w.Name, w.Volumes, want[w.Name])
		}
		if len(w.Volumes) > 0 {
			seen++
		}
	}
	if seen != len(want) {
		t.Errorf("%d workloads with a volume, want %d", seen, len(want))
	}
	// The doors that install these charts must not order another size.
	bss := readRepo(t, "products", "catalyst", "bootstrap", "api", "internal", "handler", "organization_gitops.go")
	for door, paths := range map[string][][]string{
		"orgTenantBPAgenity":   {{"persistence"}},
		"orgTenantBPWordPress": {{"database", "cluster", "storageSize"}, {"database", "cluster", "instances"}, {"persistence"}, {"media"}},
		"orgTenantBPStalwart":  {{"persistence"}, {"webmail", "persistence"}},
	} {
		values := helmReleaseValues(t, goRawString(t, bss, "const "+door+" = "))
		for _, p := range paths {
			if v, set := dig(values, p...); set {
				t.Errorf("%s sets %s to %v: pin that figure instead of the chart's", door, strings.Join(p, "."), v)
			}
		}
	}
}

// bundledPostgresVolume is the volume of the PostgreSQL in the Keycloak chart
// the platform vendors, while neither the platform's chart nor the
// controller's render orders another size.
func bundledPostgresVolume(t *testing.T) string {
	t.Helper()
	size := []string{"primary", "persistence", "size"}
	for what, values := range map[string]map[string]any{
		"the controller's render": helmReleaseValues(t, controllerKeycloakDoc(t)),
		"the platform's chart":    yamlFile(t, "platform", "keycloak", "chart", "values.yaml"),
	} {
		if v, set := dig(values, append([]string{"keycloak", "postgresql"}, size...)...); set {
			t.Fatalf("%s orders %v: pin that figure", what, v)
		}
	}
	archives, err := filepath.Glob(filepath.Join(repoRoot(t), "platform", "keycloak", "chart", "charts", "keycloak-*.tgz"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("one vendored Keycloak chart expected, got %v (%v)", archives, err)
	}
	if _, set := dig(chartFile(t, archives[0], "keycloak/values.yaml"), append([]string{"postgresql"}, size...)...); set {
		t.Fatal("the vendored Keycloak chart orders its own size for its database: pin that figure")
	}
	return scalarAt(t, chartFile(t, archives[0], "keycloak/charts/postgresql/values.yaml"), size...)
}

// chartFile reads one YAML file of a packed chart.
func chartFile(t *testing.T, archive, name string) map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Clean(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("%s holds no %s", archive, name)
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name != name {
			continue
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		if err := yaml.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
}

// The controller may read the databases only where it has copies to count.
func TestPlatformScopeRole_ReadsDatabasesOnlyBesideASecondRegion(t *testing.T) {
	t.Parallel()
	for _, paired := range []bool{false, true} {
		in := planStorageInputs("s")
		in.PairedRegions = paired
		out, err := Render(in)
		if err != nil {
			t.Fatal(err)
		}
		pods := string(out["vcluster/"+platformScopeRBACDoc])
		if pods == "" || strings.Contains(pods, "postgresql.cnpg.io") {
			t.Errorf("paired %v: the Role for the pods reads more or is missing:\n%s", paired, pods)
		}
		doc := string(out["vcluster/"+databasesRBACDoc])
		if listed := strings.Contains(string(out["vcluster/kustomization.yaml"]), databasesRBACDoc); listed != paired || (doc != "") != paired {
			t.Errorf("paired %v: the Role for the databases is rendered %v, listed %v", paired, doc != "", listed)
		}
		if !paired {
			continue
		}
		role, binding, _ := strings.Cut(doc, "\n---\n")
		var d struct {
			Metadata struct{ Name, Namespace string }                 `json:"metadata"`
			Rules    []struct{ APIGroups, Resources, Verbs []string } `json:"rules"`
		}
		var b struct {
			Metadata struct{ Namespace string }               `json:"metadata"`
			RoleRef  struct{ Kind, Name string }              `json:"roleRef"`
			Subjects []struct{ Kind, Name, Namespace string } `json:"subjects"`
		}
		if err := yaml.Unmarshal([]byte(role), &d); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal([]byte(binding), &b); err != nil {
			t.Fatal(err)
		}
		if len(d.Rules) != 1 || !slices.Equal(d.Rules[0].APIGroups, []string{"postgresql.cnpg.io"}) ||
			!slices.Equal(d.Rules[0].Resources, []string{"clusters"}) || !slices.Equal(d.Rules[0].Verbs, []string{"get", "list"}) {
			t.Errorf("two regions: rules %+v, want to read the databases alone", d.Rules)
		}
		if d.Metadata.Namespace != in.Slug || b.Metadata.Namespace != in.Slug || b.RoleRef.Kind != "Role" || b.RoleRef.Name != d.Metadata.Name ||
			len(b.Subjects) != 1 || b.Subjects[0].Kind != "ServiceAccount" || b.Subjects[0].Name == "" || b.Subjects[0].Namespace == "" {
			t.Errorf("two regions: the binding %+v does not give the Role %+v to the controller in %s", b, d.Metadata, in.Slug)
		}
	}
}
