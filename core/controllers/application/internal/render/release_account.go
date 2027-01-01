package render

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// ReleaseAccountName is the service account every release of an Organization's
// namespace runs as (spec.serviceAccountName of its HelmRelease). One account
// serves all Applications of the namespace: they share the namespace's
// boundary, and the account outlives each of them, so an uninstall always
// finds it.
const ReleaseAccountName = "catalyst-release"

// releaseRule lists resources of one API group a release may write.
type releaseRule struct {
	group     string
	resources []string
}

// releaseRules are the kinds a chart may bring into the Organization's
// namespace. Every kind is namespaced, and the account is bound by a
// RoleBinding, so a cluster-scoped object and another namespace are refused by
// the API server, not by a check of ours.
//
// What is left out on purpose: the platform's own objects (Applications,
// Environments, HelmReleases, Kustomizations and their sources, the access and
// continuity kinds) and the namespace's quota and limits. A release that could
// write one of them would hand itself another account or another namespace.
//
// TestReleaseAccountCoversTheCatalog reads the charts an Application may
// install and fails when one brings a kind that is missing here.
var releaseRules = []releaseRule{
	{"", []string{"configmaps", "secrets", "services", "endpoints", "events", "serviceaccounts", "persistentvolumeclaims", "pods", "pods/exec", "pods/log"}},
	{"apps", []string{"deployments", "statefulsets", "daemonsets", "replicasets"}},
	{"autoscaling", []string{"horizontalpodautoscalers"}},
	{"batch", []string{"jobs", "cronjobs"}},
	{"cert-manager.io", []string{"certificates", "issuers"}},
	{"cilium.io", []string{"ciliumnetworkpolicies"}},
	{"compose.openova.io", []string{"objectbuckets", "postgresinstances", "virtualmachines"}},
	{"external-secrets.io", []string{"externalsecrets", "pushsecrets", "secretstores"}},
	{"gateway.networking.k8s.io", []string{"grpcroutes", "httproutes", "tcproutes", "tlsroutes", "udproutes"}},
	{"generators.external-secrets.io", []string{"fakes", "passwords", "vaultdynamicsecrets"}},
	{"monitoring.coreos.com", []string{"podmonitors", "prometheusrules", "servicemonitors"}},
	{"networking.k8s.io", []string{"ingresses", "networkpolicies"}},
	{"orgs.openova.io", []string{"partnerclients"}},
	{"policy", []string{"poddisruptionbudgets"}},
	{"postgresql.cnpg.io", []string{"backups", "clusters", "databases", "poolers", "scheduledbackups"}},
	{"rbac.authorization.k8s.io", []string{"rolebindings", "roles"}},
	{"secrets-store.csi.x-k8s.io", []string{"secretproviderclasses"}},
}

// releaseVerbs are named one by one: `*` would include `escalate`, `bind` and
// `impersonate`, with which the account could give itself any right.
var releaseVerbs = []string{"create", "delete", "deletecollection", "get", "list", "patch", "update", "watch"}

// ReleaseAccountPath is the file that carries the account of one namespace in
// one region's folder of the Organization's repository. No Application can
// have this file name: an object name never begins with an underscore.
func ReleaseAccountPath(region, namespace string) string {
	return regionfile.AppsDir(region) + "/_release-account-" + namespace + ".yaml"
}

// ReleaseAccountFile renders the account of an Organization's namespace: the
// ServiceAccount, the Role over the kinds above, its RoleBinding, and the one
// thing a chart reads outside its namespace while it renders: the nodes (a
// chart looks up the regions they carry) and the Organization's own object.
func ReleaseAccountFile(namespace string) ([]byte, error) {
	if namespace == "" {
		return nil, fmt.Errorf("render: the release account needs a namespace")
	}
	const rbac = "rbac.authorization.k8s.io/v1"
	object := func(apiVersion, kind, name string, namespaced bool, fields map[string]interface{}) *unstructured.Unstructured {
		meta := map[string]interface{}{
			"name": name,
			"labels": map[string]interface{}{
				"app.kubernetes.io/managed-by": "application-controller",
				"app.kubernetes.io/component":  "release-account",
			},
			// The account must be there as long as a release is: helm-controller
			// uninstalls with it. It goes with the namespace.
			"annotations": map[string]interface{}{"kustomize.toolkit.fluxcd.io/prune": "disabled"},
		}
		if namespaced {
			meta["namespace"] = namespace
		}
		o := map[string]interface{}{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
		for k, v := range fields {
			o[k] = v
		}
		return &unstructured.Unstructured{Object: o}
	}
	list := func(s ...string) []interface{} {
		out := make([]interface{}, len(s))
		for i := range s {
			out[i] = s[i]
		}
		return out
	}
	subject := []interface{}{map[string]interface{}{"kind": "ServiceAccount", "name": ReleaseAccountName, "namespace": namespace}}
	ref := func(kind, name string) map[string]interface{} {
		return map[string]interface{}{"apiGroup": "rbac.authorization.k8s.io", "kind": kind, "name": name}
	}

	rules := make([]interface{}, 0, len(releaseRules))
	for _, r := range releaseRules {
		rules = append(rules, map[string]interface{}{
			"apiGroups": list(r.group), "resources": list(r.resources...), "verbs": list(releaseVerbs...),
		})
	}
	// Two namespaces never share a cluster-scoped name.
	reader := ReleaseAccountName + "-reader-" + namespace
	return regionfile.Marshal([]*unstructured.Unstructured{
		// Pods never use this account, so it mounts no token into one.
		object("v1", "ServiceAccount", ReleaseAccountName, true, map[string]interface{}{"automountServiceAccountToken": false}),
		object(rbac, "Role", ReleaseAccountName, true, map[string]interface{}{"rules": rules}),
		object(rbac, "RoleBinding", ReleaseAccountName, true, map[string]interface{}{"roleRef": ref("Role", ReleaseAccountName), "subjects": subject}),
		object(rbac, "ClusterRole", reader, false, map[string]interface{}{"rules": []interface{}{
			map[string]interface{}{"apiGroups": list(""), "resources": list("nodes"), "verbs": list("get", "list")},
			map[string]interface{}{"apiGroups": list("orgs.openova.io"), "resources": list("organizations"), "resourceNames": list(namespace), "verbs": list("get")},
		}}),
		object(rbac, "ClusterRoleBinding", reader, false, map[string]interface{}{"roleRef": ref("ClusterRole", reader), "subjects": subject}),
	})
}

// SetReleaseAccount makes every HelmRelease run as the account of namespace.
//
// A HelmRelease in another namespace, or one that installs into another, is an
// error: the account does not exist there, and nothing may be committed that
// would run without it.
func SetReleaseAccount(objs []*unstructured.Unstructured, namespace string) error {
	for _, o := range objs {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		spec, _ := o.Object["spec"].(map[string]interface{})
		if spec == nil {
			return fmt.Errorf("render: HelmRelease %s/%s has no spec", o.GetNamespace(), o.GetName())
		}
		for _, ns := range []interface{}{o.GetNamespace(), spec["targetNamespace"], spec["storageNamespace"]} {
			if s, _ := ns.(string); s != "" && s != namespace {
				return fmt.Errorf("render: the release %s would write into the namespace %q; an Application's release writes into its own namespace %q only", o.GetName(), s, namespace)
			}
		}
		spec["serviceAccountName"] = ReleaseAccountName
	}
	return nil
}
