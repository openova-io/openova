// Package provisioner — tests for the SSH key planted on a Sovereign's nodes.
//
// A Sovereign's nodes must not accept a static key that anyone holds
// (SOV-436). catalyst-api therefore generates the key itself, plants only the
// public half and keeps no private half; a request body can never supply one.
package provisioner

import (
	"encoding/json"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// keylessRequest is a valid single-region request that carries no SSH key,
// the shape every wizard POST now has.
func keylessRequest() Request {
	r := validBase()
	r.Region = "fsn1"
	r.ControlPlaneSize = "cx42"
	r.WorkerSize = "cx32"
	r.SSHPublicKey = ""
	return r
}

func TestValidate_PlantsAGeneratedEd25519KeyWhenNoneIsSet(t *testing.T) {
	first := keylessRequest()
	if err := first.Validate(); err != nil {
		t.Fatalf("a request without an SSH key must validate: %v", err)
	}
	key, comment, _, rest, err := ssh.ParseAuthorizedKey([]byte(first.SSHPublicKey))
	if err != nil {
		t.Fatalf("the planted key %q is not an authorized_keys line: %v", first.SSHPublicKey, err)
	}
	if key.Type() != ssh.KeyAlgoED25519 {
		t.Errorf("the planted key type is %q, want %q", key.Type(), ssh.KeyAlgoED25519)
	}
	// The line is the key alone: no comment naming a person or a host, no
	// second line.
	if comment != "" || len(rest) != 0 {
		t.Errorf("the planted key carries the comment %q and the trailing text %q", comment, rest)
	}

	second := keylessRequest()
	if err := second.Validate(); err != nil {
		t.Fatalf("a second request without an SSH key must validate: %v", err)
	}
	if second.SSHPublicKey == first.SSHPublicKey {
		t.Errorf("two Sovereigns got the same node key %q: each must get its own", first.SSHPublicKey)
	}
}

func TestValidate_KeepsTheKeyARecordAlreadyCarries(t *testing.T) {
	r := keylessRequest()
	if err := r.Validate(); err != nil {
		t.Fatalf("first Validate: %v", err)
	}
	planted := r.SSHPublicKey
	// A resume or retry re-validates the stored request; the key must not
	// change, or Hetzner would replace every server (ssh_keys is ForceNew).
	if err := r.Validate(); err != nil {
		t.Fatalf("second Validate: %v", err)
	}
	if r.SSHPublicKey != planted {
		t.Errorf("Validate replaced the stored key %q with %q", planted, r.SSHPublicKey)
	}
}

func TestRequest_BodyCannotSupplyOrReadTheNodeKey(t *testing.T) {
	const posted = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOperatorHeldKeyNotReal operator@laptop"
	var r Request
	if err := json.Unmarshal([]byte(`{"orgName":"ACME","sshPublicKey":"`+posted+`"}`), &r); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if r.SSHPublicKey != "" {
		t.Errorf("a POST body set the node key to %q: a key someone holds would reach the nodes", r.SSHPublicKey)
	}

	r = keylessRequest()
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if strings.Contains(string(raw), "sshPublicKey") || strings.Contains(string(raw), r.SSHPublicKey) {
		t.Errorf("the encoded request carries the node key: %s", raw)
	}
}
