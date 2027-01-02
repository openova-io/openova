package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// A node pool with bounds (infra/providers/aws/day2/nodepool, ADR-0068) is a
// scaling group and its launch template. They are in the state of the pool's
// own Workspace, inside the installation, and not in the state of the destroy.
// The wipe ends them with the machines before the destroy (pools_wipe.go) and
// looks again here after it. The module puts the deployment tag on both
// (volumeDeploymentTag).
const (
	groupKind    = "scaling_groups"
	templateKind = "launch_templates"

	autoscalingService  = "autoscaling"
	autoscalingVersion  = "2011-01-01"
	autoscalingPageSize = "100"
	templatePageSize    = "200"
)

// A group is listed until its last machine has ended: the wipe reads this many
// times, this far apart.
const (
	scalingReads = 30
	scalingPause = 10 * time.Second
)

// poolKinds are the kinds that removeScaling reads.
var poolKinds = []string{groupKind, templateKind}

// errTemplatesUnread: the groups of the region were read and the templates not.
var errTemplatesUnread = errors.New("the launch templates cannot be read")

// scalingObject is a scaling group or a launch template of the deployment.
type scalingObject struct {
	id     string // what a delete names: the name of a group, the id of a template
	status string // of a group that the cloud is deleting
}

type scalingGroupsAnswer struct {
	XMLName xml.Name `xml:"DescribeAutoScalingGroupsResponse"`
	Result  *struct {
		Groups []struct {
			Name   string `xml:"AutoScalingGroupName"`
			Status string `xml:"Status"`
			Tags   []struct {
				Key   string `xml:"Key"`
				Value string `xml:"Value"`
			} `xml:"Tags>member"`
		} `xml:"AutoScalingGroups>member"`
		NextToken string `xml:"NextToken"`
	} `xml:"DescribeAutoScalingGroupsResult"`
}

type templatesAnswer struct {
	XMLName xml.Name `xml:"DescribeLaunchTemplatesResponse"`
	Set     *struct {
		Templates []struct {
			ID   string `xml:"launchTemplateId"`
			Tags []struct {
				Key   string `xml:"key"`
				Value string `xml:"value"`
			} `xml:"tagSet>item"`
		} `xml:"item"`
	} `xml:"launchTemplates"`
	NextToken string `xml:"nextToken"`
}

// removeScaling removes the scaling groups and launch templates of the
// deployment in every cloud region of the record and writes what it removed
// into out, and what is left or could not be read. It reports whether it read
// every list to its end and none is left. It runs after the destroy, whatever
// that answered, and has the last word about both kinds: a kind counts as read
// when the last list of every region answered.
func (p *Provider) removeScaling(ctx context.Context, spec providers.WipeSpec, out *providers.WipeResult, progress func(string)) bool {
	fail := func(msg string) {
		out.Errors = append(out.Errors, msg)
	}
	unread := map[string]bool{}
	defer func() {
		for _, kind := range poolKinds {
			if unread[kind] {
				out.KindsNotRead = append(out.KindsNotRead, kind)
			} else {
				out.KindsRead = append(out.KindsRead, kind)
			}
		}
	}()
	var regions []string
	for _, r := range spec.Recorded.Regions {
		regions = appendNew(regions, strings.TrimSpace(r.CloudRegion))
	}
	c, err := credentialsOf(spec.Creds)
	if len(regions) == 0 {
		err = errors.New("the record of the deployment names no cloud region")
	}
	if err != nil {
		fail("scaling groups and launch templates not verified: " + err.Error())
		unread[groupKind], unread[templateKind] = true, true
		return false
	}
	clean := true
	for _, region := range regions {
		deleted, left, err := p.removeScalingIn(ctx, c, region, spec.DeploymentID)
		clean = clean && err == nil && len(left[groupKind])+len(left[templateKind]) == 0
		for _, kind := range poolKinds {
			unread[kind] = unread[kind] || err != nil && !errors.Is(err, errTemplatesUnread)
			for _, id := range deleted[kind] {
				out.ProviderPurge[kind] = appendNew(out.ProviderPurge[kind], id)
			}
			if n := len(deleted[kind]); n > 0 {
				progress(fmt.Sprintf("%s: %d %s of node pools deleted", region, n, strings.ReplaceAll(kind, "_", " ")))
			}
			for _, id := range sortedKeys(left[kind]) {
				if out.ResidualOrphans == nil {
					out.ResidualOrphans = map[string][]string{}
				}
				out.ResidualOrphans[kind] = append(out.ResidualOrphans[kind], id)
				fail(fmt.Sprintf("%s: %s not verified: %s is left: %s", region, strings.ReplaceAll(kind, "_", " "), id, left[kind][id]))
			}
		}
		if err != nil {
			unread[templateKind] = true
			fail(fmt.Sprintf("%s: scaling groups and launch templates not verified: %v", region, err))
		}
	}
	return clean
}

