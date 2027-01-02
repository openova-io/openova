package runner

import (
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The ways the nodes of a cluster encrypt the traffic between them. Every node
// of a cluster uses the same one; the first boot chose it
// (core/cmd/sovereign-ops/internal/firstboot/machine_encryption.go).
const (
	EncryptionWireGuard = "wireguard"
	EncryptionIPsec     = "ipsec"

	// ReasonEncryption is a machine whose kernel cannot do what the cluster does.
	ReasonEncryption = "EncryptionNotSupported"

	// xfrmStat is the file of a kernel that has the framework of IPsec and counts
	// its errors. knownModule is one every node needs: a modprobe that does not
	// know it does not tell which modules the kernel has.
	xfrmStat    = "/proc/net/xfrm_stat"
	knownModule = "overlay"
)

// encryptionModules are the kernel modules of each way, the same as the first
// boot's.
var encryptionModules = map[string][]string{
	EncryptionWireGuard: {"wireguard"},
	EncryptionIPsec:     {"esp4", "xfrm_user", "xfrm_algo", "gcm", "ctr", "seqiv"},
}

// checkEncryption reads whether the kernel can encrypt the way the cluster does.
// It loads no module. nil: it can.
func checkEncryption(m rootShell, mode string, facts *runresult.Worker) *taskResult {
	command := "for m in " + knownModule + " " + strings.Join(encryptionModules[mode], " ") + "; do modprobe -n -q $m || echo $m; done"
	if mode == EncryptionIPsec {
		command = "test -f " + xfrmStat + " || echo xfrm; " + command
	}
	out, err := m.run(command, "")
	if err != nil {
		t := failed("the kernel's modules were not read: %v", err)
		return &t
	}
	missing := strings.Fields(out)
	if slices.Contains(missing, knownModule) {
		t := failed("modprobe on the machine does not tell which modules the kernel has (it does not know %s, which every node needs)", knownModule)
		return &t
	}
	if len(missing) > 0 {
		return notFit(facts, ReasonEncryption, "the cluster encrypts the traffic between its machines with %s, and the machine's kernel has no %s: "+
			"install the package with the kernel's further modules, or start the machine with a kernel that has them; nothing was changed", mode, strings.Join(missing, ", no "))
	}
	return nil
}
