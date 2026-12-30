package capability

import "testing"

// TestContractsPromiseEveryKey: a consumer chart lists the keys of a contract in its mount without
// knowing the implementation, and the store's CSI provider fails the whole mount when one of them is
// absent ("key ... does not exist at the secret path"). A contract key is therefore always written; a
// key without a value is empty, and its description says when. No contract may call a key optional.
func TestContractsPromiseEveryKey(t *testing.T) {
	out, errs := Build(repoRoot, realSchema(t, SchemaPath))
	if len(errs) > 0 {
		t.Fatalf("Build errors: %v", errs)
	}
	idx, err := LoadIndex(out)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range idx.Capabilities() {
		for _, contract := range idx.(*index).byName[name].Contracts {
			for _, k := range contract.Keys {
				checked++
				if !k.Required {
					t.Errorf("%s %s: key %s is not required: a chart that lists it cannot start where it is absent", name, contract.Version, k.Name)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no contract key was checked")
	}
}
