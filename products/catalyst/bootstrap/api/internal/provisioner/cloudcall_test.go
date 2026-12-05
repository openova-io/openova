package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// The installation documents of the tests of this package: neutral names and
// addresses (RFC 2606, RFC 5737). testInstallationC has no API domain.
const (
	testInstallation  = "test-installation"
	testInstallationB = "test-installation-b"
	testInstallationC = "test-installation-c"
)

func testInstallationDoc(name, api, cidr string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata:
  name: %s
spec:
  extends: huawei
  lifecycle: proven
%s  regions:
    - {code: region-1, label: Region 1, location: Test, zones: [region-1a], defaultZone: region-1a}
  compute:
    image: 00000000-0000-4000-8000-000000000001
    flavors:
      - {name: s7n.large.4, vcpu: 2, memoryGiB: 8, roles: [control-plane, worker]}
      - {name: m7n.large.8, vcpu: 2, memoryGiB: 16, roles: [control-plane, worker]}
      - {name: m7n.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
      - {name: m7n.2xlarge.8, vcpu: 8, memoryGiB: 64, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: m7n.xlarge.8, workerFlavor: m7n.2xlarge.8}
  network:
    apiCIDRs: ["%s"]
`, name, api, cidr))
}

var testDocs = map[string][]byte{
	testInstallation:  testInstallationDoc(testInstallation, "  api: {domain: example-cloud.test, authURL: \"\", insecureTLS: true}\n", "192.0.2.0/24"),
	testInstallationB: testInstallationDoc(testInstallationB, "  api: {domain: cloud-b.example.test, authURL: \"\", insecureTLS: false}\n", "198.51.100.0/24"),
	testInstallationC: testInstallationDoc(testInstallationC, "", "203.0.113.0/24"),
}

// init makes testInstallation the one installation document of the parent of
// every test of this package (huaweiValidBase names it); withParent changes
// that for one test.
func init() {
	ListInstallations = func(context.Context) ([][]byte, error) { return [][]byte{testDocs[testInstallation]}, nil }
	ReadInstallation = InstallationByName(ListInstallations)
}

// withParent makes the documents named the installation documents of the
// parent for one test (ListInstallations and ReadInstallation, as cmd/api
// wires them), and the server's configuration name configured, or none.
func withParent(t *testing.T, configured string, names ...string) {
	t.Helper()
	oldList, oldRead := ListInstallations, ReadInstallation
	t.Cleanup(func() { ListInstallations, ReadInstallation = oldList, oldRead })
	ListInstallations = func(context.Context) ([][]byte, error) {
		var docs [][]byte
		for _, n := range names {
			docs = append(docs, testDocs[n])
		}
		return docs, nil
	}
	ReadInstallation = InstallationByName(ListInstallations)
	dir := t.TempDir()
	if configured != "" {
		if err := os.WriteFile(filepath.Join(dir, "cloud-credential.huawei."+InstallationSetting), []byte(configured+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := CloudCredentialsDir()
	t.Cleanup(func() { SetCloudCredentialsDir(old) })
	SetCloudCredentialsDir(dir)
}

// used names the installation and the domain of a cell that is used.
func used(installation, domain string) string { return "used: " + installation + " " + domain }

// TestCloudCall_TheTableOfTheCallSites is the table of the ticket (CLD-162):
// every call site against every case of the installation it runs with. A call
// site is the engine function the site calls (named in its row); each cell
// is the installation and the cloud API domain the call gets, or the sentence
// it is refused with. Nothing is guessed: a cell not in the table fails.
func TestCloudCall_TheTableOfTheCallSites(t *testing.T) {
	type situation struct {
		named, configured string   // the request's or the record's; the server's configuration
		parent            []string // the installation documents of the parent
	}
	columns := []struct {
		name string
		situation
	}{
		{"named and found", situation{testInstallation, "", []string{testInstallation}}},
		{"named, the parent has two", situation{testInstallationB, "", []string{testInstallation, testInstallationB}}},
		{"none named, configured, the parent has two", situation{"", testInstallationB, []string{testInstallation, testInstallationB}}},
		{"none named, one document", situation{"", "", []string{testInstallation}}},
		{"none named, zero documents", situation{"", "", nil}},
		{"none named, two documents", situation{"", "", []string{testInstallation, testInstallationB}}},
		{"named, its document gives no domain", situation{testInstallationC, "", []string{testInstallationC}}},
		{"named, not on the parent", situation{testInstallationB, "", []string{testInstallation}}},
	}
	const (
		noneNamed = "refused: gives no cloud API domain and no installation is named"
		zero      = "refused: 0 installation documents of pack \"huawei\" were found on the parent"
		two       = "refused: 2 installation documents of pack \"huawei\" were found on the parent"
		noDomain  = "refused: the installation document \"test-installation-c\" gives no cloud API domain"
		notFound  = "refused: 0 installation documents named \"test-installation-b\" on the parent"
	)
	usedA, usedB := used(testInstallation, "example-cloud.test"), used(testInstallationB, "cloud-b.example.test")
	deployment := []string{usedA, usedB, usedB, usedA, zero, two, noDomain, notFound}
	rows := []struct {
		site  string
		run   func(situation) (string, string, error)
		cells []string
	}{
		{"check of credentials (handler credentials.go: EffectiveProfile + RequestCloudCall)", func(s situation) (string, string, error) {
			p, err := EffectiveProfile("huawei", s.named)
			if err != nil {
				return "", "", err
			}
			creds := map[string]string{}
			if fe := RequestCloudCall(map[string]string{}, creds, p); fe != nil {
				return "", "", fe
			}
			return s.named, creds[CloudAPIDomainKey], nil
		}, []string{usedA, usedB, noneNamed, noneNamed, noneNamed, noneNamed, noDomain, notFound}},
		{"create (Validate, then the pre-flight's capabilitySpec)", func(s situation) (string, string, error) {
			r := huaweiValidBase()
			r.Installation = s.named
			if err := r.Validate(); err != nil {
				return "", "", err
			}
			return r.Installation, capabilitySpec(r).Creds.Get(CloudAPIDomainKey), nil
		}, []string{usedA, usedB, noneNamed, noneNamed, noneNamed, noneNamed, noDomain, notFound}},
		{"wipe, list of servers, liveness, janitor destroy (handler wipe.go and janitor.go: StampRecordCloudCall of the record)", func(s situation) (string, string, error) {
			creds := map[string]string{}
			return stamped(creds, StampRecordCloudCall(context.Background(), "huawei", s.named, creds))
		}, deployment},
		{"gateway and console ELB members (handler post_handover_gateway_elb.go: RecordCloudCall of the record)", func(s situation) (string, string, error) {
			return stamped(RecordCloudCall(context.Background(), "huawei", Request{Provider: "huawei", Installation: s.named}, "access_key"))
		}, deployment},
		{"retry (handler retry.go: RecordInstallation of the record, then Provision)", func(s situation) (string, string, error) {
			name, err := RecordInstallation(context.Background(), "huawei", s.named)
			if err != nil {
				return "", "", err
			}
			r := huaweiValidBase()
			r.Installation = name
			if err := r.Validate(); err != nil {
				return "", "", err
			}
			return name, capabilitySpec(r).Creds.Get(CloudAPIDomainKey), nil
		}, deployment},
		{"sweep of the operator's account (handler janitor.go: StampRecordCloudCall, no record)", func(s situation) (string, string, error) {
			creds := map[string]string{}
			return stamped(creds, StampRecordCloudCall(context.Background(), "huawei", "", creds))
		}, []string{usedA, two, usedB, usedA, zero, two, noDomain, usedA}},
		{"destroy of an old workdir (the installation of the wipe, then its variables)", func(s situation) (string, string, error) {
			creds := map[string]string{}
			name, err := DeploymentCloudCall(context.Background(), "huawei", s.named, creds)
			if err != nil {
				return "", "", err
			}
			path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
			if err := os.WriteFile(path, []byte(`{"regions":[{"code":"a","cloud_region":"region-1"}]}`), 0o600); err != nil {
				return "", "", err
			}
			if err := RegenerateInstallationVariables(path, Request{Provider: "huawei", Installation: creds[InstallationSetting], Credentials: creds}); err != nil {
				return "", "", err
			}
			var vars map[string]any
			raw, _ := os.ReadFile(filepath.Clean(path))
			if err := json.Unmarshal(raw, &vars); err != nil {
				return "", "", err
			}
			cidrs, _ := vars["provider_api_cidrs"].([]any)
			domain := map[string]string{"192.0.2.0/24": "example-cloud.test", "198.51.100.0/24": "cloud-b.example.test"}[fmt.Sprint(cidrs[0])]
			return name, domain, nil
		}, deployment},
	}
	for _, row := range rows {
		if len(row.cells) != len(columns) {
			t.Fatalf("%s: %d cells for %d columns", row.site, len(row.cells), len(columns))
		}
		for i, col := range columns {
			withParent(t, col.configured, col.parent...)
			// The sweep has no record: a column's named installation is not its
			// input, the parent's documents and the server's configuration are.
			name, domain, err := row.run(col.situation)
			got := used(name, domain)
			if err != nil {
				got = "refused: " + err.Error()
			}
			want := row.cells[i]
			if !strings.HasPrefix(want, "refused: ") && got != want || strings.HasPrefix(want, "refused: ") && !strings.Contains(got, strings.TrimPrefix(want, "refused: ")) {
				t.Errorf("%s | %s: got %q; want %q", row.site, col.name, got, want)
			}
			var fe *providers.FieldError
			if err != nil && !strings.Contains(err.Error(), "installation") && !errors.As(err, &fe) {
				t.Errorf("%s | %s: the refusal %q does not name the installation", row.site, col.name, err)
			}
		}
	}
}

// stamped returns the installation and the cloud API domain that creds were
// stamped with, or fe as the error (a nil *providers.FieldError is no error).
func stamped(creds map[string]string, fe *providers.FieldError) (string, string, error) {
	if fe != nil {
		return "", "", fe
	}
	return creds[InstallationSetting], creds[CloudAPIDomainKey], nil
}

// The keys of the cloud call are server-only: a request body that names one
// is refused, and a file of the operator's configuration of one is refused and
// not read; the other files are still read.
func TestCloudCallKeys_NeverFromABodyOrAFile(t *testing.T) {
	for _, key := range CloudCallKeys {
		if !slices.Contains(ServerOnlyCredentialKeys, key) {
			t.Errorf("%s is not a server-only key", key)
		}
		r := Request{Credentials: map[string]string{key: "x"}}
		if fe := RefuseServerOnlyCredentials(&r); fe == nil || fe.Field != "credentials."+key {
			t.Errorf("RefuseServerOnlyCredentials(%s) = %v; want a refusal on credentials.%s", key, fe, key)
		}
		if fe := RefuseCloudCallKeys(map[string]string{key: "x", "access_key": "a"}); fe == nil || fe.Field != "credentials."+key {
			t.Errorf("RefuseCloudCallKeys(%s) = %v; want a refusal on credentials.%s", key, fe, key)
		}
		dir := t.TempDir()
		for name, value := range map[string]string{"cloud-credential.huawei." + key: "x", "cloud-credential.huawei.region": "region-1"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := ReadOperatorCredentials(dir)
		if err == nil || !strings.Contains(err.Error(), key+" is set from the installation document") {
			t.Errorf("ReadOperatorCredentials with a file of %s: err = %v; want a refusal", key, err)
		}
		if _, read := got["huawei"][key]; read || got["huawei"]["region"] != "region-1" {
			t.Errorf("ReadOperatorCredentials with a file of %s = %v; want the region and not the key", key, got)
		}
	}
	if fe := RefuseCloudCallKeys(map[string]string{"access_key": "a", "region": "r"}); fe != nil {
		t.Errorf("RefuseCloudCallKeys refused the keys of a check: %v", fe)
	}
}

// StampCloudCall replaces any value of the keys, and leaves a region that the
// credentials name.
func TestStampCloudCall_ReplacesTheSettingsAndKeepsTheRegion(t *testing.T) {
	withParent(t, "", testInstallationB)
	p, err := EffectiveProfile("huawei", testInstallationB)
	if err != nil {
		t.Fatal(err)
	}
	creds := map[string]string{CloudAPIDomainKey: "elsewhere.example.test", CloudAPIInsecureTLSKey: "true", "region": "region-7"}
	if err := StampCloudCall(creds, p); err != nil {
		t.Fatal(err)
	}
	if creds[CloudAPIDomainKey] != "cloud-b.example.test" || creds[CloudAPIInsecureTLSKey] != "false" || creds["region"] != "region-7" {
		t.Errorf("creds = %v; want the document's domain and TLS posture and the named region", creds)
	}
	delete(creds, "region")
	if err := StampCloudCall(creds, p); err != nil || creds["region"] != "region-1" {
		t.Errorf("creds = %v, %v; want the one region of the document", creds, err)
	}
}

// A kept variables file of today's form gets the installation variables and
// the zone from the effective profile; a value the file holds is kept, and a
// file that holds all of them is not written again.
func TestRegenerateInstallationVariables_KeepsWhatTheFileHolds(t *testing.T) {
	withParent(t, "", testInstallation)
	withDouble(t, func(spec *providers.ProvisionSpec) {
		for i := range spec.Regions {
			spec.Regions[i].Zone = "region-1a"
		}
	}, func(providers.ProvisionSpec) (map[string]any, error) {
		return map[string]any{"image_id": "from-the-profile", "huawei_project_id": "from-the-request"}, nil
	})
	path := filepath.Join(t.TempDir(), "tofu.auto.tfvars.json")
	if err := os.WriteFile(path, []byte(`{"huawei_project_id":"kept","regions":[{"code":"a","cloud_region":"region-1","availability_zone":""},{"code":"b","cloud_region":"region-1","availability_zone":"kept-zone"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req := huaweiValidBase()
	req.Installation = testInstallation
	if err := RegenerateInstallationVariables(path, req); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Clean(path))
	want := `{"huawei_project_id":"kept","image_id":"from-the-profile","provider_api_cidrs":["192.0.2.0/24"],"regions":[{"availability_zone":"region-1a","cloud_region":"region-1","code":"a"},{"availability_zone":"kept-zone","cloud_region":"region-1","code":"b"}]}`
	var got any
	_ = json.Unmarshal(raw, &got)
	compact, _ := json.Marshal(got)
	if string(compact) != want {
		t.Errorf("regenerated = %s\nwant %s", compact, want)
	}
	info, _ := os.Stat(path)
	if err := RegenerateInstallationVariables(path, req); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.Stat(path); !again.ModTime().Equal(info.ModTime()) {
		t.Error("a file that holds every variable was written again")
	}
}

// The destroy of a kept workdir of today's form regenerates its installation
// variables before any tofu command: the stand-in tofu fails the first one,
// and the file already holds them (CLD-162).
func TestDestroy_RegeneratesAnOldWorkdirBeforeAnyTofuCommand(t *testing.T) {
	withParent(t, "", testInstallation)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tofu"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // a stand-in program of the test
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	module, err := filepath.Abs(filepath.Join(ProvidersDir, "huawei"))
	if err != nil {
		t.Fatal(err)
	}
	req := huaweiValidBase()
	req.Regions, req.DeploymentID = nil, "0123456789abcdef"
	work := t.TempDir()
	dir := filepath.Join(work, req.workdirKey())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tofu.auto.tfvars.json")
	kept := `{"catalyst_api_url":"https://console.parent.example.test/sovereign","regions":[{"code":"a","cloud_region":"region-1","availability_zone":""}],"variables":{}}`
	if err := os.WriteFile(path, []byte(kept), 0o600); err != nil {
		t.Fatal(err)
	}
	err = (&Provisioner{WorkDir: work, ModulePath: module}).Destroy(context.Background(), req, make(chan Event, 256))
	if err == nil || !strings.Contains(err.Error(), "tofu init") {
		t.Fatalf("Destroy = %v; want the stand-in tofu's failure", err)
	}
	var vars map[string]any
	raw, _ := os.ReadFile(filepath.Clean(path))
	if err := json.Unmarshal(raw, &vars); err != nil {
		t.Fatal(err)
	}
	if cidrs, _ := vars["provider_api_cidrs"].([]any); len(cidrs) != 1 || cidrs[0] != "192.0.2.0/24" {
		t.Errorf("provider_api_cidrs = %v; want the installation's, written before tofu ran", vars["provider_api_cidrs"])
	}
}