// removeScalingIn reads both lists of one region, deletes what they hold and
// reads again until they are empty or the reads are used up. A template is
// deleted only when no group is left, and an object counts as deleted only once
// a later read no longer lists it. Lists that were not empty before are read
// empty two times: a group may come back while its installation ends.
func (p *Provider) removeScalingIn(ctx context.Context, c credentials, region, deploymentID string) (deleted map[string][]string, left map[string]map[string]string, err error) {
	deleted = map[string][]string{}
	asked := map[string]map[string]bool{groupKind: {}, templateKind: {}}
	mustConfirm := false
	for read := 1; ; read++ {
		groups, err := p.groupsOf(ctx, c, region, deploymentID)
		if err != nil {
			return deleted, left, fmt.Errorf("the scaling groups cannot be read: %w", err)
		}
		templates, err := p.templatesOf(ctx, c, region, deploymentID)
		if err != nil {
			return deleted, left, fmt.Errorf("%w: %w", errTemplatesUnread, err)
		}
		left = map[string]map[string]string{groupKind: {}, templateKind: {}}
		for kind, found := range map[string][]scalingObject{groupKind: groups, templateKind: templates} {
			for _, o := range found {
				left[kind][o.id] = "it is still listed"
			}
			for _, id := range sortedKeys(asked[kind]) {
				if _, listed := left[kind][id]; !listed {
					deleted[kind] = append(deleted[kind], id)
					delete(asked[kind], id)
				}
			}
		}
		none := len(groups)+len(templates) == 0
		if none && !mustConfirm {
			return deleted, left, nil
		}
		if read == scalingReads {
			if none {
				return deleted, left, errors.New("the empty lists were not read a second time")
			}
			return deleted, left, nil
		}
		mustConfirm = !none
		for _, g := range groups {
			if g.status != "" {
				left[groupKind][g.id] = "its status is " + g.status
			} else if err := p.deleteGroup(ctx, c, region, g.id); err != nil {
				left[groupKind][g.id] = err.Error()
			} else {
				asked[groupKind][g.id] = true
			}
		}
		for _, t := range templates {
			if len(groups) > 0 {
				left[templateKind][t.id] = "a scaling group is still listed"
			} else if err := p.deleteTemplate(ctx, c, region, t.id); err != nil {
				left[templateKind][t.id] = err.Error()
			} else {
				asked[templateKind][t.id] = true
			}
		}
		if err := p.wait(ctx, scalingPause); err != nil {
			return deleted, left, err
		}
	}
}

// groupsOf reads every page of the deployment's scaling groups of one region:
// the whole list, or an error. The tag is compared exactly, since a filter
// value of the cloud may hold wildcards.
func (p *Provider) groupsOf(ctx context.Context, c credentials, region, deploymentID string) ([]scalingObject, error) {
	var found []scalingObject
	token := ""
	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("Action", "DescribeAutoScalingGroups")
		q.Set("Version", autoscalingVersion)
		q.Set("MaxRecords", autoscalingPageSize)
		q.Set("Filters.member.1.Name", "tag:"+volumeDeploymentTag)
		q.Set("Filters.member.1.Values.member.1", deploymentID)
		if token != "" {
			q.Set("NextToken", token)
		}
		body, err := p.call(ctx, p.client, c, p.autoscaling(region), autoscalingService, region, q)
		if err != nil {
			return nil, err
		}
		var answer scalingGroupsAnswer
		if err := xml.Unmarshal(body, &answer); err != nil {
			return nil, fmt.Errorf("the answer cannot be read: %w", err)
		}
		if answer.Result == nil {
			return nil, errors.New("the answer cannot be read: no DescribeAutoScalingGroupsResult element")
		}
		for _, g := range answer.Result.Groups {
			for _, t := range g.Tags {
				if t.Key != volumeDeploymentTag || t.Value != deploymentID {
					continue
				}
				if g.Name == "" {
					return nil, errors.New("the answer cannot be read: a scaling group without a name")
				}
				found = append(found, scalingObject{id: g.Name, status: g.Status})
			}
		}
		if token = answer.Result.NextToken; token == "" {
			return found, nil
		}
	}
	return nil, fmt.Errorf("more than %d pages", maxPages)
}

// templatesOf reads every page of the deployment's launch templates of one
// region, as groupsOf reads the groups.
func (p *Provider) templatesOf(ctx context.Context, c credentials, region, deploymentID string) ([]scalingObject, error) {
	var found []scalingObject
	token := ""
	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("Action", "DescribeLaunchTemplates")
		q.Set("Version", ec2Version)
		q.Set("MaxResults", templatePageSize)
		q.Set("Filter.1.Name", "tag:"+volumeDeploymentTag)
		q.Set("Filter.1.Value.1", deploymentID)
		if token != "" {
			q.Set("NextToken", token)
		}
		body, err := p.query(ctx, p.client, c, region, q)
		if err != nil {
			return nil, err
		}
		var answer templatesAnswer
		if err := xml.Unmarshal(body, &answer); err != nil {
			return nil, fmt.Errorf("the answer cannot be read: %w", err)
		}
		if answer.Set == nil {
			return nil, errors.New("the answer cannot be read: no launchTemplates element")
		}
		for _, o := range answer.Set.Templates {
			for _, t := range o.Tags {
				if t.Key != volumeDeploymentTag || t.Value != deploymentID {
					continue
				}
				if o.ID == "" {
					return nil, errors.New("the answer cannot be read: a launch template without an id")
				}
				found = append(found, scalingObject{id: o.ID})
			}
		}
		if token = answer.NextToken; token == "" {
			return found, nil
		}
	}
	return nil, fmt.Errorf("more than %d pages", maxPages)
}

// deleteGroup deletes one scaling group together with its machines.
func (p *Provider) deleteGroup(ctx context.Context, c credentials, region, name string) error {
	q := url.Values{}
	q.Set("Action", "DeleteAutoScalingGroup")
	q.Set("Version", autoscalingVersion)
	q.Set("AutoScalingGroupName", name)
	q.Set("ForceDelete", "true")
	_, err := p.call(ctx, p.client, c, p.autoscaling(region), autoscalingService, region, q)
	return err
}

// deleteTemplate deletes one launch template with all its versions.
func (p *Provider) deleteTemplate(ctx context.Context, c credentials, region, id string) error {
	q := url.Values{}
	q.Set("Action", "DeleteLaunchTemplate")
	q.Set("Version", ec2Version)
	q.Set("LaunchTemplateId", id)
	_, err := p.query(ctx, p.client, c, region, q)
	return err
}
