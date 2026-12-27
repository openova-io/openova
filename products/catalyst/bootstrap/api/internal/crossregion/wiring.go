package crossregion

// wiring.go: the one writer of the values that wire two regions together
// (SOV-650).
//
// The values live in a ConfigMap of their own, which the boot template names
// as a substituteFrom source. The specification of a Kustomization belongs to
// Git, so the control plane never writes it. Before the hand-over no Git
// repository of the Sovereign exists and this file writes the ConfigMap; from
// the seed on Flux owns the ConfigMap and the values go to Git. Who writes is
// read from the object itself (the label Flux puts on what it applies), never
// from a clock or a flag.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
)

// ErrHeldByGit says that Flux owns the ConfigMap and this caller has no way to
// write the Sovereign's Git repository, so it changes nothing.
var ErrHeldByGit = errors.New("the wiring values are held by Git")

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

// Write writes the values. Values held by Git without a Git writer are not a
// failure of the caller: its part ends here and the Sovereign's own loop goes
// on, so it is one line in the log.
func (w Wiring) Write(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface, kustomizations []string, values map[string]string) (bool, error) {
	changed, err := WriteWiring(ctx, cs, dyn, kustomizations, values, w.CallTimeout, w.Git)
	if errors.Is(err, ErrHeldByGit) {
		if w.Log != nil {
			w.Log.Info("wiring: held by Git, nothing written", "configMap", WiringConfigMap, "kustomizations", kustomizations)
		}
		return false, nil
	}
	return changed, err
}

// WriteWiring makes values effective for every named Kustomization of one
// region and says whether it changed anything. All names go into one call:
// they read the same ConfigMap, so a second call would find the values equal
// and its Kustomization would never be asked to reconcile.
func WriteWiring(ctx context.Context, cs kubernetes.Interface, dyn dynamic.Interface, kustomizations []string, values map[string]string, callTimeout time.Duration, git GitWiring) (bool, error) {
	if cs == nil || dyn == nil {
		return false, errors.New("wiring: no cluster client")
	}
	w := wiringWrite{cs: cs, dyn: dyn, names: kustomizations, values: values, timeout: callTimeout}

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
		perName = append(perName, diff)
		fromSource = fromSource && readsWiring(ks, values)
	}
	if len(differing) == 0 {
		return false, nil
	}
	if !fromSource {
		return w.inline(ctx, perName)
	}

	getCtx, cancel := context.WithTimeout(ctx, callTimeout)
	cm, err := cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Get(getCtx, WiringConfigMap, metav1.GetOptions{})
	cancel()
	switch {
	case apierrors.IsNotFound(err):
		err = w.create(ctx)
	case err != nil:
		return false, fmt.Errorf("wiring: read ConfigMap %s: %w", WiringConfigMap, err)
	case cm.Labels[fluxOwnerLabel] != "":
		if git == nil {
			return false, fmt.Errorf("wiring: ConfigMap %s is owned by Flux: %w", WiringConfigMap, ErrHeldByGit)
		}
		return git.SetWiring(ctx, cs, values)
	default:
		err = w.patch(ctx, cm, differing)
	}
	if err != nil {
		return false, err
	}
	return true, w.requestReconcile(ctx)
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

func (w wiringWrite) create(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: WiringConfigMap, Namespace: helmwatch.FluxNamespace},
		Data:       w.values,
	}
	if _, err := w.cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("wiring: create ConfigMap %s: %w", WiringConfigMap, err)
	}
	return nil
}

// patch writes every differing key in one merge patch; the keys of other
// callers stay. The resource version it read is a condition of the patch: when
// Flux takes the ConfigMap over in between, the patch is refused and the next
// pass sees the new owner.
func (w wiringWrite) patch(ctx context.Context, cm *corev1.ConfigMap, differing map[string]string) error {
	data := map[string]string{}
	for k, v := range differing {
		if have, ok := cm.Data[k]; !ok || have != v {
			data[k] = v
		}
	}
	if len(data) == 0 {
		return fmt.Errorf("wiring: ConfigMap %s holds the values, but a later substituteFrom source overrides them", WiringConfigMap)
	}
	body := map[string]any{"data": data}
	if cm.ResourceVersion != "" {
		body["metadata"] = map[string]any{"resourceVersion": cm.ResourceVersion}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("wiring: encode the patch: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	if _, err := w.cs.CoreV1().ConfigMaps(helmwatch.FluxNamespace).Patch(ctx, WiringConfigMap, types.MergePatchType, raw, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("wiring: patch ConfigMap %s: %w", WiringConfigMap, err)
	}
	return nil
}

// requestReconcile asks each Kustomization in the order given. One refusal
// does not keep the others from being asked: the values are written and the
// next pass finds them equal.
func (w wiringWrite) requestReconcile(ctx context.Context) error {
	var errs []error
	for _, name := range w.names {
		if err := w.patchKustomization(ctx, name, nil); err != nil {
			errs = append(errs, fmt.Errorf("wiring: ask Kustomization %s to reconcile: %w", name, err))
		}
	}
	return errors.Join(errs...)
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
		if err := w.patchKustomization(ctx, name, perName[i]); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

func (w wiringWrite) patchKustomization(ctx context.Context, name string, inline map[string]string) error {
	body := map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{reconcileRequestedAt: time.Now().UTC().Format(time.RFC3339Nano)},
	}}
	if len(inline) > 0 {
		body["spec"] = map[string]any{"postBuild": map[string]any{"substitute": inline}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	_, err = w.dyn.Resource(kustomizationGVR).Namespace(helmwatch.FluxNamespace).Patch(ctx, name, types.MergePatchType, raw, metav1.PatchOptions{})
	return err
}
