package providers

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// APIPort is the port of the Kubernetes API, the one the creation opens for
// the address ranges of the parent.
const APIPort = 6443

// ParentAccessInput names what the creation opened for the parent on one cloud.
type ParentAccessInput struct {
	Creds         ProviderCreds
	DeploymentID  string
	SovereignFQDN string
	// Regions are the regions of this cloud, as the module's variables name them.
	Regions []ParentAccessRegion
	// Sources are the address ranges of the parent. A range the
	// sovereign-admin opened too is not in the list: its rule is the owner's.
	Sources []string
}

// ParentAccessRegion is one region of the cloud.
type ParentAccessRegion struct {
	Code        string `json:"code"`
	CloudRegion string `json:"cloudRegion"`
}

// ParentAccess closes on the cloud what the creation opened for the parent, and
// reads what is open. Both calls are levels, not edges: a repeat is safe.
type ParentAccess interface {
	// CloseParentAccess removes, from the packet filters the module made for
	// the deployment, every rule that lets a source of in reach APIPort and
	// nothing else. No other rule changes. nil says that the cloud took each
	// call; only OpenParentAccess says that the access is closed.
	CloseParentAccess(ctx context.Context, in ParentAccessInput) error
	// OpenParentAccess returns one line for each rule that lets a source of in
	// reach APIPort, also one that opens more than that port. An empty list is
	// the cloud's answer that nothing is open. An error says that it is not
	// known: a call that failed, an answer that cannot be read, or a filter of
	// the deployment the cloud does not list. No text holds a value of the
	// credentials.
	OpenParentAccess(ctx context.Context, in ParentAccessInput) (open []string, err error)
}

// Check refuses an input that names no region, no source, or a source that is
// not an IPv4 range in its canonical form or is the whole internet.
func (in ParentAccessInput) Check() error {
	if len(in.Regions) == 0 {
		return errors.New("regions names no region")
	}
	for _, r := range in.Regions {
		if r.Code == "" {
			return errors.New("a region of regions has no code")
		}
	}
	if len(in.Sources) == 0 {
		return errors.New("sources names no address range")
	}
	for _, s := range in.Sources {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Addr().Is4() || p.Bits() == 0 || p.Masked() != p {
			return errors.New("a value of sources is not an IPv4 range in its canonical form")
		}
	}
	return nil
}

// CloudRegions are the cloud's own names of the regions, each once.
func (in ParentAccessInput) CloudRegions() ([]string, error) {
	var out []string
	for _, r := range in.Regions {
		name := strings.TrimSpace(r.CloudRegion)
		if name == "" {
			return nil, fmt.Errorf("the region %s names no region of the cloud", r.Code)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, nil
}

// ParentAccessLine is the line of OpenParentAccess for one rule.
func ParentAccessLine(filter, region, source string) string {
	if region != "" {
		filter += " in " + region
	}
	return fmt.Sprintf("%s lets %s reach port %d", filter, source, APIPort)
}
