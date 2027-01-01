package suite

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CLD-G06, Crossplane upgrade leaves Workspaces and packages intact. It
// asserts what one run can see.
//
// The read-only adoption is gone (SOV-450): no CloudAdoption claim, no
// cluster-scoped Workspace and no ProviderConfig default exist any more. Every
// Workspace is of the namespaced kind (workspaces.opentofu.m.upbound.io) and
// keeps its state through the one ClusterProviderConfig cloud
// (clusters/_template/infrastructure/base/provider-config-cloud.yaml; contract
// C6, docs/contracts/c6-crossplane-conventions.md). The permanent canary
// Workspace catalyst-infra/state-canary (state-canary.yaml beside it) exists on
// every Sovereign from the first boot, so the check always has a Workspace to
// measure. That layer, and provider-opentofu with it, is the primary region's
// alone: the root of a secondary region deletes the Flux Kustomization
// infrastructure-providers (clusters/_template/root/base-secondary and
// multi-region-secondary). So, in the primary region (the first of the run):
//   - ClusterProviderConfig cloud exists;
//   - the canary Workspace catalyst-infra/state-canary exists, names
//     ClusterProviderConfig cloud and is Synced=True and Ready=True;
//   - every Workspace names ClusterProviderConfig cloud (none names the deleted
//     ProviderConfig default). The other Workspaces (the base and the units)
//     are counted and named as evidence; their readiness is not judged here.
//
// In every other region: no Workspace exists (a region that does not serve the
// kind holds none). A Workspace there would act on the cloud a second time
// beside the primary's.
//
// In the primary region the OpenTofu CLI configuration of the provider pod
// (SOV-342: the key .tofurc of the ConfigMap crossplane-system/opentofu-cli-config,
// with which every tofu init of a Workspace installs its providers) is judged
// (SOV-343): it names at least one OCI mirror (repository_template) and no other
// installation method (direct, network_mirror, filesystem_mirror, dev_overrides);
// when the ConfigMap catalyst/self-sovereign-cutover-status says
// step.upstream-flip.result=success or cutoverComplete=true every mirror is the
// Sovereign's registry (registry. or harbor. before SOVEREIGN_FQDN of
// flux-system/sovereign-variables, then /openova-io/tofu-providers-2/), before
// that the origin (ghcr.io/openova-io/tofu-providers-2/). That step sets the
// registry the configuration is rendered with, so its recorded success asks for
// the own registry at once, not only when the whole chain is complete: a chain
// can stand in its pause before the parent's release for hours, and an origin
// that is still named then is a finding. A configuration that is absent is a
// finding: tofu init then takes the implied configuration, which installs from
// the public registry.
//
// The package reference (spec.package) of every Crossplane provider and
// function is recorded as evidence and not judged: the hand-over rewrites the
// package references, so one run cannot say which registry is right. The check
// only reads: it runs `kubectl get` and nothing else.
const crossplaneID = "CLD-G06"

// crossplaneFlipKey is the recorded result of the hand-over step that moves the
// Sovereign to its own registry.
const crossplaneFlipKey = "step.upstream-flip.result"

// The OpenTofu CLI configuration of the provider pod, and the mirror paths it
// may name.
const (
	crossplaneCLINamespace  = "crossplane-system"
	crossplaneCLIConfigMap  = "opentofu-cli-config"
	crossplaneCLIKey        = ".tofurc"
	crossplaneTofuOrigin    = "ghcr.io/openova-io/tofu-providers-2/"
	crossplaneTofuLocalPath = "/openova-io/tofu-providers-2/"
)

// crossplaneCLIMethods are the installation methods of an OpenTofu CLI
// configuration other than oci_mirror: each can fetch a provider from a source
// the Sovereign does not hold.
var crossplaneCLIMethods = []string{"direct", "network_mirror", "filesystem_mirror", "dev_overrides"}

// The kinds the check reads, by their full resource names.
const (
	crossplaneWorkspaceResource = "workspaces.opentofu.m.upbound.io"
	crossplaneConfigResource    = "clusterproviderconfigs.opentofu.m.upbound.io"
	crossplaneProviderResource  = "providers.pkg.crossplane.io"
	crossplaneFunctionResource  = "functions.pkg.crossplane.io"
)

// The one ClusterProviderConfig of every Workspace, and the canary Workspace
// that names it on every Sovereign.
const (
	crossplaneConfigKind = "ClusterProviderConfig"
	crossplaneConfigName = "cloud"
	crossplaneCanaryNS   = "catalyst-infra"
	crossplaneCanaryName = "state-canary"
)

