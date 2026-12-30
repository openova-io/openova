// Package cutoverready proves, before the first step of the cutover runs, that
// every further region of the Sovereign is ready for it: it can be read, it
// runs the primary's release candidate at the primary's digest, and its
// platform is settled.
//
// A region pair flips in one Git commit, so a region that is behind, broken or
// not readable is found here, where nothing has changed yet. The primary's own
// health stays with the pre-flight of step harbor-prewarm
// (platform/self-sovereign-cutover/chart/templates/03-harbor-prewarm-job.yaml);
// the other regions are measured by the same conditions and exclusions, but any
// reason in the override annotation is accepted here, also on a healthy release.
package cutoverready

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/wayback"
)

// StepSecondRegion is the failedStep of a further region that is not ready;
// StepKubeconfigs the one of a region the cutover got no access to.
const (
	StepSecondRegion = "second-region"
	StepKubeconfigs  = "secondary-kubeconfigs"
)

// Chart is the name of the cutover's own chart; the handler reads its version
// from the helm.sh/chart label ("<name>-<version>").
const Chart = "bp-self-sovereign-cutover"

const (
	fluxNamespace    = "flux-system"
	catalogName      = "catalog"
	releaseName      = "sovereign-release"
	releaseKey       = "RELEASE_RUNNING_VERSION"
	overrideNote     = "catalyst.openova.io/cutover-settled-roll-override"
	organizationMark = "openova.io/organization"
	appNameLabel     = "app.kubernetes.io/name"
	named            = 5 // offenders a reason names; the rest is a count
)

var (
	ociRepositories = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
	helmReleases    = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
)

// Timeout bounds the wait for a region that is still rolling. InCluster gives
// the client of the primary's own API. Tests replace both.
var (
	Timeout   = 5 * time.Minute
	InCluster = func() (dynamic.Interface, error) {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, err
		}
		return dynamic.NewForConfig(cfg)
	}
)

type notReady struct{ err error }

func (e notReady) Error() string {
	return "a further region of this Sovereign is not ready for the cutover, nothing was changed: " + e.err.Error()
}
func (e notReady) Unwrap() error { return e.err }

// StepOf names the failedStep of an error that ended the run before step 1.
func StepOf(err error) string {
	if errors.As(err, new(notReady)) {
		return StepSecondRegion
	}
	return StepKubeconfigs
}

type (
	coreFactory = func(string) (kubernetes.Interface, error)
	dynFactory  = func(string) (dynamic.Interface, error)
)

// Run waits until every further region is ready, or answers why not. A run
// whose flip was started (its commit may be in Git) and a run that takes the cutover back are not
// held: the regions must then converge, not wait.
func Run(ctx context.Context, status map[string]string, regionsOf func(coreFactory) registrypivot.RegionsFunc, core coreFactory, dyn dynFactory) error {
	if wayback.FlipBegan(status) || wayback.Pending(status) {
		return nil
	}
	if core == nil {
		core = helmwatch.NewKubernetesClientFromKubeconfig
	}
	if dyn == nil {
		dyn = helmwatch.NewDynamicClientFromKubeconfig
	}
	clients := map[string]dynamic.Interface{}
	listed := regionsOf(func(kubeconfig string) (kubernetes.Interface, error) {
		d, err := dyn(kubeconfig)
		if err != nil {
			return nil, err
		}
		c, err := core(kubeconfig)
		if err != nil {
			return nil, err
		}
		return withDynamic{Interface: c, dyn: d}, nil
	})
	regions := func(ctx context.Context) ([]registrypivot.Region, []string) {
		rs, missing := listed(ctx)
		if len(rs) < 2 {
			return nil, missing // the primary alone: its own pre-flight judges it
		}
		if clients["primary"] == nil {
			d, err := InCluster()
			if err != nil {
				return nil, append(missing, fmt.Sprintf("region %s: no client for its own API: %v", rs[0].Name, err))
			}
			clients["primary"] = d
		}
		return rs[1:], missing
	}
	err := registrypivot.Await(ctx, Timeout, regions, func(ctx context.Context, r registrypivot.Region) (string, error) {
		c, ok := r.Client.(withDynamic)
		if !ok {
			return "no client for its API", nil
		}
		want, reason := releaseOf(ctx, clients["primary"])
		if reason != "" {
			return "the primary region: " + reason, nil
		}
		have, reason := releaseOf(ctx, c.dyn)
		if reason != "" {
			return reason, nil
		}
		if have != want {
			return fmt.Sprintf("runs %s, the primary region runs %s", have, want), nil
		}
		return unsettled(ctx, c), nil
	})
	if err != nil && ctx.Err() == nil {
		return notReady{err}
	}
	return err
}

