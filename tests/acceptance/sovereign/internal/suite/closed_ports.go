package suite

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"
)

// A port that stays silent is closed only for a caller that could have reached
// it. The release gate runs this program in a Job on the parent whose
// NetworkPolicy admits a fixed list of ports: a probe of any other port, or of
// an address the policy does not name, times out on that policy, and a lost
// route looks the same. So a check that reads silence as "closed" (NET-G13 and
// step WAF-4 of NET-G15) judges an address only when
//
//   - the probed port is one the Job's policy admits (gatePolicyTCPPorts,
//     which a test compares with the policy scripts/gate-parent-job.sh writes);
//   - a control answers first: from the same place, the same address accepts a
//     connection on a port that must be open there.
//
// Otherwise its verdict on the address is "not judged", which is never PASS: a
// Gateway with a listener on a port outside the list makes WAF-4 red with that
// reason until the policy and the list name the port.

// gatePolicyTCPPorts are the TCP ports the policy of the gate's Job admits
// toward the addresses of the Sovereign; UDP is admitted on port 53 alone. The
// pairs 8444/8081 and 8445/8082 are the inner ports of the shared and of the
// console Gateway behind a firewall (ADR-0050, point 12): WAF-4 must be able to
// find them open.
var gatePolicyTCPPorts = []int{nameServersPort, 80, entryControlPort, peerPortsControlPort, 8080, 8081, 8082, 8443, 8444, 8445}

// entryControlPort is the port that must be open at an entry address: the
// Gateway serves the console there. At a control plane's own outside address
// it is peerPortsControlPort, the Kubernetes API the gate itself uses.
const entryControlPort = 443

// closedControlTimeout bounds one control dial. The tests shorten it.
var closedControlTimeout = 5 * time.Second

// closedNotJudged says why silence of ports at address proves nothing, or ""
// when it does. dial connects over TCP and returns the reason it could not.
func closedNotJudged(ctx context.Context, dial func(context.Context, string) error, address string, control int, ports []int) string {
	for _, port := range ports {
		if !slices.Contains(gatePolicyTCPPorts, port) {
			return fmt.Sprintf("%s: not judged: the network policy of the release gate's Job does not admit port %d, so its silence says nothing", address, port)
		}
	}
	dctx, cancel := context.WithTimeout(ctx, closedControlTimeout)
	defer cancel()
	if err := dial(dctx, net.JoinHostPort(address, strconv.Itoa(control))); err != nil {
		return fmt.Sprintf("%s: not judged: port %d, which must be open there, does not answer from here either, so a silent port says nothing: %v", address, control, err)
	}
	return ""
}