type crossplaneCheck struct{}

func init() { RegisterCheck(crossplaneCheck{}) }

func (crossplaneCheck) ID() string { return crossplaneID }

func (crossplaneCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	for i, region := range cc.Regions {
		id := crossplaneID + "." + strconv.Itoa(i+1)
		if i > 0 {
			rec.Step(id, "follower region "+region.ID+" holds no Workspace: the Workspaces are the primary region's", func(ev Evidence) error {
				crossplanePackages(ctx, region, ev)
				workspaces, err := region.GetList(ctx, crossplaneWorkspaceResource, "")
				if err != nil && strings.Contains(err.Error(), notServed) {
					ev["workspaces"], ev["workspaces_served"] = 0, false
					return nil
				}
				if err != nil {
					return err
				}
				names := crossplaneNames(workspaces)
				ev["workspaces"], ev["workspace_names"] = len(workspaces), names
				if len(workspaces) > 0 {
					return fmt.Errorf("follower region %s holds %d Workspaces (%s): the Workspaces are the primary region's alone",
						region.ID, len(workspaces), strings.Join(names, ", "))
				}
				return nil
			})
			continue
		}
		rec.Step(id, "ClusterProviderConfig "+crossplaneConfigName+" exists, every Workspace names it, and the canary Workspace "+
			crossplaneCanaryNS+"/"+crossplaneCanaryName+" is Synced and Ready in the primary region "+region.ID, func(ev Evidence) error {
			crossplanePackages(ctx, region, ev)
			configs, err := region.GetList(ctx, crossplaneConfigResource, "")
			if err != nil {
				return err
			}
			workspaces, err := region.GetList(ctx, crossplaneWorkspaceResource, "")
			if err != nil {
				return err
			}
			var bad []string
			found := false
			for _, c := range configs {
				found = found || c.Name() == crossplaneConfigName
			}
			if !found {
				bad = append(bad, crossplaneConfigKind+" "+crossplaneConfigName+" does not exist: no Workspace has its state back end")
			}
			want := crossplaneConfigKind + "/" + crossplaneConfigName
			var canary kube.Object
			for _, w := range workspaces {
				name := w.Namespace() + "/" + w.Name()
				if ref := w.Str("spec", "providerConfigRef", "kind") + "/" + w.Str("spec", "providerConfigRef", "name"); ref != want {
					bad = append(bad, "Workspace "+name+" names "+ref+", not "+want)
				}
				if w.Namespace() == crossplaneCanaryNS && w.Name() == crossplaneCanaryName {
					canary = w
				}
			}
			if canary == nil {
				bad = append(bad, "the canary Workspace "+crossplaneCanaryNS+"/"+crossplaneCanaryName+" does not exist: nothing was measured")
			} else if why := crossplaneSyncedReady(canary); why != "" {
				bad = append(bad, "the canary Workspace "+crossplaneCanaryNS+"/"+crossplaneCanaryName+" "+why)
			}
			bad = append(bad, crossplaneCLIConfig(ctx, region, ev)...)
			sort.Strings(bad)
			ev["provider_config"], ev["canary"] = found, canary != nil
			ev["workspaces"], ev["workspace_names"], ev["problems"] = len(workspaces), crossplaneNames(workspaces), bad
			if len(bad) > 0 {
				return fmt.Errorf("%d problems with the %d Workspaces: %s", len(bad), len(workspaces), strings.Join(bad, "; "))
			}
			return nil
		})
	}
	return nil
}

// crossplaneNames returns namespace/name of every object, sorted.
func crossplaneNames(list []kube.Object) []string {
	names := make([]string, 0, len(list))
	for _, o := range list {
		names = append(names, o.Namespace()+"/"+o.Name())
	}
	sort.Strings(names)
	return names
}

// crossplaneSyncedReady returns "" when the object is Synced=True and
// Ready=True, and else what is wrong with it.
func crossplaneSyncedReady(o kube.Object) string {
	why := []string{}
	for _, t := range []string{"Synced", "Ready"} {
		status, reason, _, found := o.Condition(t)
		switch {
		case !found:
			why = append(why, "has no "+t+" condition")
		case status != "True":
			why = append(why, "is "+t+"="+status+" ("+reason+")")
		}
	}
	return strings.Join(why, " and ")
}

