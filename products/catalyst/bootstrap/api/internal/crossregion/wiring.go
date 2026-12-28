package crossregion

// wiring.go: the one writer of the values that wire two regions together
// (SOV-650).
//
// The values live in a ConfigMap of their own, which the boot template names
// as a substituteFrom source. The specification of a Kustomization belongs to
// Git, so the control plane never writes it. Before the hand-over no Git
// repository of the Sovereign exists and this file writes the ConfigMap; from
// the seed on Flux owns the ConfigMap and the values go to Git. Who writes is
// read from the objects themselves (the label Flux puts on what it applies),
// never from a clock or a flag.
//
// Every pass compares three places, so that nothing is asked for only once
// (SOV-628): the values in force, the values in Git, and the wiring each
// Kustomization was last asked to reconcile for. Only the first of them decides
// whether the caller may go on: a pair whose values are all in force does not
// need Git, so a Git outage is logged and tried again, never a stopped heal.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

const (
	// WiringConfigMap is the ConfigMap of the Flux namespace that holds the
	// wiring of one region. It never holds a secret.
	WiringConfigMap = "sovereign-wiring"

	// fluxOwnerLabel is on every object a Flux Kustomization applies.
	fluxOwnerLabel = "kustomize.toolkit.fluxcd.io/name"

	// reconcileRequestedAt asks Flux to reconcile now, not at its interval.
	reconcileRequestedAt = "reconcile.fluxcd.io/requestedAt"

	// wiringRequested is on a Kustomization, written together with the request:
	// the digest of the wiring it was last asked to reconcile for. A refused
	// request leaves the old digest, so the next pass asks again.
	wiringRequested = "catalyst.openova.io/wiring-requested"

	// regionSource names the GitRepository of a region's folder in the
	// Sovereign's Git and the Kustomization that applies the folder
	// (clusters/_template/sovereign-region/base).
	regionSource = "sovereign-region"
)

// ErrHeldByGit says that Flux owns the ConfigMap and this caller has no way to
// write the Sovereign's Git repository, so it changes nothing.
var ErrHeldByGit = errors.New("the wiring values are held by Git")

// ErrInForce says that every value is in force in the cluster and only the
// rest failed: the write to Git or a request to reconcile. The next pass tries
// it again.
var ErrInForce = errors.New("wiring: every value is in force, but Git or a reconcile request failed")

// GitWiring writes wiring values into the Sovereign's Git repository. cs is
// the client of the region the values belong to; the region names itself.
type GitWiring interface {
	SetWiring(ctx context.Context, cs kubernetes.Interface, values map[string]string) (bool, error)
}

// Wiring is WriteWiring with what one process holds: its Git writer (nil on
// the installing side), its call timeout and its log.
type Wiring struct {
	Git         GitWiring
	CallTimeout time.Duration
	Log         *slog.Logger
}

// Write writes the values. Two outcomes are not a failure of the caller, so
// each is one line in the log: values held by Git without a Git writer (the
// Sovereign's own loop goes on), and values in force of which Git or Flux could
// not be told (the next pass tells them).
func (w Wiring) Write(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface, kustomizations []string, values map[string]string) (bool, error) {
	changed, err := WriteWiring(ctx, cs, dyn, kustomizations, values, w.CallTimeout, w.Git)
	if errors.Is(err, ErrHeldByGit) {
		if w.Log != nil {
			w.Log.Info("wiring: held by Git, nothing written", "configMap", WiringConfigMap, "kustomizations", kustomizations)
		}
		return false, nil
	}
	if errors.Is(err, ErrInForce) {
		if w.Log != nil {
			w.Log.Warn("wiring: not finished, the next pass tries again", "configMap", WiringConfigMap, "kustomizations", kustomizations, "err", err)
		}
		return changed, nil
	}
	return changed, err
}

