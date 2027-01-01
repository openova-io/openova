package providers

import (
	"fmt"
	"strings"
)

// deploymentIDLength is the length of an id the control plane gives a
// deployment (16 hexadecimal characters). A shorter text can be the start of
// another deployment's id.
const deploymentIDLength = 16

// CheckDeploymentID refuses an id by which nothing may be selected for a
// deletion: an empty one, one shorter than the control plane's ids, and one
// with a character such an id never holds. It is asked before the first call to
// a cloud.
func CheckDeploymentID(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("the deployment id is empty")
	}
	if len(id) < deploymentIDLength {
		return fmt.Errorf("the deployment id has %d characters, a whole one has %d", len(id), deploymentIDLength)
	}
	for _, c := range id {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789-", c) {
			return fmt.Errorf("the deployment id holds %q, which no deployment id does", c)
		}
	}
	return nil
}
