package provisioner

import "context"

// WriteTfvars writes tofu.auto.tfvars.json into dir for req, with the code
// that Provision runs after Validate. The command tfvars-regenerate rebuilds a
// deployment's variables file with it from the deployment record, and gate
// check CLD-G12 plans that file against a copy of the deployment's working
// directory (work package CLD-094).
//
// The parent's own variables document is req.OwnDoc, the one read of the
// caller (SOV-810): cmd/tfvars-regenerate reads it once at start and sets it.
// A req without it is read here once, under ctx; a read that fails is the
// error, never no document.
func WriteTfvars(ctx context.Context, dir string, req Request) error {
	if req.OwnDoc == nil {
		own, found, err := ReadParentDocument(ctx)
		if err != nil {
			return err
		}
		req.OwnDoc = &OwnDocResult{Own: own, Found: found}
	}
	return writeTfvars(dir, req)
}