// WriteWiring makes values effective for every named Kustomization of one
// region and says whether it changed a value, in the cluster or in Git. It is
// called again and again: a pass repeats what an earlier one could not finish
// and writes nothing when nothing is left.
func WriteWiring(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface, kustomizations []string, values map[string]string, callTimeout time.Duration, git GitWiring) (bool, error) {
	if cs == nil || dyn == nil {
		return false, errors.New("wiring: no cluster client")
	}
	w := wiringWrite{cs: cs, dyn: dyn, names: kustomizations, values: values, timeout: callTimeout}

	objs := make([]*unstructured.Unstructured, 0, len(kustomizations))
	differing := map[string]string{}
	perName := make([]map[string]string, 0, len(kustomizations))
	fromSource := true
	for _, name := range kustomizations {
		ks, err := w.kustomization(ctx, name)
		if err != nil {
			return false, err
		}
		effective, err := KitSubstitutes(ctx, cs, ks, callTimeout)
		if err != nil {
			return false, fmt.Errorf("wiring: values of Kustomization %s: %w", name, err)
		}
		diff := map[string]string{}
		for k, v := range values {
			if have, ok := effective[k]; !ok || have != v {
				diff[k], differing[k] = v, v
			}
		}
		objs = append(objs, ks)
		perName = append(perName, diff)
		fromSource = fromSource && readsWiring(ks, values)
	}
	if !fromSource {
		return w.inline(ctx, perName)
	}

	getCtx, cancel := context.WithTimeout(ctx, callTimeout)
	cm, err := cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Get(getCtx, WiringConfigMap, metav1.GetOptions{})
	cancel()
	if apierrors.IsNotFound(err) {
		cm = nil
	} else if err != nil {
		return false, fmt.Errorf("wiring: read ConfigMap %s: %w", WiringConfigMap, err)
	}
	owned := cm != nil && cm.Labels[fluxOwnerLabel] != ""
	if owned && git == nil {
		if len(differing) == 0 {
			return false, nil
		}
		return false, fmt.Errorf("wiring: ConfigMap %s is owned by Flux: %w", WiringConfigMap, ErrHeldByGit)
	}

	changed := false
	if !owned && len(differing) > 0 {
		if cm == nil {
			cm, err = w.create(ctx, differing)
		} else {
			cm, err = w.patch(ctx, cm, differing)
		}
		if err != nil {
			return false, err
		}
		changed = true
	}
	var errs []error
	if cm != nil {
		errs = append(errs, w.askKustomizations(ctx, objs, cm.Data))
	}
	if git != nil && (owned || appliedFromGit(objs)) {
		committed, err := w.commit(ctx, git, len(differing) == 0)
		changed = changed || committed
		switch {
		case err != nil:
			errs = append(errs, err)
		case owned && !committed && len(differing) > 0 && len(lacking(cm, differing)) == 0:
			errs = append(errs, errOverridden)
		case committed || !owned || len(lacking(cm, values)) > 0:
			// Asked on every pass until Flux has applied the file, also when a
			// value is in force from another source.
			errs = append(errs, w.askGitRepository(ctx))
		}
	}
	err = errors.Join(errs...)
	if err != nil && len(differing) == 0 {
		err = fmt.Errorf("%w: %w", ErrInForce, err)
	}
	return changed, err
}

// errOverridden: writing the value again, to the cluster or to Git, cannot help.
var errOverridden = fmt.Errorf("wiring: ConfigMap %s holds the values, but a later substituteFrom source overrides them", WiringConfigMap)

// lacking returns the values the ConfigMap does not hold.
func lacking(cm *corev1.ConfigMap, values map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range values {
		if have, ok := cm.Data[k]; !ok || have != v {
			out[k] = v
		}
	}
	return out
}

// appliedFromGit says whether the region's folder in the Sovereign's Git holds
// these Kustomizations: from then on Git holds the wiring too, also when the
// ConfigMap in the cluster is still the one this API wrote.
func appliedFromGit(kustomizations []*unstructured.Unstructured) bool {
	for _, ks := range kustomizations {
		if ks.GetLabels()[fluxOwnerLabel] == regionSource {
			return true
		}
	}
	return false
}

// readsWiring says whether the Kustomization takes the values from the
// ConfigMap: it names the source and no key stands inline with another value
// (an inline value always wins over a source).
func readsWiring(ks *unstructured.Unstructured, values map[string]string) bool {
	inline, _, _ := unstructured.NestedStringMap(ks.Object, "spec", "postBuild", "substitute")
	for k, v := range values {
		if have, ok := inline[k]; ok && have != v {
			return false
		}
	}
	sources, _, _ := unstructured.NestedSlice(ks.Object, "spec", "postBuild", "substituteFrom")
	for _, raw := range sources {
		if src, ok := raw.(map[string]any); ok && src["kind"] == "ConfigMap" && src["name"] == WiringConfigMap {
			return true
		}
	}
	return false
}

// wiringWrite is one call of WriteWiring.
type wiringWrite struct {
	cs      kubernetes.Interface
	dyn     dynamic.Interface
	names   []string
	values  map[string]string
	timeout time.Duration
}