// crossplaneCLIConfig judges the OpenTofu CLI configuration of the region: one
// line per problem. It records the cutover state, the mirrors and the other
// installation methods it read as evidence.
func crossplaneCLIConfig(ctx context.Context, region kube.Region, ev Evidence) []string {
	const where = "the OpenTofu CLI configuration " + crossplaneCLINamespace + "/" + crossplaneCLIConfigMap
	status, _, err := getNamed(ctx, region, "configmaps", "catalyst", "self-sovereign-cutover-status")
	if err != nil {
		return []string{"the cutover state cannot be read, so " + where + " cannot be judged: " + err.Error()}
	}
	data := stringValues(status.Get("data"))
	complete, flipped := data["cutoverComplete"] == "true", data[crossplaneFlipKey] == "success"
	cut, state := complete || flipped, fmt.Sprintf("cutoverComplete=%t", complete)
	if flipped && !complete {
		state = crossplaneFlipKey + "=success"
	}
	ev["cutover_complete"], ev["upstream_flipped"] = complete, flipped
	want := []string{crossplaneTofuOrigin}
	if cut {
		vars, _, err := sovereignVariables(ctx, region)
		if err != nil {
			return []string{"the Sovereign's registry cannot be named, so " + where + " cannot be judged: " + err.Error()}
		}
		fqdn := vars["SOVEREIGN_FQDN"]
		if fqdn == "" {
			return []string{"SOVEREIGN_FQDN is empty: the Sovereign's registry cannot be named, so " + where + " cannot be judged"}
		}
		want = []string{"registry." + fqdn + crossplaneTofuLocalPath, "harbor." + fqdn + crossplaneTofuLocalPath}
	}
	cm, found, err := getNamed(ctx, region, "configmaps", crossplaneCLINamespace, crossplaneCLIConfigMap)
	if err != nil {
		return []string{where + " cannot be read: " + err.Error()}
	}
	text := stringValues(cm.Get("data"))[crossplaneCLIKey]
	if !found || strings.TrimSpace(text) == "" {
		return []string{where + " (key " + crossplaneCLIKey + ") is absent: tofu init takes the implied configuration, which installs from registry.opentofu.org"}
	}
	mirrors, methods := crossplaneCLIParse(text)
	ev["tofu_mirrors"], ev["tofu_methods"] = mirrors, methods
	var bad []string
	for _, m := range methods {
		bad = append(bad, where+" names the installation method "+m+": a provider can come from outside the Sovereign's registry")
	}
	if len(mirrors) == 0 {
		bad = append(bad, where+" names no OCI mirror (repository_template)")
	}
	for _, m := range mirrors {
		ok := false
		for _, w := range want {
			ok = ok || strings.HasPrefix(m, w)
		}
		if !ok {
			bad = append(bad, fmt.Sprintf("%s names the mirror %s; with %s it may name only %s", where, m, state, strings.Join(want, " or ")))
		}
	}
	return bad
}

// crossplaneCLIParse returns the repository_template values of an OpenTofu CLI
// configuration and the other installation methods it opens, in their order.
// Comment lines (# or //) are not read.
func crossplaneCLIParse(text string) (mirrors, methods []string) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "repository_template"); ok {
			if v, ok := strings.CutPrefix(strings.TrimSpace(rest), "="); ok {
				mirrors = append(mirrors, strings.Trim(strings.TrimSpace(v), `"`))
			}
			continue
		}
		word := strings.TrimSpace(strings.SplitN(line, "{", 2)[0])
		for _, m := range crossplaneCLIMethods {
			if word == m {
				methods = append(methods, m)
			}
		}
	}
	return mirrors, methods
}

// crossplanePackages records the package reference of every Crossplane
// provider and function of the region as evidence. Nothing here is judged:
// a list that cannot be read is recorded with its error.
func crossplanePackages(ctx context.Context, region kube.Region, ev Evidence) {
	packages, unread := map[string]string{}, []string{}
	for _, kind := range []struct{ prefix, resource string }{
		{"provider/", crossplaneProviderResource},
		{"function/", crossplaneFunctionResource},
	} {
		list, err := region.GetList(ctx, kind.resource, "")
		if err != nil {
			unread = append(unread, err.Error())
			continue
		}
		for _, p := range list {
			packages[kind.prefix+p.Name()] = p.Str("spec", "package")
		}
	}
	ev["packages"] = packages
	if len(unread) > 0 {
		ev["packages_unread"] = unread
	}
}
