package intent

// Batch B3 (CTL-182, ADR-0039): Environment objects have one writer. Flux
// applies them from clusters/<fqdn>/intent/environments/<name>.yaml of the
// fleet repository OfferRepo (contract C4, 2.1) through the Kustomization
// sovereign-intent, and only this package writes those files, with the scope
// fleet-intent:
//
//   - the Environment of an Organization once its vCluster is ready
//     (CommitOrganizationEnvironment), only when neither its file nor the
//     object exists, and never again after that;
//   - the Sovereign's own control-plane Organization and Environment at
//     start-up (CommitControlPlane), each only when its file is absent;
//   - a file for every live Environment that has none (AdoptEnvironments);
//   - the deletion of the files of an Organization's Environments, in the
//     commit that deletes the file of the Organization (DeleteOrganization).
//
// No file carries an owner reference: an Environment lives as long as its
// file. An Environment adopted from the cluster keeps the owner reference it
// has there, which the file does not hold.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// EnvironmentAPIVersion is the group and version of the kind Environment.
const EnvironmentAPIVersion = "catalyst.openova.io/v1"

// readyProvisioningIncomplete is the reason of the condition Ready, False,
// of an Organization whose vCluster is ready while another of its parts is
// still missing (the organization-controller's provisioning postconditions).
const readyProvisioningIncomplete = "ProvisioningIncomplete"

// The Environment of an Organization carries one region whose values the
// Environment CRD accepts: provider and region match these patterns, and the
// region of a host cluster named {provider}-{region}-{bb}-{envType} is taken
// from its name.
var (
	envRegionCodePattern  = regexp.MustCompile(`^[a-z]{3}[a-z0-9]?$`)
	envProviderPattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	envHostClusterPattern = regexp.MustCompile(`^([a-z][a-z0-9]*)-([a-z]{3}[a-z0-9]?)-([a-z]{3})-([a-z]{2,5})$`)
	envTypes              = map[string]bool{"prod": true, "stg": true, "uat": true, "dev": true, "poc": true}
)

// defaultEnvRegionCode is the region of an Environment whose host cluster
// names none: the CRD needs one, and none is chosen anywhere else.
const defaultEnvRegionCode = "mee"

// EnvironmentsDir is the folder of the Environment files of Sovereign fqdn.
func EnvironmentsDir(fqdn string) string {
	return "clusters/" + fqdn + "/intent/environments"
}

// EnvironmentPath is the file of Environment name of Sovereign fqdn.
func EnvironmentPath(fqdn, name string) string {
	return EnvironmentsDir(fqdn) + "/" + name + ".yaml"
}

// VClusterReady reports whether the vCluster of Organization org is ready as
// the organization-controller reports it: the condition Ready is True, or
// False with the reason ProvisioningIncomplete.
func VClusterReady(org *unstructured.Unstructured) bool {
	if org == nil {
		return false
	}
	conds, _, _ := unstructured.NestedSlice(org.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m["type"] != "Ready" {
			continue
		}
		return m["status"] == "True" || (m["status"] == "False" && m["reason"] == readyProvisioningIncomplete)
	}
	return false
}

