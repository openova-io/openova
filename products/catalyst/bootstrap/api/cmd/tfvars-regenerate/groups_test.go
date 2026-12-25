package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

const secondCloudKey = "AKIATESTSECONDCLOUD0"

// pair writes what the engine leaves for a deployment on two clouds: one
// working directory per provider group and the record. It returns the record's
// path and the directories, the first group's first.
func pair(t *testing.T) (string, []string) {
	t.Helper()
	pinEnv(t)
	module, err := filepath.Abs(filepath.Join(provisioner.ProvidersDir, "huawei"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CATALYST_TOFU_MODULE_PATH", module)
	req := request("huawei")
	req.StorageClass = "" // a class belongs to one cloud
	req.Regions[1] = provisioner.RegionSpec{
		Provider: "aws", CloudRegion: "eu-central-1", Code: "eu-central-1", Role: "secondary",
		ControlPlaneSize: "m6i.xlarge", WorkerSize: "m6i.xlarge", WorkerCount: 2,
	}
	req.CredentialsByProvider = map[string]map[string]string{
		"aws": {"aws_access_key": secondCloudKey, "aws_secret_key": strings.Repeat("s", 40)},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("the test request is not valid: %v", err)
	}
	dirs := provisioner.GroupDirs(filepath.Join(t.TempDir(), req.DeploymentID), req)
	if len(dirs) != 2 {
		t.Fatalf("the request has the directories %v, want two", dirs)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	peers := []string{"", `{"regions":[]}`}
	if err := provisioner.WriteGroupTfvars(context.Background(), dirs, peers, req); err != nil {
		t.Fatalf("WriteGroupTfvars: %v", err)
	}
	raw, err := json.Marshal(store.Record{ID: req.DeploymentID, Status: "ready", Request: store.Redact(req)})
	if err != nil {
		t.Fatalf("encode the record: %v", err)
	}
	recordPath := filepath.Join(t.TempDir(), req.DeploymentID+".json")
	if err := os.WriteFile(recordPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return recordPath, dirs
}

// TestGroupsRoundTrip: the file of each provider group is written again as it
// was, the credentials of a cloud, which no record holds, from its own group's
// file alone.
func TestGroupsRoundTrip(t *testing.T) {
	recordPath, dirs := pair(t)
	want := make([][]byte, len(dirs))
	for i, d := range dirs {
		want[i] = readFile(t, filepath.Join(d, tfvarsName))
	}
	if bytes.Contains(want[0], []byte(secondCloudKey)) || !bytes.Contains(want[1], []byte(secondCloudKey)) {
		t.Fatal("the second cloud's key must be in the second group's file and in no other")
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", dirs[0]}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
	}
	for i, d := range dirs {
		if got := readFile(t, filepath.Join(d, tfvarsName)); !bytes.Equal(got, want[i]) {
			t.Errorf("the file of group %d differs from the kept file; reported: %q", i, stdout.String())
		}
	}
	if stdout.Len() != 0 {
		t.Errorf("reported differences for an unchanged deployment: %q", stdout.String())
	}
}

// TestGroupsReportTheSecondGroup: a kept value of the second group that the
// record does not give is written again and named with its group.
func TestGroupsReportTheSecondGroup(t *testing.T) {
	recordPath, dirs := pair(t)
	path := filepath.Join(dirs[1], tfvarsName)
	var file map[string]any
	if err := json.Unmarshal(readFile(t, path), &file); err != nil {
		t.Fatal(err)
	}
	file["sovereign_fqdn"] = "other.example.com"
	raw, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", dirs[0]}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
	}
	if got, want := stdout.String(), "changed sovereign_fqdn (group ~r1)\n"; got != want {
		t.Errorf("reported %q, want %q", got, want)
	}
}

// TestGroupsMissingDirectory: a second group without its kept file is an
// error, never a run on the first group alone.
func TestGroupsMissingDirectory(t *testing.T) {
	recordPath, dirs := pair(t)
	if err := os.RemoveAll(dirs[1]); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-dir", dirs[0]}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "~r1") {
		t.Errorf("exit code %d, stderr %q; want 2 and the missing directory", code, stderr.String())
	}
}

// TestGroupsList: -groups names every provider group, the first one as "-".
func TestGroupsList(t *testing.T) {
	recordPath, _ := pair(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-record", recordPath, "-groups"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d, stderr: %s", code, stderr.String())
	}
	if got, want := stdout.String(), "- huawei\n~r1 aws\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	if code := run([]string{"-record", recordPath, "-groups", "-dir", "x"}, &stdout, &stderr); code != 2 {
		t.Errorf("-groups with -dir: exit code %d, want 2", code)
	}
}
