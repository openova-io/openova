// PRD-612: the create request switches the chat model of kit slot 39 on
// (MODEL_PLANE_CHAT), and is refused when no worker it asks for has an
// accelerator.

package provisioner

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	chatInstallation = "test-installation-accelerator"
	chatFlavor       = "acc.2xlarge.8"
)

// chatRequest is a valid request with one region whose workers are count
// machines of size, on an installation that offers one flavor with an
// accelerator, and the settable list of the contract.
func chatRequest(t *testing.T, value, size string, count int) Request {
	t.Helper()
	t.Setenv(EnvEgressCIDRs, cpsEgress)
	t.Setenv(EnvDefaultAdminCIDRs, cpsAdmin)
	list, err := os.ReadFile(filepath.Join(ProvidersDir, "..", "..", "docs", "contracts", "c5-kit-keys-settable.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, line := range strings.Split(string(list), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			keys = append(keys, line)
		}
	}
	settable(t, keys...)

	doc := string(testInstallationDoc(chatInstallation, "  api: {domain: example-cloud.test, authURL: \"\", insecureTLS: true}\n", "192.0.2.0/24"))
	const last = "      - {name: m7n.2xlarge.8,"
	testDocs[chatInstallation] = []byte(strings.Replace(doc, last,
		"      - {name: "+chatFlavor+", vcpu: 8, memoryGiB: 64, accelerators: 1, roles: [worker]}\n"+last, 1))
	t.Cleanup(func() { delete(testDocs, chatInstallation) })
	withParent(t, "", chatInstallation)

	req := huaweiValidBase()
	req.Installation = chatInstallation
	req.WorkerSize, req.WorkerCount = size, count
	if value != "" {
		req.KitKeys = map[string]string{"MODEL_PLANE_CHAT": value}
	}
	return req
}

// chatSlot is the values of slot 39 with the variables the creation writes.
func chatSlot(t *testing.T, req Request) (enabled any, gpus any) {
	t.Helper()
	vars, _ := readTfvarsOf(t, req)["variables"].(map[string]any)
	raw, err := os.ReadFile(filepath.Join(ProvidersDir, "..", "..", "clusters", "_template", "bootstrap-kit", "39-bp-vllm.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	variable := regexp.MustCompile(`\$\{([A-Z_]+)(?::=([^}]*))?\}`)
	text := variable.ReplaceAllStringFunc(string(raw), func(m string) string {
		part := variable.FindStringSubmatch(m)
		if v, ok := vars[part[1]].(string); ok && v != "" {
			return v
		}
		return part[2]
	})
	for _, doc := range strings.Split(text, "\n---\n") {
		var hr struct {
			Kind string `json:"kind"`
			Spec struct {
				Values struct {
					Enabled any            `json:"enabled"`
					GPU     map[string]any `json:"gpu"`
				} `json:"values"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &hr); err != nil {
			t.Fatal(err)
		}
		if hr.Kind == "HelmRelease" {
			return hr.Spec.Values.Enabled, hr.Spec.Values.GPU["count"]
		}
	}
	t.Fatal("slot 39 holds no HelmRelease")
	return nil, nil
}

func TestCreateSwitchesTheChatModelOn(t *testing.T) {
	for _, tc := range []struct {
		name, value, size string
		count             int
		on                bool
	}{
		{"on with a fitting pool", "true", chatFlavor, 1, true},
		{"off with a fitting pool", "false", chatFlavor, 1, false},
		{"not set", "", chatFlavor, 1, false},
		{"off without a fitting pool", "false", "m7n.2xlarge.8", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := chatRequest(t, tc.value, tc.size, tc.count)
			if status, err := AdmitRequest(&req); status != http.StatusOK || err != nil {
				t.Fatalf("AdmitRequest = %d, %v; want 200", status, err)
			}
			if on, gpus := chatSlot(t, req); on != tc.on || gpus != float64(1) {
				t.Fatalf("slot 39: enabled %v, gpu.count %v; want %v and one accelerator", on, gpus, tc.on)
			}
		})
	}
}

func TestCreateRefusesTheChatModelWithoutAPool(t *testing.T) {
	two := func(first, second string) func(*Request) {
		return func(r *Request) {
			r.BcpTopology = ""
			for i, size := range []string{first, second} {
				r.Regions = append(r.Regions, RegionSpec{Provider: "huawei", CloudRegion: r.Region, Code: []string{"region-a", "region-b"}[i],
					ControlPlaneSize: r.ControlPlaneSize, WorkerSize: size, WorkerCount: 1})
			}
		}
	}
	for _, tc := range []struct {
		name, value, size string
		count             int
		change            func(*Request)
		want              string // "" = admitted
	}{
		{"workers without an accelerator", "true", "m7n.2xlarge.8", 1, nil, `the cloud profile states none for the worker size "m7n.2xlarge.8"`},
		{"no worker", "true", chatFlavor, 0, nil, "asks for no worker"},
		{"accelerator in the primary region", "true", "", 0, two(chatFlavor, "m7n.2xlarge.8"), ""},
		{"accelerator in the secondary region only", "true", "", 0, two("m7n.2xlarge.8", chatFlavor), `of region "region-a"`},
		{"no boolean", "yes", chatFlavor, 1, nil, "must be true or false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := chatRequest(t, tc.value, tc.size, tc.count)
			if tc.change != nil {
				tc.change(&req)
			}
			status, err := AdmitRequest(&req)
			if tc.want == "" {
				if status != http.StatusOK || err != nil {
					t.Fatalf("AdmitRequest = %d, %v; want 200", status, err)
				}
				return
			}
			if status != http.StatusBadRequest || fieldOf(err) != "kitKeys.MODEL_PLANE_CHAT" || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("AdmitRequest = %d, %v; want 400 on kitKeys.MODEL_PLANE_CHAT with %q", status, err, tc.want)
			}
		})
	}
}