// withDynamic carries a region's second client next to the one the region list
// holds, both built from the same kubeconfig.
type withDynamic struct {
	kubernetes.Interface
	dyn dynamic.Interface
}

// release is what a region runs: the version Git gave it, the candidate its
// catalog names and the digest its source engine pulled for it.
type release struct{ version, candidate, revision string }

func (r release) String() string {
	return fmt.Sprintf("release %s (candidate %s, pulled %s)", r.version, r.candidate, r.revision)
}

func releaseOf(ctx context.Context, d dynamic.Interface) (release, string) {
	cat, err := d.Resource(ociRepositories).Namespace(fluxNamespace).Get(ctx, catalogName, metav1.GetOptions{})
	if err != nil {
		return release{}, "its release catalog cannot be read: " + err.Error()
	}
	cm, err := d.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(fluxNamespace).Get(ctx, releaseName, metav1.GetOptions{})
	if err != nil {
		return release{}, "its release record cannot be read: " + err.Error()
	}
	var r release
	r.version, _, _ = unstructured.NestedString(cm.Object, "data", releaseKey)
	r.candidate, _, _ = unstructured.NestedString(cat.Object, "spec", "ref", "tag")
	r.revision, _, _ = unstructured.NestedString(cat.Object, "status", "artifact", "revision")
	if r.version == "" || r.candidate == "" || !strings.Contains(r.revision, "@sha256:") {
		return release{}, "it does not say what it runs yet: " + r.String()
	}
	return r, ""
}

// unsettled names what is still rolling or broken in a region, "" when nothing.
func unsettled(ctx context.Context, c withDynamic) string {
	spaces, err := c.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: organizationMark})
	if err != nil {
		return "its namespaces cannot be read: " + err.Error()
	}
	organization := map[string]bool{}
	for _, n := range spaces.Items {
		organization[n.Name] = true
	}
	releases, err := c.dyn.Resource(helmReleases).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "its Helm releases cannot be read: " + err.Error()
	}
	if len(releases.Items) == 0 {
		return "it has no Helm release at all"
	}
	deployments, err := c.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return "its Deployments cannot be read: " + err.Error()
	}
	sets, err := c.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return "its StatefulSets cannot be read: " + err.Error()
	}
	var found []string
	for i := range releases.Items {
		hr := &releases.Items[i]
		if why := unsettledRelease(hr); why != "" && !organization[hr.GetNamespace()] {
			found = append(found, "HelmRelease "+hr.GetNamespace()+"/"+hr.GetName()+" "+why)
		}
	}
	workload := func(kind string, m metav1.ObjectMeta, want *int32, observed int64, ready, updated int32) {
		n := int32(1)
		if want != nil {
			n = *want
		}
		if n == 0 || organization[m.Namespace] || m.Labels[appNameLabel] == Chart || (observed >= m.Generation && ready >= n && updated >= n) {
			return
		}
		found = append(found, fmt.Sprintf("%s %s/%s has %d of %d ready", kind, m.Namespace, m.Name, ready, n))
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		workload("Deployment", d.ObjectMeta, d.Spec.Replicas, d.Status.ObservedGeneration, d.Status.ReadyReplicas, d.Status.UpdatedReplicas)
	}
	for i := range sets.Items {
		s := &sets.Items[i]
		workload("StatefulSet", s.ObjectMeta, s.Spec.Replicas, s.Status.ObservedGeneration, s.Status.ReadyReplicas, s.Status.UpdatedReplicas)
	}
	if len(found) == 0 {
		return ""
	}
	more := ""
	if len(found) > named {
		more = fmt.Sprintf(" and %d more", len(found)-named)
		found = found[:named]
	}
	return "not settled: " + strings.Join(found, ", ") + more
}

func unsettledRelease(hr *unstructured.Unstructured) string {
	chart, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "chart")
	suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend")
	if suspended || chart == Chart || hr.GetName() == Chart || hr.GetAnnotations()[overrideNote] != "" {
		return ""
	}
	if seen, _, _ := unstructured.NestedInt64(hr.Object, "status", "observedGeneration"); seen < hr.GetGeneration() {
		return "is not reconciled at its present generation"
	}
	conditions, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
	for _, c := range conditions {
		m, _ := c.(map[string]any)
		if m["type"] != "Ready" {
			continue
		}
		if m["status"] == "True" {
			return ""
		}
		text, _ := m["message"].(string)
		return "is not Ready: " + strings.SplitN(text, "\n", 2)[0]
	}
	return "has no Ready condition"
}