// OrganizationEnvironment is the Environment of Organization org: named
// <slug>-<envType>, where envType is spec.defaultEnvironmentType when the CRD
// admits it and prod otherwise, for the Organization spec.slug, single-region,
// with one region. Its host cluster is status.vcluster.hostCluster, the host
// cluster the organization-controller runs the vCluster on; the region is
// read from that name when it is {provider}-{region}-{bb}-{envType}, and is
// defaultEnvRegionCode otherwise. The provider is the region's provider of
// that name, or provider, the provider pack of the Sovereign (CLOUD_PROVIDER);
// one the CRD refuses, or none, is left out and the schema refuses the object
// rather than record a provider nobody chose. No building block is written.
// The labels are those the organization-controller set on the Environments it
// created, so that an Environment committed here and one adopted from the
// cluster carry the same labels. It is nil when org has no slug.
func OrganizationEnvironment(org *unstructured.Unstructured, provider string) *unstructured.Unstructured {
	if org == nil {
		return nil
	}
	slug, _, _ := unstructured.NestedString(org.Object, "spec", "slug")
	if slug == "" {
		return nil
	}
	envType, _, _ := unstructured.NestedString(org.Object, "spec", "defaultEnvironmentType")
	envType = strings.ToLower(strings.TrimSpace(envType))
	if !envTypes[envType] {
		envType = "prod"
	}
	sovereign, _, _ := unstructured.NestedString(org.Object, "spec", "sovereignRef")
	hostCluster, _, _ := unstructured.NestedString(org.Object, "status", "vcluster", "hostCluster")
	hostCluster = strings.TrimSpace(hostCluster)

	provider = strings.ToLower(strings.TrimSpace(provider))
	region := defaultEnvRegionCode
	if m := envHostClusterPattern.FindStringSubmatch(hostCluster); m != nil && envProviderPattern.MatchString(m[1]) && envRegionCodePattern.MatchString(m[2]) {
		provider, region = m[1], m[2]
	}
	r := map[string]interface{}{"region": region}
	if envProviderPattern.MatchString(provider) {
		r["provider"] = provider
	}
	if hostCluster != "" {
		r["hostCluster"] = hostCluster
	}

	env := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": EnvironmentAPIVersion,
		"kind":       "Environment",
		"spec": map[string]interface{}{
			"organizationRef": slug,
			"envType":         envType,
			"placement":       "single-region",
			"regions":         []interface{}{r},
		},
	}}
	env.SetName(slug + "-" + envType)
	env.SetLabels(map[string]string{
		"openova.io/organization": slug,
		"openova.io/sovereign":    sovereign,
		"openova.io/managed-by":   "organization-controller",
	})
	return env
}

// environmentDeps refuses Deps that cannot write an Environment: those that
// cannot write an Organization.
func environmentDeps(d Deps) error {
	return organizationDeps(d)
}

// CommitOrganizationEnvironment commits the Environment of Organization org
// (OrganizationEnvironment) when the vCluster of org is ready, org is not
// marked for deletion, and neither the object nor its file exists; it never
// rewrites a file. The commit is by the controller, with IfMatch
// gitwrite.AbsentSHA, and it does not wait for Flux. It returns the name it
// committed, and "" when it committed nothing. An Environment the schema
// refuses is a *SchemaError and commits nothing.
func CommitOrganizationEnvironment(ctx context.Context, d Deps, org *unstructured.Unstructured, provider string) (string, error) {
	if err := environmentDeps(d); err != nil {
		return "", err
	}
	if org == nil || org.GetKind() != "Organization" || org.GetDeletionTimestamp() != nil || !VClusterReady(org) {
		return "", nil
	}
	env := OrganizationEnvironment(org, provider)
	if env == nil || d.Cache.Get(d.ClusterID, "environment", "", env.GetName()) != nil {
		return "", nil
	}
	names, err := commitAbsent(ctx, d, []*unstructured.Unstructured{env}, "Create Environment "+env.GetName())
	if err != nil || len(names) == 0 {
		return "", err
	}
	return names[0], nil
}

// CommitControlPlane commits the Sovereign's own control-plane Organization
// org and Environment env, each only when its file is absent, in one commit
// by the controller with the summary "Commit the control-plane Organization
// and Environment". A file that exists is left as it is. It does not wait for
// Flux. It returns the names it committed. Either object may be nil.
func CommitControlPlane(ctx context.Context, d Deps, org, env *unstructured.Unstructured) ([]string, error) {
	if err := environmentDeps(d); err != nil {
		return nil, err
	}
	var objs []*unstructured.Unstructured
	for _, o := range []*unstructured.Unstructured{org, env} {
		if o == nil {
			continue
		}
		if k := o.GetKind(); (k != "Organization" && k != "Environment") || o.GetName() == "" || len(o.GetOwnerReferences()) > 0 {
			return nil, fmt.Errorf("%w: CommitControlPlane takes an Organization and an Environment with a name and no owner reference", ErrInvalid)
		}
		objs = append(objs, o)
	}
	if len(objs) == 0 {
		return nil, nil
	}
	return commitAbsent(ctx, d, objs, "Commit the control-plane Organization and Environment")
}

