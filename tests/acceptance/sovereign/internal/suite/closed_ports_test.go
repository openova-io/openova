package suite

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"
)

// TestGatePolicyAdmitsEveryProbedPort compares the ports the checks probe with
// the NetworkPolicy the release gate really creates for its Job: a port the
// policy leaves out times out on the policy itself and would read as closed.
func TestGatePolicyAdmitsEveryProbedPort(t *testing.T) {
	const root = "../../../../../"
	raw, err := exec.Command("bash", root+"scripts/gate-parent-job.sh", "policy", "gate-9-1-live-abcdef", "203.0.113.1").Output()
	if err != nil {
		t.Fatalf("the policy of the gate's Job could not be printed: %v", err)
	}
	var policy struct {
		Spec struct {
			Egress []struct {
				Ports []struct {
					Protocol string
					Port     int
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatalf("decode the policy: %v", err)
	}
	admitted := map[string][]int{}
	for _, rule := range policy.Spec.Egress {
		for _, p := range rule.Ports {
			admitted[p.Protocol] = append(admitted[p.Protocol], p.Port)
		}
	}

	// The checks' own ports.
	for _, port := range edgePublicPorts {
		if !slices.Contains(admitted["TCP"], port) {
			t.Errorf("NET-G13 probes TCP %d, which the policy of the gate's Job does not admit: its silence would read as closed", port)
		}
	}
	for _, port := range []int{entryControlPort, peerPortsControlPort} {
		if !slices.Contains(admitted["TCP"], port) {
			t.Errorf("a control dials TCP %d, which the policy of the gate's Job does not admit", port)
		}
	}
	// WAF-4 takes its ports from the listeners of the Gateways: the ports every
	// pack sets, and the defaults of the bootstrap kit for a pack that sets none.
	gatewayPort := regexp.MustCompile(`(\w+_GATEWAY_HTTPS?_PORT)(?:: "|:=)(\d+)`)
	var packs []string
	for _, pattern := range []string{"providers/*/variables/provider-variables.yaml", "bootstrap-kit/*.yaml"} {
		files, err := filepath.Glob(root + "clusters/_template/" + pattern)
		if err != nil {
			t.Fatal(err)
		}
		ports := 0
		for _, file := range files {
			text, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			ports += len(gatewayPort.FindAll(text, -1))
		}
		if ports == 0 {
			t.Fatalf("%s: no port of a Gateway was found in %d files", pattern, len(files))
		}
		packs = append(packs, files...)
	}
	for _, pack := range packs {
		text, err := os.ReadFile(pack)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range gatewayPort.FindAllStringSubmatch(string(text), -1) {
			if port, _ := strconv.Atoi(m[2]); !slices.Contains(admitted["TCP"], port) {
				t.Errorf("WAF-4 probes TCP %d (%s of %s), which the policy of the gate's Job does not admit", port, m[1], pack)
			}
		}
	}

	// And the list the verdicts are judged by is the policy, no more and no less.
	want := slices.Sorted(slices.Values(gatePolicyTCPPorts))
	if got := slices.Sorted(slices.Values(admitted["TCP"])); !slices.Equal(got, want) {
		t.Errorf("the policy admits TCP %v, gatePolicyTCPPorts is %v", got, want)
	}
	if got := admitted["UDP"]; !slices.Equal(got, []int{nameServersPort}) {
		t.Errorf("the policy admits UDP %v, want port %d alone", got, nameServersPort)
	}
}
