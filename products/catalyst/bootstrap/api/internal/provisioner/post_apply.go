package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// postApply runs the adapter's step after a successful apply and hands it the
// module's outputs: an adapter that boots the machine itself finds the
// first-boot document there (INF-644). The outputs hold secrets of the
// installation. They live in this call alone: no event and no error repeats a
// part of them, and nothing is written to the work folder.
func (p *Provisioner) postApply(ctx context.Context, req Request, deployDir string, emit func(string, string, string)) (providers.PostApplyResult, error) {
	pa, ok, _ := providers.As[providers.PostApplier](req.Provider)
	if !ok {
		return providers.PostApplyResult{}, nil
	}
	raw, err := p.tofuOutput(ctx, deployDir, "output", "-json", "-no-color")
	if err != nil {
		return providers.PostApplyResult{}, fmt.Errorf("read the outputs: %w", err)
	}
	outputs, err := outputValues(raw)
	if err != nil {
		return providers.PostApplyResult{}, err
	}
	return pa.PostApply(ctx, providers.PostApplyInput{
		Spec:     capabilitySpec(req),
		Outputs:  outputs,
		Progress: func(msg string) { emit("post-apply", "info", msg) },
	})
}

// outputValues is the value of every output in the document of
// `tofu output -json`, which wraps each in {"value", "type", "sensitive"}.
// A document that is not one is refused without a word of its text.
func outputValues(doc []byte) (map[string]any, error) {
	var raw map[string]struct {
		Value any `json:"value"`
	}
	if json.Unmarshal(doc, &raw) != nil {
		return nil, errors.New("the outputs of the module are not a document of outputs")
	}
	out := make(map[string]any, len(raw))
	for name, o := range raw {
		out[name] = o.Value
	}
	return out, nil
}