// pathOfIntent is the file of an Organization, an Environment or a platform
// Application of Sovereign fqdn.
func pathOfIntent(fqdn string, obj *unstructured.Unstructured) string {
	switch obj.GetKind() {
	case "Organization":
		return OrganizationPath(fqdn, obj.GetName())
	case "Application":
		return PlatformApplicationPath(fqdn, obj.GetName())
	}
	return EnvironmentPath(fqdn, obj.GetName())
}

// commitAbsent is writeAbsent of objs that are checked against their schemas
// first: a refusal is a *SchemaError and commits nothing. It returns the names
// it committed.
func commitAbsent(ctx context.Context, d Deps, objs []*unstructured.Unstructured, summary string) ([]string, error) {
	for _, in := range objs {
		if errs := Validate(in); len(errs) > 0 {
			return nil, &SchemaError{Kind: in.GetKind(), Name: in.GetName(), Errors: errs}
		}
	}
	names, _, err := writeAbsent(ctx, d, objs, summary)
	return names, err
}

// writeAbsent commits, in one commit by the controller with summary, the
// file of each object of objs whose file is absent, with IfMatch
// gitwrite.AbsentSHA: a file that exists is left as it is, and one that
// appears before the commit makes it a conflict, which commits nothing and is
// not an error. It judges no object. It returns the names it committed and the
// names whose file it found.
func writeAbsent(ctx context.Context, d Deps, objs []*unstructured.Unstructured, summary string) (committed, found []string, err error) {
	scope := gitwrite.FleetIntent(d.FQDN)
	changeID := gitwrite.NewChangeID()
	change := gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: summary, ChangeID: changeID, Via: gitwrite.ViaController}
	for _, in := range objs {
		path := pathOfIntent(d.FQDN, in)
		_, _, err := d.Git.Read(ctx, scope, OfferRepo, path)
		if err == nil {
			found = append(found, in.GetName())
			continue
		}
		if !errors.Is(err, gitwrite.ErrNotFound) {
			return nil, nil, err
		}
		b, err := intentFile(in, changeID)
		if err != nil {
			return nil, nil, err
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA})
		committed = append(committed, in.GetName())
	}
	if len(committed) == 0 {
		return nil, found, nil
	}
	if _, err := d.Git.Commit(ctx, change); err != nil {
		if gitwrite.IsConflict(err) {
			return nil, found, nil
		}
		return nil, nil, err
	}
	return committed, found, nil
}

// intentFile is the file of obj as a commit by the controller with change
// identifier changeID writes it: apiVersion, kind, name, namespace, labels,
// annotations and spec, with the label of Flux and the change-id annotation,
// and without kubectl.kubernetes.io/last-applied-configuration; never
// status, owner references, finalizers or deletionTimestamp.
func intentFile(obj *unstructured.Unstructured, changeID string) ([]byte, error) {
	f := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": obj.GetAPIVersion(), "kind": obj.GetKind()}}
	if spec, ok := obj.Object["spec"]; ok {
		f.Object["spec"] = spec
	}
	f.SetName(obj.GetName())
	f.SetNamespace(obj.GetNamespace())
	labels, ann := obj.GetLabels(), obj.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	if ann == nil {
		ann = map[string]string{}
	}
	delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
	labels[ManagedByLabel], ann[ChangeIDAnnotation] = ManagedByValue, changeID
	f.SetLabels(labels)
	f.SetAnnotations(ann)
	return Serialize(f)
}

