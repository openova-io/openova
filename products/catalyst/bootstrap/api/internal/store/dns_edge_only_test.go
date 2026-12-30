// Tests that the record keeps the switch dns_edge_only across a restart
// (NET-186).
//
// The provisioner writes the variables file again on every apply from the
// request the record restores. A record that dropped the switch would make
// the first apply after a restart of catalyst-api open port 53 on the region
// group of every node again.
package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestRecord_KeepsTheDNSEdgeOnlySwitchAcrossARestart(t *testing.T) {
	for _, on := range []bool{true, false} {
		dir := t.TempDir()
		s, err := New(dir)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		const id = "0a1b2c3d4e5f6a7b"
		rec := Record{ID: id, Status: "ready", Request: Redact(provisioner.Request{OrgName: "Acme", DNSEdgeOnly: on})}
		if err := s.Save(rec); err != nil {
			t.Fatalf("Save: %v", err)
		}
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, id+".json")))
		if err != nil {
			t.Fatalf("read the saved record: %v", err)
		}
		if got := strings.Contains(string(raw), `"dnsEdgeOnly": true`) || strings.Contains(string(raw), `"dnsEdgeOnly":true`); got != on {
			t.Errorf("switch %v: the saved record names dnsEdgeOnly true = %v (record: %s)", on, got, raw)
		}
		// A new Store reads the volume as catalyst-api does after a restart.
		again, err := New(dir)
		if err != nil {
			t.Fatalf("New after the restart: %v", err)
		}
		back, err := again.Load(id)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := back.Request.ToProvisionerRequest().DNSEdgeOnly; got != on {
			t.Errorf("switch %v: after a restart the request carries DNSEdgeOnly = %v", on, got)
		}
	}
}

// TestRecord_SavedBeforeTheSwitchRestoresItOff reads a record written before
// the field existed (no dnsEdgeOnly key): the switch comes back off, which is
// the module's default.
func TestRecord_SavedBeforeTheSwitchRestoresItOff(t *testing.T) {
	const id = "4c3a9e1f0b2d7a65" // the "id" inside the record
	raw, err := os.ReadFile(filepath.Join("..", "provisioner", "testdata", "legacy-record.json"))
	if err != nil {
		t.Fatalf("read the legacy record: %v", err)
	}
	if strings.Contains(string(raw), "dnsEdgeOnly") {
		t.Fatalf("the legacy record names dnsEdgeOnly; it must be a record saved before the field existed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, id+".json"), raw, 0o600); err != nil {
		t.Fatalf("place the legacy record: %v", err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec, err := s.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if rec.Request.DNSEdgeOnly || rec.Request.ToProvisionerRequest().DNSEdgeOnly {
		t.Errorf("a record saved before the switch restores DNSEdgeOnly on; want off")
	}
}
