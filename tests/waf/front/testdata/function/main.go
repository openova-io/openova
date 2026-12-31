// This program runs the function the kit installs, function-patch-and-transform,
// once: a Composition, the variables of its Kustomization and an object go in,
// the composed resources come out. front-files.sh puts it in place of the
// function's own main.go, in the unchanged source of the version the kit pins,
// so what judges and patches the Composition here is what runs in Crossplane.
//
// Usage: compose <composition.json> <vars.json> < object.json > resources.json
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	fnv1 "github.com/crossplane/function-sdk-go/proto/v1"
	"github.com/fluxcd/pkg/envsubst"
	"google.golang.org/protobuf/types/known/structpb"
	"sigs.k8s.io/yaml"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 3 {
		return errors.New("usage: compose <composition.json> <vars.json> < object.json")
	}
	input, err := functionInput(os.Args[1], os.Args[2])
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	composite := &structpb.Struct{}
	if err := composite.UnmarshalJSON(raw); err != nil {
		return fmt.Errorf("the object: %w", err)
	}
	state := func() *fnv1.State { return &fnv1.State{Composite: &fnv1.Resource{Resource: composite}} }
	f := &Function{log: logging.NewNopLogger()}
	rsp, err := f.RunFunction(context.Background(), &fnv1.RunFunctionRequest{Input: input, Observed: state(), Desired: state()})
	if err != nil {
		return err
	}
	for _, r := range rsp.GetResults() {
		if r.GetSeverity() != fnv1.Severity_SEVERITY_NORMAL {
			err = errors.Join(err, fmt.Errorf("the function answered %s: %s", r.GetSeverity(), r.GetMessage()))
		}
	}
	if err != nil {
		return err
	}
	out := map[string]any{}
	for name, r := range rsp.GetDesired().GetResources() {
		out[name] = r.GetResource().AsMap()
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

// functionInput is the input of the Composition's one step. The variables are
// put in as Flux does it: with its own library, in the object written as YAML,
// and an unknown variable becomes empty text.
func functionInput(composition, variables string) (*structpb.Struct, error) {
	raw, err := os.ReadFile(composition) // #nosec G304 -- a file of the test
	if err != nil {
		return nil, err
	}
	text, err := yaml.JSONToYAML(raw)
	if err != nil {
		return nil, err
	}
	raw, err = os.ReadFile(variables) // #nosec G304 -- a file of the test
	if err != nil {
		return nil, err
	}
	vars := map[string]string{}
	if err := json.Unmarshal(raw, &vars); err != nil {
		return nil, err
	}
	filled, err := envsubst.Eval(string(text), func(name string) (string, bool) { return vars[name], true })
	if err != nil {
		return nil, err
	}
	var doc struct {
		Spec struct {
			Pipeline []struct {
				Input json.RawMessage `json:"input"`
			} `json:"pipeline"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(filled), &doc); err != nil {
		return nil, err
	}
	if n := len(doc.Spec.Pipeline); n != 1 {
		return nil, fmt.Errorf("the Composition has %d steps, this program runs one", n)
	}
	input := &structpb.Struct{}
	return input, input.UnmarshalJSON(doc.Spec.Pipeline[0].Input)
}
