// Tests that the record keeps the nodes' SSH key across a restart.
//
// provisioner.Request never reads or writes the key in JSON (SOV-436), so
// the record is the only place it survives a catalyst-api restart. A run
// resumed from the record must plant the same key, or the clouds would
// replace every node.
package store

import (
	"encoding/json"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestRecord_KeepsTheNodeKeyAcrossARestart(t *testing.T) {
	const planted = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPlantedByCatalystApiNotReal"
	req := provisioner.Request{OrgName: "Acme", SSHPublicKey: planted}

	raw, err := json.Marshal(Redact(req))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var back RedactedRequest
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := back.ToProvisionerRequest().SSHPublicKey; got != planted {
		t.Errorf("after a restart the node key is %q, want %q (record: %s)", got, planted, raw)
	}
}
