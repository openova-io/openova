package firstboot

import (
	"os"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/nodesshtrust"
)

// statSSH names what the platform's SSH trust (internal/nodesshtrust) left on
// the machine. The cluster laid it, not the preparation, so the record does not
// hold what was there before, and it may be the way the owner comes in at this
// moment: this program changes nothing of it.
func (m *machine) statSSH(f *findings) {
	include := slices.Contains(strings.Split(m.text(nodesshtrust.MainFile), "\n"), "Include "+nodesshtrust.DropIn)
	var files []string
	for _, p := range []string{nodesshtrust.DropIn, nodesshtrust.CAFile, nodesshtrust.KeptMain} {
		if m.exists(p) {
			files = append(files, p)
		}
	}
	if files == nil && !include {
		return // files of other names are not the platform's
	}
	var logins []string
	list, _ := os.ReadDir(m.path(nodesshtrust.PrincipalsDir))
	for _, e := range list {
		logins = append(logins, e.Name())
		files = append(files, nodesshtrust.PrincipalsDir+"/"+e.Name())
	}
	repair := "first make sure of another way in to this machine. Then delete these files"
	if include {
		files = append(files, nodesshtrust.MainFile)
		repair = "first make sure of another way in to this machine. Then take the line \"Include " + nodesshtrust.DropIn + "\" out of " + nodesshtrust.MainFile + " (never delete that file) and delete the others"
	}
	reason := "the machine still trusts the SSH keys of the removed installation"
	if logins != nil {
		reason += ", for the logins " + strings.Join(logins, ", ") + "; the platform makes such a login when the machine has none"
		repair += ", and the logins nobody needs"
	}
	f.add(foundLeft, findingStated, strings.Join(files, " "), reason, repair+"; run sshd -t, and only when it names no fault reload sshd")
}