func (w wiringWrite) kustomization(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	ks, err := w.dyn.Resource(kustomizationGVR).Namespace(helmwatch.FluxNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("wiring: read Kustomization %s: %w", name, err)
	}
	return ks, nil
}

// commit gives Git every value. When all of them are in force the caller has
// other work to do, so a Git server that does not answer costs it no more than
// one call to the cluster would.
func (w wiringWrite) commit(ctx context.Context, git GitWiring, inForce bool) (bool, error) {
	if inForce {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, w.timeout)
		defer cancel()
	}
	return git.SetWiring(ctx, w.cs, w.values)
}

// create writes the ConfigMap with the values no other source holds yet.
func (w wiringWrite) create(ctx context.Context, differing map[string]string) (*corev1.ConfigMap, error) {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: WiringConfigMap, Namespace: helmwatch.FluxNamespace},
		Data:       differing,
	}
	created, err := w.cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Create(ctx, cm, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("wiring: create ConfigMap %s: %w", WiringConfigMap, err)
	}
	return created, nil
}

// patch writes every differing key in one merge patch; the keys of other
// callers stay. The resource version it read is a condition of the patch: when
// Flux takes the ConfigMap over in between, the patch is refused and the next
// pass sees the new owner.
func (w wiringWrite) patch(ctx context.Context, cm *corev1.ConfigMap, differing map[string]string) (*corev1.ConfigMap, error) {
	data := lacking(cm, differing)
	if len(data) == 0 {
		return nil, errOverridden
	}
	body := map[string]any{"data": data}
	if cm.ResourceVersion != "" {
		body["metadata"] = map[string]any{"resourceVersion": cm.ResourceVersion}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("wiring: encode the patch: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	patched, err := w.cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Patch(ctx, WiringConfigMap, types.MergePatchType, raw, metav1.PatchOptions{})
	if err != nil {
		return nil, fmt.Errorf("wiring: patch ConfigMap %s: %w", WiringConfigMap, err)
	}
	return patched, nil
}

// askKustomizations asks each Kustomization, in the order given, to reconcile
// for the wiring in data, unless an accepted request for the same wiring stands
// on it already. One refusal does not keep the others from being asked.
func (w wiringWrite) askKustomizations(ctx context.Context, kustomizations []*unstructured.Unstructured, data map[string]string) error {
	raw, err := json.Marshal(data) // keys in sorted order
	if err != nil {
		return fmt.Errorf("wiring: encode the values: %w", err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:8])
	var errs []error
	for _, ks := range kustomizations {
		if ks.GetAnnotations()[wiringRequested] == digest {
			continue
		}
		if err := w.request(ctx, kustomizationGVR, ks.GetName(), map[string]string{wiringRequested: digest}, nil); err != nil {
			errs = append(errs, fmt.Errorf("wiring: ask Kustomization %s to reconcile: %w", ks.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

// askGitRepository asks Flux to fetch the region's folder now. The Kustomization
// that applies it follows a new revision by itself.
func (w wiringWrite) askGitRepository(ctx context.Context) error {
	if err := w.request(ctx, helmwatch.GitRepositoryGVR, regionSource, nil, nil); err != nil {
		return fmt.Errorf("wiring: ask GitRepository %s to reconcile: %w", regionSource, err)
	}
	return nil
}

// inline serves a Kustomization of an older release, which does not name the
// ConfigMap or holds a key inline: it writes the inline map as that release
// expects. An error is returned unchanged, also the refusal of the lock on
// Flux objects. SOV-652 removes this once no such installation is left.
func (w wiringWrite) inline(ctx context.Context, perName []map[string]string) (bool, error) {
	changed := false
	for i, name := range w.names {
		if len(perName[i]) == 0 {
			continue
		}
		if err := w.request(ctx, kustomizationGVR, name, nil, perName[i]); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// request asks Flux to reconcile one object now. The marks and the inline
// values of an older release go into the same patch, so they stand on the
// object only when the request was accepted.
func (w wiringWrite) request(ctx context.Context, gvr schema.GroupVersionResource, name string, marks, inline map[string]string) error {
	annotations := map[string]string{reconcileRequestedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	maps.Copy(annotations, marks)
	body := map[string]any{"metadata": map[string]any{"annotations": annotations}}
	if len(inline) > 0 {
		body["spec"] = map[string]any{"postBuild": map[string]any{"substitute": inline}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	_, err = w.dyn.Resource(gvr).Namespace(helmwatch.FluxNamespace).Patch(ctx, name, types.MergePatchType, raw, metav1.PatchOptions{})
	return err
}
