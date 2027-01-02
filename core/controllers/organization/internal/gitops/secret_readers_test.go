package gitops

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// secretRule is one right to read Secrets that a file of an Organization's tree
// gives: who, in which namespace, which names and verbs.
type secretRule struct{ file, subject, namespace, names, verbs string }

type rbacDoc struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Rules []struct {
		APIGroups     []string `json:"apiGroups"`
		Resources     []string `json:"resources"`
		ResourceNames []string `json:"resourceNames"`
		Verbs         []string `json:"verbs"`
	} `json:"rules"`
	RoleRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"roleRef"`
	Subjects []struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"subjects"`
}

// secretRules are the rights to Secrets, any verb, that the files of a tree give
// through a Role, and clusterBindings the subjects of every ClusterRoleBinding
// and of every RoleBinding to a ClusterRole, which these files do not define.
func secretRules(t *testing.T, tree map[string][]byte) (rules []secretRule, clusterBindings []string) {
	t.Helper()
	roles, bindings := map[string]rbacDoc{}, map[string][]rbacDoc{}
	for file, raw := range tree {
		if !strings.HasSuffix(file, ".yaml") {
			continue
		}
		for _, doc := range kcDocSep.Split(string(raw), -1) {
			var d rbacDoc
			if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			switch d.Kind {
			case "Role":
				roles[file+" "+d.Metadata.Namespace+"/"+d.Metadata.Name] = d
			case "RoleBinding", "ClusterRoleBinding":
				bindings[file] = append(bindings[file], d)
			}
		}
	}
	for file, docs := range bindings {
		for _, b := range docs {
			for _, s := range b.Subjects {
				subject := s.Kind + " " + s.Namespace + "/" + s.Name
				if b.RoleRef.Kind != "Role" {
					clusterBindings = append(clusterBindings, file+" "+subject+" -> "+b.RoleRef.Name)
					continue
				}
				key := file + " " + b.Metadata.Namespace + "/" + b.RoleRef.Name
				role, ok := roles[key]
				if !ok {
					t.Errorf("%s: the RoleBinding %s/%s names a Role that is not in its file", file, b.Metadata.Namespace, b.Metadata.Name)
				}
				for _, r := range role.Rules {
					all := strings.Join(r.Resources, " ")
					if !strings.Contains(" "+all+" ", " secrets ") && !strings.Contains(all, "*") {
						continue
					}
					rules = append(rules, secretRule{file, subject, b.Metadata.Namespace,
						strings.Join(r.ResourceNames, " "), strings.Join(r.Verbs, " ")})
				}
			}
		}
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].file < rules[j].file })
	sort.Strings(clusterBindings)
	return rules, clusterBindings
}

// secretReaderPlans are the plans whose trees the tests below read.
var secretReaderPlans = []string{"s", "m", "l", "xl", "flexi"}

// An Organization's tree gives the provisioning service one Secret by name, the
// Organization's own kubeconfig, by get, in the Organization's namespace and in
// flux-system. It gives the organization-controller three, each by name: the
// two copies it judges and the certificate of the Organization's console. No
// other subject gets a Secret. The provisioning service's right in the
// Organization's namespace stands in the shared tree and in the baseline copy,
// of which each region applies one; the right in flux-system stands beside the
// Secret it names, in the boundary tree that every region applies.
func TestSecretReaders_AreTheProvisioningServiceByName(t *testing.T) {
	t.Parallel()
	for _, plan := range secretReaderPlans {
		for _, slug := range []string{"acme", "bob"} {
			tree, err := Render(Inputs{Slug: slug, PlanSlug: plan, OpenBaoListenerStage: "tls",
				ConsoleCertificate: "certificate-of-" + slug, ConsoleCertificateNamespace: "kube-system"})
			if err != nil {
				t.Fatal(err)
			}
			got, cluster := secretRules(t, tree)
			name, who := "tenant-"+slug+"-kubeconfig", "ServiceAccount org-services/provisioning"
			file, controller := "vcluster/"+controllerSecretsRBACDoc, "ServiceAccount catalyst-system/catalyst-organization-controller"
			want := []secretRule{
				{file, controller, "flux-system", name, "get"},
				{file, controller, "kube-system", "certificate-of-" + slug, "get"},
				{file, controller, slug, "ghcr-pull", "get"},
				{SharedHostAppsDir + "/" + provisioningRBACDoc, who, slug, name, "get"},
				{"vcluster/" + kubeconfigMirrorDoc, who, "flux-system", name, "get"},
				{RegionBaselineHostAppsDir + "/" + provisioningRBACDoc, who, slug, name, "get"},
			}
			byPlace := func(a, b secretRule) int {
				return strings.Compare(a.file+" "+a.namespace, b.file+" "+b.namespace)
			}
			slices.SortFunc(got, byPlace)
			slices.SortFunc(want, byPlace)
			if len(got) != len(want) {
				t.Fatalf("plan %s, Organization %s: the tree gives %d rights to Secrets, want %d:\n%+v", plan, slug, len(got), len(want), got)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("plan %s, Organization %s: right %d is\n%+v, want\n%+v", plan, slug, i, got[i], want[i])
				}
			}
			// A right through a ClusterRole is judged by the guard kit-policies,
			// which renders the ClusterRoles. The service gets none here.
			for _, b := range cluster {
				if strings.Contains(b, "org-services/provisioning") {
					t.Errorf("plan %s, Organization %s: %s", plan, slug, b)
				}
			}
		}
	}
}

// The right in flux-system comes and goes with the Organization: its file is in
// the index of the boundary tree, which Flux applies with prune, and none of
// its objects is kept from the prune. Each Organization's Role has its own name,
// so the removal of one takes no other's.
func TestSecretReaders_TheRightInFluxSystemIsPrunedWithTheOrganization(t *testing.T) {
	t.Parallel()
	seen := map[string]string{}
	for _, slug := range []string{"acme", "bob"} {
		tree := esoRender(t, slug, "m")
		if _, ok := parseKustomizationResources(string(tree["vcluster/kustomization.yaml"]))[kubeconfigMirrorDoc]; !ok {
			t.Fatalf("Organization %s: vcluster/kustomization.yaml does not list %s", slug, kubeconfigMirrorDoc)
		}
		found := 0
		for _, doc := range kcDocSep.Split(string(tree["vcluster/"+kubeconfigMirrorDoc]), -1) {
			var d rbacDoc
			if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
				t.Fatal(err)
			}
			if d.Kind != "Role" && d.Kind != "RoleBinding" {
				continue
			}
			found++
			if d.Metadata.Annotations[PruneAnnotation] == PruneDisabled {
				t.Errorf("Organization %s: %s %s stays when the Organization goes", slug, d.Kind, d.Metadata.Name)
			}
			key := d.Kind + " " + d.Metadata.Namespace + "/" + d.Metadata.Name
			if other := seen[key]; other != "" {
				t.Errorf("Organizations %s and %s write the same %s", other, slug, key)
			}
			seen[key] = slug
		}
		if found != 2 {
			t.Errorf("Organization %s: %d objects of the right in flux-system, want a Role and a RoleBinding", slug, found)
		}
	}
}
