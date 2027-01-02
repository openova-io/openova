package provisioner

import (
	"fmt"
	"slices"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// ChatModelKey is the kit key that switches the chat model of slot 39 on.
const ChatModelKey = "MODEL_PLANE_CHAT"

// refuseChatModelWithoutPool refuses a create request that switches the chat
// model on while no machine it asks for can carry it. The model runs in the
// primary region (the home of slot 39) and takes one accelerator there, so the
// workers of that region must exist and their flavor must state accelerators
// in the effective cloud profile. Without the refusal the Sovereign comes up
// with a server that no node can ever start. req is a validated request.
func refuseChatModelWithoutPool(req *Request) error {
	refuse := func(format string, args ...any) error {
		return &providers.FieldError{Field: "kitKeys." + ChatModelKey, Message: fmt.Sprintf(format, args...)}
	}
	switch value := req.KitKeys[ChatModelKey]; value {
	case "", "false":
		return nil
	case "true":
	default:
		return refuse("must be true or false, not %q", value)
	}
	primary := req.providerSpec().Regions[0]
	if primary.WorkerCount < 1 {
		return refuse("the chat model needs a worker with an accelerator in the primary region, and region %q asks for no worker", primary.Code)
	}
	// After Validate, Provider and Installation are those of the primary region.
	profile, err := EffectiveProfile(req.Provider, req.Installation)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(profile.Spec.Compute.Flavors, func(f cloudprofile.Flavor) bool {
		return f.Name == primary.WorkerSize && f.Accelerators > 0
	}) {
		return refuse("the chat model needs a worker with an accelerator in the primary region, and the cloud profile states none for the worker size %q of region %q", primary.WorkerSize, primary.Code)
	}
	return nil
}