// AdoptEnvironments records what is live: it writes the file of every live
// Environment that has none and is not marked for deletion, in one commit
// with the summary "Adopt existing Environments", by the controller, with
// IfMatch gitwrite.AbsentSHA. It judges nothing: an Environment whose spec
// fails its schema is adopted as it runs. A file holds apiVersion, kind,
// name, labels, annotations and spec (intentFile), so Flux applies the spec
// the object has and its generation stays. It does not wait for Flux.
// Nothing to adopt commits nothing. It returns the names it adopted.
func AdoptEnvironments(ctx context.Context, d Deps, live []*unstructured.Unstructured) ([]string, error) {
	if err := environmentDeps(d); err != nil {
		return nil, err
	}
	scope := gitwrite.FleetIntent(d.FQDN)
	entries, err := d.Git.List(ctx, scope, OfferRepo, EnvironmentsDir(d.FQDN))
	if err != nil {
		return nil, err
	}
	have := map[string]bool{} // by repository path
	for _, e := range entries {
		have[e.Path] = true
	}
	changeID := gitwrite.NewChangeID()
	change := gitwrite.Change{Scope: scope, Repo: OfferRepo, Summary: "Adopt existing Environments", ChangeID: changeID, Via: gitwrite.ViaController}
	var adopted []string
	for _, o := range live {
		if o == nil || o.GetKind() != "Environment" || o.GetName() == "" || o.GetDeletionTimestamp() != nil || have[EnvironmentPath(d.FQDN, o.GetName())] {
			continue
		}
		b, err := intentFile(o, changeID)
		if err != nil {
			return nil, err
		}
		change.Files = append(change.Files, gitwrite.FileChange{Path: EnvironmentPath(d.FQDN, o.GetName()), Op: gitwrite.OpUpsert, Content: b, IfMatch: gitwrite.AbsentSHA})
		adopted = append(adopted, o.GetName())
	}
	if len(adopted) == 0 {
		return nil, nil
	}
	if _, err := d.Git.Commit(ctx, change); err != nil {
		return nil, err
	}
	return adopted, nil
}

// organizationEnvironmentTargets are the delete targets of the files of the
// Environments of Organization slug: each file of EnvironmentsDir whose name
// begins with "<slug>-" (the API names every Environment of an Organization
// so) and whose spec.organizationRef is slug.
func organizationEnvironmentTargets(ctx context.Context, d Deps, slug string) ([]Target, error) {
	scope := gitwrite.FleetIntent(d.FQDN)
	entries, err := d.Git.List(ctx, scope, OfferRepo, EnvironmentsDir(d.FQDN))
	if err != nil {
		return nil, err
	}
	var out []Target
	for _, e := range entries {
		file := e.Path[strings.LastIndex(e.Path, "/")+1:]
		if e.IsDir || !strings.HasPrefix(file, slug+"-") || !strings.HasSuffix(file, ".yaml") {
			continue
		}
		content, _, err := d.Git.Read(ctx, scope, OfferRepo, e.Path)
		if err != nil {
			return nil, err
		}
		obj, ok := parseFile(content)
		if !ok {
			continue
		}
		if ref, _, _ := unstructured.NestedString(obj.Object, "spec", "organizationRef"); ref == slug {
			out = append(out, Target{APIVersion: EnvironmentAPIVersion, Kind: "Environment", Name: obj.GetName(), Path: e.Path})
		}
	}
	return out, nil
}

// EnvironmentProvider is the provider of a region of an Environment: own, the
// one the region's record names, else sovereign, the provider pack of the
// Sovereign (CLOUD_PROVIDER), lower-cased and trimmed. It is an error when
// both are empty or the one taken is not a name the CRD accepts: no provider
// is chosen in their place.
func EnvironmentProvider(own, sovereign string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(own))
	if p == "" {
		p = strings.ToLower(strings.TrimSpace(sovereign))
	}
	switch {
	case p == "":
		return "", errors.New("no provider: the region's record names none and CLOUD_PROVIDER is empty")
	case !envProviderPattern.MatchString(p):
		return "", fmt.Errorf("provider %q is not a provider pack name the Environment CRD accepts (%s)", p, envProviderPattern)
	}
	return p, nil
}
