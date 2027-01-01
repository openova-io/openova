// parent_access.go: providers.ParentAccess of this adapter. The unit
// day2/provisioner-access opens port 6443 for the parent in the security group
// <prefix>-<region code>-sg of each region, which the module makes
// (infra/providers/huawei/main.tf, huaweicloud_networking_secgroup.region).

package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.ParentAccess = (*Provider)(nil)

type regionGroup struct {
	Name string `json:"name"`
	// Rules is nil when the answer carries no rules, which is not an empty list.
	Rules *[]groupRule `json:"security_group_rules"`
}

type groupRule struct {
	ID        string  `json:"id"`
	Direction string  `json:"direction"`
	Protocol  *string `json:"protocol"`
	Min       *int    `json:"port_range_min"`
	Max       *int    `json:"port_range_max"`
	Source    *string `json:"remote_ip_prefix"`
}

// from reports whether the rule lets one of sources in to the API port. A rule
// without a protocol is for every protocol, one without ports for every port.
func (r groupRule) from(sources []string) bool {
	if r.Direction != "ingress" || r.Source == nil || !slices.Contains(sources, *r.Source) {
		return false
	}
	if r.Protocol != nil && *r.Protocol != "" && *r.Protocol != "tcp" && *r.Protocol != "6" {
		return false
	}
	return (r.Min == nil || *r.Min <= providers.APIPort) && (r.Max == nil || *r.Max >= providers.APIPort)
}

// apiAlone reports whether the rule is the unit's: tcp and the API port alone.
func (r groupRule) apiAlone() bool {
	return r.Protocol != nil && *r.Protocol == "tcp" && r.Min != nil && r.Max != nil && *r.Min == providers.APIPort && *r.Max == providers.APIPort
}

// CloseParentAccess implements providers.ParentAccess.
func (p *Provider) CloseParentAccess(ctx context.Context, in providers.ParentAccessInput) error {
	return eachRegionGroup(ctx, in, func(hw hwCreds, g regionGroup) error {
		for _, r := range *g.Rules {
			if !r.from(in.Sources) || !r.apiAlone() {
				continue
			}
			url := fmt.Sprintf("%s/v1/%s/security-group-rules/%s", endpointFor("vpc", hw.Region, hw.Domain), hw.ProjectID, r.ID)
			body, status, err := signedCall(ctx, hw, http.MethodDelete, url)
			if err == nil && status != http.StatusNotFound && (status < 200 || status > 299) {
				err = fmt.Errorf("status %d: %s", status, snippet(body, 240))
			}
			if err != nil {
				return fmt.Errorf("huawei: remove the rule of the security group %s: %w", g.Name, err)
			}
		}
		return nil
	})
}

// OpenParentAccess implements providers.ParentAccess.
func (p *Provider) OpenParentAccess(ctx context.Context, in providers.ParentAccessInput) ([]string, error) {
	var open []string
	err := eachRegionGroup(ctx, in, func(hw hwCreds, g regionGroup) error {
		for _, r := range *g.Rules {
			if r.from(in.Sources) {
				open = append(open, providers.ParentAccessLine("the security group "+g.Name, hw.Region, *r.Source))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return open, nil
}

// eachRegionGroup calls do with the security group of each region of in, once
// all are read. A group the cloud does not list is an error: the module made
// it, and a list may be cut short.
func eachRegionGroup(ctx context.Context, in providers.ParentAccessInput, do func(hw hwCreds, g regionGroup) error) error {
	hw, err := credsFromProviderCreds(in.Creds)
	if err != nil {
		return err
	}
	if err := in.Check(); err != nil {
		return fmt.Errorf("huawei: %w", err)
	}
	scope, err := newDeploymentScope(in.SovereignFQDN, in.DeploymentID)
	if err != nil {
		return fmt.Errorf("huawei: %w", err)
	}
	if _, err := in.CloudRegions(); err != nil {
		return fmt.Errorf("huawei: %w", err)
	}
	listed := map[string][]regionGroup{}
	for _, r := range in.Regions {
		at := hw
		at.Region = strings.TrimSpace(r.CloudRegion)
		groups, read := listed[at.Region]
		if !read {
			if groups, err = regionGroups(ctx, at); err != nil {
				return fmt.Errorf("huawei: the security groups in %s are not known: %w", at.Region, err)
			}
			listed[at.Region] = groups
		}
		name := scope.prefix + "-" + r.Code + "-sg"
		found := false
		for _, g := range groups {
			if g.Name != name {
				continue
			}
			if g.Rules == nil {
				return fmt.Errorf("huawei: the cloud answered no rules of the security group %s", name)
			}
			found = true
			if err := do(at, g); err != nil {
				return err
			}
		}
		if !found {
			return fmt.Errorf("huawei: the cloud does not list the security group %s in %s", name, at.Region)
		}
	}
	return nil
}

// regionGroups lists the security groups of the region with their rules.
func regionGroups(ctx context.Context, hw hwCreds) ([]regionGroup, error) {
	body, status, err := signedCall(ctx, hw, http.MethodGet, fmt.Sprintf("%s/v1/%s/security-groups", endpointFor("vpc", hw.Region, hw.Domain), hw.ProjectID))
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("status %d: %s", status, snippet(body, 240))
	}
	var answer struct {
		Groups *[]regionGroup `json:"security_groups"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("the answer cannot be read: %w", err)
	}
	if answer.Groups == nil {
		return nil, errors.New("the answer cannot be read: no security_groups")
	}
	return *answer.Groups, nil
}

// signedCall sends one signed request without a body under ctx.
func signedCall(ctx context.Context, hw hwCreds, method, url string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build the request: %w", err)
	}
	if _, err := signRequest(req, hw, nil); err != nil {
		return nil, 0, fmt.Errorf("sign the request: %w", err)
	}
	resp, err := httpClientFor(hw).Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("the cloud did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, 0, fmt.Errorf("the answer cannot be read: %w", err)
	}
	return body, resp.StatusCode, nil
}
