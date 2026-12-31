// Package firstbootlog reads the cloud-init log that a node uploads during its
// first boot.
package firstbootlog

import (
	"fmt"
	"regexp"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// MaxNodeKeyLen bounds the file name of a node's log. HOST_NAME_MAX is 64 on
// Linux; 96 leaves room without letting a hostile caller push the path
// toward NAME_MAX.
const MaxNodeKeyLen = 96

// Phase is the phase of an event read from a node's log.
const Phase = "first-boot"

// fallback is the line oci_fetch and the first-boot program write when an
// install file is not at the origin registry and the node takes it from the
// internet instead: the file, its tag and the answer of the registry.
var fallback = regexp.MustCompile(`oci_fetch: ([a-z0-9-]{1,63}):([A-Za-z0-9._-]{1,128}) not at the origin \(([^()\r\n]{0,64})\), fallback `)

// Fallbacks returns one warning for each install file that the node took from
// the internet (SOV-624). A node uploads its whole log again and again, so a
// fallback that the events before hold already is not returned a second time.
func Fallbacks(node string, log []byte, before []provisioner.Event) []provisioner.Event {
	if node == "" {
		node = "unnamed"
	}
	reported := map[string]bool{}
	for _, ev := range before {
		reported[ev.Message] = true
	}
	var out []provisioner.Event
	for _, m := range fallback.FindAllSubmatch(log, -1) {
		msg := fmt.Sprintf("First boot of node %s: %s:%s was not at the origin registry (%s), so the node took it from the internet", node, m[1], m[2], m[3])
		if reported[msg] {
			continue
		}
		reported[msg] = true
		out = append(out, provisioner.Event{Time: time.Now().UTC().Format(time.RFC3339), Phase: Phase, Level: "warn", Message: msg})
	}
	return out
}
