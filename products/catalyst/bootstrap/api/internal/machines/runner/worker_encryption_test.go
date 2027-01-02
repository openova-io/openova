package runner

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

const firstBootEncryption = "../../../../../../../core/cmd/sovereign-ops/internal/firstboot/machine_encryption.go"

// A machine joins only when its kernel encrypts the way the cluster does. The
// stand-in's modprobe does not know what stands in the file missing-modules.
func TestWorkerKernelMustEncryptAsTheClusterDoes(t *testing.T) {
	type test struct {
		name, mode, missing string
		framework           bool
		outcome             runresult.Outcome
	}
	tests := []test{
		{"WireGuard", EncryptionWireGuard, "", false, runresult.Succeeded},
		{"IPsec", EncryptionIPsec, "wireguard", true, runresult.Succeeded},
		{"IPsec here, WireGuard there", EncryptionWireGuard, "wireguard", true, runresult.Refused},
		{"WireGuard here, IPsec there", EncryptionIPsec, "", false, runresult.Refused},
		{"a modprobe that says no to all", EncryptionWireGuard, "wireguard\noverlay", true, runresult.Failed},
	}
	for _, module := range encryptionModules[EncryptionIPsec] {
		tests = append(tests, test{"IPsec without " + module, EncryptionIPsec, module, true, runresult.Refused})
	}
	for _, c := range tests {
		for _, task := range []string{TaskWorkerCheck, TaskWorkerJoin} {
			t.Run(c.name+"/"+task, func(t *testing.T) {
				cfg, env, bao, s := workerSetup(t, task)
				cfg.Worker.Encryption = c.mode
				s.put("missing-modules", c.missing+"\n")
				if c.framework {
					s.put(xfrmStat[1:], "")
				}
				before := s.files()
				doc := runFacts(t, cfg, env)
				if doc.Outcome != c.outcome {
					t.Fatalf("document %+v, want %s", doc, c.outcome)
				}
				if c.outcome == runresult.Refused && (doc.Worker == nil || doc.Worker.Reason != ReasonEncryption || !strings.Contains(doc.Message, c.mode)) {
					t.Errorf("worker %+v, message %q", doc.Worker, doc.Message)
				}
				if c.outcome != runresult.Succeeded && (!mapsEqual(before, s.files()) || bao.joinReads != 0) {
					t.Error("the machine was changed, or its join secret was read")
				}
			})
		}
	}
}

func TestWorkerPlanNamesOneWayToEncrypt(t *testing.T) {
	for mode, good := range map[string]bool{EncryptionWireGuard: true, EncryptionIPsec: true, "": false, "none": false, "wireguard ipsec": false} {
		said := ""
		c := Config{Mode: ModeSSH, Task: TaskWorkerCheck}
		parseWorker(&c, `{"uid":"`+testUID+`","node":"arm-1","servers":["10.0.0.10:6443"],"k3sVersion":"v1.35.10+k3s1","registryHost":"harbor.t99.omani.works","registries":"eA==","nodeArtifacts":"x","encryption":"`+mode+`"}`,
			func(format string, _ ...any) { said += format })
		if (said == "") != good {
			t.Errorf("%q: %s", mode, said)
		}
	}
}

// TestTheJoinAsksForWhatTheFirstBootAsks: the first machine chooses a way by
// one list of modules and the next machines are checked by another. The two
// programs are two Go modules, so the lists are read from the source.
func TestTheJoinAsksForWhatTheFirstBootAsks(t *testing.T) {
	src, err := os.ReadFile(firstBootEncryption)
	must(t, err)
	for what, want := range map[string]string{
		`var ipsecModules = strings\.Fields\("([^"]*)"\)`: strings.Join(encryptionModules[EncryptionIPsec], " "),
		`xfrmFile = "([^"]*)"`:                            xfrmStat,
		`knownModule = "([^"]*)"`:                         knownModule,
		`wireguardMode = "([^"]*)"`:                       EncryptionWireGuard,
		`ipsecMode     = "([^"]*)"`:                       EncryptionIPsec,
	} {
		if got := regexp.MustCompile(what).FindSubmatch(src); got == nil || string(got[1]) != want {
			t.Errorf("%s: the first boot has %q, the join %q", what, got, want)
		}
	}
	if !slices.Equal(encryptionModules[EncryptionWireGuard], []string{"wireguard"}) {
		t.Error("the module of WireGuard")
	}
}
