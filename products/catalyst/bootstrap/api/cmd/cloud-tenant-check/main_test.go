package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const document = `apiVersion: catalyst.openova.io/v1alpha1
kind: CloudProfile
metadata: {name: site-a}
spec:
  extends: huawei
  lifecycle: proven
  api: {domain: example-cloud.test, authURL: "", insecureTLS: false}
  network: {apiCIDRs: ["192.0.2.0/24"]}
  regions:
    - {code: region-1, label: Region 1, location: Example City, zones: [region-1a], defaultZone: region-1a}
  compute:
    image: 00000000-0000-0000-0000-000000000000
    flavors:
      - {name: example.xlarge.8, vcpu: 4, memoryGiB: 32, roles: [control-plane, worker]}
    defaults: {controlPlaneFlavor: example.xlarge.8, workerFlavor: example.xlarge.8}
  registry: {mirrorEndpoint: "https://registry-mirror.example-cloud.test"}
`

const keys = `{"access_key":"ONE-KEY","secret_key":"ITS-SECRET","project_id":"THE-PROJECT"}`

// standIn answers the check in place of the cloud.
type standIn struct {
	report providers.TenantReport
	creds  *providers.ProviderCreds
}

func (s standIn) CheckTenant(_ context.Context, _ *cloudprofile.Profile, c providers.ProviderCreds) (providers.TenantReport, error) {
	*s.creds = c
	return s.report, nil
}

func ask(t *testing.T, doc, in string, report providers.TenantReport, args ...string) (code int, out, errs string, creds providers.ProviderCreds) {
	t.Helper()
	orig := checkerOf
	defer func() { checkerOf = orig }()
	if _, ok, err := orig("huawei"); !ok || err != nil {
		t.Fatalf("the pack has no check: %v, %v", ok, err)
	}
	checkerOf = func(string) (providers.TenantChecker, bool, error) { return standIn{report, &creds}, true, nil }
	file := filepath.Join(t.TempDir(), "site-a.yaml")
	if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	var stdout, stderr bytes.Buffer
	code = run(append(append([]string{"-providers", dir}, args...), file), strings.NewReader(in), &stdout, &stderr)
	return code, stdout.String(), stderr.String(), creds
}

func TestRun_TheReport(t *testing.T) {
	for name, tc := range map[string]struct {
		report providers.TenantReport
		code   int
		out    string
	}{
		"complete": {providers.TenantReport{Found: []string{"the image"}}, 0, "there     the image\n"},
		"missing":  {providers.TenantReport{Found: []string{"a"}, Missing: []string{"b"}}, 1, "there     a\nmissing   b\n"},
		"not read": {providers.TenantReport{Found: []string{"a"}, Unread: []string{"c: ITS-SECRET of ONE-KEY"}}, 1, "there     a\nnot read  c: [redacted] of [redacted]\n"},
		"nothing":  {providers.TenantReport{}, 1, ""},
	} {
		code, out, errs, creds := ask(t, document, keys, tc.report)
		if code != tc.code || out != tc.out || errs != "" {
			t.Errorf("%s: exit %d, %q, %q; want %d, %q", name, code, out, errs, tc.code, tc.out)
		}
		if creds.Get("region") != "region-1" || creds.Get(provisioner.CloudAPIDomainKey) != "example-cloud.test" {
			t.Errorf("%s: the check was not given the region and the domain of the document", name)
		}
	}
}

func TestRun_Refused(t *testing.T) {
	for name, tc := range map[string]struct{ doc, in, want string }{
		"no credentials":        {document, "", "standard input"},
		"no JSON":               {document, "ONE-KEY", "standard input"},
		"a setting of the call": {document, `{"` + provisioner.CloudAPIDomainKey + `":"elsewhere.test"}`, "comes from the installation document"},
		"a broken document":     {strings.Replace(document, "image: 0", "picture: 0", 1), keys, "picture"},
	} {
		code, out, errs, _ := ask(t, tc.doc, tc.in, providers.TenantReport{Found: []string{"x"}})
		if code != 2 || out != "" || !strings.Contains(errs, tc.want) || strings.Contains(errs, "ONE-KEY") {
			t.Errorf("%s: exit %d, %q, %q; want 2 and %q", name, code, out, errs, tc.want)
		}
	}
}

// The document that the guide shows (RUNBOOKS 2.48) is one that the check takes.
func TestRun_TheDocumentOfTheGuide(t *testing.T) {
	guide, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "docs", "RUNBOOKS.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(guide), "\n### 2.48 ")
	_, rest, _ := strings.Cut(section, "```yaml\n")
	doc, _, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatal("the guide shows no document")
	}
	if code, _, errs, _ := ask(t, doc, keys, providers.TenantReport{Found: []string{"x"}}); code != 0 {
		t.Errorf("exit %d: %s", code, errs)
	}
}
