package agentproject

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// InstallableField is the field of a Blueprint's spec that opens it to a
// limited agent: `agentInstallable: true`. Without it the agent installs no
// Application of the Blueprint. It belongs on a Blueprint only when its chart
// renders nothing but objects of the release's own namespace that are called
// after the Application, which scripts/check-agent-installable.sh proves in a
// test of the chart (docs/RUNBOOKS.md 3.4).
const InstallableField = "agentInstallable"

// markedInstallable reports whether bp says that an agent may install it, and
// so whether its chart calls every object after the Application.
func markedInstallable(bp *unstructured.Unstructured) bool {
	if bp == nil {
		return false
	}
	marked, _, err := unstructured.NestedBool(bp.Object, "spec", InstallableField)
	return marked && err == nil
}

// blueprintRefusal says why a limited agent may not install an Application of
// blueprint at version, and which Blueprints it may install; "" when it may. The
// rule of the platform (instances.ClassLifecycleRefusal) holds for an agent as
// for a person who is no sovereign-admin.
func blueprintRefusal(d intent.Deps, blueprint, version string) string {
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", blueprint)
	why := whyNotInstallable(blueprint, bp)
	if why == "" {
		why = versionRefusal(blueprint, bp, version)
	}
	if why == "" {
		return ""
	}
	var may []string
	if lister, ok := d.Cache.(Lister); ok {
		all, _ := lister.List(d.ClusterID, "blueprint", "") // without an answer the refusal names none
		for _, bp := range all {
			if whyNotInstallable(bp.GetName(), bp) == "" {
				may = append(may, bp.GetName()+" "+versionOf(bp))
			}
		}
	}
	if len(may) == 0 {
		return why + ". An agent of a project can install no Blueprint of this catalog; a person installs it."
	}
	slices.Sort(may)
	return why + ". An agent of a project installs only " + strings.Join(may, ", ") + "; a person installs any other."
}

// versionOf is the version of a Blueprint in the cluster.
func versionOf(bp *unstructured.Unstructured) string {
	version, _, _ := unstructured.NestedString(bp.Object, "spec", "version")
	return version
}

// versionRefusal says why a limited agent may not bring an Application of
// blueprint, whose object in the cluster is bp, to version; "" when it may. The
// catalog also serves older and other versions, each with a chart of its own.
// What the object says, the mark, the schema and the databases, it says of the
// one version it carries (spec.version), so an agent installs and moves to that
// one alone.
func versionRefusal(blueprint string, bp *unstructured.Unstructured, version string) string {
	if bp == nil {
		return fmt.Sprintf("Blueprint %q is not in the catalog of this cluster", blueprint)
	}
	if now := versionOf(bp); version == "" || version != now {
		return fmt.Sprintf("version %q of Blueprint %s is not the one the catalog of this cluster has, which is %q; an agent of a project uses that one alone", version, blueprint, now)
	}
	return ""
}

func whyNotInstallable(name string, bp *unstructured.Unstructured) string {
	if bp == nil {
		return fmt.Sprintf("Blueprint %q is not in the catalog of this cluster", name)
	}
	class, _, _ := unstructured.NestedString(bp.Object, "spec", "class")
	lifecycle, _, _ := unstructured.NestedString(bp.Object, "spec", "lifecycle")
	visibility, _, _ := unstructured.NestedString(bp.Object, "spec", "visibility")
	switch refusal := instances.ClassLifecycleRefusal(name, class, lifecycle, false); {
	case refusal != nil:
		return refusal.Message
	case visibility != "listed":
		return fmt.Sprintf("Blueprint %s is not listed in the catalog", name)
	case !markedInstallable(bp):
		return fmt.Sprintf("Blueprint %s does not say that an agent may install it (spec.%s)", name, InstallableField)
	}
	return ""
}
