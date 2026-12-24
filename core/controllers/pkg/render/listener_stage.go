package render

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/storetls"
)

// SetListenerStage writes the Sovereign's store listener stage (env
// OPENBAO_LISTENER_STAGE of the controller, SEC-330) into every HelmRelease of
// objs as spec.values.global.openbaoListenerStage, the value a chart's store
// clients derive their address and scheme from.
//
// It is the ONE writer of that value: no renderer takes the stage, the
// reconciler calls this once on the complete list of releases it is about to
// commit, so a release cannot leave the controller without it, whichever path
// rendered it. The stage is the controller's: one sent in an Application's
// parameters is overwritten, every other key of `global` is kept. An unknown
// stage is an error and changes nothing; an empty stage writes nothing.
func SetListenerStage(objs []*unstructured.Unstructured, stage string) error {
	if stage == "" {
		return nil
	}
	if _, err := storetls.ServedPorts(stage); err != nil {
		return fmt.Errorf("render: %w", err)
	}
	for _, o := range objs {
		if o.GetKind() != "HelmRelease" {
			continue
		}
		spec, _ := o.Object["spec"].(map[string]interface{})
		if spec == nil {
			return fmt.Errorf("render: HelmRelease %s/%s has no spec to write the listener stage into", o.GetNamespace(), o.GetName())
		}
		// The legs of a fan-out share one values map with the Application's
		// parameters: copy the two maps written here, never change them.
		values, _ := spec["values"].(map[string]interface{})
		out := make(map[string]interface{}, len(values)+1)
		for k, v := range values {
			out[k] = v
		}
		out["global"] = withListenerStage(values["global"], stage)
		spec["values"] = out
	}
	return nil
}

// withListenerStage returns a copy of the values' global map with the
// store's listener stage set; the caller's map is never changed. A global
// that is not a map is replaced, as a chart could not read it either.
func withListenerStage(global interface{}, stage string) map[string]interface{} {
	user, _ := global.(map[string]interface{})
	out := make(map[string]interface{}, len(user)+1)
	for k, v := range user {
		out[k] = v
	}
	out["openbaoListenerStage"] = stage
	return out
}
