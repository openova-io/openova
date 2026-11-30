package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
)

func TestParseControllers(t *testing.T) {
	for value, want := range map[string][]string{
		"inventory": {"inventory"}, "operations": {"operations"}, "operations, inventory": {"inventory", "operations"},
	} {
		if got, err := parseControllers(value); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseControllers(%q) = %v, %v; want %v", value, got, err, want)
		}
	}
	for _, bad := range []string{"", "patching", "inventory,inventory", "inventory,", " "} {
		if got, err := parseControllers(bad); err == nil {
			t.Errorf("parseControllers(%q) = %v, want an error", bad, got)
		}
	}
}

func TestRunRefusesUnknownController(t *testing.T) {
	if err := run([]string{"--controllers=patching"}); err == nil {
		t.Fatal("run accepted a controller this binary does not have")
	}
	if err := run(nil); err == nil {
		t.Fatal("run accepted an empty --controllers")
	}
}

func TestOperationsNeedsItsSettings(t *testing.T) {
	err := run([]string{"--controllers=operations"})
	if err == nil || !strings.Contains(err.Error(), "the controller operations needs --job-namespace") {
		t.Fatalf("run started the controller operations without its flags: %v", err)
	}
	good := operations.Settings{JobNamespace: "machine-ops", RunnerImage: "registry.example/machine-runner@sha256:0", EvidenceEndpoint: "https://s3.example",
		EvidenceRegion: "region-1", EvidenceBucket: "machine-evidence", Retention: 720 * time.Hour}
	if err := checkSettings(good); err != nil {
		t.Fatalf("checkSettings refused complete settings: %v", err)
	}
	withDB := good
	withDB.VulnerabilityDB = "harbor.example:8443/proxy/aquasecurity/trivy-db:2"
	if err := checkSettings(withDB); err != nil {
		t.Fatalf("checkSettings refused a database repository: %v", err)
	}
	inCluster := good
	inCluster.EvidenceEndpoint = "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333"
	if err := checkSettings(inCluster); err != nil {
		t.Fatalf("checkSettings refused plain http to a service of the cluster: %v", err)
	}
	for name, bad := range map[string]func(s operations.Settings) operations.Settings{
		"no job namespace": func(s operations.Settings) operations.Settings { s.JobNamespace = ""; return s },
		"no runner image":  func(s operations.Settings) operations.Settings { s.RunnerImage = ""; return s },
		"no endpoint":      func(s operations.Settings) operations.Settings { s.EvidenceEndpoint = ""; return s },
		"plain http":       func(s operations.Settings) operations.Settings { s.EvidenceEndpoint = "http://s3.example"; return s },
		"no region":        func(s operations.Settings) operations.Settings { s.EvidenceRegion = ""; return s },
		"no bucket":        func(s operations.Settings) operations.Settings { s.EvidenceBucket = ""; return s },
		"no retention":     func(s operations.Settings) operations.Settings { s.Retention = 0; return s },
		"a database repository that is a URL": func(s operations.Settings) operations.Settings {
			s.VulnerabilityDB = "https://registry.example/trivy-db"
			return s
		},
	} {
		if checkSettings(bad(good)) == nil {
			t.Errorf("checkSettings accepted settings with %s", name)
		}
	}
}

func TestRematchScheduleIsChecked(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := parseRematch(operations.DefaultRematchSchedule, now); err != nil {
		t.Fatalf("the default rematch schedule was refused: %v", err)
	}
	for _, bad := range []string{"", "30 3 * *", "61 3 * * *", "0 0 31 2 *"} {
		if _, err := parseRematch(bad, now); err == nil || !strings.HasPrefix(err.Error(), "--rematch-schedule: ") {
			t.Errorf("parseRematch(%q) = %v, want an error naming --rematch-schedule", bad, err)
		}
	}
}
