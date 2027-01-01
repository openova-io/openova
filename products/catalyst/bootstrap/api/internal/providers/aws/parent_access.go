// parent_access.go: providers.ParentAccess of this adapter. The module opens
// port 6443 for the parent in the security group of each region
// (infra/providers/aws/main.tf, local.api_rules) and puts the deployment tag on
// everything it makes. The adapter finds the groups by that tag, so a group
// another deployment or the account's owner made is never read or changed.

package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.ParentAccess = (*Provider)(nil)

// ruleGoneCode is the answer to the removal of a rule that is not there.
const ruleGoneCode = "InvalidPermission.NotFound"

type groupsAnswer struct {
	XMLName   xml.Name   `xml:"DescribeSecurityGroupsResponse"`
	Groups    []ec2Group `xml:"securityGroupInfo>item"`
	NextToken string     `xml:"nextToken"`
}

type ec2Group struct {
	GroupID string          `xml:"groupId"`
	Ingress []ec2Permission `xml:"ipPermissions>item"`
	Tags    []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
}

type ec2Permission struct {
	Protocol string   `xml:"ipProtocol"`
	From     *int     `xml:"fromPort"`
	To       *int     `xml:"toPort"`
	Sources  []string `xml:"ipRanges>item>cidrIp"`
}

// reachesAPI reports whether the permission covers the API port. -1 is every
// protocol; a tcp permission without ports is read as every port.
func (e ec2Permission) reachesAPI() bool {
	switch e.Protocol {
	case "-1":
		return true
	case "tcp", "6":
		return (e.From == nil || *e.From <= providers.APIPort) && (e.To == nil || *e.To >= providers.APIPort)
	}
	return false
}

// apiAlone reports whether the permission is the module's: the API port alone.
func (e ec2Permission) apiAlone() bool {
	return e.Protocol == "tcp" && e.From != nil && e.To != nil && *e.From == providers.APIPort && *e.To == providers.APIPort
}

// CloseParentAccess implements providers.ParentAccess.
func (p *Provider) CloseParentAccess(ctx context.Context, in providers.ParentAccessInput) error {
	c, err := credentialsOf(in.Creds)
	if err != nil {
		return err
	}
	return p.eachDeploymentGroup(ctx, c, in, func(region string, g ec2Group) error {
		for _, perm := range g.Ingress {
			if !perm.apiAlone() {
				continue
			}
			for _, source := range perm.Sources {
				if !slices.Contains(in.Sources, source) {
					continue
				}
				if err := p.revokeAPIRule(ctx, c, region, g.GroupID, source); err != nil {
					return fmt.Errorf("aws: remove the rule of the security group %s in %s: %w", g.GroupID, region, err)
				}
			}
		}
		return nil
	})
}

// OpenParentAccess implements providers.ParentAccess.
func (p *Provider) OpenParentAccess(ctx context.Context, in providers.ParentAccessInput) ([]string, error) {
	c, err := credentialsOf(in.Creds)
	if err != nil {
		return nil, err
	}
	var open []string
	err = p.eachDeploymentGroup(ctx, c, in, func(region string, g ec2Group) error {
		for _, perm := range g.Ingress {
			for _, source := range perm.Sources {
				if perm.reachesAPI() && slices.Contains(in.Sources, source) {
					open = appendNew(open, providers.ParentAccessLine("the security group "+g.GroupID, region, source))
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return open, nil
}

// eachDeploymentGroup calls do with every security group of the deployment in
// each region of in. A region that lists none is an error: the module made one.
func (p *Provider) eachDeploymentGroup(ctx context.Context, c credentials, in providers.ParentAccessInput, do func(region string, g ec2Group) error) error {
	if err := in.Check(); err != nil {
		return fmt.Errorf("aws: %w", err)
	}
	if strings.TrimSpace(in.DeploymentID) == "" {
		return errors.New("aws: no deployment id, so no tag selects the security groups")
	}
	regions, err := in.CloudRegions()
	if err != nil {
		return fmt.Errorf("aws: %w", err)
	}
	for _, region := range regions {
		groups, err := p.deploymentGroups(ctx, c, region, in.DeploymentID)
		if err != nil {
			return fmt.Errorf("aws: the security groups in %s are not known: %w", region, err)
		}
		if len(groups) == 0 {
			return fmt.Errorf("aws: the cloud lists no security group of the deployment in %s", region)
		}
		for _, g := range groups {
			if err := do(region, g); err != nil {
				return err
			}
		}
	}
	return nil
}

// deploymentGroups reads every page of the region's security groups that carry
// the deployment tag. The tag is compared again exactly: a filter value of the
// cloud may hold wildcards.
func (p *Provider) deploymentGroups(ctx context.Context, c credentials, region, deploymentID string) ([]ec2Group, error) {
	var out []ec2Group
	token := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, fmt.Errorf("the list has more than %d pages", maxPages)
		}
		q := url.Values{}
		q.Set("Action", "DescribeSecurityGroups")
		q.Set("Version", ec2Version)
		q.Set("MaxResults", ec2PageSize)
		q.Set("Filter.1.Name", "tag:"+volumeDeploymentTag)
		q.Set("Filter.1.Value.1", deploymentID)
		if token != "" {
			q.Set("NextToken", token)
		}
		body, err := p.query(ctx, p.client, c, region, q)
		if err != nil {
			return nil, err
		}
		var answer groupsAnswer
		if err := xml.Unmarshal(body, &answer); err != nil {
			return nil, fmt.Errorf("the answer cannot be read: %w", err)
		}
		for _, g := range answer.Groups {
			for _, t := range g.Tags {
				if t.Key == volumeDeploymentTag && t.Value == deploymentID {
					out = append(out, g)
					break
				}
			}
		}
		if answer.NextToken == "" {
			return out, nil
		}
		token = answer.NextToken
	}
}

// revokeAPIRule removes one rule. One that is gone already is no error.
func (p *Provider) revokeAPIRule(ctx context.Context, c credentials, region, group, source string) error {
	port := strconv.Itoa(providers.APIPort)
	q := url.Values{}
	q.Set("Action", "RevokeSecurityGroupIngress")
	q.Set("Version", ec2Version)
	q.Set("GroupId", group)
	q.Set("IpPermissions.1.IpProtocol", "tcp")
	q.Set("IpPermissions.1.FromPort", port)
	q.Set("IpPermissions.1.ToPort", port)
	q.Set("IpPermissions.1.IpRanges.1.CidrIp", source)
	_, err := p.query(ctx, p.client, c, region, q)
	if err != nil && strings.Contains(err.Error(), ruleGoneCode) {
		return nil
	}
	return err
}
