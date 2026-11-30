package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/operations"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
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

// The kit slot that installs bp-machine-operations, and the chart's values, from the root of
// the repository.
var (
	kitSlot     = filepath.Join("..", "..", "..", "..", "..", "..", "clusters", "_template", "bootstrap-kit", "64-bp-machine-operations.yaml")
	chartValues = filepath.Join("..", "..", "..", "..", "..", "..", "platform", "machine-operations", "chart", "values.yaml")
	// kitVariable is a variable of Flux's substitution with its default, ${NAME:=default}.
	kitVariable = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*):=([^}]*)\}`)
)

// kitValues reads the values of the HelmRelease of the kit slot after Flux's substitution:
// each ${NAME:=default} becomes vars[NAME], or its default when vars has no NAME.
func kitValues(t *testing.T, vars map[string]string) (namespace string, v kitSlotValues) {
	t.Helper()
	data, err := os.ReadFile(kitSlot) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	data = kitVariable.ReplaceAllFunc(data, func(m []byte) []byte {
		sub := kitVariable.FindSubmatch(m)
		if value, ok := vars[string(sub[1])]; ok {
			return []byte(value)
		}
		return sub[2]
	})
	releases := 0
	for dec := yaml.NewDecoder(bytes.NewReader(data)); ; {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				TargetNamespace string        `yaml:"targetNamespace"`
				Values          kitSlotValues `yaml:"values"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("%s: %v", kitSlot, err)
		}
		if doc.Kind == "HelmRelease" {
			releases++
			namespace, v = doc.Spec.TargetNamespace, doc.Spec.Values
		}
	}
	if releases != 1 {
		t.Fatalf("%s holds %d HelmReleases, want 1", kitSlot, releases)
	}
	return namespace, v
}

// kitSlotValues are the values of the chart that the operations controller and its runner
// Jobs read (templates/deployment-operations.yaml); a value the kit slot does not set keeps
// the chart's default.
type kitSlotValues struct {
	Image  string `yaml:"image"`
	Runner struct {
		Image string `yaml:"image"`
	} `yaml:"runner"`
	Evidence struct {
		Endpoint string `yaml:"endpoint"`
		Region   string `yaml:"region"`
		Bucket   string `yaml:"bucket"`
	} `yaml:"evidence"`
	Runs struct {
		Retention string `yaml:"retention"`
	} `yaml:"runs"`
	VulnerabilityDb struct {
		Repository string `yaml:"repository"`
	} `yaml:"vulnerabilityDb"`
	Rematch struct {
		Schedule string `yaml:"schedule"`
	} `yaml:"rematch"`
}

// TestKitSlotSettingsAreAccepted reads the HelmRelease of the kit slot that installs
// bp-machine-operations, with the chart's defaults for what it leaves out, and checks that
// the operations controller accepts the settings the chart passes it
// (templates/deployment-operations.yaml), and that the runner accepts the arguments of
// the match Job and of the Job of a node that the controller builds from them. A setting
// either refuses, such as an endpoint, stops the controller at start or fails every scan.
// It reads the slot with the defaults of its variables and with the values of contract C5.
//
// The slot names the catalyst-api and the machine-runner image by the tag of the commit
// each was built from. The acceptance of INF-160 runs this test on the source of each of
// those commits, so it judges the controller and the runner that the slot runs.
func TestKitSlotSettingsAreAccepted(t *testing.T) {
	data, err := os.ReadFile(chartValues) // #nosec G304 -- a fixed path of the repository
	if err != nil {
		t.Fatal(err)
	}
	var chart kitSlotValues
	if err := yaml.Unmarshal(data, &chart); err != nil {
		t.Fatalf("%s: %v", chartValues, err)
	}
	contract := map[string]string{"LOCAL_REGISTRY_HOST": "registry.sov.example.test", "REGISTRY_PATH_VULN_DB": "proxy-vulndb/aquasecurity/trivy-db"}
	for name, vars := range map[string]map[string]string{"the defaults": {}, "contract C5": contract} {
		namespace, v := kitValues(t, vars)
		retention, rematch := v.Runs.Retention, v.Rematch.Schedule
		if retention == "" {
			retention = chart.Runs.Retention
		}
		if rematch == "" {
			rematch = chart.Rematch.Schedule
		}
		keep, err := time.ParseDuration(retention)
		if err != nil {
			t.Fatalf("%s: runs.retention %q: %v", name, retention, err)
		}
		s := operations.Settings{JobNamespace: namespace, RunnerImage: v.Runner.Image, EvidenceEndpoint: v.Evidence.Endpoint,
			EvidenceRegion: v.Evidence.Region, EvidenceBucket: v.Evidence.Bucket, Retention: keep, VulnerabilityDB: v.VulnerabilityDb.Repository}
		if err := checkSettings(s); err != nil {
			t.Errorf("with %s the operations controller refuses the settings of %s: %v", name, kitSlot, err)
		}
		if _, err := parseRematch(rematch, time.Now()); err != nil {
			t.Errorf("with %s the operations controller refuses the rematch schedule: %v", name, err)
		}
		if name == "contract C5" && s.VulnerabilityDB != "registry.sov.example.test/proxy-vulndb/aquasecurity/trivy-db" {
			t.Errorf("with %s vulnerabilityDb.repository is %q, not the repository of contract C5", name, s.VulnerabilityDB)
		}
		run := &v1alpha1.MachineRun{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-infra", Name: "nodes-1"}}
		m := &v1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "catalyst-infra", Name: "cp-1"}, Spec: v1alpha1.MachineSpec{ExternalID: "cp-1"},
			Status: v1alpha1.MachineStatus{OS: &v1alpha1.OS{Family: "ubuntu", Version: "24.04"}}}
		jobs := []*batchv1.Job{
			s.MatchJob(run, []string{"catalyst-infra/cp-1/nodes-1/sbom.cdx.json"}),
			s.NodeJob(run, m, []operations.Task{{Name: runner.TaskInventory, Args: s.TaskArgs(runner.TaskInventory, run, m, "", nil)}}),
		}
		for _, job := range jobs {
			for _, c := range job.Spec.Template.Spec.Containers {
				if _, err := runner.ParseArgs(c.Args); err != nil {
					t.Errorf("with %s the runner refuses the arguments of container %s of Job %s: %v", name, c.Name, job.Name, err)
				}
				if c.Image != v.Runner.Image {
					t.Errorf("with %s container %s of Job %s runs %q, not runner.image", name, c.Name, job.Name, c.Image)
				}
			}
		}
	}
	_, v := kitValues(t, nil)
	if !regexp.MustCompile(`^ghcr\.io/openova-io/openova/catalyst-api:[0-9a-f]{7}$`).MatchString(v.Image) {
		t.Errorf("%s gives image %q, not the catalyst-api image of a commit", kitSlot, v.Image)
	}
	if !regexp.MustCompile(`^ghcr\.io/openova-io/openova/machine-runner:[0-9a-f]{7}@sha256:[0-9a-f]{64}$`).MatchString(v.Runner.Image) {
		t.Errorf("%s gives runner.image %q, not the machine-runner image of a commit by its tag and digest", kitSlot, v.Runner.Image)
	}
}
